// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"hcp-bridges/discord/discordapi"
	"hcp-bridges/discord/hcp"
	"hcp-bridges/discord/state"
)

// hcpLoop follows the HCP event feed (spec §10.8), saving the cursor after
// each batch.
func (b *Bridge) hcpLoop(ctx context.Context) error {
	for {
		after := b.st.Cursor()
		next, evs, err := b.hcp.Events(ctx, after, 30)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if e, ok := err.(*hcp.Error); ok && e.Status == 401 {
				return fmt.Errorf("hcp refused the bridge token: %w", err)
			}
			b.log.Printf("hcp events: %v", err)
			if sleepCtx(ctx, 3*time.Second) != nil {
				return ctx.Err()
			}
			continue
		}
		for _, ev := range evs {
			if err := b.onHCP(ctx, ev); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				b.log.Printf("hcp %s %d: %v", ev.Type, ev.Seq, err)
			}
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

func (b *Bridge) onHCP(ctx context.Context, ev hcp.Event) error {
	conv := ev.ConvID()
	switch ev.Type {
	case "bridge.open":
		var o hcp.Open
		if err := json.Unmarshal(ev.Data, &o); err != nil {
			return err
		}
		return b.onOpen(ctx, o)
	case "bridge.request":
		var r hcp.Request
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
		var m hcp.Message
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
		var m hcp.Message
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return err
		}
		p := b.st.PortalByConv(conv)
		if p == nil || b.echo(&m) {
			return nil
		}
		l := b.st.MessageByHCP(m.ID)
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
		var m hcp.Message
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return err
		}
		p := b.st.PortalByConv(conv)
		l := b.st.MessageByHCP(m.ID)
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

// echo reports messages the bridge itself put into HCP.
func (b *Bridge) echo(m *hcp.Message) bool {
	return b.ours(m.From.Addr) || (m.Origin != nil && m.Origin.Net == Net)
}

// toDiscord posts an HCP person's message to the linked channel.
func (b *Bridge) toDiscord(ctx context.Context, p *state.Portal, m *hcp.Message) error {
	if b.st.MessageByHCP(m.ID) != nil {
		return nil // relayed before a restart
	}
	content, err := b.compose(ctx, m)
	if err != nil {
		return err
	}
	var files []discordapi.File
	var failed []string
	for _, f := range m.Files {
		if f.Size > b.cfg.MaxFileBytes {
			failed = append(failed, f.Name+" is too large for Discord")
			continue
		}
		data, ctype, err := b.hcp.Download(ctx, f.URL, b.cfg.MaxFileBytes)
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
		return b.status(ctx, m.ID, "failed", strings.Join(append(failed, "nothing Discord can show"), "; "))
	}
	c, err := b.conv(ctx, p.Conv)
	if err != nil {
		return err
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
	var dm discordapi.Message
	if p.WebhookID != "" && !p.DM {
		send.Username = webhookName(name)
		dm, err = b.dc.ExecuteWebhook(ctx, p.WebhookID, p.WebhookToken, send)
	} else {
		send.Content = b.botContent(p, m.From.Addr, name, content)
		dm, err = b.dc.CreateMessage(ctx, p.Channel, send)
	}
	if discordapi.IsCode(err, discordapi.CodeCannotDM) {
		return b.status(ctx, m.ID, "failed", p.Name+" doesn't accept direct messages from the bot on Discord")
	}
	if err != nil {
		b.status(ctx, m.ID, "failed", "Discord: "+err.Error())
		return err
	}
	if err := b.st.PutMessage(state.Message{Discord: dm.ID, Channel: p.Channel, HCP: m.ID, Conv: p.Conv, Webhook: p.WebhookID != "" && !p.DM}); err != nil {
		return err
	}
	if len(failed) > 0 {
		return b.status(ctx, m.ID, "failed", strings.Join(failed, "; "))
	}
	return b.status(ctx, m.ID, "sent", "")
}

func (b *Bridge) status(ctx context.Context, msg, status, reason string) error {
	body := map[string]string{"status": status}
	if reason != "" {
		body["reason"] = trim(reason, 500)
	}
	return b.hcp.Do(ctx, "POST", "/bridge/messages/"+url.PathEscape(msg)+"/status", "", body, nil)
}

// compose is the Discord text for an HCP message: a quote line for replies,
// then the text, cut to Discord's 2000 characters.
func (b *Bridge) compose(ctx context.Context, m *hcp.Message) (string, error) {
	text := m.Text()
	if m.ReplyTo != nil {
		var orig hcp.Message
		if err := b.hcp.Do(ctx, "GET", "/messages/"+url.PathEscape(*m.ReplyTo), "", nil, &orig); err == nil && !orig.Deleted {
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
// HCP people (not bridged users) who reacted with a key.
func (b *Bridge) syncReaction(ctx context.Context, msgID, key string) error {
	l := b.st.MessageByHCP(msgID)
	if l == nil || !emojiOnly(key) {
		return nil
	}
	var m hcp.Message
	if err := b.hcp.Do(ctx, "GET", "/messages/"+url.PathEscape(msgID), "", nil, &m); err != nil {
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
		n = "HCP"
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
