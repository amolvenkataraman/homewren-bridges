// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"hcp-bridges/matrix/internal/format"
	"hcp-bridges/matrix/internal/hcp"
	"hcp-bridges/matrix/internal/store"
)

// This file relays hcpd's event feed (spec §8, as a bridge §10.2) to Matrix,
// sending as the owner's account: the owner's messages as theirs, other
// household members' labelled with their names (§10.6). Matrix transaction
// IDs are derived from the HCP message ID or the event's seq, so a replayed
// event never sends twice.

func (g *Gateway) handleHCP(ctx context.Context, ev hcp.Event) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch ev.Type {
	case "bridge.open":
		return g.onOpen(ctx, ev)
	case "bridge.request":
		return g.onRequest(ctx, ev)
	}
	var p *store.Portal
	g.st.View(func(d *store.Data) { p = d.PortalByConv(ev.Conv) })
	if p == nil {
		if ev.Type == "msg.new" && ev.Conv != "" {
			return g.onOwnerChat(ctx, ev) // the owner's commands (owner.go)
		}
		return nil
	}
	switch ev.Type {
	case "msg.new":
		return g.hcpNew(ctx, p, ev)
	case "msg.edited":
		return g.hcpEdited(ctx, p, ev)
	case "msg.deleted":
		return g.hcpDeleted(ctx, p, ev)
	case "reaction.added":
		return g.hcpReaction(ctx, p, ev, true)
	case "reaction.removed":
		return g.hcpReaction(ctx, p, ev, false)
	case "read.updated":
		return g.hcpRead(ctx, p, ev)
	case "member.added":
		return g.hcpMember(ctx, p, ev, true)
	case "member.removed":
		return g.hcpMember(ctx, p, ev, false)
	case "conv.updated":
		return g.hcpConvUpdated(ctx, p, ev)
	}
	return nil
}

// onRequest: the owner of a portal created from a Matrix invitation
// accepted it (their account joins the room) or declined it (the
// invitation stays unanswered) in HCP (bridge.request, spec §10.4).
func (g *Gateway) onRequest(ctx context.Context, ev hcp.Event) error {
	var rd hcp.RequestData
	if err := json.Unmarshal(ev.Data, &rd); err != nil {
		return err
	}
	var p *store.Portal
	g.st.View(func(d *store.Data) { p = d.PortalByConv(rd.Conv) })
	if p == nil || p.Request != "pending" || hcp.Bare(rd.Addr) != p.Owner {
		return nil
	}
	if !rd.Accepted {
		// Declined: as with any HCP request, the sender learns nothing, so
		// the Matrix invitation is left unanswered.
		return g.st.Update(func(d *store.Data) error { p.Request = "declined"; return nil })
	}
	a := g.ownerAcct()
	if a == nil {
		return nil
	}
	if err := g.joinPortal(ctx, a, p); err != nil {
		return err
	}
	return g.st.Update(func(d *store.Data) error { p.Request = ""; return nil })
}

// status reports a relay result to hcpd; failures to report are logged only.
// remoteID is the Matrix event a sent message became (§10.4).
func (g *Gateway) status(ctx context.Context, msgID, status, reason string, remoteID ...string) {
	rid := ""
	if len(remoteID) > 0 {
		rid = remoteID[0]
	}
	if err := g.hcp.Status(ctx, msgID, status, reason, rid); err != nil {
		g.log.Warn("reporting delivery status failed", "msg", msgID, "err", err)
	}
}

// mentionOut resolves a mention in an HCP message to a Matrix pill: a
// bridged user, or the owner's own account. Other household members aren't
// on Matrix, so their mentions stay plain text.
func (g *Gateway) mentionOut(addr string) (string, string, bool) {
	addr = hcp.Bare(addr)
	var uid, name string
	g.st.View(func(d *store.Data) {
		if isGhost(addr) {
			if gh := d.GhostByAddr(addr); gh != nil {
				uid, name = gh.UserID, gh.DisplayName
			}
			return
		}
		if addr == g.owner {
			if sa := d.Accounts[addr]; sa != nil {
				uid, name = sa.UserID, addr
			}
		}
	})
	return uid, name, uid != ""
}

// labelled puts a household member's name in front of a message the
// owner's account relays for them (§10.6): "Name: text" in the plain body,
// with the name in bold in the formatted one. Spans move along.
func labelled(name, text string, spans []hcp.Span) (string, []hcp.Span) {
	n := utf8.RuneCountInString(name)
	out := []hcp.Span{{T: "bold", S: 0, E: n}}
	if text == "" {
		return name, out
	}
	shift := n + 2 // ": "
	for _, sp := range spans {
		sp.S += shift
		sp.E += shift
		out = append(out, sp)
	}
	return name + ": " + text, out
}

// nameOf returns a household member's display name in a conversation, for
// the label of a message relayed for them. Their address stands in when the
// conversation doesn't say.
func (g *Gateway) nameOf(ctx context.Context, conv, addr string) (string, error) {
	c, err := g.hcp.GetConversation(ctx, conv)
	if err != nil {
		if transient(err) {
			return "", err
		}
		return addr, nil
	}
	for _, m := range c.Members {
		if hcp.Bare(m.Addr) == addr && strings.TrimSpace(m.DisplayName) != "" {
			return strings.TrimSpace(m.DisplayName), nil
		}
	}
	return addr, nil
}

// notLoggedIn is the delivery status while the owner has no working Matrix
// account.
func (g *Gateway) notLoggedIn() string {
	return "Not sent to Matrix: the bridge isn't logged in to Matrix. " + g.owner + " can send \"login\" to it."
}

func (g *Gateway) hcpNew(ctx context.Context, p *store.Portal, ev hcp.Event) error {
	var m hcp.Message
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		return err
	}
	var bridgeDevice string
	var known bool
	g.st.View(func(d *store.Data) {
		bridgeDevice = d.BridgeDevice
		known = d.LinkByMsg(m.ID) != nil
	})
	switch {
	case known, m.Deleted:
		return nil
	case m.Origin != nil && m.Origin.Net == Net:
		return nil // came from Matrix
	case bridgeDevice != "" && m.From.Device == bridgeDevice, m.Txn != "":
		return nil // sent through this bridge: hcpd shows a bridge the txn of its own sends only (§10.2)
	case m.Persist != nil && !*m.Persist:
		return nil
	case strings.HasPrefix(m.Type, "hcp."):
		return nil // server-written messages such as calls
	}
	addr := hcp.Bare(m.From.Addr)
	if isGhost(addr) || addr == g.botUser {
		return nil
	}
	a := g.ownerAcct()
	if a == nil {
		g.status(ctx, m.ID, "failed", g.notLoggedIn())
		return nil
	}
	if p.Encrypted && a.cli.Crypto == nil {
		g.status(ctx, m.ID, "failed", "Not sent to Matrix: the room is encrypted, and this gateway has no encryption yet.")
		return nil
	}
	// Another household member's message goes out through the owner's
	// account, labelled with their name (§10.6).
	label := ""
	if addr != g.owner {
		var err error
		if label, err = g.nameOf(ctx, p.ConvID, addr); err != nil {
			return err
		}
	}
	if err := g.ensureJoined(ctx, p, a); err != nil {
		return g.sendFailed(ctx, m.ID, err)
	}
	if err := g.prepareEncrypted(ctx, p, a); err != nil {
		return g.sendFailed(ctx, m.ID, err)
	}
	var reply *event.RelatesTo
	if m.ReplyTo != "" {
		var rl *store.Link
		g.st.View(func(d *store.Data) { rl = d.LinkByMsg(m.ReplyTo) })
		if rl != nil {
			reply = (&event.RelatesTo{}).SetReplyTo(id.EventID(rl.EventID))
		}
	}
	text, spans := "", []hcp.Span(nil)
	if m.Body != nil {
		text, spans = m.Body.Text, m.Body.Spans
	} else if m.Fallback != "" {
		text = m.Fallback // extension types carry a plain text fallback
	}
	if label != "" && len(m.Files) == 0 && strings.TrimSpace(text) == "" {
		return nil
	}
	render := func(text string, spans []hcp.Span) (string, string, []string) {
		if label != "" {
			text, spans = labelled(label, text, spans)
		}
		return format.ToMatrix(text, spans, g.mentionOut)
	}
	body, html, mentions := render(text, spans)
	var contents []*event.MessageEventContent
	for i, f := range m.Files {
		c, err := g.fileContent(ctx, p, a, f)
		if err != nil {
			return g.sendFailed(ctx, m.ID, err)
		}
		// A caption (MSC2530): body is the caption, filename the name. A
		// labelled file carries the name as (or before) its caption.
		cb, ch := body, html
		if i > 0 {
			cb, ch, _ = render("", nil)
		}
		if cb != "" {
			c.Body = cb
			if ch != "" {
				c.Format, c.FormattedBody = event.FormatHTML, ch
			}
		}
		contents = append(contents, c)
	}
	if len(contents) == 0 {
		if strings.TrimSpace(body) == "" {
			return nil
		}
		c := &event.MessageEventContent{MsgType: event.MsgText, Body: body, Mentions: &event.Mentions{}}
		if html != "" {
			c.Format, c.FormattedBody = event.FormatHTML, html
		}
		for _, u := range mentions {
			c.Mentions.Add(id.UserID(u))
		}
		contents = append(contents, c)
	}
	var ids []string
	for i, c := range contents {
		if i == 0 {
			c.RelatesTo = reply
		}
		txn := "hcp." + m.ID
		if i > 0 {
			txn += ".f" + strconv.Itoa(i)
		}
		resp, err := a.cli.SendMessageEvent(ctx, id.RoomID(p.RoomID), event.EventMessage, c, mautrix.ReqSendEvent{TransactionID: txn})
		if err != nil {
			if len(ids) == 0 {
				return g.sendFailed(ctx, m.ID, err)
			}
			g.log.Warn("sending a further file failed", "msg", m.ID, "err", err)
			break
		}
		ids = append(ids, resp.EventID.String())
	}
	// Saved with the batch's feed position (PollHCP): a crash before that
	// replays this message with the same txn, which the homeserver answers
	// with the same event.
	g.st.Note(func(d *store.Data) {
		d.PutLink(&store.Link{EventID: ids[0], Extra: ids[1:], RoomID: p.RoomID, ConvID: p.ConvID,
			MsgID: m.ID, N: m.N, Sender: a.cli.UserID.String(), Label: label, FromHCP: true})
	})
	g.status(ctx, m.ID, "sent", "", ids[0])
	return nil
}

// sendFailed reports a permanent failure, or returns a transient one for retry.
func (g *Gateway) sendFailed(ctx context.Context, msgID string, err error) error {
	if transient(err) {
		return err
	}
	g.status(ctx, msgID, "failed", "Matrix refused it: "+err.Error())
	return nil
}

// fileContent copies an HCP file to the account's homeserver, encrypting it
// first when the room is encrypted.
func (g *Gateway) fileContent(ctx context.Context, p *store.Portal, a *account, f hcp.File) (*event.MessageEventContent, error) {
	data, err := g.hcp.Download(ctx, f.ID)
	if err != nil {
		return nil, err
	}
	mime := f.Mime
	if mime == "" {
		mime = "application/octet-stream"
	}
	name := f.Name
	if name == "" {
		name = "file"
	}
	c := &event.MessageEventContent{Body: name, FileName: name, Info: &event.FileInfo{MimeType: mime, Size: len(data), Width: f.W, Height: f.H}}
	switch {
	case strings.HasPrefix(mime, "image/"):
		c.MsgType = event.MsgImage
	case strings.HasPrefix(mime, "video/"):
		c.MsgType = event.MsgVideo
	case strings.HasPrefix(mime, "audio/"):
		c.MsgType = event.MsgAudio
	default:
		c.MsgType = event.MsgFile
	}
	upType := mime
	var ef *attachment.EncryptedFile
	if p.Encrypted {
		ef = attachment.NewEncryptedFile()
		ef.EncryptInPlace(data)
		upType = "application/octet-stream"
	}
	up, err := a.cli.UploadMedia(ctx, mautrix.ReqUploadMedia{ContentBytes: data, ContentType: upType, FileName: name})
	if err != nil {
		return nil, err
	}
	if ef != nil {
		c.File = &event.EncryptedFileInfo{EncryptedFile: *ef, URL: up.ContentURI.CUString()}
	} else {
		c.URL = up.ContentURI.CUString()
	}
	return c, nil
}

// prepareEncrypted makes sure, before anything is sent into an encrypted
// room, that the account's state store knows the room is encrypted (so the
// send is never plaintext) and knows its members (so the room key reaches
// every device). The /sync that would teach it both may not have run yet.
func (g *Gateway) prepareEncrypted(ctx context.Context, p *store.Portal, a *account) error {
	if !p.Encrypted || a.cli.Crypto == nil || a.cli.StateStore == nil {
		return nil
	}
	room := id.RoomID(p.RoomID)
	if enc, err := a.cli.StateStore.IsEncrypted(ctx, room); err != nil {
		return err
	} else if !enc {
		if err := a.cli.StateStore.SetEncryptionEvent(ctx, room, &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}); err != nil {
			return err
		}
	}
	if members, err := a.cli.StateStore.GetRoomJoinedOrInvitedMembers(ctx, room); err == nil && len(members) > 1 {
		return nil
	}
	_, err := a.cli.JoinedMembers(ctx, room) // also fills the state store
	return err
}

// ensureJoined makes sure the owner's account is in the room.
func (g *Gateway) ensureJoined(ctx context.Context, p *store.Portal, a *account) error {
	if a.cli.StateStore != nil {
		if m, err := a.cli.StateStore.GetMember(ctx, id.RoomID(p.RoomID), a.cli.UserID); err == nil && m != nil && m.Membership == event.MembershipJoin {
			return nil
		}
	}
	_, err := a.cli.JoinRoomByID(ctx, id.RoomID(p.RoomID))
	return err
}

func (g *Gateway) hcpEdited(ctx context.Context, p *store.Portal, ev hcp.Event) error {
	var m hcp.Message
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		return err
	}
	addr := hcp.Bare(m.From.Addr)
	var l *store.Link
	echo := false
	err := g.takeEcho("edit:"+m.ID, &echo, func(d *store.Data) { l = d.LinkByMsg(m.ID) })
	if err != nil || l == nil || echo || isGhost(addr) || addr == g.botUser || m.Deleted || m.Body == nil || len(m.Files) > 0 {
		return err // file captions aren't edited on Matrix (see README)
	}
	a := g.ownerAcct()
	if a == nil || (p.Encrypted && a.cli.Crypto == nil) || l.Sender != a.cli.UserID.String() {
		return nil
	}
	if err := g.prepareEncrypted(ctx, p, a); err != nil {
		return err
	}
	text, spans := m.Body.Text, m.Body.Spans
	if addr != g.owner { // relayed for another household member: keep the label
		label := l.Label
		if label == "" {
			if label, err = g.nameOf(ctx, p.ConvID, addr); err != nil {
				return err
			}
		}
		text, spans = labelled(label, text, spans)
	}
	body, html, mentions := format.ToMatrix(text, spans, g.mentionOut)
	nc := &event.MessageEventContent{MsgType: event.MsgText, Body: body, Mentions: &event.Mentions{}}
	if html != "" {
		nc.Format, nc.FormattedBody = event.FormatHTML, html
	}
	for _, u := range mentions {
		nc.Mentions.Add(id.UserID(u))
	}
	c := &event.MessageEventContent{MsgType: event.MsgText, Body: "* " + body, NewContent: nc,
		RelatesTo: (&event.RelatesTo{}).SetReplace(id.EventID(l.EventID)), Mentions: &event.Mentions{}}
	if html != "" {
		c.Format, c.FormattedBody = event.FormatHTML, "* "+html
	}
	resp, err := a.cli.SendMessageEvent(ctx, id.RoomID(p.RoomID), event.EventMessage, c,
		mautrix.ReqSendEvent{TransactionID: "hcp.e." + strconv.FormatInt(ev.Seq, 10)})
	if err != nil {
		return err
	}
	return g.st.Update(func(d *store.Data) error { d.AddEdit(l, resp.EventID.String()); return nil })
}

func (g *Gateway) hcpDeleted(ctx context.Context, p *store.Portal, ev hcp.Event) error {
	var m hcp.Message
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		return err
	}
	var l *store.Link
	echo := false
	err := g.takeEcho("del:"+m.ID, &echo, func(d *store.Data) { l = d.LinkByMsg(m.ID) })
	if err != nil || l == nil || echo {
		return err
	}
	// The owner's account redacts: its own events (the owner's messages and
	// those relayed labelled), and someone else's where it has the power to.
	a := g.ownerAcct()
	if a == nil {
		return nil
	}
	targets := append([]string{l.EventID}, l.Extra...)
	targets = append(targets, l.Edits...)
	for _, t := range targets {
		_, err := a.cli.RedactEvent(ctx, id.RoomID(p.RoomID), id.EventID(t),
			mautrix.ReqRedact{TxnID: "hcp.d." + shortHash(t), Reason: "Deleted in HCP"})
		if err != nil {
			if transient(err) {
				return err
			}
			g.log.Warn("redacting on Matrix failed", "event", t, "err", err)
		}
	}
	return nil
}

// hcpReaction relays the owner's reactions. Other household members'
// reactions are dropped: a Matrix reaction can't carry a label, and sending
// it as the owner's would put words in the owner's mouth (see README).
func (g *Gateway) hcpReaction(ctx context.Context, p *store.Portal, ev hcp.Event, added bool) error {
	var rd hcp.ReactionData
	if err := json.Unmarshal(ev.Data, &rd); err != nil {
		return err
	}
	addr := hcp.Bare(rd.Addr)
	if addr != g.owner {
		return nil
	}
	sign := "react-"
	if added {
		sign = "react+"
	}
	var l *store.Link
	var r *store.Reaction
	echo := false
	err := g.takeEcho(sign+rd.Message+"|"+rd.Key+"|"+addr, &echo, func(d *store.Data) {
		l = d.LinkByMsg(rd.Message)
		r = d.ReactionFor(rd.Message, rd.Key, addr)
	})
	if err != nil || echo || l == nil {
		return err
	}
	a := g.ownerAcct()
	if a == nil {
		return nil
	}
	if !added {
		if r == nil {
			return nil
		}
		if _, err := a.cli.RedactEvent(ctx, id.RoomID(p.RoomID), id.EventID(r.EventID),
			mautrix.ReqRedact{TxnID: "hcp.u." + strconv.FormatInt(ev.Seq, 10)}); err != nil {
			return err
		}
		return g.st.Update(func(d *store.Data) error { d.DeleteReaction(r.EventID); return nil })
	}
	if r != nil {
		return nil
	}
	content := &event.ReactionEventContent{RelatesTo: event.RelatesTo{Type: event.RelAnnotation, EventID: id.EventID(l.EventID), Key: rd.Key}}
	evType, payload := event.EventReaction, any(content)
	if p.Encrypted {
		// mautrix-go sends reactions in the clear even in encrypted rooms;
		// encrypt them here, and keep the emoji out of the cleartext
		// relation (the server only needs the event it relates to).
		if a.cli.Crypto == nil {
			return nil
		}
		if err := g.prepareEncrypted(ctx, p, a); err != nil {
			return err
		}
		enc, err := a.cli.Crypto.Encrypt(ctx, id.RoomID(p.RoomID), event.EventReaction, content)
		if err != nil {
			return err
		}
		if enc.RelatesTo != nil {
			enc.RelatesTo.Key = ""
		}
		evType, payload = event.EventEncrypted, enc
	}
	resp, err := a.cli.SendMessageEvent(ctx, id.RoomID(p.RoomID), evType, payload,
		mautrix.ReqSendEvent{TransactionID: "hcp.r." + strconv.FormatInt(ev.Seq, 10)})
	if err != nil {
		return err
	}
	return g.st.Update(func(d *store.Data) error {
		d.PutReaction(&store.Reaction{EventID: resp.EventID.String(), RoomID: p.RoomID, MsgID: rd.Message, Key: rd.Key, Addr: addr, Sender: a.cli.UserID.String()})
		return nil
	})
}

// hcpRead relays the owner's read marker as a Matrix read receipt.
func (g *Gateway) hcpRead(ctx context.Context, p *store.Portal, ev hcp.Event) error {
	var rd hcp.ReadData
	if err := json.Unmarshal(ev.Data, &rd); err != nil {
		return err
	}
	if hcp.Bare(rd.Addr) != g.owner {
		return nil
	}
	a := g.ownerAcct()
	if a == nil {
		return nil
	}
	var l *store.Link
	g.st.View(func(d *store.Data) { l = d.LatestLinkUpTo(p.ConvID, rd.N) })
	if l == nil {
		return nil
	}
	return a.cli.SendReceipt(ctx, id.RoomID(p.RoomID), id.EventID(l.EventID), event.ReceiptTypeRead, nil)
}

func (g *Gateway) hcpMember(ctx context.Context, p *store.Portal, ev hcp.Event, added bool) error {
	var md hcp.MemberData
	if err := json.Unmarshal(ev.Data, &md); err != nil {
		return err
	}
	addr := hcp.Bare(md.Addr)
	if addr == g.botUser || added == p.Members[addr] {
		return nil // already mirrored (or our own change coming back)
	}
	if err := g.st.Update(func(d *store.Data) error {
		if added {
			p.Members[addr] = true
		} else {
			delete(p.Members, addr)
		}
		return nil
	}); err != nil {
		return err
	}
	room := id.RoomID(p.RoomID)
	a := g.ownerAcct()
	switch {
	case a == nil:
		return nil
	case isGhost(addr):
		var uid string
		g.st.View(func(d *store.Data) { uid = ghostUserID(d, addr) })
		if uid == "" {
			return nil
		}
		var err error
		if added {
			_, err = a.cli.InviteUser(ctx, room, &mautrix.ReqInviteUser{UserID: id.UserID(uid)})
		} else {
			_, err = a.cli.KickUser(ctx, room, &mautrix.ReqKickUser{UserID: id.UserID(uid), Reason: "Removed in HCP"})
		}
		if err != nil {
			return err
		}
	case addr == g.owner:
		if added {
			if err := g.ensureJoined(ctx, p, a); err != nil {
				return err
			}
		} else if _, err := a.cli.LeaveRoom(ctx, room); err != nil {
			return err
		}
	default:
		// Another household member, added by the owner: nothing changes on
		// Matrix. Their messages go out through the owner's account,
		// labelled (§10.6).
		return nil
	}
	return g.refreshServers(ctx, p)
}

func (g *Gateway) hcpConvUpdated(ctx context.Context, p *store.Portal, ev hcp.Event) error {
	var c hcp.Conversation
	if err := json.Unmarshal(ev.Data, &c); err != nil {
		return err
	}
	if p.Direct || c.Title == p.Title {
		return nil
	}
	if err := g.st.Update(func(d *store.Data) error { p.Title = c.Title; return nil }); err != nil {
		return err
	}
	a := g.ownerAcct()
	if a == nil {
		return nil
	}
	_, err := a.cli.SendStateEvent(ctx, id.RoomID(p.RoomID), event.StateRoomName, "", &event.RoomNameEventContent{Name: c.Title})
	return err
}

// StartDirect opens a Matrix DM between the owner's account and a remote
// Matrix user, and its HCP portal, or returns the one that exists. This is
// what "matrix/<user>" in New chat (bridge.open, §10.5) and the start-dm
// command do.
func (g *Gateway) StartDirect(ctx context.Context, remote id.UserID) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	a := g.ownerAcct()
	if a == nil {
		return "", errNoAccount
	}
	return g.openDirect(ctx, a, remote, "", "")
}

// openDirect finds the owner's direct portal with remote or creates one: a
// new DM room (encrypted when this gateway can encrypt) that invites them.
// openID is the bridge.open request it answers, if any: the owner asked for
// this chat, so hcpd doesn't apply their rules for strangers (§10.5).
// Callers hold g.mu.
func (g *Gateway) openDirect(ctx context.Context, a *account, remote id.UserID, displayName, openID string) (string, error) {
	ghost, err := g.ensureGhost(ctx, nil, "", remote, displayName)
	if err != nil {
		return "", err
	}
	var existing string
	g.st.View(func(d *store.Data) {
		for _, p := range d.Portals {
			if p.Direct && p.Request == "" && p.Owner == g.owner && p.Members[ghost] {
				existing = p.ConvID
				return
			}
		}
	})
	if existing != "" {
		return existing, nil
	}
	req := &mautrix.ReqCreateRoom{Preset: "trusted_private_chat", IsDirect: true, Invite: []id.UserID{remote}}
	if g.cfg.Crypto != nil {
		req.InitialState = []*event.Event{{
			Type:    event.StateEncryption,
			Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}},
		}}
	}
	resp, err := a.cli.CreateRoom(ctx, req)
	if err != nil {
		return "", err
	}
	conv, err := g.hcp.CreatePortal(ctx, hcp.PortalRequest{Type: "direct", Members: []string{g.owner, ghost}, RemoteID: resp.RoomID.String(), Open: openID})
	if err != nil {
		return "", err
	}
	p := &store.Portal{RoomID: resp.RoomID.String(), ConvID: conv.ID, Owner: g.owner, Direct: true, Encrypted: g.cfg.Crypto != nil,
		Members: map[string]bool{g.owner: true, ghost: true}, Created: time.Now().UnixMilli()}
	if err := g.st.Update(func(d *store.Data) error { d.PutPortal(p); return nil }); err != nil {
		return "", err
	}
	return conv.ID, g.refreshServers(ctx, p)
}

// takeEcho reads what look needs and takes the expected echo key, if there
// is one. The store is written only when there is an echo to forget:
// most events have none, and every write rewrites the whole store.
func (g *Gateway) takeEcho(key string, echo *bool, look func(d *store.Data)) error {
	g.st.View(func(d *store.Data) {
		look(d)
		_, *echo = d.Echoes[key]
	})
	if !*echo {
		return nil
	}
	return g.st.Update(func(d *store.Data) error { d.TakeEcho(key); return nil })
}
