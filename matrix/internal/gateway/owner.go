// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"

	"hcp-bridges/matrix/internal/hcp"
	"hcp-bridges/matrix/internal/mxid"
	"hcp-bridges/matrix/internal/store"
)

// This file handles what comes from the owner alone: "matrix/<target>" typed
// in New chat (bridge.open, spec §10.5), and commands in their chat with the
// bridge's own user, *matrix/<owner> (§10.1).

// onOpen answers a bridge.open: the owner typed matrix/<target> in New chat.
// A Matrix user ID opens (or reuses) a DM with them; rooms are refused with
// a message. Callers hold g.mu.
func (g *Gateway) onOpen(ctx context.Context, ev hcp.Event) error {
	var od hcp.OpenData
	if err := json.Unmarshal(ev.Data, &od); err != nil {
		return err
	}
	if od.ID == "" {
		return nil
	}
	if exp, err := time.Parse(time.RFC3339, od.ExpiresAt); err == nil && time.Now().After(exp) {
		return nil // the person already had an answer (§10.5)
	}
	conv, code, msg := g.open(ctx, od.ID, od.Target)
	if code != "" {
		g.log.Info("couldn't open a Matrix chat", "target", od.Target, "code", code, "reason", msg)
	}
	err := g.hcp.AnswerOpen(ctx, od.ID, conv, code, msg)
	if hcp.IsCode(err, "not_found") {
		return nil // expired meanwhile
	}
	return err
}

// open resolves a target and returns the portal, or an error code and a
// message for the person (§10.5).
func (g *Gateway) open(ctx context.Context, openID, target string) (conv, code, msg string) {
	kind, ident, err := mxid.ParseTarget(target)
	if err != nil {
		return "", "bad_request", err.Error()
	}
	if kind != mxid.TargetUser {
		return "", "bridge.not_allowed", "Opening Matrix rooms from HCP isn't supported yet. Ask someone in " + ident +
			" to invite your Matrix account, or type a person's Matrix ID, such as bob:matrix.org."
	}
	a := g.ownerAcct()
	if a == nil {
		return "", "bridge.unreachable", "The Matrix bridge isn't logged in. Send \"login\" in your chat with it first."
	}
	user := id.UserID(ident)
	if user == a.cli.UserID {
		return "", "bad_request", ident + " is your own Matrix account."
	}
	// Does the person exist? A server may refuse profile lookups for
	// people who share no room (M_FORBIDDEN): then the invitation decides.
	name := ""
	prof, err := a.cli.GetProfile(ctx, user)
	switch {
	case err == nil:
		name = prof.DisplayName
	case errors.Is(err, mautrix.MNotFound):
		return "", "bridge.not_found", "There's no Matrix user " + ident + "."
	case unreachable(err):
		return "", "bridge.unreachable", "The Matrix homeserver can't be reached right now. Try again later."
	default:
		g.log.Info("Matrix profile lookup failed; inviting anyway", "user", user, "err", err)
	}
	conv, err = g.openDirect(ctx, a, user, name, openID)
	switch {
	case err == nil:
		return conv, "", ""
	case hcp.IsCode(err, "reach.denied"):
		return "", "reach.denied", "Your contact rules don't allow this chat."
	case errors.Is(err, mautrix.MNotFound):
		return "", "bridge.not_found", "There's no Matrix user " + ident + "."
	case unreachable(err):
		return "", "bridge.unreachable", "The Matrix homeserver can't be reached right now. Try again later."
	}
	return "", "bridge.not_allowed", "Matrix refused to start the chat (" + err.Error() + ")."
}

// unreachable reports whether a Matrix error means the homeserver (or hcpd)
// couldn't be reached or failed, rather than refusing.
func unreachable(err error) bool {
	var me mautrix.HTTPError
	if errors.As(err, &me) {
		return me.Response == nil || me.Response.StatusCode >= 500
	}
	return transient(err)
}

// onOwnerChat handles a message in a conversation that isn't a portal. In
// the owner's chat with the bridge's own user, the owner's messages are
// commands; anything else is ignored. Callers hold g.mu.
func (g *Gateway) onOwnerChat(ctx context.Context, ev hcp.Event) error {
	var m hcp.Message
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		return err
	}
	if hcp.Bare(m.From.Addr) != g.owner || m.Body == nil || m.Deleted || m.Origin != nil || m.Txn != "" {
		return nil
	}
	var device string
	var done bool
	g.st.View(func(d *store.Data) { device, done = d.BridgeDevice, d.WasHandled("cmd:"+m.ID) })
	if done || (device != "" && m.From.Device == device) {
		return nil
	}
	ok, err := g.isBotChat(ctx, ev.Conv)
	if err != nil || !ok {
		return err
	}
	// A command is acted on once, and only while it is fresh: a feed
	// replayed from an old position must not log in again.
	if t, err := time.Parse(time.RFC3339Nano, m.TS.Recv); err == nil && time.Since(t) > time.Hour {
		return nil
	}
	reply := g.command(ctx, strings.TrimSpace(m.Body.Text))
	if err := g.st.Update(func(d *store.Data) error { d.MarkHandled("cmd:" + m.ID); return nil }); err != nil {
		return err
	}
	if reply == "" {
		return nil
	}
	if _, err := g.hcp.Send(ctx, ev.Conv, "", hcp.SendRequest{Txn: "cmd." + m.ID, Type: "msg.text", Body: &hcp.Body{Text: reply}}); err != nil {
		g.log.Warn("answering the owner failed", "err", err)
	}
	return nil
}

// isBotChat reports whether conv is the owner's direct chat with the
// bridge's own user. Callers hold g.mu.
func (g *Gateway) isBotChat(ctx context.Context, conv string) (bool, error) {
	if ok, known := g.botChats[conv]; known {
		return ok, nil
	}
	c, err := g.hcp.GetConversation(ctx, conv)
	if err != nil {
		if transient(err) {
			return false, err
		}
		return false, nil
	}
	ok := false
	if c.Type == "direct" {
		for _, mem := range c.Members {
			if hcp.Bare(mem.Addr) == g.botUser {
				ok = true
			}
		}
	}
	g.botChats[conv] = ok
	return ok, nil
}

const helpText = `Commands:
• login @you:your.server <password>: log the bridge in to your Matrix account, as a new device ("HCP gateway"). The password is used once and not kept; delete your message afterwards. To name the homeserver's client API: login https://matrix.your.server @you:your.server <password>
• logout: log the bridge's device out of Matrix
• status: what the bridge is logged in as

To chat with someone on Matrix, type matrix/ and their Matrix ID in New chat, such as matrix/bob:matrix.org. Other people you add to your Matrix group chats are sent through your account, with their name in front.`

// command runs one of the owner's commands and returns the answer.
// Callers hold g.mu.
func (g *Gateway) command(ctx context.Context, text string) string {
	word, rest, _ := strings.Cut(text, " ")
	switch strings.ToLower(strings.TrimLeft(word, "/!")) {
	case "":
		return ""
	case "help", "?":
		return helpText
	case "status":
		return g.statusText()
	case "login":
		return g.loginCommand(ctx, strings.TrimSpace(rest))
	case "logout":
		return g.logoutCommand(ctx)
	}
	return "I don't know “" + word + "”. Send help for the commands."
}

func (g *Gateway) statusText() string {
	var sa *store.Account
	var portals int
	g.st.View(func(d *store.Data) {
		if a := d.Accounts[g.owner]; a != nil {
			c := *a
			sa = &c
		}
		for _, p := range d.Portals {
			if p.Owner == g.owner {
				portals++
			}
		}
	})
	if sa == nil || g.acct == nil {
		return "Not logged in to Matrix. Send: login @you:your.server <password>"
	}
	enc := "off: encrypted rooms aren't bridged"
	if g.acct.crypto != nil {
		enc = "on"
	}
	s := fmt.Sprintf("Logged in as %s (device %s) on %s. Encryption %s. %d Matrix chats.", sa.UserID, sa.DeviceID, sa.Homeserver, enc, portals)
	if sa.Problem != "" {
		s += " Problem: " + sa.Problem
	}
	return s
}

// loginCommand: "login [<homeserver URL>] <@user:server> <password>".
func (g *Gateway) loginCommand(ctx context.Context, args string) string {
	const usage = "Send: login @you:your.server <password>"
	if a := g.ownerAcct(); a != nil {
		return "Already logged in as " + a.cli.UserID.String() + ". Send logout first."
	}
	hsURL := ""
	first, rest, _ := strings.Cut(args, " ")
	if strings.HasPrefix(first, "https://") || strings.HasPrefix(first, "http://") {
		hsURL = first
		first, rest, _ = strings.Cut(strings.TrimSpace(rest), " ")
	}
	kind, user, err := mxid.ParseTarget(first)
	password := strings.TrimSpace(rest)
	if err != nil || kind != mxid.TargetUser || password == "" {
		return usage
	}
	if hsURL == "" {
		hsURL = g.cfg.Homeserver
	}
	if hsURL == "" {
		hsURL = g.discover(ctx, mxid.Server(user))
	}
	sa, err := g.Login(ctx, hsURL, user, password)
	if err != nil {
		return "Login failed: " + err.Error()
	}
	a, err := g.loadAccount(ctx, *sa)
	if err != nil {
		return "Logged in, but the account couldn't start: " + err.Error()
	}
	if g.acct != nil && g.acct.crypto != nil {
		g.acct.crypto.Close()
	}
	g.acct = a
	return "Logged in as " + sa.UserID + " (new device " + sa.DeviceID + "). Delete your message with the password now. Log out of old Matrix apps you no longer use."
}

// discover finds a server's client API through .well-known/matrix/client,
// falling back to https://<server>.
func (g *Gateway) discover(ctx context.Context, server string) string {
	cl := g.cfg.HTTPClient
	if cl == nil {
		cl = &http.Client{Timeout: 30 * time.Second}
	}
	if wk, err := mautrix.DiscoverClientAPIWithClient(ctx, cl, server); err == nil && wk != nil && wk.Homeserver.BaseURL != "" {
		return strings.TrimRight(wk.Homeserver.BaseURL, "/")
	}
	return "https://" + server
}

// logoutCommand logs the gateway's device out of Matrix and forgets the
// account. Portals stay; they wait for the next login.
func (g *Gateway) logoutCommand(ctx context.Context) string {
	a := g.acct
	if a == nil {
		return "Not logged in to Matrix."
	}
	if _, err := a.cli.Logout(ctx); err != nil && !errors.Is(err, mautrix.MUnknownToken) {
		if unreachable(err) {
			return "The Matrix homeserver can't be reached right now, so the device is still logged in. Try again later."
		}
		g.log.Warn("Matrix logout", "err", err)
	}
	if a.crypto != nil {
		a.crypto.Close()
	}
	g.acct = nil
	if err := g.st.Update(func(d *store.Data) error { d.DeleteAccount(a.addr); return nil }); err != nil {
		return "Logged out of Matrix, but the bridge couldn't forget the account: " + err.Error()
	}
	return "Logged out of Matrix (" + a.cli.UserID.String() + "). Send login to link an account again."
}
