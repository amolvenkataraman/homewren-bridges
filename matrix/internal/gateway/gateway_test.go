// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"hcp-bridges/matrix/internal/fakes"
	"hcp-bridges/matrix/internal/hcp"
	"hcp-bridges/matrix/internal/secret"
	"hcp-bridges/matrix/internal/store"
)

// The cast: Alice and Bob are the household (HCP). Alice owns the bridge,
// and her Matrix account is on the household's server; Bob has none, and
// his messages in Alice's portals go out labelled through her account.
// Charlie and Dave are Matrix people on another server.
const (
	aliceMX   = "@alice:home.example"
	charlieMX = "@charlie:remote.example"
	daveMX    = "@dave:remote.example"
	charlieG  = "matrix/charlie:remote.example"
	daveG     = "matrix/dave:remote.example"
)

type env struct {
	t   *testing.T
	ctx context.Context
	hs  *fakes.Homeserver
	h   *fakes.HCPD
	gw  *Gateway
	st  *store.Store
}

func setup(t *testing.T, crypto CryptoProvider) *env {
	t.Helper()
	ctx := t.Context()
	hs := fakes.NewHomeserver(t, "home.example")
	h := fakes.NewHCPD(t, "alice")
	h.AddPerson("alice", "Alice")
	h.AddPerson("bob", "Bob")
	box, err := secret.Parse(secret.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	st := store.Memory()
	gw := New(Config{Crypto: crypto, Homeserver: hs.Server.URL}, hcp.New(h.API, h.Token), st, box)
	t.Cleanup(gw.Close)
	if err := gw.LoadRefused(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.Hello(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.Register(ctx, hs.Server.URL, hs.RegToken); err != nil {
		t.Fatal(err)
	}
	if err := gw.LoadAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: ctx, hs: hs, h: h, gw: gw, st: st}
	e.pump() // the gateway starts its feed position
	return e
}

// pump runs a few rounds of both directions until things settle.
func (e *env) pump() {
	e.t.Helper()
	for i := 0; i < 4; i++ {
		if err := e.gw.SyncOnce(e.ctx, 0); err != nil && !errors.Is(err, errNoAccount) {
			e.t.Fatalf("matrix sync: %v", err)
		}
		if err := e.gw.PollHCP(e.ctx, 0); err != nil {
			e.t.Fatalf("hcp poll: %v", err)
		}
	}
}

// portal has Charlie create a room and invite Alice, and returns the room
// and its HCP conversation.
func (e *env) portal(charlie *mautrix.Client, name string) (id.RoomID, string) {
	e.t.Helper()
	resp, err := charlie.CreateRoom(e.ctx, &mautrix.ReqCreateRoom{Name: name, Invite: []id.UserID{aliceMX}})
	if err != nil {
		e.t.Fatal(err)
	}
	e.pump()
	conv := e.h.ConvByRemote(resp.RoomID.String())
	if conv == "" {
		e.t.Fatal("no portal created for the invite")
	}
	return resp.RoomID, conv
}

func text(c *mautrix.Client, ctx context.Context, t *testing.T, room id.RoomID, body string) id.EventID {
	t.Helper()
	r, err := c.SendText(ctx, room, body)
	if err != nil {
		t.Fatal(err)
	}
	return r.EventID
}

func lastMsg(t *testing.T, msgs []hcp.Message) hcp.Message {
	t.Helper()
	if len(msgs) == 0 {
		t.Fatal("no messages")
	}
	return msgs[len(msgs)-1]
}

// matrixMsgs returns room messages (not edits) by sender.
func matrixMsgs(hs *fakes.Homeserver, room id.RoomID, sender string) []fakes.Event {
	var out []fakes.Event
	for _, ev := range hs.Timeline(room.String()) {
		if ev.Type == "m.room.message" && ev.Sender == sender {
			if rel, _ := ev.Content["m.relates_to"].(map[string]any); rel != nil && rel["rel_type"] == "m.replace" {
				continue
			}
			out = append(out, ev)
		}
	}
	return out
}

func eventsOfType(hs *fakes.Homeserver, room id.RoomID, typ, sender string) []fakes.Event {
	var out []fakes.Event
	for _, ev := range hs.Timeline(room.String()) {
		if ev.Type == typ && ev.Sender == sender {
			out = append(out, ev)
		}
	}
	return out
}

func TestTextBothWays(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	e.hs.SetDisplayName(charlieMX, "Charlie")
	room, conv := e.portal(charlie, "Book club")

	c, servers := e.h.Conversation(conv)
	if c.Type != "group" || c.Title != "Book club" {
		t.Fatalf("portal %+v", c)
	}
	if strings.Join(servers, ",") != "home.example,remote.example" {
		t.Fatalf("servers %v", servers)
	}
	if g := e.h.Ghost(charlieG); g == nil || g.RemoteID != charlieMX {
		t.Fatalf("ghost %+v", g)
	}

	// Matrix → HCP, with formatting.
	resp, err := charlie.SendMessageEvent(e.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgText, Body: "hello **all**", Format: event.FormatHTML, FormattedBody: "hello <strong>all</strong>",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.pump()
	m := lastMsg(t, e.h.Messages(conv))
	if m.From.Addr != charlieG || m.Body.Text != "hello all" || len(m.Body.Spans) != 1 || m.Body.Spans[0].T != "bold" {
		t.Fatalf("bridged message %+v body %+v", m, m.Body)
	}
	if m.Origin == nil || m.Origin.Net != "matrix" || m.Origin.RemoteID != resp.EventID.String() || m.Origin.RemoteFrom != charlieMX {
		t.Fatalf("origin %+v", m.Origin)
	}

	// HCP → Matrix, with a mention.
	sent := e.h.Say(t, conv, "alice", "hi Charlie!", hcp.Span{T: "mention", S: 3, E: 10, Addr: charlieG})
	e.pump()
	out := matrixMsgs(e.hs, room, aliceMX)
	if len(out) != 1 || out[0].Content["body"] != "hi Charlie!" {
		t.Fatalf("alice on Matrix: %+v", out)
	}
	if !strings.Contains(out[0].Content["formatted_body"].(string), "https://matrix.to/#/@charlie:remote.example") {
		t.Fatalf("mention pill missing: %v", out[0].Content)
	}
	if st := e.h.Statuses(); len(st) != 1 || st[0].Message != sent.ID || st[0].Status != "sent" {
		t.Fatalf("statuses %+v", st)
	}

	// No echoes either way.
	e.pump()
	if n := len(e.h.Messages(conv)); n != 2 {
		t.Fatalf("HCP has %d messages, want 2", n)
	}
	if n := len(matrixMsgs(e.hs, room, aliceMX)) + len(matrixMsgs(e.hs, room, charlieMX)); n != 2 {
		t.Fatalf("Matrix has %d messages, want 2", n)
	}
}

func TestEditsReactionsRedactionsBothWays(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Plans")

	// Matrix → HCP: an edit.
	orig := text(charlie, e.ctx, t, room, "lunch at 12?")
	_, err := charlie.SendMessageEvent(e.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgText, Body: "* lunch at 1?",
		NewContent: &event.MessageEventContent{MsgType: event.MsgText, Body: "lunch at 1?"},
		RelatesTo:  (&event.RelatesTo{}).SetReplace(orig),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.pump()
	msgs := e.h.Messages(conv)
	if len(msgs) != 1 || msgs[0].Body.Text != "lunch at 1?" || !msgs[0].Edited {
		t.Fatalf("after Matrix edit: %+v", msgs)
	}
	charlieMsg := msgs[0].ID

	// HCP → Matrix: Alice answers, then edits.
	mine := e.h.Say(t, conv, "alice", "1 works")
	e.pump()
	aliceEv := matrixMsgs(e.hs, room, aliceMX)[0].ID
	e.h.EditAs(t, mine.ID, "alice", "1 works, see you")
	e.pump()
	edits := []fakes.Event{}
	for _, ev := range eventsOfType(e.hs, room, "m.room.message", aliceMX) {
		if rel, _ := ev.Content["m.relates_to"].(map[string]any); rel != nil && rel["rel_type"] == "m.replace" {
			edits = append(edits, ev)
		}
	}
	if len(edits) != 1 || edits[0].Content["m.new_content"].(map[string]any)["body"] != "1 works, see you" ||
		edits[0].Content["m.relates_to"].(map[string]any)["event_id"] != aliceEv {
		t.Fatalf("edit on Matrix: %+v", edits)
	}

	// Matrix → HCP: Charlie reacts to Alice's message, then takes it back.
	rr, err := charlie.SendReaction(e.ctx, room, id.EventID(aliceEv), "👍")
	if err != nil {
		t.Fatal(err)
	}
	e.pump()
	if got := e.h.Messages(conv)[1].Reactions["👍"]; len(got) != 1 || got[0] != charlieG {
		t.Fatalf("reaction in HCP: %v", e.h.Messages(conv)[1].Reactions)
	}
	if _, err := charlie.RedactEvent(e.ctx, room, rr.EventID); err != nil {
		t.Fatal(err)
	}
	e.pump()
	if got := e.h.Messages(conv)[1].Reactions; len(got) != 0 {
		t.Fatalf("reaction not removed in HCP: %v", got)
	}

	// HCP → Matrix: Alice reacts to Charlie's message, then takes it back.
	e.h.ReactAs(t, charlieMsg, "alice", "❤", true)
	e.pump()
	reacts := eventsOfType(e.hs, room, "m.reaction", aliceMX)
	if len(reacts) != 1 {
		t.Fatalf("reactions on Matrix: %+v", reacts)
	}
	rel := reacts[0].Content["m.relates_to"].(map[string]any)
	if rel["key"] != "❤" || rel["event_id"] != orig.String() || rel["rel_type"] != "m.annotation" {
		t.Fatalf("reaction content %v", rel)
	}
	e.h.ReactAs(t, charlieMsg, "alice", "❤", false)
	e.pump()
	reds := eventsOfType(e.hs, room, "m.room.redaction", aliceMX)
	if len(reds) != 1 || reds[0].Redacts != reacts[0].ID {
		t.Fatalf("unreact on Matrix: %+v", reds)
	}

	// HCP → Matrix: Alice deletes her message; the original and its edit go.
	e.h.DeleteAs(t, mine.ID, "alice")
	e.pump()
	redacted := map[string]bool{}
	for _, r := range eventsOfType(e.hs, room, "m.room.redaction", aliceMX) {
		redacted[r.Redacts] = true
	}
	if !redacted[aliceEv] || !redacted[edits[0].ID] {
		t.Fatalf("delete should redact the message and its edit: %v", redacted)
	}

	// Matrix → HCP: Charlie deletes his message.
	if _, err := charlie.RedactEvent(e.ctx, room, orig); err != nil {
		t.Fatal(err)
	}
	e.pump()
	if m := e.h.Messages(conv)[0]; !m.Deleted || m.Body != nil {
		t.Fatalf("Charlie's message not deleted in HCP: %+v", m)
	}

	// Nothing echoed back.
	e.pump()
	if n := len(eventsOfType(e.hs, room, "m.reaction", aliceMX)); n != 1 {
		t.Fatalf("%d reactions from Alice on Matrix, want 1", n)
	}
	if n := len(eventsOfType(e.hs, room, "m.room.message", aliceMX)); n != 2 {
		t.Fatalf("%d messages from Alice on Matrix, want 2 (message and edit)", n)
	}
	if n := len(e.h.Messages(conv)); n != 2 {
		t.Fatalf("%d HCP messages, want 2", n)
	}
}

func TestRepliesAndReadMarkers(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Chat")

	mine := e.h.Say(t, conv, "alice", "question?")
	e.pump()
	aliceEv := id.EventID(matrixMsgs(e.hs, room, aliceMX)[0].ID)
	_, err := charlie.SendMessageEvent(e.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgText, Body: "> <@alice:home.example> question?\n\nanswer",
		RelatesTo: (&event.RelatesTo{}).SetReplyTo(aliceEv),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.pump()
	reply := lastMsg(t, e.h.Messages(conv))
	if reply.ReplyTo != mine.ID || reply.Body.Text != "answer" {
		t.Fatalf("reply %+v %+v", reply, reply.Body)
	}

	// Charlie reads; HCP moves his marker.
	if err := charlie.SendReceipt(e.ctx, room, aliceEv, event.ReceiptTypeRead, nil); err != nil {
		t.Fatal(err)
	}
	e.pump()
	if n := e.h.ReadMarker(conv, charlieG); n < mine.N {
		t.Fatalf("Charlie's read marker %d, want ≥ %d", n, mine.N)
	}

	// Alice replies in HCP and reads; Matrix gets the reply relation and a receipt.
	e.h.SayFull(t, conv, "alice", hcp.SendRequest{Type: "msg.text", Body: &hcp.Body{Text: "thanks"}, ReplyTo: reply.ID})
	e.h.ReadAs(conv, "alice", reply.N)
	e.pump()
	out := matrixMsgs(e.hs, room, aliceMX)
	rel := out[len(out)-1].Content["m.relates_to"].(map[string]any)["m.in_reply_to"].(map[string]any)
	if rel["event_id"] != reply.Origin.RemoteID {
		t.Fatalf("reply relation %v", rel)
	}
	if got := e.hs.Receipts(room.String())[aliceMX]; got != reply.Origin.RemoteID {
		t.Fatalf("Alice's receipt on %q, want %q", got, reply.Origin.RemoteID)
	}
}

func TestFilesBothWays(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Photos")

	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 100)...)
	uri := e.hs.UploadRaw(png, "image/png")
	_, err := charlie.SendMessageEvent(e.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgImage, Body: "sunset!", FileName: "sunset.png", URL: id.ContentURIString(uri),
		Info: &event.FileInfo{MimeType: "image/png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.pump()
	m := lastMsg(t, e.h.Messages(conv))
	if m.Type != "msg.file" || len(m.Files) != 1 || m.Files[0].Name != "sunset.png" || m.Body == nil || m.Body.Text != "sunset!" {
		t.Fatalf("file message %+v", m)
	}
	if !bytes.Equal(e.h.MediaBytes(m.Files[0].ID), png) {
		t.Fatal("file bytes differ in HCP")
	}

	doc := []byte("%PDF-1.4 minutes")
	e.h.SayFile(t, conv, "alice", doc, "application/pdf", "minutes.pdf", "")
	e.pump()
	out := matrixMsgs(e.hs, room, aliceMX)
	if len(out) != 1 || out[0].Content["msgtype"] != "m.file" || out[0].Content["filename"] != "minutes.pdf" {
		t.Fatalf("file on Matrix %+v", out)
	}
	if !bytes.Equal(e.hs.MediaBytes(out[0].Content["url"].(string)), doc) {
		t.Fatal("file bytes differ on Matrix")
	}
}

// Other household members in Alice's portals are relayed through her
// account, labelled with their names (§10.6): text, edits, deletes and
// files. Their reactions can't be labelled and are dropped.
func TestLabelledRelay(t *testing.T) {
	e := setup(t, nil)
	if !e.h.RelaysHousehold() {
		t.Fatal("the gateway must declare relays_household")
	}
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Mixed")
	text(charlie, e.ctx, t, room, "hello both")
	e.pump()
	fromCharlie := lastMsg(t, e.h.Messages(conv))

	if !e.h.AddMemberAs(conv, "alice", "bob") {
		t.Fatal("Bob couldn't be added to Alice's portal")
	}
	e.pump()
	msg := e.h.Say(t, conv, "bob", "hello from HCP", hcp.Span{T: "italic", S: 11, E: 14})
	e.pump()
	out := matrixMsgs(e.hs, room, aliceMX)
	last := out[len(out)-1]
	if last.Content["body"] != "Bob: hello from HCP" || last.Content["formatted_body"] != "<strong>Bob</strong>: hello from <em>HCP</em>" {
		t.Fatalf("Bob's message on Matrix: %v", last.Content)
	}
	for _, ev := range e.hs.Timeline(room.String()) {
		if ev.Type == "m.room.member" && ev.Content["membership"] == "invite" && ev.Sender == aliceMX {
			t.Fatalf("someone was invited for Bob: %+v", ev)
		}
	}
	st := e.h.Statuses()
	if s := st[len(st)-1]; s.Message != msg.ID || s.Status != "sent" {
		t.Fatalf("statuses %+v", st)
	}

	// An edit keeps the label; a delete redacts.
	e.h.EditAs(t, msg.ID, "bob", "hello again")
	e.pump()
	var edit *fakes.Event
	for _, ev := range eventsOfType(e.hs, room, "m.room.message", aliceMX) {
		if nc, _ := ev.Content["m.new_content"].(map[string]any); nc != nil {
			edit = &ev
		}
	}
	if edit == nil || edit.Content["m.new_content"].(map[string]any)["body"] != "Bob: hello again" ||
		edit.Content["m.new_content"].(map[string]any)["formatted_body"] != "<strong>Bob</strong>: hello again" {
		t.Fatalf("Bob's edit on Matrix: %+v", edit)
	}

	// A file carries the label as its caption.
	e.h.SayFile(t, conv, "bob", []byte("%PDF-1.4 notes"), "application/pdf", "notes.pdf", "")
	e.pump()
	out = matrixMsgs(e.hs, room, aliceMX)
	if f := out[len(out)-1]; f.Content["msgtype"] != "m.file" || f.Content["filename"] != "notes.pdf" || f.Content["body"] != "Bob" ||
		f.Content["formatted_body"] != "<strong>Bob</strong>" {
		t.Fatalf("Bob's file on Matrix: %v", f.Content)
	}

	// Bob's reaction can't be labelled: nothing reaches Matrix.
	e.h.ReactAs(t, fromCharlie.ID, "bob", "👍", true)
	e.pump()
	if n := len(eventsOfType(e.hs, room, "m.reaction", aliceMX)); n != 0 {
		t.Fatalf("%d reactions on Matrix for Bob", n)
	}

	e.h.DeleteAs(t, msg.ID, "bob")
	e.pump()
	redacted := map[string]bool{}
	for _, r := range eventsOfType(e.hs, room, "m.room.redaction", aliceMX) {
		redacted[r.Redacts] = true
	}
	if !redacted[last.ID] || !redacted[edit.ID] {
		t.Fatalf("Bob's delete should redact his message and its edit: %v", redacted)
	}
}

// Without a Matrix login, the owner's messages fail with a status that
// says how to log in.
func TestNotLoggedIn(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	_, conv := e.portal(charlie, "Later")
	e.gw.mu.Lock()
	e.gw.acct = nil
	e.gw.mu.Unlock()
	m := e.h.Say(t, conv, "alice", "anyone?")
	e.pump()
	st := e.h.Statuses()
	if s := st[len(st)-1]; s.Message != m.ID || s.Status != "failed" || !strings.Contains(s.Reason, "isn't logged in") {
		t.Fatalf("statuses %+v", st)
	}
}

// An invitation an older gateway queued while waiting for consent is
// answered on start: consent is implicit for the owner now.
func TestLeftoverInvitesResume(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	resp, err := charlie.CreateRoom(e.ctx, &mautrix.ReqCreateRoom{Invite: []id.UserID{aliceMX}, IsDirect: true, Preset: "trusted_private_chat"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Update(func(d *store.Data) error {
		d.Pending[resp.RoomID.String()] = []*store.Invite{{Addr: "alice", Inviter: charlieMX, Direct: true, TS: time.Now().UnixMilli()}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.gw.ResumePending(e.ctx); err != nil {
		t.Fatal(err)
	}
	conv := e.h.ConvByRemote(resp.RoomID.String())
	if conv == "" || e.hs.Membership(resp.RoomID.String(), aliceMX) != "join" {
		t.Fatal("no portal for the leftover invitation")
	}
	if c, _ := e.h.Conversation(conv); c.Type != "direct" {
		t.Fatalf("a DM should be a direct portal, got %q", c.Type)
	}
	e.pump()
	var left int
	e.st.View(func(d *store.Data) { left = len(d.Pending) })
	if left != 0 || e.h.ConvByRemote(resp.RoomID.String()) != conv {
		t.Fatal("the invitation was handled twice or left queued")
	}
}

func TestStartDirectAndMembership(t *testing.T) {
	e := setup(t, nil)
	conv, err := e.gw.StartDirect(e.ctx, charlieMX)
	if err != nil {
		t.Fatal(err)
	}
	var room string
	e.st.View(func(d *store.Data) { room = d.PortalByConv(conv).RoomID })
	if e.hs.Membership(room, charlieMX) != "invite" {
		t.Fatal("Charlie wasn't invited")
	}
	charlie := e.hs.Client(t, charlieMX)
	if _, err := charlie.JoinRoomByID(e.ctx, id.RoomID(room)); err != nil {
		t.Fatal(err)
	}
	text(charlie, e.ctx, t, id.RoomID(room), "hi Alice")
	e.pump()
	if m := lastMsg(t, e.h.Messages(conv)); m.From.Addr != charlieG || m.Body.Text != "hi Alice" {
		t.Fatalf("got %+v", m)
	}
	if c, _ := e.h.Conversation(conv); len(c.Members) != 2 {
		t.Fatalf("members %+v", c.Members)
	}
}

func TestGroupMembershipAndTitle(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Club")

	// Dave joins on Matrix → he appears in HCP; he leaves → he's removed.
	if _, err := charlie.InviteUser(e.ctx, room, &mautrix.ReqInviteUser{UserID: daveMX}); err != nil {
		t.Fatal(err)
	}
	dave := e.hs.Client(t, daveMX)
	if _, err := dave.JoinRoomByID(e.ctx, room); err != nil {
		t.Fatal(err)
	}
	e.pump()
	has := func(addr string) bool {
		c, _ := e.h.Conversation(conv)
		for _, m := range c.Members {
			if m.Addr == addr {
				return true
			}
		}
		return false
	}
	if !has(daveG) {
		t.Fatal("Dave not added in HCP")
	}
	if _, err := dave.LeaveRoom(e.ctx, room); err != nil {
		t.Fatal(err)
	}
	e.pump()
	if has(daveG) {
		t.Fatal("Dave not removed in HCP")
	}

	// Titles both ways, without loops.
	if _, err := charlie.SendStateEvent(e.ctx, room, event.StateRoomName, "", &event.RoomNameEventContent{Name: "Club 2"}); err != nil {
		t.Fatal(err)
	}
	e.pump()
	if c, _ := e.h.Conversation(conv); c.Title != "Club 2" {
		t.Fatalf("title %q", c.Title)
	}
	e.h.RenameAs(conv, "alice", "Club 3")
	e.pump()
	names := eventsOfType(e.hs, room, "m.room.name", aliceMX)
	if len(names) != 1 || names[0].Content["name"] != "Club 3" {
		t.Fatalf("room names from Alice: %+v", names)
	}
}

func TestReplaysDontDuplicate(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Replay")
	text(charlie, e.ctx, t, room, "one")
	m := e.h.Say(t, conv, "alice", "two")
	e.pump()
	e.h.ReactAs(t, m.ID, "alice", "👍", true)
	e.h.EditAs(t, m.ID, "alice", "two!")
	e.pump()
	before := len(e.hs.Timeline(room.String()))

	// Forget both feed positions, as after losing the store's last writes.
	if err := e.st.Update(func(d *store.Data) error {
		d.Accounts["alice"].NextBatch = ""
		d.Cursor = 0
		d.Handled = map[string]int64{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.pump()
	if n := len(e.h.Messages(conv)); n != 2 {
		t.Fatalf("%d HCP messages after replay, want 2", n)
	}
	if after := len(e.hs.Timeline(room.String())); after != before {
		t.Fatalf("Matrix timeline grew from %d to %d on replay", before, after)
	}
}

func TestEncryptedRoomWithoutCrypto(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	resp, err := charlie.CreateRoom(e.ctx, &mautrix.ReqCreateRoom{Invite: []id.UserID{aliceMX}, InitialState: []*event.Event{{
		Type: event.StateEncryption, Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	e.pump()
	conv := e.h.ConvByRemote(resp.RoomID.String())
	if _, err := charlie.SendMessageEvent(e.ctx, resp.RoomID, event.EventEncrypted, map[string]any{"algorithm": "m.megolm.v1.aes-sha2", "ciphertext": "xyz"}); err != nil {
		t.Fatal(err)
	}
	m := e.h.Say(t, conv, "alice", "can you read this?")
	e.pump()
	if got := lastMsg(t, e.h.Messages(conv)); got.From.Addr != charlieG || !strings.Contains(got.Body.Text, "can't decrypt") {
		t.Fatalf("placeholder %+v", got)
	}
	if st := e.h.Statuses(); len(st) != 1 || st[0].Message != m.ID || st[0].Status != "failed" {
		t.Fatalf("statuses %+v", st)
	}
	if n := len(matrixMsgs(e.hs, resp.RoomID, aliceMX)); n != 0 {
		t.Fatal("plaintext sent into an encrypted room")
	}
}

func TestAccountRules(t *testing.T) {
	e := setup(t, nil)
	// Refused hosts that aren't one company with end-to-end encryption stay
	// refused: a platform that can read its chats, big tech, and an entry
	// whose category the list doesn't describe (fail closed).
	for _, uid := range []string{"@bob:discord.com", "@bob:chat.discord.com", "@bob:google.com", "@bob:odd.example"} {
		e.hs.AddUser(uid, "pw")
		if _, err := e.gw.Login(e.ctx, e.hs.Server.URL, uid, "pw"); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("an account on %s must be refused, got %v", uid, err)
		}
	}
	for _, hs := range []string{"https://discord.com", "https://matrix.odd.example"} {
		if _, err := e.gw.Login(e.ctx, hs, "@alice:home.example", "pw"); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("a homeserver at %s must be refused, got %v", hs, err)
		}
	}
	// Without hcpd's list, nothing is allowed.
	list := e.gw.blocked
	e.gw.blocked = nil
	if e.gw.hostRefused("home.example") == nil {
		t.Fatal("no list must refuse (fail closed)")
	}
	e.gw.blocked = list
	// matrix.org is one organisation with end-to-end encryption, like
	// Signal (owner, 2026-12-15): an account there is allowed, amber.
	e.hs.AddUser("@alice:matrix.org", "pw")
	if a, err := e.gw.Login(e.ctx, e.hs.Server.URL, "@alice:matrix.org", "pw"); err != nil || a.UserID != "@alice:matrix.org" || a.Addr != "alice" {
		t.Fatalf("an account on matrix.org must be allowed: %+v %v", a, err)
	}
	if e.gw.hostRefused("matrix-client.matrix.org") != nil {
		t.Fatal("matrix.org's client API host must be allowed")
	}
	// HCPM_ALLOWED_HOMESERVERS still narrows it.
	e.gw.cfg.AllowedHomeservers = []string{"tuwunel.home.example"}
	if err := e.gw.checkHomeserver("https://matrix-client.matrix.org", "@carol:matrix.org"); err == nil {
		t.Fatal("matrix.org outside the allow list was accepted")
	}
	e.gw.cfg.AllowedHomeservers = nil
	if _, err := e.gw.Register(e.ctx, e.hs.Server.URL, "wrong-token"); err == nil {
		t.Fatal("registration with a wrong token succeeded")
	}
	e.gw.cfg.AllowedHomeservers = []string{"tuwunel.home.example"}
	if _, err := e.gw.Register(e.ctx, e.hs.Server.URL, e.hs.RegToken); err == nil {
		t.Fatal("a homeserver outside the allow list was accepted")
	}
	// Linking an existing account by password: the token is stored sealed,
	// under the owner's address.
	e.gw.cfg.AllowedHomeservers = nil
	e.hs.AddUser("@alice2:home.example", "hunter2")
	a, err := e.gw.Login(e.ctx, e.hs.Server.URL, "@alice2:home.example", "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	if a.Addr != "alice" || !strings.HasPrefix(a.Token, "v1:") || strings.Contains(a.Token, "tok") {
		t.Fatalf("token stored in the clear, or not for the owner: %+v", a)
	}
}

// TestRunLoop drives the real long-polling loops instead of single steps.
func TestRunLoop(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Live")
	e.gw.cfg.SyncTimeout = time.Second

	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() { done <- e.gw.Run(ctx) }()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if ok() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	text(charlie, e.ctx, t, room, "are you there?")
	waitFor("Charlie's message in HCP", func() bool { return len(e.h.Messages(conv)) == 1 })
	e.h.Say(t, conv, "alice", "yes")
	waitFor("Alice's message on Matrix", func() bool { return len(matrixMsgs(e.hs, room, aliceMX)) == 1 })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run didn't stop")
	}
}

// Hello learns the bridge's owner and device and declares its features and
// relays_household (§10.1, §10.2); a rate-limited answer is retried after
// retry_after.
func TestHelloAndRateLimit(t *testing.T) {
	e := setup(t, nil)
	var dev string
	e.st.View(func(d *store.Data) { dev = d.BridgeDevice })
	if dev != e.h.BridgeDevice {
		t.Fatalf("device %q, want %q", dev, e.h.BridgeDevice)
	}
	if e.gw.Owner() != "alice" || e.gw.botUser != "*matrix/alice" {
		t.Fatalf("owner %q, user %q", e.gw.Owner(), e.gw.botUser)
	}
	if got := strings.Join(e.h.Features(), ","); got != strings.Join(Features, ",") || !e.h.RelaysHousehold() {
		t.Fatalf("features %s, relays_household %v", got, e.h.RelaysHousehold())
	}
	e.h.Throttle(1)
	start := time.Now()
	if _, err := e.gw.Hello(e.ctx); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 900*time.Millisecond {
		t.Fatal("didn't wait retry_after")
	}
}

// An invitation from a stranger becomes a request when the person's rules
// say so (spec §6.10, §10.4 invited_by): the account joins only after they
// accept, and a declined request rejects the invitation.
func TestInviteAsRequest(t *testing.T) {
	e := setup(t, nil)
	e.h.SetStrangers("alice", "requests")
	charlie := e.hs.Client(t, charlieMX)
	e.hs.SetDisplayName(charlieMX, "Charlie")
	resp, err := charlie.CreateRoom(e.ctx, &mautrix.ReqCreateRoom{Name: "Club", Invite: []id.UserID{aliceMX}})
	if err != nil {
		t.Fatal(err)
	}
	room := resp.RoomID
	e.pump()
	conv := e.h.ConvByRemote(room.String())
	if conv == "" || e.h.Held(conv, "alice") != "request" {
		t.Fatalf("want a held request, got conv %q hold %q", conv, e.h.Held(conv, "alice"))
	}
	if c, _ := e.h.Conversation(conv); c.Title != "Club" {
		t.Fatalf("the request should show the room's name, got %q", c.Title)
	}
	if e.hs.Membership(room.String(), aliceMX) != "invite" {
		t.Fatal("joined before Alice accepted")
	}
	text(charlie, e.ctx, t, room, "welcome!")
	e.h.Answer(t, conv, "alice", true)
	e.pump()
	if e.hs.Membership(room.String(), aliceMX) != "join" {
		t.Fatal("didn't join after Alice accepted")
	}
	text(charlie, e.ctx, t, room, "glad you're here")
	e.pump()
	if m := lastMsg(t, e.h.Messages(conv)); m.Body.Text != "glad you're here" || m.From.Addr != charlieG {
		t.Fatalf("after accepting: %+v", m)
	}

	// Declined: the sender learns nothing; the invitation stays unanswered.
	resp2, err := charlie.CreateRoom(e.ctx, &mautrix.ReqCreateRoom{Name: "Spam", Invite: []id.UserID{aliceMX}})
	if err != nil {
		t.Fatal(err)
	}
	e.pump()
	conv2 := e.h.ConvByRemote(resp2.RoomID.String())
	e.h.Answer(t, conv2, "alice", false)
	e.pump()
	if m := e.hs.Membership(resp2.RoomID.String(), aliceMX); m != "invite" {
		t.Fatalf("declined invitation: membership %q", m)
	}
	var p *store.Portal
	e.st.View(func(d *store.Data) { p = d.Portals[resp2.RoomID.String()] })
	if p == nil || p.Request != "declined" {
		t.Fatalf("declined portal %+v", p)
	}

	// Refused by her rules: no portal, the invitation stays unanswered.
	e.h.SetStrangers("alice", "refuse")
	resp3, err := charlie.CreateRoom(e.ctx, &mautrix.ReqCreateRoom{Invite: []id.UserID{aliceMX}})
	if err != nil {
		t.Fatal(err)
	}
	e.pump()
	if e.h.ConvByRemote(resp3.RoomID.String()) != "" || e.hs.Membership(resp3.RoomID.String(), aliceMX) != "invite" {
		t.Fatal("a refused invitation should leave no portal and no answer")
	}
}

// A room moderator's redaction of a remote person's message deletes it in
// HCP (the bridge deletes as itself, §10.4); a household member's message
// redacted by someone else stays. Sent messages report their Matrix event ID.
func TestModerationAndRemoteIDs(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Mods")
	dave := e.hs.Client(t, daveMX)
	if _, err := charlie.InviteUser(e.ctx, room, &mautrix.ReqInviteUser{UserID: daveMX}); err != nil {
		t.Fatal(err)
	}
	if _, err := dave.JoinRoomByID(e.ctx, room); err != nil {
		t.Fatal(err)
	}
	spam := text(dave, e.ctx, t, room, "buy now")
	mine := e.h.Say(t, conv, "alice", "hello")
	e.pump()
	aliceEv := matrixMsgs(e.hs, room, aliceMX)[0].ID
	m, err := e.gw.hcp.MessageByRemoteID(e.ctx, conv, aliceEv)
	if err != nil || m.ID != mine.ID {
		t.Fatalf("remote_id of a sent message: %v %+v", err, m)
	}
	if _, err := charlie.RedactEvent(e.ctx, room, spam); err != nil {
		t.Fatal(err)
	}
	if _, err := charlie.RedactEvent(e.ctx, room, id.EventID(aliceEv)); err != nil {
		t.Fatal(err)
	}
	e.pump()
	for _, m := range e.h.Messages(conv) {
		switch m.From.Addr {
		case daveG:
			if !m.Deleted {
				t.Fatal("Dave's message should be deleted by the moderator's redaction")
			}
		case "alice":
			if m.Deleted {
				t.Fatal("Alice's message stays in HCP")
			}
		}
	}
}

// TestPortalReportsEncryption: the gateway tells hcpd whether a portal's room
// is end-to-end encrypted, with its servers, the owner's own homeserver
// included (§10.4). hcpd turns a one-company server such as matrix.org red
// in a room that isn't (§10.7).
func TestPortalReportsEncryption(t *testing.T) {
	e := setup(t, nil)
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Plain")
	c, servers := e.h.Conversation(conv)
	if enc := c.Bridges[0].Encrypted; enc == nil || *enc {
		t.Fatalf("an unencrypted room must be reported as such: %+v", c.Bridges)
	}
	if strings.Join(servers, ",") != "home.example,remote.example" {
		t.Fatalf("servers %v", servers)
	}
	if _, err := charlie.SendStateEvent(e.ctx, room, event.StateEncryption, "", &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}); err != nil {
		t.Fatal(err)
	}
	e.pump()
	if c, _ := e.h.Conversation(conv); c.Bridges[0].Encrypted == nil || !*c.Bridges[0].Encrypted {
		t.Fatalf("turning encryption on must be reported: %+v", c.Bridges)
	}
}

// "matrix/<user>" in New chat (§10.5): a DM with a real user opens (once),
// and every other answer is the right error code.
func TestOpenChat(t *testing.T) {
	e := setup(t, nil)
	e.hs.Client(t, charlieMX) // Charlie exists
	e.hs.SetDisplayName(charlieMX, "Charlie C")

	o := e.h.OpenChat("charlie:remote.example", 20*time.Second)
	e.pump()
	ans := e.h.OpenAnswer(o.ID)
	if !ans.Answered || ans.Code != "" || ans.Conv == "" {
		t.Fatalf("open answer %+v", ans)
	}
	c, _ := e.h.Conversation(ans.Conv)
	if c.Type != "direct" || len(c.Members) != 2 {
		t.Fatalf("portal %+v", c)
	}
	if g := e.h.Ghost(charlieG); g == nil || g.RemoteID != charlieMX || g.DisplayName != "Charlie C" {
		t.Fatalf("bridged user %+v", g)
	}
	var room string
	e.st.View(func(d *store.Data) { room = d.PortalByConv(ans.Conv).RoomID })
	if e.hs.Membership(room, charlieMX) != "invite" {
		t.Fatal("Charlie wasn't invited to the DM")
	}

	// Again, with the "@" form: the same portal, no second room.
	o2 := e.h.OpenChat("@charlie:remote.example", 20*time.Second)
	e.pump()
	if a2 := e.h.OpenAnswer(o2.ID); a2.Conv != ans.Conv {
		t.Fatalf("second open %+v, want conv %s", a2, ans.Conv)
	}

	for target, code := range map[string]string{
		"nobody:remote.example": "bridge.not_found",
		"just-text":             "bad_request",
		"#club:remote.example":  "bridge.not_allowed",
		"alice:home.example":    "bad_request", // her own account
	} {
		o := e.h.OpenChat(target, 20*time.Second)
		e.pump()
		if a := e.h.OpenAnswer(o.ID); a.Code != code || a.Message == "" || a.Conv != "" {
			t.Errorf("open %q: %+v, want %s", target, a, code)
		}
	}

	// Alice holds strangers as requests, but she asked for this chat
	// herself: the portal names her request ("open"), so her rules don't
	// stop it (§10.5). Started any other way, they do.
	e.h.SetStrangers("alice", "requests")
	e.hs.Client(t, daveMX)
	od := e.h.OpenChat("dave:remote.example", 20*time.Second)
	e.pump()
	if a := e.h.OpenAnswer(od.ID); a.Code != "" || a.Conv == "" {
		t.Fatalf("open under strangers: requests: %+v", a)
	}
	e.hs.Client(t, "@erin:remote.example")
	if _, err := e.gw.StartDirect(e.ctx, "@erin:remote.example"); !hcp.IsCode(err, "reach.denied") {
		t.Fatalf("a DM not asked for through New chat: %v, want reach.denied", err)
	}
	e.h.SetStrangers("alice", "allow")

	// The homeserver is down: unreachable.
	e.hs.SetDown(true)
	o3 := e.h.OpenChat("dave:remote.example", 20*time.Second)
	if err := e.gw.PollHCP(e.ctx, 0); err != nil {
		t.Fatal(err)
	}
	e.hs.SetDown(false)
	if a := e.h.OpenAnswer(o3.ID); a.Code != "bridge.unreachable" {
		t.Fatalf("open with the homeserver down: %+v", a)
	}

	// An expired request is skipped.
	o4 := e.h.OpenChat("dave:remote.example", -time.Second)
	e.pump()
	if a := e.h.OpenAnswer(o4.ID); a.Answered {
		t.Fatalf("an expired request was answered: %+v", a)
	}
}

// The owner's commands in their chat with *matrix/alice: help, status,
// logout and login, each acted on once.
func TestOwnerCommands(t *testing.T) {
	e := setup(t, nil)
	chat := e.h.BotChat()
	e.pump()
	ask := func(text string) string {
		t.Helper()
		e.h.Say(t, chat, "alice", text)
		e.pump()
		m := lastMsg(t, e.h.Messages(chat))
		if m.From.Addr != "*matrix/alice" {
			t.Fatalf("no answer to %q: last message %+v", text, m)
		}
		return m.Body.Text
	}
	if r := ask("help"); !strings.Contains(r, "login") || !strings.Contains(r, "matrix/bob:matrix.org") {
		t.Fatalf("help: %q", r)
	}
	if r := ask("status"); !strings.Contains(r, "Logged in as "+aliceMX) {
		t.Fatalf("status: %q", r)
	}
	if r := ask("login @alice:home.example pw"); !strings.Contains(r, "Already logged in") {
		t.Fatalf("login while logged in: %q", r)
	}
	if r := ask("logout"); !strings.Contains(r, "Logged out") {
		t.Fatalf("logout: %q", r)
	}
	var stored bool
	e.st.View(func(d *store.Data) { stored = d.Accounts["alice"] != nil })
	if stored || e.gw.ownerAcct() != nil {
		t.Fatal("the account is still there after logout")
	}
	if r := ask("status"); !strings.Contains(r, "Not logged in") {
		t.Fatalf("status after logout: %q", r)
	}
	e.hs.AddUser(aliceMX, "correct horse")
	if r := ask("login alice:home.example wrong"); !strings.Contains(r, "Login failed") {
		t.Fatalf("login with a wrong password: %q", r)
	}
	if r := ask("login @alice:home.example correct horse"); !strings.Contains(r, "Logged in as "+aliceMX) {
		t.Fatalf("login: %q", r)
	}
	if e.gw.ownerAcct() == nil {
		t.Fatal("no account after login")
	}
	if r := ask("dance"); !strings.Contains(r, "help") {
		t.Fatalf("unknown command: %q", r)
	}

	// Replaying the feed doesn't run a command twice (no second login).
	before := len(e.h.Messages(chat))
	if err := e.st.Update(func(d *store.Data) error { d.Cursor = 0; return nil }); err != nil {
		t.Fatal(err)
	}
	e.pump()
	if after := len(e.h.Messages(chat)); after != before {
		t.Fatalf("replaying the feed answered again: %d → %d messages", before, after)
	}

	// After logging in again, portals work.
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "After login")
	e.h.Say(t, conv, "alice", "back")
	e.pump()
	if out := matrixMsgs(e.hs, room, aliceMX); len(out) != 1 || out[0].Content["body"] != "back" {
		t.Fatalf("Alice on Matrix after logging in again: %+v", out)
	}
}

// A Matrix user hcpd already knows under another address (a "~2" one kept
// when the address-range model was left, §10.9) is used under that address.
func TestGhostAddressFromHCPD(t *testing.T) {
	e := setup(t, nil)
	e.h.PutGhost("matrix/charlie:remote.example~2", charlieMX, "Charlie")
	charlie := e.hs.Client(t, charlieMX)
	room, conv := e.portal(charlie, "Clash")
	text(charlie, e.ctx, t, room, "hi")
	e.pump()
	if m := lastMsg(t, e.h.Messages(conv)); m.From.Addr != "matrix/charlie:remote.example~2" {
		t.Fatalf("from %q", m.From.Addr)
	}
}
