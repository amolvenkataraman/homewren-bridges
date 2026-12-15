// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"hcp-bridges/discord/discordapi"
	"hcp-bridges/discord/hcp"
	"hcp-bridges/discord/state"
)

// discordLoop handles Gateway dispatches one at a time, in order. A
// dispatch that fails because hcpd (or Discord) is down is tried again
// until it goes through (persist), so nothing is dropped during an outage:
// later dispatches wait in the Gateway's queue (1024 of them); once that is
// full the Gateway stops reading, and Discord replays what was missed when
// the session resumes. If Discord won't resume it, the new session's
// catch-up fetches the messages after the last one relayed.
func (b *Bridge) discordLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d := <-b.gw.Events:
			err := b.persist(ctx, "discord "+d.Type, func() error { return b.onDiscord(ctx, d) })
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				b.log.Printf("discord %s: %v", d.Type, err)
			}
		}
	}
}

func (b *Bridge) onDiscord(ctx context.Context, d discordapi.Dispatch) error {
	switch d.Type {
	case "READY":
		var r discordapi.Ready
		if err := json.Unmarshal(d.Data, &r); err != nil {
			return err
		}
		b.mu.Lock()
		b.botID = r.User.ID
		b.mu.Unlock()
		select {
		case <-b.ready:
		default:
			close(b.ready)
		}
		b.log.Printf("discord: connected as %s", r.User.Username)
		// A new session (a restart, or a session Discord wouldn't resume)
		// replays nothing: fetch what was said meanwhile.
		b.catchUp(ctx)
	case "GUILD_CREATE":
		var g discordapi.Guild
		if err := json.Unmarshal(d.Data, &g); err != nil {
			return err
		}
		b.mu.Lock()
		b.guilds[g.ID] = true
		for _, c := range g.Channels {
			c.GuildID = g.ID
			if c.GuildText() {
				b.channels[c.ID] = c
			}
		}
		b.mu.Unlock()
	case "MESSAGE_CREATE":
		var m discordapi.Message
		if err := json.Unmarshal(d.Data, &m); err != nil {
			return err
		}
		return b.fromDiscord(ctx, &m)
	case "MESSAGE_UPDATE":
		var m discordapi.MessageUpdate
		if err := json.Unmarshal(d.Data, &m); err != nil {
			return err
		}
		return b.editFromDiscord(ctx, &m)
	case "MESSAGE_DELETE":
		var m discordapi.MessageDelete
		if err := json.Unmarshal(d.Data, &m); err != nil {
			return err
		}
		return b.deleteFromDiscord(ctx, m.ID)
	case "MESSAGE_DELETE_BULK":
		var m discordapi.MessageDeleteBulk
		if err := json.Unmarshal(d.Data, &m); err != nil {
			return err
		}
		for _, id := range m.IDs {
			if err := b.deleteFromDiscord(ctx, id); err != nil {
				b.log.Printf("bulk delete %s: %v", id, err)
			}
		}
	case "MESSAGE_REACTION_ADD", "MESSAGE_REACTION_REMOVE":
		var r discordapi.Reaction
		if err := json.Unmarshal(d.Data, &r); err != nil {
			return err
		}
		return b.reactFromDiscord(ctx, &r, d.Type == "MESSAGE_REACTION_ADD")
	}
	return nil
}

// catchUpPages caps a catch-up per channel (100 messages a page): dispatches
// wait meanwhile, and the Gateway stops reading once its queue is full.
const catchUpPages = 10

// catchUp relays, for each portal, the Discord messages after the newest
// one already relayed from it, in order. Messages already relayed are
// skipped by fromDiscord (and their txn makes a repeat harmless). A portal
// with nothing relayed from Discord yet isn't backfilled: the bridge
// doesn't import history. Edits, deletes and reactions made meanwhile, and
// DMs from people with no portal yet, aren't recovered.
func (b *Bridge) catchUp(ctx context.Context) {
	last := b.st.LastInbound()
	for _, p := range b.st.Portals() {
		after := last[p.Channel]
		if after == "" || p.Declined {
			continue
		}
		n := 0
		for page := 0; ; page++ {
			if page == catchUpPages {
				b.log.Printf("catch-up of %s stopped after %d messages; older ones in the gap are not bridged", p.Channel, n)
				break
			}
			var ms []discordapi.Message
			err := b.persist(ctx, "catch-up of "+p.Channel, func() (err error) {
				ms, err = b.dc.MessagesAfter(ctx, p.Channel, after)
				return err
			})
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				b.log.Printf("catch-up of %s: %v", p.Channel, err)
				break
			}
			for i := range ms {
				m := &ms[i]
				if m.GuildID == "" {
					m.GuildID = p.Guild
				}
				err := b.persist(ctx, "catch-up of "+p.Channel+", message "+m.ID, func() error { return b.fromDiscord(ctx, m) })
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					b.log.Printf("catch-up of %s, message %s: %v", p.Channel, m.ID, err)
				}
				after = m.ID
				n++
			}
			if len(ms) < 100 {
				break
			}
		}
		if n > 0 {
			b.log.Printf("caught up %d messages in %s", n, p.Channel)
		}
	}
}

func (b *Bridge) isBot(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return id != "" && id == b.botID
}

// fromDiscord relays a new Discord message to its portal.
func (b *Bridge) fromDiscord(ctx context.Context, m *discordapi.Message) error {
	if b.isBot(m.Author.ID) {
		return nil // our own echo
	}
	if m.Type != discordapi.MessageDefault && m.Type != discordapi.MessageReply {
		return nil // joins, pins and other system messages
	}
	if b.st.Message(m.ID) != nil {
		return nil // already relayed (a replay after resuming)
	}
	p := b.st.Portal(m.ChannelID)
	if p == nil && m.GuildID == "" && m.WebhookID == "" && !m.Author.Bot {
		// A DM from someone with no portal yet: it starts as their
		// invitation, and the owner's contact rules decide (§10.4).
		var err error
		p, err = b.dmPortal(ctx, discordapi.Channel{ID: m.ChannelID, Type: discordapi.ChannelDM}, m.Author, true, "")
		if hcp.IsCode(err, "reach.denied") {
			b.log.Printf("DM from %s refused by the owner's contact rules", m.Author.ID)
			return nil
		}
		if err != nil {
			return err
		}
	}
	if p == nil || (m.WebhookID != "" && m.WebhookID == p.WebhookID) {
		return nil // not bridged, or our own echo
	}
	if p.Declined {
		return nil // the owner declined this DM; the sender learns nothing
	}
	u, err := b.bridgedUser(ctx, m.Author, m.Member)
	if err != nil {
		return err
	}
	if err := b.ensureMember(ctx, p, u.Addr); err != nil {
		return err
	}
	text := b.plain(m.Content, m.Mentions)
	in := hcp.SendInput{
		Txn:    "discord:" + m.ID,
		Origin: &hcp.Origin{Net: Net, RemoteID: m.ID, RemoteFrom: m.Author.ID},
	}
	if !m.Timestamp.IsZero() {
		t := m.Timestamp
		in.Sent = &t
	}
	if ref := m.MessageReference; ref != nil && ref.MessageID != "" {
		if l := b.st.Message(ref.MessageID); l != nil && l.Conv == p.Conv {
			in.ReplyTo = &l.HCP
		}
	}
	var notes []string
	for _, a := range m.Attachments {
		f, err := b.importAttachment(ctx, a)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if hcp.Transient(err) {
			return err // hcpd is down: the whole message waits (persist)
		}
		if err != nil {
			b.log.Printf("attachment %s: %v", a.Filename, err)
			notes = append(notes, fmt.Sprintf("[file not bridged: %s]", a.Filename))
			continue
		}
		in.Files = append(in.Files, f)
	}
	for _, s := range m.StickerItems {
		notes = append(notes, "[sticker: "+s.Name+"]")
	}
	if len(notes) > 0 {
		text = strings.TrimSpace(text + "\n" + strings.Join(notes, "\n"))
	}
	switch {
	case strings.TrimSpace(text) != "":
		in.Type, in.Body = "msg.text", &hcp.Body{Text: text}
	case len(in.Files) > 0:
		in.Type = "msg.file"
	default:
		return nil // an embed-only message: nothing to show
	}
	var sent hcp.Message
	if err := b.hcp.Do(ctx, "POST", "/conversations/"+url.PathEscape(p.Conv)+"/messages", u.Addr, in, &sent); err != nil {
		return err
	}
	return b.st.PutMessage(state.Message{Discord: m.ID, Channel: m.ChannelID, HCP: sent.ID, Conv: p.Conv, Author: u.Addr})
}

// importTries is how often a file is tried when the failure is transient
// (Discord's CDN or hcpd not answering, a 5xx) before it is given up as
// "[file not bridged]" (or, when hcpd is the trouble, the message waits).
const importTries = 3

// importAttachment copies a Discord attachment to hcpd, trying again with
// backoff after a transient failure.
func (b *Bridge) importAttachment(ctx context.Context, a discordapi.Attachment) (hcp.FileRef, error) {
	wait := b.minBackoff()
	for try := 1; ; try++ {
		f, err := b.importOnce(ctx, a)
		if err == nil || !transient(err) || try == importTries || ctx.Err() != nil {
			return f, err
		}
		b.log.Printf("attachment %s: %v; trying again in %v", a.Filename, err, wait)
		if sleepCtx(ctx, wait) != nil {
			return f, ctx.Err()
		}
		wait *= 2
	}
}

func (b *Bridge) importOnce(ctx context.Context, a discordapi.Attachment) (hcp.FileRef, error) {
	if a.Size > b.cfg.MaxFileBytes {
		return hcp.FileRef{}, fmt.Errorf("%d bytes is over the limit", a.Size)
	}
	if !b.allowedCDN(a.URL) {
		return hcp.FileRef{}, fmt.Errorf("not on Discord's CDN: %s", a.URL)
	}
	data, ctype, err := b.dc.Download(ctx, a.URL, b.cfg.MaxFileBytes)
	if err != nil {
		return hcp.FileRef{}, err
	}
	if a.ContentType != "" {
		ctype = a.ContentType
	}
	f, err := b.hcp.Upload(ctx, data, ctype)
	if err != nil {
		return hcp.FileRef{}, err
	}
	return hcp.FileRef{ID: f.ID, Name: a.Filename}, nil
}

// bridgedUser creates or refreshes the HCP user for a Discord user.
func (b *Bridge) bridgedUser(ctx context.Context, du discordapi.User, mem *discordapi.Member) (*state.User, error) {
	name := du.Name()
	if mem != nil && mem.Nick != "" {
		name = mem.Nick
	}
	display := name + " (Discord)"
	known := b.st.User(du.ID)
	if known != nil && known.Name == display && known.Avatar == du.Avatar {
		return known, nil
	}
	body := map[string]any{"display_name": display, "remote_id": du.ID, "remote": du.Username}
	avatar := ""
	if known != nil {
		avatar = known.Avatar
	}
	if du.Avatar != "" && du.Avatar != avatar && len(b.cfg.DiscordCDN) > 0 {
		src := strings.TrimRight(b.cfg.DiscordCDN[0], "/") + "/avatars/" + url.PathEscape(du.ID) + "/" + url.PathEscape(du.Avatar) + ".png?size=128"
		if data, _, err := b.dc.Download(ctx, src, 2<<20); err == nil {
			if f, err := b.hcp.Upload(ctx, data, "image/png"); err == nil {
				body["avatar"] = f.ID
				avatar = du.Avatar
			} else {
				b.log.Printf("avatar upload: %v", err)
			}
		} else {
			b.log.Printf("avatar download: %v", err)
		}
	}
	var u hcp.User
	if err := b.hcp.Do(ctx, "PUT", "/bridge/users/"+url.PathEscape(addr(du.ID)), "", body, &u); err != nil {
		return nil, err
	}
	su := state.User{Discord: du.ID, Addr: u.Addr, Name: display, Avatar: avatar}
	return &su, b.st.PutUser(su)
}

// ensureMember adds a bridged user to a portal, acting as the bridge's
// owner, or else as a bridged user already in it.
func (b *Bridge) ensureMember(ctx context.Context, p *state.Portal, addr string) error {
	c, err := b.conv(ctx, p.Conv)
	if err != nil {
		return err
	}
	if c.Has(addr) {
		return nil
	}
	actors := []string{b.self.Owner}
	for _, m := range c.Members {
		if b.ours(m.Addr) && m.Addr != b.self.User {
			actors = append(actors, m.Addr)
			break
		}
	}
	var last error
	for _, as := range actors {
		var nc hcp.Conversation
		err := b.hcp.Do(ctx, "POST", "/conversations/"+url.PathEscape(p.Conv)+"/members", as, map[string]string{"addr": addr}, &nc)
		if err == nil {
			b.mu.Lock()
			b.convs[nc.ID] = &nc
			b.mu.Unlock()
			return nil
		}
		last = err
	}
	b.forgetConv(p.Conv)
	// A retried add whose first try committed (the 500 came after) is
	// refused as a repeat: the person is in, which is what we wanted.
	if c, err := b.conv(ctx, p.Conv); err == nil && c.Has(addr) {
		return nil
	}
	return last
}

func (b *Bridge) editFromDiscord(ctx context.Context, m *discordapi.MessageUpdate) error {
	if m.Content == nil || (m.Author != nil && b.isBot(m.Author.ID)) {
		return nil
	}
	p := b.st.Portal(m.ChannelID)
	if p == nil || (m.WebhookID != "" && m.WebhookID == p.WebhookID) {
		return nil
	}
	l := b.st.Message(m.ID)
	if l == nil || l.Author == "" {
		return nil
	}
	text := b.plain(*m.Content, m.Mentions)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	cur := hcp.Message{}
	if err := b.hcp.Do(ctx, "GET", "/messages/"+url.PathEscape(l.HCP), "", nil, &cur); err == nil && cur.Text() == text {
		return nil // nothing changed (embeds unfurling also send MESSAGE_UPDATE)
	}
	return b.hcp.Do(ctx, "PATCH", "/messages/"+url.PathEscape(l.HCP), l.Author, map[string]any{"body": hcp.Body{Text: text}}, nil)
}

func (b *Bridge) deleteFromDiscord(ctx context.Context, id string) error {
	l := b.st.Message(id)
	if l == nil {
		return nil
	}
	// Forget it first, so the msg.deleted echo finds nothing to relay back.
	if err := b.st.DeleteMessage(id); err != nil {
		return err
	}
	if l.Author == "" {
		return nil // an HCP person's message, removed on Discord: theirs stays at home
	}
	err := b.hcp.Do(ctx, "DELETE", "/messages/"+url.PathEscape(l.HCP), l.Author, nil, nil)
	if hcp.IsCode(err, "not_found") {
		return nil
	}
	return err
}

func (b *Bridge) reactFromDiscord(ctx context.Context, r *discordapi.Reaction, add bool) error {
	if b.isBot(r.UserID) || r.Emoji.ID != "" {
		return nil // our own echo, or a custom emoji HCP can't show
	}
	if b.st.Portal(r.ChannelID) == nil {
		return nil
	}
	l := b.st.Message(r.MessageID)
	if l == nil {
		return nil
	}
	var u *state.User
	if add && r.Member != nil && r.Member.User != nil {
		var err error
		if u, err = b.bridgedUser(ctx, *r.Member.User, r.Member); err != nil {
			return err
		}
	} else if u = b.st.User(r.UserID); u == nil {
		return nil // someone the bridge has never seen; nothing to add or take back
	}
	method := "DELETE"
	if add {
		method = "PUT"
		if err := b.ensureMember(ctx, b.st.Portal(r.ChannelID), u.Addr); err != nil {
			return err
		}
	}
	err := b.hcp.Do(ctx, method, "/messages/"+url.PathEscape(l.HCP)+"/reactions/"+hcp.EscapeKey(r.Emoji.Name), u.Addr, nil, nil)
	if hcp.IsCode(err, "not_found") {
		return nil
	}
	return err
}

var (
	userMention    = regexp.MustCompile(`<@!?(\d+)>`)
	channelMention = regexp.MustCompile(`<#(\d+)>`)
	customEmoji    = regexp.MustCompile(`<a?(:[A-Za-z0-9_~]+:)\d+>`)
	roleMention    = regexp.MustCompile(`<@&\d+>`)
	timestampTag   = regexp.MustCompile(`<t:(\d+)(:[tTdDfFR])?>`)
)

// plain turns Discord markup into readable text.
func (b *Bridge) plain(s string, mentions []discordapi.User) string {
	names := map[string]string{}
	for _, u := range mentions {
		names[u.ID] = u.Name()
	}
	s = userMention.ReplaceAllStringFunc(s, func(m string) string {
		id := userMention.FindStringSubmatch(m)[1]
		if n, ok := names[id]; ok {
			return "@" + n
		}
		if u := b.st.User(id); u != nil {
			return "@" + strings.TrimSuffix(u.Name, " (Discord)")
		}
		return "@user"
	})
	s = channelMention.ReplaceAllStringFunc(s, func(m string) string {
		id := channelMention.FindStringSubmatch(m)[1]
		b.mu.Lock()
		c, ok := b.channels[id]
		b.mu.Unlock()
		if ok {
			return "#" + c.Name
		}
		return "#channel"
	})
	s = customEmoji.ReplaceAllString(s, "$1")
	s = roleMention.ReplaceAllString(s, "@role")
	s = timestampTag.ReplaceAllStringFunc(s, func(m string) string {
		var sec int64
		fmt.Sscan(timestampTag.FindStringSubmatch(m)[1], &sec)
		return time.Unix(sec, 0).UTC().Format("2006-01-02 15:04 UTC")
	})
	return s
}
