// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/hfcp"
	"homewren-bridges/discord/state"
)

// onOpen answers a bridge.open (spec §10.5): the owner typed
// discord/<target> in New chat. A channel ID the bot can see becomes a
// group portal; a user ID becomes a direct portal on the bot's DM channel
// with them.
func (b *Bridge) onOpen(ctx context.Context, o hfcp.Open) error {
	if !o.ExpiresAt.IsZero() && time.Now().After(o.ExpiresAt) {
		return nil // the person already had their answer
	}
	conv, oe := b.open(ctx, o.ID, o.Target)
	if oe != nil {
		b.log.Printf("open %q: %s", o.Target, oe)
	}
	return b.hfcp.AnswerOpen(ctx, o.ID, conv, oe)
}

// open resolves a target; openID is the bridge.open it answers, sent along
// when making the portal so the owner's own request isn't held by their
// contact rules for strangers.
func (b *Bridge) open(ctx context.Context, openID, target string) (string, *hfcp.OpenError) {
	id, ok := snowflake(target)
	if !ok {
		return "", &hfcp.OpenError{Code: "bad_request", Message: fmt.Sprintf(
			"%q isn't a Discord ID. Use a channel's or a person's ID (Developer Mode, then Copy ID).", target)}
	}
	if b.isBot(id) {
		return "", &hfcp.OpenError{Code: "bridge.not_allowed", Message: "That's the bridge's own bot."}
	}
	ch, err := b.dc.Channel(ctx, id)
	switch {
	case err == nil && ch.GuildText():
		p, err := b.link(ctx, id, openID)
		if err != nil {
			return "", openError(err)
		}
		return p.Conv, nil
	case err == nil && ch.Type == discordapi.ChannelDM && len(ch.Recipients) == 1:
		return b.openDM(ctx, openID, ch.Recipients[0].ID)
	case err == nil:
		return "", &hfcp.OpenError{Code: "bridge.not_allowed", Message: "Only a server's text channels and people can be bridged, not this kind of channel."}
	case discordapi.IsCode(err, discordapi.CodeMissingAccess):
		return "", &hfcp.OpenError{Code: "bridge.not_allowed", Message: "The bot can't see that channel. Give it View Channels there."}
	case discordapi.IsNotFound(err):
		return b.openDM(ctx, openID, id) // not a channel the bot knows: a person?
	default:
		return "", openError(err)
	}
}

// openDM opens the bot's DM channel with a Discord user and its direct portal.
func (b *Bridge) openDM(ctx context.Context, openID, id string) (string, *hfcp.OpenError) {
	u, err := b.dc.User(ctx, id)
	if discordapi.IsNotFound(err) {
		return "", &hfcp.OpenError{Code: "bridge.not_found", Message: "No Discord channel or person has the ID " + id + "."}
	}
	if err != nil {
		return "", openError(err)
	}
	shared, err := b.sharesGuild(ctx, id)
	if err != nil {
		return "", openError(err)
	}
	if !shared {
		return "", &hfcp.OpenError{Code: "bridge.not_allowed", Message: u.Name() +
			" shares no Discord server with the bot, so the bot can't message them. Add the bot to a server you're both in."}
	}
	ch, err := b.dc.CreateDM(ctx, id)
	if discordapi.IsCode(err, discordapi.CodeCannotDM) {
		return "", &hfcp.OpenError{Code: "bridge.not_allowed", Message: u.Name() + " doesn't accept direct messages from the bot."}
	}
	if err != nil {
		return "", openError(err)
	}
	p, err := b.dmPortal(ctx, ch, u, false, openID)
	if err != nil {
		return "", openError(err)
	}
	return p.Conv, nil
}

// sharesGuild reports whether a user is in one of the bot's servers: Discord
// lets a bot DM only them.
func (b *Bridge) sharesGuild(ctx context.Context, user string) (bool, error) {
	b.mu.Lock()
	var guilds []string
	for g := range b.guilds {
		guilds = append(guilds, g)
	}
	b.mu.Unlock()
	for _, g := range guilds {
		_, err := b.dc.Member(ctx, g, user)
		if err == nil {
			return true, nil
		}
		if !discordapi.IsNotFound(err) {
			return false, err
		}
	}
	return false, nil
}

// dmPortal finds or makes the direct portal for the bot's DM channel with a
// Discord user. invited says the user wrote first: the portal is their
// invitation, and the owner's contact rules decide (§10.4). open is the
// bridge.open it answers: the owner asked, so a portal they declined as a
// request is asked for again.
func (b *Bridge) dmPortal(ctx context.Context, ch discordapi.Channel, u discordapi.User, invited bool, open string) (*state.Portal, error) {
	if p := b.st.Portal(ch.ID); p != nil && (!p.Declined || open == "") {
		return p, nil
	}
	bu, err := b.bridgedUser(ctx, u, nil)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"type": "direct", "members": []string{bu.Addr}, "remote_id": ch.ID}
	if invited {
		body["invited_by"] = bu.Addr
	}
	if open != "" {
		body["open"] = open
	}
	var conv hfcp.Conversation
	if err := b.hfcp.Do(ctx, "POST", "/bridge/conversations", "", body, &conv); err != nil {
		return nil, err
	}
	p := state.Portal{Channel: ch.ID, Name: u.Name(), Conv: conv.ID, DM: true, User: u.ID, Declined: conv.Request == "declined"}
	if old := b.st.Portal(ch.ID); old != nil {
		p.Linked, p.CaughtUp = old.Linked, old.CaughtUp
	} else {
		p.Linked = discordapi.SnowflakeAt(time.Now())
	}
	b.mu.Lock()
	b.convs[conv.ID] = &conv
	b.mu.Unlock()
	b.presenceSeen(u.ID)
	return &p, b.st.PutPortal(p)
}

// snowflake reads a Discord ID as typed: digits, or a mention copied from
// Discord (<#id>, <@id>, <@!id>).
func snowflake(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">") {
		s = strings.TrimPrefix(strings.TrimSuffix(s[1:], ">"), "#")
		s = strings.TrimPrefix(strings.TrimPrefix(s, "@"), "!")
	}
	if len(s) < 15 || len(s) > 21 {
		return "", false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return s, true
}

// openError turns a failure into an answer for the person (§10.5).
func openError(err error) *hfcp.OpenError {
	var de *discordapi.Error
	var he *hfcp.Error
	switch {
	case errors.As(err, &he):
		if he.Code == "reach.denied" {
			msg := he.Message
			if msg == "" {
				msg = "Your contact rules don't allow this chat."
			}
			return &hfcp.OpenError{Code: "reach.denied", Message: msg}
		}
		return &hfcp.OpenError{Code: "bridge.not_allowed", Message: "The server refused the chat: " + he.Message}
	case errors.Is(err, errNotText):
		return &hfcp.OpenError{Code: "bridge.not_allowed", Message: "Only a server's text channels can be bridged."}
	case errors.As(err, &de):
		switch {
		case de.Status == 404:
			return &hfcp.OpenError{Code: "bridge.not_found", Message: "Discord doesn't know that ID."}
		case de.Status == 401:
			return &hfcp.OpenError{Code: "bridge.unreachable", Message: "Discord refused the bot's token."}
		case de.Status == 403:
			return &hfcp.OpenError{Code: "bridge.not_allowed", Message: "Discord doesn't allow the bot that: " + de.Message}
		case de.Status == 429 || de.Status >= 500:
			return &hfcp.OpenError{Code: "bridge.unreachable", Message: "Discord isn't answering right now. Try again later."}
		}
		return &hfcp.OpenError{Code: "bridge.not_allowed", Message: "Discord: " + de.Message}
	}
	return &hfcp.OpenError{Code: "bridge.unreachable", Message: "Can't reach Discord right now. Try again later."}
}
