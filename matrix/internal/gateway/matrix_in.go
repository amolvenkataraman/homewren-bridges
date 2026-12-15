// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

import (
	"context"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"hcp-bridges/matrix/internal/format"
	"hcp-bridges/matrix/internal/hcp"
	"hcp-bridges/matrix/internal/mxid"
	"hcp-bridges/matrix/internal/store"
)

// This file handles what arrives from Matrix (one account's /sync) and
// writes it to hcpd. Writes carry txn "mx:<event ID>" and origin.remote_id,
// so a replayed batch never duplicates anything.

func (g *Gateway) onMatrixEvent(a *account) mautrix.EventHandler {
	return func(ctx context.Context, evt *event.Event) {
		if err := g.handleMatrix(ctx, a, evt); err != nil {
			if transient(err) {
				record(ctx, err)
				return
			}
			g.log.Warn("bridging a Matrix event failed", "event", evt.ID, "type", evt.Type.Type, "err", err)
		}
	}
}

func (g *Gateway) handleMatrix(ctx context.Context, a *account, evt *event.Event) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	src := evt.Mautrix.EventSource
	switch {
	case src&event.SourceInvite != 0:
		return nil // after the batch, in onInvites
	case src&event.SourceEphemeral != 0:
		if evt.Type == event.EphemeralEventReceipt {
			return g.onReceipt(ctx, evt)
		}
		return nil // typing: no bridge API in §10 yet (see README)
	case src&event.SourceJoin != 0 && src&event.SourceTimeline != 0:
	default:
		return nil
	}
	if evt.ID == "" {
		return nil
	}
	var p *store.Portal
	seen := false
	g.st.View(func(d *store.Data) {
		p = d.Portals[evt.RoomID.String()]
		seen = d.WasHandled(evt.ID.String()) || d.LinkByEvent(evt.ID.String()) != nil ||
			d.IsSecondary(evt.ID.String()) || d.Reactions[evt.ID.String()] != nil
	})
	if p == nil || seen {
		return nil
	}
	if evt.Type == event.EventEncrypted && a.cli.Crypto != nil {
		return nil // the crypto helper decrypts it and dispatches the cleartext event
	}
	// Our own device's echo: the server marks it with our transaction ID.
	if evt.Sender == a.cli.UserID && evt.Unsigned.TransactionID != "" {
		return g.markHandled(evt.ID)
	}
	if evt.Timestamp < p.Created && evt.Type != event.StateMember {
		return g.markHandled(evt.ID) // history from before the portal (spec §10.6: joined history)
	}
	var err error
	switch evt.Type {
	case event.StateMember:
		err = g.onMember(ctx, a, p, evt)
	case event.EventMessage, event.EventSticker:
		err = g.onMessage(ctx, a, p, evt)
	case event.EventReaction:
		err = g.onReaction(ctx, a, p, evt)
	case event.EventRedaction:
		err = g.onRedaction(ctx, a, p, evt)
	case event.StateRoomName:
		err = g.onRoomName(ctx, a, p, evt)
	case event.StateEncryption:
		if err = g.st.Update(func(d *store.Data) error { p.Encrypted = true; return nil }); err == nil {
			err = g.refreshServers(ctx, p) // the lock follows the room's encryption (§10.7)
		}
	case event.EventEncrypted:
		err = g.onUndecryptable(ctx, a, p, evt)
	}
	if err != nil {
		if transient(err) {
			return err
		}
		g.log.Warn("bridging a Matrix event failed", "event", evt.ID, "type", evt.Type.Type, "err", err)
	}
	return g.markHandled(evt.ID)
}

// markHandled notes that a Matrix event was handled. The note is saved with
// the next write, at the latest with the /sync position at the end of the
// batch: a crash before that replays the batch, and every handler is safe
// to replay (writes are keyed by the event ID).
func (g *Gateway) markHandled(ev id.EventID) error {
	g.st.Note(func(d *store.Data) { d.MarkHandled(ev.String()) })
	return nil
}

// ensureGhost provisions a remote Matrix user as a bridged HCP user (§10.3)
// and returns their address, "matrix/<localpart>:<server>" in lowercase, with
// the exact Matrix ID as remote_id. displayName "" keeps the known one.
func (g *Gateway) ensureGhost(ctx context.Context, a *account, room id.RoomID, userID id.UserID, displayName string) (string, error) {
	var known *store.Ghost
	g.st.View(func(d *store.Data) { known = d.Ghosts[userID.String()] })
	if known != nil && (displayName == "" || displayName == known.DisplayName) {
		return known.Addr, nil
	}
	addr, err := mxid.Addr(userID.String())
	if err != nil {
		return "", err
	}
	if known != nil {
		addr = known.Addr
	}
	if displayName == "" && known == nil && a != nil && room != "" {
		var mc event.MemberEventContent
		if err := a.cli.StateEvent(ctx, room, event.StateMember, userID.String(), &mc); err == nil {
			displayName = mc.Displayname
		}
	}
	if displayName == "" {
		if known != nil {
			displayName = known.DisplayName
		} else {
			displayName, _, _ = mxid.Split(userID.String())
		}
	}
	req := hcp.BridgedUserRequest{DisplayName: displayName, RemoteID: userID.String(), Remote: userID.String()}
	u, err := g.hcp.PutBridgedUser(ctx, addr, req)
	if hcp.IsCode(err, "conflict.username") {
		// Another address already has this Matrix ID (hcpd kept a "~2" one
		// when two IDs differed only in case, §10.9): use that one.
		if u, err = g.hcp.BridgedUserByRemoteID(ctx, userID.String()); err == nil && u.Addr != "" {
			addr = hcp.Bare(u.Addr)
			_, err = g.hcp.PutBridgedUser(ctx, addr, req)
		}
	}
	if err != nil {
		return "", err
	}
	err = g.st.Update(func(d *store.Data) error {
		d.Ghosts[userID.String()] = &store.Ghost{UserID: userID.String(), Addr: addr, DisplayName: displayName}
		return nil
	})
	return addr, err
}

// actor returns the HCP address that a Matrix sender acts as: the owner
// (their own account, used from another device) or a bridged user. The
// second result is false when the sender can't be bridged.
func (g *Gateway) actor(ctx context.Context, a *account, p *store.Portal, sender id.UserID) (string, bool, error) {
	if sender == a.cli.UserID {
		return a.addr, true, nil
	}
	ghost, err := g.ensureGhost(ctx, a, id.RoomID(p.RoomID), sender, "")
	if err != nil {
		return "", false, err
	}
	if !p.Members[ghost] {
		if err := g.addMember(ctx, p, ghost); err != nil {
			return "", false, err
		}
	}
	return ghost, true, nil
}

func (g *Gateway) addMember(ctx context.Context, p *store.Portal, addr string) error {
	if err := g.st.Update(func(d *store.Data) error { p.Members[addr] = true; return nil }); err != nil {
		return err
	}
	if err := g.hcp.AddMember(ctx, p.ConvID, p.Owner, addr); err != nil {
		_ = g.st.Update(func(d *store.Data) error { delete(p.Members, addr); return nil })
		return err
	}
	return g.refreshServers(ctx, p)
}

func (g *Gateway) removeMember(ctx context.Context, p *store.Portal, actAs, addr string) error {
	if err := g.st.Update(func(d *store.Data) error { delete(p.Members, addr); return nil }); err != nil {
		return err
	}
	if err := g.hcp.RemoveMember(ctx, p.ConvID, actAs, addr); err != nil && !hcp.IsCode(err, "not_found") {
		return err
	}
	return g.refreshServers(ctx, p)
}

// inviteOf reads an invitation from a room's stripped state (rooms.invite in
// /sync): who invited the owner's account, whether it is a DM, the room's name and
// whether it is encrypted. ok is false if it isn't an invite for a.
func inviteOf(a *account, events []*event.Event) (*store.Invite, bool) {
	inv := &store.Invite{Addr: a.addr}
	ok := false
	for _, evt := range events {
		if evt.Content.Parsed == nil {
			_ = evt.Content.ParseRaw(evt.Type)
		}
		switch evt.Type {
		case event.StateMember:
			if evt.GetStateKey() == a.cli.UserID.String() && evt.Content.AsMember().Membership == event.MembershipInvite {
				inv.Inviter, inv.Direct, inv.TS, ok = evt.Sender.String(), evt.Content.AsMember().IsDirect, evt.Timestamp, true
			}
		case event.StateRoomName:
			inv.Name = evt.Content.AsRoomName().Name
		case event.StateEncryption:
			inv.Encrypted = evt.Content.AsEncryption().Algorithm != ""
		}
	}
	return inv, ok && inv.Inviter != ""
}

// onInvites handles the invitations in one /sync response, after its other
// events: each becomes a portal.
func (g *Gateway) onInvites(ctx context.Context, a *account, resp *mautrix.RespSync) error {
	for room, ir := range resp.Rooms.Invite {
		inv, ok := inviteOf(a, ir.State.Events)
		if !ok {
			continue
		}
		g.mu.Lock()
		err := g.onInvite(ctx, a, room, inv)
		g.mu.Unlock()
		if err != nil {
			if transient(err) {
				return err
			}
			g.log.Warn("handling a Matrix invitation failed", "room", room, "err", err)
		}
	}
	return nil
}

// ResumePending answers invitations that an older gateway queued while
// waiting for the person's consent. Consent is implicit for the owner now
// (§10.1), so each becomes a portal; invitations to anyone else's account
// are left alone.
func (g *Gateway) ResumePending(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	a := g.ownerAcct()
	if a == nil {
		return nil
	}
	type waiting struct {
		room string
		inv  *store.Invite
	}
	var invs []waiting
	g.st.View(func(d *store.Data) {
		for room, list := range d.Pending {
			for _, x := range list {
				if x.Addr == a.addr {
					invs = append(invs, waiting{room, x})
				}
			}
		}
	})
	for _, w := range invs {
		if err := g.onInvite(ctx, a, id.RoomID(w.room), w.inv); err != nil {
			if transient(err) {
				return err
			}
			g.log.Warn("answering an invitation left from before failed", "room", w.room, "err", err)
		}
	}
	return nil
}

// onInvite handles an invitation to the owner's account. The portal is
// created with invited_by, so the owner's contact rules decide (spec
// §10.4): a normal portal (the account joins at once), a request they
// accept or decline in HCP (the account joins only after accepting), or a
// refusal (the invitation is left unanswered). Callers hold g.mu.
func (g *Gateway) onInvite(ctx context.Context, a *account, room id.RoomID, inv *store.Invite) error {
	var p *store.Portal
	var refused bool
	g.st.View(func(d *store.Data) {
		p = d.Portals[room.String()]
		refused = d.WasHandled("invite:" + room.String())
	})
	if refused {
		return nil
	}
	if p != nil {
		if p.Request != "" {
			return nil
		}
		_, err := a.cli.JoinRoomByID(ctx, room) // our join arrives in the timeline and adds the member
		return err
	}
	ghost, err := g.ensureGhost(ctx, nil, room, id.UserID(inv.Inviter), "")
	if err != nil {
		return err
	}
	req := hcp.PortalRequest{Type: "group", Title: inv.Name, Members: []string{a.addr, ghost}, RemoteID: room.String(), InvitedBy: ghost}
	if inv.Direct {
		req.Type, req.Title = "direct", ""
	}
	conv, err := g.hcp.CreatePortal(ctx, req)
	if hcp.IsCode(err, "reach.denied") {
		// The owner's rules refuse this stranger. As in HCP, the sender
		// learns nothing: the invitation is left unanswered, not rejected.
		g.log.Info("the owner's contact rules refuse this invitation", "room", room, "inviter", inv.Inviter)
		return g.st.Update(func(d *store.Data) error {
			delete(d.Pending, room.String())
			d.MarkHandled("invite:" + room.String())
			return nil
		})
	}
	if err != nil {
		return err
	}
	created := inv.TS
	if created == 0 {
		created = time.Now().UnixMilli()
	}
	p = &store.Portal{RoomID: room.String(), ConvID: conv.ID, Owner: a.addr, Direct: req.Type == "direct",
		Encrypted: inv.Encrypted, Title: req.Title, Members: map[string]bool{a.addr: true, ghost: true}, Created: created,
		Request: conv.Request}
	if err := g.st.Update(func(d *store.Data) error { d.PutPortal(p); delete(d.Pending, room.String()); return nil }); err != nil {
		return err
	}
	if p.Request != "" {
		return g.refreshServers(ctx, p) // waits in the owner's Requests until they answer
	}
	return g.joinPortal(ctx, a, p)
}

// joinPortal joins a's account to a portal's room and brings the HCP side
// up to date with the room: its members, name and encryption.
func (g *Gateway) joinPortal(ctx context.Context, a *account, p *store.Portal) error {
	room := id.RoomID(p.RoomID)
	if _, err := a.cli.JoinRoomByID(ctx, room); err != nil {
		return err
	}
	members, err := a.cli.JoinedMembers(ctx, room)
	if err != nil {
		return err
	}
	var name event.RoomNameEventContent
	if a.cli.StateEvent(ctx, room, event.StateRoomName, "", &name) == nil && !p.Direct && name.Name != "" && name.Name != p.Title {
		if err := g.hcp.SetTitle(ctx, p.ConvID, a.addr, name.Name); err != nil {
			return err
		}
		if err := g.st.Update(func(d *store.Data) error { p.Title = name.Name; return nil }); err != nil {
			return err
		}
	}
	var enc event.EncryptionEventContent
	if !p.Encrypted && a.cli.StateEvent(ctx, room, event.StateEncryption, "", &enc) == nil && enc.Algorithm != "" {
		if err := g.st.Update(func(d *store.Data) error { p.Encrypted = true; return nil }); err != nil {
			return err
		}
	}
	for uid, m := range members.Joined {
		if uid == a.cli.UserID {
			continue
		}
		ghost, err := g.ensureGhost(ctx, a, room, uid, m.DisplayName)
		if err != nil {
			return err
		}
		if !p.Members[ghost] {
			if err := g.addMember(ctx, p, ghost); err != nil {
				if transient(err) {
					return err
				}
				g.log.Warn("adding a Matrix member to a portal failed", "user", uid, "err", err)
			}
		}
	}
	return g.refreshServers(ctx, p)
}

func (g *Gateway) onMember(ctx context.Context, a *account, p *store.Portal, evt *event.Event) error {
	target := id.UserID(evt.GetStateKey())
	mc := evt.Content.AsMember()
	if target == a.cli.UserID {
		// The owner's own account: the portal is theirs, and stays theirs
		// in HCP whatever their account does on Matrix.
		return nil
	}
	switch mc.Membership {
	case event.MembershipJoin:
		ghost, err := g.ensureGhost(ctx, a, evt.RoomID, target, mc.Displayname)
		if err != nil {
			return err
		}
		if !p.Members[ghost] {
			return g.addMember(ctx, p, ghost)
		}
	case event.MembershipLeave, event.MembershipBan:
		var ghost string
		g.st.View(func(d *store.Data) {
			if gh := d.Ghosts[target.String()]; gh != nil {
				ghost = gh.Addr
			}
		})
		if ghost == "" || !p.Members[ghost] {
			return nil
		}
		actAs := p.Owner
		if evt.Sender == target {
			actAs = ghost // left by themselves
		}
		return g.removeMember(ctx, p, actAs, ghost)
	}
	return nil
}

// mentionIn resolves Matrix pills to HCP addresses: the owner's account to
// the owner, remote people to their bridged users.
func (g *Gateway) mentionIn(userID string) (string, bool) {
	var addr string
	var ok bool
	g.st.View(func(d *store.Data) {
		if sa := d.Accounts[g.owner]; sa != nil && sa.UserID == userID {
			addr, ok = g.owner, true
			return
		}
		if gh := d.Ghosts[userID]; gh != nil {
			addr, ok = gh.Addr, true
		}
	})
	return addr, ok
}

// msgFor finds the HCP message for a Matrix event: in the store, or in hcpd
// by remote ID (spec §10.4) if the store doesn't know it.
func (g *Gateway) msgFor(ctx context.Context, p *store.Portal, ev id.EventID) (*store.Link, string, error) {
	if ev == "" {
		return nil, "", nil
	}
	var l *store.Link
	g.st.View(func(d *store.Data) { l = d.LinkByEvent(ev.String()) })
	if l != nil {
		return l, l.MsgID, nil
	}
	m, err := g.hcp.MessageByRemoteID(ctx, p.ConvID, ev.String())
	if hcp.IsCode(err, "not_found") {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return nil, m.ID, nil
}

func (g *Gateway) onMessage(ctx context.Context, a *account, p *store.Portal, evt *event.Event) error {
	content := evt.Content.AsMessage()
	who, ok, err := g.actor(ctx, a, p, evt.Sender)
	if err != nil || !ok {
		return err
	}
	if content.RelatesTo != nil && content.RelatesTo.Type == event.RelReplace {
		return g.onEdit(ctx, p, evt, content, who)
	}
	req := hcp.SendRequest{
		Txn:    "mx:" + evt.ID.String(),
		Type:   "msg.text",
		Sent:   hcp.FormatTime(evt.Timestamp),
		Origin: &hcp.Origin{Net: Net, RemoteID: evt.ID.String(), RemoteFrom: evt.Sender.String()},
	}
	replyEv := content.RelatesTo.GetReplyTo()
	if replyEv == "" {
		replyEv = content.RelatesTo.GetThreadParent() // threads become replies to their root
	}
	if _, msgID, err := g.msgFor(ctx, p, replyEv); err != nil {
		return err
	} else {
		req.ReplyTo = msgID
	}
	isReply := content.RelatesTo.GetReplyTo() != ""
	switch {
	case evt.Type == event.EventSticker || content.MsgType == event.MsgImage || content.MsgType == event.MsgFile ||
		content.MsgType == event.MsgVideo || content.MsgType == event.MsgAudio:
		f, err := g.copyMedia(ctx, a, content)
		if err != nil {
			if transient(err) {
				return err
			}
			name := content.FileName
			if name == "" {
				name = content.Body
			}
			req.Body = &hcp.Body{Text: "[A file that couldn't be copied from Matrix: " + name + "]"}
			break
		}
		req.Type = "msg.file"
		req.Files = []hcp.File{*f}
		if content.FileName != "" && content.Body != "" && content.Body != content.FileName {
			text, spans := format.FromMatrix(content.Body, string(content.Format), content.FormattedBody, isReply, g.mentionIn)
			req.Body = &hcp.Body{Text: text, Spans: spans}
		}
	case content.MsgType == event.MsgLocation:
		text := strings.TrimSpace(content.Body + "\n" + content.GeoURI)
		req.Body = &hcp.Body{Text: text}
	default:
		text, spans := format.FromMatrix(content.Body, string(content.Format), content.FormattedBody, isReply, g.mentionIn)
		if content.MsgType == event.MsgEmote {
			text = "* " + text
			for i := range spans {
				spans[i].S += 2
				spans[i].E += 2
			}
		}
		req.Body = &hcp.Body{Text: text, Spans: spans}
	}
	if req.Type == "msg.text" && (req.Body == nil || strings.TrimSpace(req.Body.Text) == "") {
		return nil
	}
	m, err := g.sendIn(ctx, p, who, req)
	if err != nil {
		return err
	}
	// Saved with the /sync position (SyncOnce): a crash before that replays
	// the event, and its txn makes hcpd return the same message.
	g.st.Note(func(d *store.Data) {
		d.PutLink(&store.Link{EventID: evt.ID.String(), RoomID: p.RoomID, ConvID: p.ConvID, MsgID: m.ID, N: m.N, Sender: evt.Sender.String()})
		if d.BridgeDevice == "" && m.From.Device != "" {
			d.BridgeDevice = m.From.Device
		}
	})
	return nil
}

// sendIn posts a Matrix message to hcpd. The txn and origin.remote_id both
// come from the event ID, so a replay returns the original. If the replay
// differs (a file that failed to copy the first time, or an event that was
// first stored as undecryptable), hcpd answers conflict.txn (§10.4) and the
// message already stored for that event is the answer.
func (g *Gateway) sendIn(ctx context.Context, p *store.Portal, who string, req hcp.SendRequest) (*hcp.Message, error) {
	m, err := g.hcp.Send(ctx, p.ConvID, who, req)
	if hcp.IsCode(err, "conflict.txn") && req.Origin != nil {
		return g.hcp.MessageByRemoteID(ctx, p.ConvID, req.Origin.RemoteID)
	}
	return m, err
}

// copyMedia downloads a Matrix file (decrypting an encrypted attachment) and
// uploads it to hcpd.
func (g *Gateway) copyMedia(ctx context.Context, a *account, c *event.MessageEventContent) (*hcp.File, error) {
	uriStr := c.URL
	if c.File != nil {
		uriStr = c.File.URL
	}
	uri, err := uriStr.Parse()
	if err != nil {
		return nil, err
	}
	data, err := a.cli.DownloadBytes(ctx, uri)
	if err != nil {
		return nil, err
	}
	if c.File != nil {
		if err := c.File.DecryptInPlace(data); err != nil {
			return nil, err
		}
	}
	mime := ""
	if c.Info != nil {
		mime = c.Info.MimeType
	}
	f, err := g.hcp.Upload(ctx, data, mime)
	if err != nil {
		return nil, err
	}
	name := c.FileName
	if name == "" {
		name = c.Body
	}
	return &hcp.File{ID: f.ID, Name: name}, nil
}

func (g *Gateway) onEdit(ctx context.Context, p *store.Portal, evt *event.Event, content *event.MessageEventContent, who string) error {
	l, msgID, err := g.msgFor(ctx, p, content.RelatesTo.EventID)
	if err != nil || msgID == "" {
		return err
	}
	nc := content.NewContent
	if nc == nil {
		nc = &event.MessageEventContent{Body: strings.TrimPrefix(content.Body, "* ")}
	}
	text, spans := format.FromMatrix(nc.Body, string(nc.Format), nc.FormattedBody, false, g.mentionIn)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	if err := g.st.Update(func(d *store.Data) error { d.ExpectEcho("edit:" + msgID); return nil }); err != nil {
		return err
	}
	if _, err := g.hcp.Edit(ctx, msgID, who, hcp.Body{Text: text, Spans: spans}); err != nil {
		return err
	}
	if l == nil {
		return nil
	}
	return g.st.Update(func(d *store.Data) error { d.AddEdit(l, evt.ID.String()); return nil })
}

func (g *Gateway) onReaction(ctx context.Context, a *account, p *store.Portal, evt *event.Event) error {
	rel := evt.Content.AsReaction().RelatesTo
	if rel.Type != event.RelAnnotation || rel.Key == "" {
		return nil
	}
	_, msgID, err := g.msgFor(ctx, p, rel.EventID)
	if err != nil || msgID == "" {
		return err
	}
	who, ok, err := g.actor(ctx, a, p, evt.Sender)
	if err != nil || !ok {
		return err
	}
	echo := "react+" + msgID + "|" + rel.Key + "|" + who
	if err := g.st.Update(func(d *store.Data) error { d.ExpectEcho(echo); return nil }); err != nil {
		return err
	}
	if err := g.hcp.React(ctx, msgID, rel.Key, who); err != nil {
		if hcp.IsCode(err, "bad_request") {
			return nil // not one grapheme (custom emoji, text): HCP can't carry it
		}
		return err
	}
	return g.st.Update(func(d *store.Data) error {
		d.PutReaction(&store.Reaction{EventID: evt.ID.String(), RoomID: p.RoomID, MsgID: msgID, Key: rel.Key, Addr: who, Sender: evt.Sender.String()})
		return nil
	})
}

func (g *Gateway) onRedaction(ctx context.Context, a *account, p *store.Portal, evt *event.Event) error {
	target := evt.Redacts
	if target == "" {
		target = evt.Content.AsRedaction().Redacts
	}
	var r *store.Reaction
	var l *store.Link
	g.st.View(func(d *store.Data) {
		r = d.Reactions[target.String()]
		l = d.LinkByEvent(target.String())
	})
	switch {
	case r != nil:
		if r.Sender != evt.Sender.String() {
			return nil // removing someone else's reaction: not mirrored
		}
		echo := "react-" + r.MsgID + "|" + r.Key + "|" + r.Addr
		if err := g.st.Update(func(d *store.Data) error { d.ExpectEcho(echo); return nil }); err != nil {
			return err
		}
		if err := g.hcp.Unreact(ctx, r.MsgID, r.Key, r.Addr); err != nil && !hcp.IsCode(err, "not_found") {
			return err
		}
		return g.st.Update(func(d *store.Data) error { d.DeleteReaction(r.EventID); return nil })
	case l != nil:
		who := ""
		if l.Sender == evt.Sender.String() {
			var ok bool
			var err error
			if who, ok, err = g.actor(ctx, a, p, evt.Sender); err != nil || !ok {
				return err
			}
		} else {
			// A moderator redacting someone else's message. A remote
			// person's message is deleted by the bridge itself (spec §10.4,
			// moderation); a household member's message stays in HCP.
			if l.Sender == a.cli.UserID.String() || l.FromHCP {
				return nil
			}
		}
		if err := g.st.Update(func(d *store.Data) error { d.ExpectEcho("del:" + l.MsgID); return nil }); err != nil {
			return err
		}
		if err := g.hcp.Delete(ctx, l.MsgID, who); err != nil && !hcp.IsCode(err, "not_found") {
			return err
		}
	}
	return nil
}

func (g *Gateway) onRoomName(ctx context.Context, a *account, p *store.Portal, evt *event.Event) error {
	name := evt.Content.AsRoomName().Name
	if p.Direct || name == p.Title || name == "" {
		return nil
	}
	who, ok, err := g.actor(ctx, a, p, evt.Sender)
	if err != nil || !ok {
		return err
	}
	if err := g.st.Update(func(d *store.Data) error { p.Title = name; return nil }); err != nil {
		return err
	}
	return g.hcp.SetTitle(ctx, p.ConvID, who, name)
}

// onUndecryptable tells the conversation that a Matrix message arrived that
// this gateway (built without encryption) can't read.
func (g *Gateway) onUndecryptable(ctx context.Context, a *account, p *store.Portal, evt *event.Event) error {
	who, ok, err := g.actor(ctx, a, p, evt.Sender)
	if err != nil || !ok {
		return err
	}
	m, err := g.sendIn(ctx, p, who, hcp.SendRequest{
		Txn:    "mx:" + evt.ID.String(),
		Type:   "msg.text",
		Body:   &hcp.Body{Text: "[An encrypted Matrix message. This gateway can't decrypt Matrix messages yet.]"},
		Sent:   hcp.FormatTime(evt.Timestamp),
		Origin: &hcp.Origin{Net: Net, RemoteID: evt.ID.String(), RemoteFrom: evt.Sender.String()},
	})
	if err != nil {
		return err
	}
	if err := g.st.Update(func(d *store.Data) error {
		p.Encrypted = true
		d.PutLink(&store.Link{EventID: evt.ID.String(), RoomID: p.RoomID, ConvID: p.ConvID, MsgID: m.ID, N: m.N, Sender: evt.Sender.String()})
		return nil
	}); err != nil {
		return err
	}
	return g.refreshServers(ctx, p)
}

// onReceipt moves remote people's read markers in HCP.
func (g *Gateway) onReceipt(ctx context.Context, evt *event.Event) error {
	var p *store.Portal
	g.st.View(func(d *store.Data) { p = d.Portals[evt.RoomID.String()] })
	if p == nil {
		return nil
	}
	for evID, receipts := range *evt.Content.AsReceipt() {
		var l *store.Link
		g.st.View(func(d *store.Data) { l = d.LinkByEvent(evID.String()) })
		if l == nil || l.N == 0 {
			continue
		}
		for uid := range receipts[event.ReceiptTypeRead] {
			var ghost string
			g.st.View(func(d *store.Data) {
				if gh := d.Ghosts[uid.String()]; gh != nil {
					ghost = gh.Addr
				}
			})
			if ghost == "" || !p.Members[ghost] {
				continue
			}
			if err := g.hcp.Read(ctx, p.ConvID, ghost, l.N); err != nil {
				return err
			}
		}
	}
	return nil
}
