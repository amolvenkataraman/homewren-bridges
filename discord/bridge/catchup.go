// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"time"

	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/hfcp"
	"homewren-bridges/discord/state"
)

// Catch-up: the Discord messages the bridge may have missed, fetched with
// REST and relayed in order. It runs on every path where events can be
// lost:
//   - a new Gateway session (the bridge's start, or a session Discord
//     wouldn't resume), which replays nothing (READY);
//   - homewren coming back after an outage, and any dispatch that had to wait
//     one out (requestCatchUp), in case the Gateway's queue overflowed and
//     Discord didn't replay what it missed.
//
// For each portal (DMs included) it fetches what is newer than where the
// bridge left off: the newest message it relayed from there, or when
// bridging started, or the last catch-up's limit. It brings over at most
// the newest catchup_max_messages, none older than catchup_max_age; if it
// had to leave some out, it says so once in the portal. Messages already
// relayed are skipped (and their txn makes a repeat harmless). Edits,
// deletes and reactions made meanwhile aren't recovered, nor DMs from
// people with no portal yet (a bot can't list its DM channels).

// catchUpScan caps how many pages past the message budget a catch-up reads
// looking for where it left off (the bridge's own posts don't count).
const catchUpScan = 10

// markLinked gives portals from before catch-up markers a start: those
// with nothing relayed from Discord yet are caught up from now on. (Those
// with something start from it, as before.)
func (b *Bridge) markLinked() {
	last := b.st.LastInbound()
	now := discordapi.SnowflakeAt(time.Now())
	for _, p := range b.st.Portals() {
		if p.Linked == "" && last[p.Channel] == "" {
			p.Linked = now
			if err := b.st.PutPortal(p); err != nil {
				b.log.Printf("portal %s: %v", p.Channel, err)
			}
		}
	}
}

func newestID(ids ...string) string {
	out := ""
	for _, id := range ids {
		if id != "" && (out == "" || discordapi.CompareIDs(id, out) > 0) {
			out = id
		}
	}
	return out
}

func (b *Bridge) catchUp(ctx context.Context, why string) {
	b.mu.Lock()
	bot := b.botID
	b.mu.Unlock()
	if bot == "" {
		return // not connected yet: READY will
	}
	last := b.st.LastInbound()
	now := time.Now()
	for _, p := range b.st.Portals() {
		if p.Declined {
			continue
		}
		// Where it left off: the newest message relayed from Discord, or
		// (with none yet) when bridging started; past a limit reported.
		base := last[p.Channel]
		if base == "" {
			base = p.Linked
		}
		base = newestID(base, p.CaughtUp)
		if base == "" {
			continue
		}
		if err := b.catchUpPortal(ctx, p, base, now, why); err != nil {
			if ctx.Err() != nil {
				return
			}
			b.log.Printf("catch-up of %s: %v", p.Channel, err)
		}
	}
}

// relayable: a message fromDiscord would bring over (not the bridge's own
// posts, not joins and other system messages).
func (b *Bridge) relayable(p *state.Portal, m *discordapi.Message, bot string) bool {
	if m.Author.ID == bot || (m.WebhookID != "" && m.WebhookID == p.WebhookID) {
		return false
	}
	return m.Type == discordapi.MessageDefault || m.Type == discordapi.MessageReply
}

func (b *Bridge) catchUpPortal(ctx context.Context, p state.Portal, base string, now time.Time, why string) error {
	b.mu.Lock()
	bot := b.botID
	b.mu.Unlock()
	max := b.cfg.CatchUpMaxMessages
	floor := discordapi.SnowflakeAt(now.Add(-time.Duration(b.cfg.CatchUpMaxAge)))
	// Newest first, back to base: keep the newest max that aren't too old.
	var todo []discordapi.Message
	var left *discordapi.Message // the newest message left out, if any
	before := ""
	done := false
	for page := 0; !done && page < max/100+1+catchUpScan; page++ {
		var ms []discordapi.Message
		err := b.persist(ctx, "catch-up of "+p.Channel, func() (err error) {
			ms, err = b.dc.MessagesBefore(ctx, p.Channel, before)
			return err
		})
		if err != nil {
			return err
		}
		for i := range ms {
			m := ms[i]
			before = m.ID
			if discordapi.CompareIDs(m.ID, base) <= 0 {
				done = true
				break
			}
			if !b.relayable(&p, &m, bot) {
				continue
			}
			if discordapi.CompareIDs(m.ID, floor) < 0 || len(todo) == max {
				left, done = &m, true
				break
			}
			todo = append(todo, m)
		}
		if len(ms) < 100 {
			done = true
		}
	}
	if !done {
		b.log.Printf("catch-up of %s: no end found within %d pages; relaying what was found", p.Channel, max/100+1+catchUpScan)
	}
	slices.Reverse(todo)
	n := 0
	for i := range todo {
		m := &todo[i]
		if b.st.Message(m.ID) != nil {
			continue
		}
		if m.GuildID == "" {
			m.GuildID = p.Guild
		}
		err := b.persist(ctx, "catch-up of "+p.Channel+", message "+m.ID, func() error { return b.fromDiscord(ctx, m) })
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			b.log.Printf("catch-up of %s, message %s: %v", p.Channel, m.ID, err)
			continue
		}
		n++
	}
	if n > 0 {
		b.log.Printf("caught up %d messages in %s (%s)", n, p.Channel, why)
	}
	if left == nil {
		return nil
	}
	// Some were left out: say so once, and start after them next time.
	from, _ := discordapi.SnowflakeTime(base)
	to := left.Timestamp
	if to.IsZero() {
		to, _ = discordapi.SnowflakeTime(left.ID)
	}
	b.log.Printf("catch-up of %s left out messages from %s to %s (limits: %d messages, %v)", p.Channel, noticeTime(from), noticeTime(to), max, time.Duration(b.cfg.CatchUpMaxAge))
	if cur := b.st.Portal(p.Channel); cur != nil {
		cur.CaughtUp = left.ID
		if err := b.st.PutPortal(*cur); err != nil {
			return err
		}
	}
	text := fmt.Sprintf("Some Discord messages from %s to %s weren't brought over (catch-up limit).", noticeTime(from), noticeTime(to))
	return b.persist(ctx, "catch-up notice in "+p.Channel, func() error { return b.notice(ctx, p, "catchup:"+p.Channel+":"+left.ID, text) })
}

func noticeTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// notice posts a message from the bridge itself (its own user) into a
// portal. A direct portal holds only two people, so for a DM it goes to the
// owner's chat with the bridge instead, naming the DM.
func (b *Bridge) notice(ctx context.Context, p state.Portal, txn, text string) error {
	conv := p.Conv
	if p.DM {
		var c hfcp.Conversation
		if err := b.hfcp.Do(ctx, "POST", "/conversations", "", map[string]any{"type": "direct", "members": []string{b.self.Owner}}, &c); err != nil {
			return err
		}
		conv, text = c.ID, "In the Discord DM with "+p.Name+": "+text
	} else if err := b.ensureMember(ctx, &p, b.self.User); err != nil {
		return err
	}
	in := hfcp.SendInput{Txn: txn, Type: "msg.text", Body: &hfcp.Body{Text: text}}
	return b.hfcp.Do(ctx, "POST", "/conversations/"+url.PathEscape(conv)+"/messages", "", in, nil)
}
