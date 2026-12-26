// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/hfcp"
	"homewren-bridges/discord/state"
)

// hfcpLoop follows the HFCP event feed (spec §10.8), saving the cursor after
// each batch. An event that fails transiently (Discord or homewren down, a 5xx)
// holds up the batch: it is tried again with backoff (persist) and the
// cursor stays put, so a crash meanwhile replays it. If both services
// answer and it still fails, it is given up, and a message is marked
// failed at home.
//
// When homewren comes back after an outage (the feed failed, or an event had to
// wait), it asks for a catch-up from Discord: messages said meanwhile may
// never have reached the bridge, if the Gateway's queue overflowed and
// Discord didn't replay them.
func (b *Bridge) hfcpLoop(ctx context.Context) error {
	down := false
	for {
		after := b.st.Cursor()
		wait := 30
		if down {
			wait = 0 // answer at once, so its return is noticed at once
		}
		next, evs, err := b.hfcp.Events(ctx, after, wait)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if e, ok := err.(*hfcp.Error); ok && e.Status == 401 {
				return fmt.Errorf("the server refused the bridge token: %w", err)
			}
			down = down || transient(err)
			b.log.Printf("hfcp events: %v", err)
			if sleepCtx(ctx, 3*b.minBackoff()) != nil {
				return ctx.Err()
			}
			continue
		}
		if down {
			down = false
			b.log.Printf("homewren is back: catching up with Discord")
			b.requestCatchUp()
		}
		waits := b.waits.Load()
		for _, ev := range evs {
			what := fmt.Sprintf("hfcp %s %d", ev.Type, ev.Seq)
			err := b.persist(ctx, what, func() error { return b.onHFCP(ctx, ev) })
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				b.log.Printf("%s: %v", what, err)
				var g *gaveUp
				if errors.As(err, &g) && ev.Type == "msg.new" {
					b.gaveUpOn(ctx, ev, err)
				}
			}
		}
		if b.waits.Load() != waits {
			b.requestCatchUp() // an event waited out an outage
		}
		if next > after {
			if err := b.st.SetCursor(next); err != nil {
				return err
			}
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Bridge) onHFCP(ctx context.Context, ev hfcp.Event) error {
	conv := ev.ConvID()
	switch ev.Type {
	case "bridge.open":
		var o hfcp.Open
		if err := json.Unmarshal(ev.Data, &o); err != nil {
			return err
		}
		return b.onOpen(ctx, o)
	case "bridge.request":
		var r hfcp.Request
		if err := json.Unmarshal(ev.Data, &r); err != nil {
			return err
		}
		b.forgetConv(r.Conv)
		if p := b.st.PortalByConv(r.Conv); p != nil && p.Declined == r.Accepted {
			p.Declined = !r.Accepted
			return b.st.PutPortal(*p)
		}
		return nil
	case "member.added", "member.removed", "conv.updated":
		b.forgetConv(conv)
		return nil
	case "msg.new":
		var m hfcp.Message
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return err
		}
		p := b.st.PortalByConv(conv)
		if p == nil {
			return b.command(ctx, conv, &m)
		}
		if b.echo(&m) || m.Deleted {
			return nil
		}
		return b.toDiscord(ctx, p, &m)
	case "msg.edited":
		var m hfcp.Message
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return err
		}
		p := b.st.PortalByConv(conv)
		if p == nil || b.echo(&m) {
			return nil
		}
		l := b.st.MessageByHFCP(m.ID)
		if l == nil || l.Author != "" {
			return nil
		}
		content, err := b.compose(ctx, &m)
		if err != nil {
			return err
		}
		if l.Webhook {
			return b.dc.EditWebhookMessage(ctx, p.WebhookID, p.WebhookToken, l.Discord, content)
		}
		c, err := b.conv(ctx, p.Conv)
		if err != nil {
			return err
		}
		return b.dc.EditMessage(ctx, l.Channel, l.Discord, b.botContent(p, m.From.Addr, c.Name(m.From.Addr), content))
	case "msg.deleted":
		var m hfcp.Message
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return err
		}
		p := b.st.PortalByConv(conv)
		l := b.st.MessageByHFCP(m.ID)
		if p == nil || l == nil {
			return nil
		}
		if err := b.st.DeleteMessage(l.Discord); err != nil {
			return err
		}
		var err error
		if l.Webhook {
			err = b.dc.DeleteWebhookMessage(ctx, p.WebhookID, p.WebhookToken, l.Discord)
		} else {
			// The bot's own message, or a Discord user's removed at home by a
			// moderator (that needs Manage Messages on Discord).
			err = b.dc.DeleteMessage(ctx, l.Channel, l.Discord)
		}
		if discordapi.IsNotFound(err) {
			return nil
		}
		return err
	case "reaction.added", "reaction.removed":
		var r struct {
			Message string `json:"message"`
			Key     string `json:"key"`
			Addr    string `json:"addr"`
		}
		if err := json.Unmarshal(ev.Data, &r); err != nil {
			return err
		}
		if b.ours(r.Addr) || b.st.PortalByConv(conv) == nil {
			return nil
		}
		return b.syncReaction(ctx, r.Message, r.Key)
	}
	return nil
}

// echo reports messages the bridge itself put into HFCP.
func (b *Bridge) echo(m *hfcp.Message) bool {
	return b.ours(m.From.Addr) || (m.Origin != nil && m.Origin.Net == Net)
}

// gaveUpOn marks a message failed at home after persist gave up on it.
func (b *Bridge) gaveUpOn(ctx context.Context, ev hfcp.Event, err error) {
	var m hfcp.Message
	if json.Unmarshal(ev.Data, &m) != nil || b.st.PortalByConv(ev.ConvID()) == nil || b.echo(&m) || m.Deleted {
		return
	}
	if b.st.MessageByHFCP(m.ID) != nil {
		return // it did go out
	}
	if serr := b.status(ctx, m.ID, "failed", reasonFor(err)); serr != nil {
		b.log.Printf("status of %s: %v", m.ID, serr)
	}
}

// failure is a reason for a failed status, to show at home as it is.
type failure string

func (f failure) Error() string { return string(f) }

// reasonFor is what a failed status says about an error.
func reasonFor(err error) string {
	var f failure
	var de *discordapi.Error
	var dn *discordapi.NetError
	switch {
	case errors.As(err, &f):
		return string(f)
	case errors.As(err, &de) || errors.As(err, &dn):
		return "Discord: " + err.Error()
	}
	return err.Error()
}

// toDiscord posts an HFCP person's message to the linked channel and
// reports the outcome (msg.status). A transient failure (Discord or homewren
// down, a 5xx) reports nothing and returns the error, for the caller to
// try again; anything else is reported as failed.
func (b *Bridge) toDiscord(ctx context.Context, p *state.Portal, m *hfcp.Message) error {
	if b.st.MessageByHFCP(m.ID) != nil {
		// Relayed already: the event is replayed after a crash or a failed
		// status, so the status may be missing. Saying sent again is harmless.
		return b.status(ctx, m.ID, "sent", "")
	}
	failed, err := b.post(ctx, p, m)
	if err != nil {
		if ctx.Err() != nil || transient(err) {
			return err
		}
		if serr := b.status(ctx, m.ID, "failed", reasonFor(err)); serr != nil {
			return serr // tried again: the post fails the same way, then this
		}
		return err
	}
	if len(failed) > 0 {
		return b.status(ctx, m.ID, "failed", strings.Join(failed, "; "))
	}
	return b.status(ctx, m.ID, "sent", "")
}

// post sends an HFCP message to Discord and records the mapping. failed
// lists files that couldn't go.
func (b *Bridge) post(ctx context.Context, p *state.Portal, m *hfcp.Message) (failed []string, err error) {
	content, err := b.compose(ctx, m)
	if err != nil {
		return nil, err
	}
	var files []discordapi.File
	for _, f := range m.Files {
		if f.Size > b.cfg.MaxFileBytes {
			failed = append(failed, f.Name+" is too large for Discord")
			continue
		}
		data, ctype, err := b.hfcp.Download(ctx, f.URL, b.cfg.MaxFileBytes)
		if transient(err) || ctx.Err() != nil {
			return nil, err // homewren is down: try the whole message again
		}
		if err != nil {
			failed = append(failed, f.Name+": "+err.Error())
			continue
		}
		name := f.Name
		if name == "" {
			name = "file" + extFor(f.Mime, ctype)
		}
		files = append(files, discordapi.File{Name: name, Type: f.Mime, Data: data})
	}
	if strings.TrimSpace(content) == "" && len(files) == 0 {
		return nil, failure(strings.Join(append(failed, "nothing Discord can show"), "; "))
	}
	c, err := b.conv(ctx, p.Conv)
	if err != nil {
		return nil, err
	}
	name := c.Name(m.From.Addr)
	if name == m.From.Addr {
		b.forgetConv(p.Conv) // a new member: refresh names for next time
	}
	// Labelled relay (§10.6): in a channel the webhook posts under the
	// sender's name; without Manage Webhooks the bot posts with the name in
	// front. In a DM (no webhooks there) the bot is the owner's voice: their
	// messages go out plain, anyone else's with their name in front.
	send := discordapi.Send{Content: content, Files: files, AllowedMentions: &discordapi.AllowedMentions{Parse: []string{}}}
	webhook := p.WebhookID != "" && !p.DM
	if webhook {
		send.Username = webhookName(name)
	} else {
		send.Content = b.botContent(p, m.From.Addr, name, content)
		send.Nonce, send.EnforceNonce = nonceFor(m.ID), true
	}
	// No duplicates (a crash, or no answer, between posting and recording
	// the mapping): the post is recorded as pending first, and a pending
	// one is looked for on Discord before posting again. Bot posts also
	// carry a nonce, which Discord enforces for a few minutes.
	var dm *discordapi.Message
	if pd := b.st.Pending(m.ID); pd != nil {
		if dm, err = b.findPosted(ctx, p, pd, webhook, send); err != nil {
			return nil, err
		}
	} else if err := b.st.PutPending(state.Pending{HFCP: m.ID, Channel: p.Channel, After: discordapi.SnowflakeAt(time.Now().Add(-pendingSlack))}); err != nil {
		return nil, err
	}
	if dm == nil {
		var posted discordapi.Message
		if webhook {
			posted, err = b.dc.ExecuteWebhook(ctx, p.WebhookID, p.WebhookToken, send)
		} else {
			posted, err = b.dc.CreateMessage(ctx, p.Channel, send)
		}
		if err != nil {
			if ctx.Err() == nil && !transient(err) {
				b.st.DonePending(m.ID) // refused: nothing went out
			}
			if discordapi.IsCode(err, discordapi.CodeCannotDM) {
				return nil, failure(p.Name + " doesn't accept direct messages from the bot on Discord")
			}
			return nil, err
		}
		dm = &posted
	}
	if err := b.st.PutMessage(state.Message{Discord: dm.ID, Channel: p.Channel, HFCP: m.ID, Conv: p.Conv, Webhook: webhook}); err != nil {
		return nil, err
	}
	return failed, nil
}

// pendingSlack is how far before a post its search starts, for clocks
// that disagree with Discord's.
const pendingSlack = 5 * time.Minute

// nonceFor is a bot post's nonce: 25 characters from the HFCP message id.
func nonceFor(hfcpID string) string {
	h := sha256.Sum256([]byte(hfcpID))
	return "h" + hex.EncodeToString(h[:])[:24]
}

// findPages caps findPosted's search (100 messages a page).
const findPages = 10

// findPosted looks on Discord for a post that may have gone out before a
// crash: the oldest message after pd.After from the portal's webhook
// (under the same name) or the bot, with the same text and number of
// files, that isn't mapped to anything yet.
func (b *Bridge) findPosted(ctx context.Context, p *state.Portal, pd *state.Pending, webhook bool, send discordapi.Send) (*discordapi.Message, error) {
	b.mu.Lock()
	bot := b.botID
	b.mu.Unlock()
	after := pd.After
	for page := 0; page < findPages; page++ {
		ms, err := b.dc.MessagesAfter(ctx, p.Channel, after)
		if err != nil {
			return nil, err
		}
		for i := range ms {
			m := &ms[i]
			after = m.ID
			if b.st.Message(m.ID) != nil {
				continue
			}
			ours := m.WebhookID == "" && m.Author.ID == bot
			if webhook {
				ours = m.WebhookID == p.WebhookID && m.Author.Username == send.Username
			}
			if ours && strings.TrimSpace(m.Content) == strings.TrimSpace(send.Content) && len(m.Attachments) == len(send.Files) {
				b.log.Printf("found %s on Discord (%s), posted before a crash or a lost answer: not posting it again", pd.HFCP, m.ID)
				return m, nil
			}
		}
		if len(ms) < 100 {
			break
		}
	}
	return nil, nil
}

func (b *Bridge) status(ctx context.Context, msg, status, reason string) error {
	body := map[string]string{"status": status}
	if reason != "" {
		body["reason"] = trim(reason, 500)
	}
	return b.hfcp.Do(ctx, "POST", "/bridge/messages/"+url.PathEscape(msg)+"/status", "", body, nil)
}

// compose is the Discord text for an HFCP message: a quote line for replies,
// then the text, cut to Discord's 2000 characters.
func (b *Bridge) compose(ctx context.Context, m *hfcp.Message) (string, error) {
	text := m.Text()
	if m.ReplyTo != nil {
		var orig hfcp.Message
		if err := b.hfcp.Do(ctx, "GET", "/messages/"+url.PathEscape(*m.ReplyTo), "", nil, &orig); err == nil && !orig.Deleted {
			who := orig.From.Addr
			if c, err := b.conv(ctx, m.Conv); err == nil {
				who = c.Name(who)
			}
			q := strings.Join(strings.Fields(orig.Text()), " ")
			if q == "" && len(orig.Files) > 0 {
				q = "a file"
			}
			text = "> **" + escapeMarkdown(who) + "**: " + trim(q, 120) + "\n" + text
		}
	}
	return trim(text, 2000), nil
}

// botContent is what the bot posts for someone when there's no webhook:
// the text with their name in front, or, in a DM, the owner's text as is.
func (b *Bridge) botContent(p *state.Portal, from, name, content string) string {
	if p.DM && b.owner(from) {
		return content
	}
	return trim("**"+escapeMarkdown(name)+"**: "+content, 2000)
}

// syncReaction makes the bot's reactions on a Discord message match the
// HFCP people (not bridged users) who reacted with a key.
func (b *Bridge) syncReaction(ctx context.Context, msgID, key string) error {
	l := b.st.MessageByHFCP(msgID)
	if l == nil || !emojiOnly(key) {
		return nil
	}
	var m hfcp.Message
	if err := b.hfcp.Do(ctx, "GET", "/messages/"+url.PathEscape(msgID), "", nil, &m); err != nil {
		return err
	}
	people := 0
	for _, a := range m.Reactions[key] {
		if !b.ours(a) {
			people++
		}
	}
	has := slices.Contains(l.Reacted, key)
	switch {
	case people > 0 && !has:
		if err := b.dc.React(ctx, l.Channel, l.Discord, key, true); err != nil {
			return err
		}
		l.Reacted = append(l.Reacted, key)
	case people == 0 && has:
		if err := b.dc.React(ctx, l.Channel, l.Discord, key, false); err != nil && !discordapi.IsNotFound(err) {
			return err
		}
		l.Reacted = slices.DeleteFunc(l.Reacted, func(k string) bool { return k == key })
	default:
		return nil
	}
	return b.st.PutMessage(*l)
}

// emojiOnly: Discord takes Unicode emoji, not words or :custom: names.
func emojiOnly(k string) bool {
	if k == "" || strings.HasPrefix(k, ":") {
		return false
	}
	for _, r := range k {
		if r < 0x2000 && r != 0x00a9 && r != 0x00ae && r != 0x0023 && r != 0x002a && !(r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// webhookName fits Discord's rules for webhook names: 1-80 characters, and
// "discord" and "clyde" are refused.
func webhookName(n string) string {
	n = strings.TrimSpace(n)
	for _, bad := range []string{"discord", "clyde"} {
		for {
			i := strings.Index(strings.ToLower(n), bad)
			if i < 0 {
				break
			}
			n = n[:i] + strings.Repeat("*", len(bad)) + n[i+len(bad):]
		}
	}
	if n == "" {
		n = "HFCP"
	}
	return trim(n, 80)
}

func escapeMarkdown(s string) string {
	return strings.NewReplacer(`*`, `\*`, `_`, `\_`, "`", "\\`", `~`, `\~`, `|`, `\|`, `>`, `\>`).Replace(s)
}

// trim cuts to n characters, ending with an ellipsis.
func trim(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func extFor(types ...string) string {
	for _, t := range types {
		switch strings.SplitN(t, ";", 2)[0] {
		case "image/png":
			return ".png"
		case "image/jpeg":
			return ".jpg"
		case "image/gif":
			return ".gif"
		case "image/webp":
			return ".webp"
		case "text/plain":
			return ".txt"
		case "application/pdf":
			return ".pdf"
		}
	}
	return ""
}
