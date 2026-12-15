// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build goolm

package gateway

import (
	"bytes"
	"context"
	"net/url"
	"slices"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"hcp-bridges/matrix/internal/hcp"
)

// remoteCrypto turns a test client into an encrypting Matrix client and
// returns a function that runs one /sync for it, plus the cleartext bodies
// it has decrypted so far.
func remoteCrypto(t *testing.T, ctx context.Context, cli *mautrix.Client) (func(), *[]string) {
	t.Helper()
	cli.StateStore = mautrix.NewMemoryStateStore()
	syncer := cli.Syncer.(*mautrix.DefaultSyncer)
	syncer.OnEvent(cli.StateStoreSyncHandler)
	helper, err := cryptohelper.NewCryptoHelper(cli, []byte("remote pickle key"), crypto.NewMemoryStore(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Init(ctx); err != nil {
		t.Fatal(err)
	}
	cli.Crypto = helper
	var got []string
	syncer.OnEventType(event.EventMessage, func(ctx context.Context, evt *event.Event) {
		if evt.Mautrix.EventSource&event.SourceDecrypted != 0 && evt.Sender != cli.UserID {
			got = append(got, evt.Content.AsMessage().Body)
		}
	})
	since := ""
	return func() {
		t.Helper()
		resp, err := cli.SyncRequest(ctx, 0, since, "", false, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := syncer.ProcessResponse(ctx, resp, since); err != nil {
			t.Fatal(err)
		}
		since = resp.NextBatch
	}, &got
}

// Charlie uses an ordinary encrypting Matrix client. Alice's device is the
// gateway (goolm). Only ciphertext reaches the homeserver; hcpd gets and
// gives plaintext.
func TestEncryptedBothWays(t *testing.T) {
	e := setup(t, &Goolm{})
	charlie := e.hs.Client(t, charlieMX)
	charlieSync, decrypted := remoteCrypto(t, e.ctx, charlie)

	resp, err := charlie.CreateRoom(e.ctx, &mautrix.ReqCreateRoom{Name: "Secret", Invite: []id.UserID{aliceMX}, InitialState: []*event.Event{{
		Type: event.StateEncryption, Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	room := resp.RoomID
	e.pump()
	conv := e.h.ConvByRemote(room.String())
	if conv == "" {
		t.Fatal("no portal")
	}
	charlieSync() // Charlie sees Alice join

	if _, err := charlie.SendText(e.ctx, room, "secret hello"); err != nil {
		t.Fatal(err)
	}
	e.pump()
	m := lastMsg(t, e.h.Messages(conv))
	if m.From.Addr != charlieG || m.Body == nil || m.Body.Text != "secret hello" {
		t.Fatalf("decrypted into HCP: %+v", m)
	}

	e.h.Say(t, conv, "alice", "secret reply")
	e.pump()
	if n := len(matrixMsgs(e.hs, room, aliceMX)); n != 0 {
		t.Fatal("Alice's message reached the homeserver in plaintext")
	}
	if n := len(eventsOfType(e.hs, room, "m.room.encrypted", aliceMX)); n != 1 {
		t.Fatalf("%d encrypted events from Alice, want 1", n)
	}
	charlieSync()
	if len(*decrypted) != 1 || (*decrypted)[0] != "secret reply" {
		t.Fatalf("Charlie decrypted %v", *decrypted)
	}

	// Bob, labelled through Alice's account, encrypted too (§10.6).
	if !e.h.AddMemberAs(conv, "alice", "bob") {
		t.Fatal("Bob couldn't be added")
	}
	e.h.Say(t, conv, "bob", "secret from Bob")
	e.pump()
	charlieSync()
	if len(*decrypted) != 2 || (*decrypted)[1] != "Bob: secret from Bob" {
		t.Fatalf("Charlie decrypted %v", *decrypted)
	}
	for _, ev := range e.hs.Timeline(room.String()) {
		if ev.Type == "m.room.message" {
			t.Fatalf("plaintext on the homeserver: %+v", ev)
		}
	}
}

// The encrypted path end to end against the real hcpd: Charlie runs an
// ordinary encrypting client, Alice's device is the gateway. The homeserver
// only ever holds ciphertext; hcpd only ever holds plaintext.
func TestGatewayEndToEndEncrypted(t *testing.T) {
	r := newRig(t, &Goolm{})
	charlie := r.hs.Client(t, charlieMX)
	r.hs.SetDisplayName(charlieMX, "Charlie")
	charlie.StateStore = mautrix.NewMemoryStateStore()
	syncer := charlie.Syncer.(*mautrix.DefaultSyncer)
	syncer.OnEvent(charlie.StateStoreSyncHandler)
	helper, err := cryptohelper.NewCryptoHelper(charlie, []byte("remote pickle key"), crypto.NewMemoryStore(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Init(r.ctx); err != nil {
		t.Fatal(err)
	}
	charlie.Crypto = helper
	var got []*event.Event // what Charlie decrypted from Alice
	syncer.OnEvent(func(ctx context.Context, evt *event.Event) {
		if evt.Mautrix.EventSource&event.SourceDecrypted != 0 && evt.Sender == aliceMX {
			got = append(got, evt)
		}
	})
	since := ""
	charlieSync := func() {
		t.Helper()
		resp, err := charlie.SyncRequest(r.ctx, 0, since, "", false, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := syncer.ProcessResponse(r.ctx, resp, since); err != nil {
			t.Fatal(err)
		}
		since = resp.NextBatch
	}

	resp, err := charlie.CreateRoom(r.ctx, &mautrix.ReqCreateRoom{Name: "Secret", Invite: []id.UserID{aliceMX}, InitialState: []*event.Event{{
		Type: event.StateEncryption, Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	room := resp.RoomID
	r.pump()
	conv := r.portalOf(room)
	if conv == "" {
		t.Fatal("no portal")
	}
	checkLock(t, r.alice.conv(conv), "home.example", "remote.example")
	charlieSync()

	// Charlie → HCP: text, an edit, a reaction and a file, all encrypted.
	ev, err := charlie.SendText(r.ctx, room, "secret hello")
	if err != nil {
		t.Fatal(err)
	}
	r.pump()
	hello := msgByText(t, r.alice.history(conv), "secret hello")
	if hello.From.Addr != charlieG {
		t.Fatalf("decrypted into HCP: %+v", hello)
	}
	if _, err := charlie.SendMessageEvent(r.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgText, Body: "* secret hello again",
		NewContent: &event.MessageEventContent{MsgType: event.MsgText, Body: "secret hello again"},
		RelatesTo:  (&event.RelatesTo{}).SetReplace(ev.EventID),
	}); err != nil {
		t.Fatal(err)
	}
	plain := []byte("a private photo, really")
	ef := attachment.NewEncryptedFile()
	cipher := append([]byte(nil), plain...)
	ef.EncryptInPlace(cipher)
	up, err := charlie.UploadMedia(r.ctx, mautrix.ReqUploadMedia{ContentBytes: cipher, ContentType: "application/octet-stream"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := charlie.SendMessageEvent(r.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgFile, Body: "photo.txt", FileName: "photo.txt", Info: &event.FileInfo{MimeType: "text/plain"},
		File: &event.EncryptedFileInfo{EncryptedFile: *ef, URL: up.ContentURI.CUString()},
	}); err != nil {
		t.Fatal(err)
	}
	r.pump()
	if m := r.alice.message(hello.ID); m.Body.Text != "secret hello again" || !m.Edited {
		t.Fatalf("encrypted edit: %+v", m)
	}
	var file *hcp.Message
	for _, m := range r.alice.history(conv) {
		if m.Type == "msg.file" {
			file = &m
		}
	}
	if file == nil || len(file.Files) != 1 || !bytes.Equal(r.alice.download(file.Files[0].ID), plain) {
		t.Fatalf("encrypted file into HCP: %+v", file)
	}

	// HCP → Charlie: a reply, an edit, a reaction and a file, which Charlie
	// decrypts.
	var mine hcp.Message
	r.alice.must("POST", "/conversations/"+conv+"/messages", map[string]any{"txn": "s1", "type": "msg.text",
		"body": map[string]string{"text": "secret reply"}, "reply_to": hello.ID}, &mine)
	r.pump()
	r.alice.must("PATCH", "/messages/"+mine.ID, map[string]any{"body": map[string]string{"text": "secret reply, edited"}}, nil)
	r.alice.must("PUT", "/messages/"+hello.ID+"/reactions/"+url.PathEscape("👍"), nil, nil)
	doc := []byte("%PDF-1.4 secret minutes")
	fid := r.alice.upload(doc, "application/pdf")
	r.alice.must("POST", "/conversations/"+conv+"/messages", map[string]any{"txn": "s2", "type": "msg.file",
		"files": []map[string]string{{"id": fid, "name": "minutes.pdf"}}}, nil)
	r.pump()
	charlieSync()
	var bodies []string
	var reaction string
	var pdf *event.MessageEventContent
	for _, e := range got {
		switch e.Type {
		case event.EventMessage:
			c := e.Content.AsMessage()
			bodies = append(bodies, c.Body)
			if c.MsgType == event.MsgFile {
				pdf = c
			}
		case event.EventReaction:
			reaction = e.Content.AsReaction().RelatesTo.Key
		}
	}
	if !slices.Contains(bodies, "secret reply") || !slices.Contains(bodies, "* secret reply, edited") {
		t.Fatalf("Charlie decrypted %q", bodies)
	}
	if reaction != "👍" {
		t.Fatalf("Charlie's view of Alice's reaction: %q", reaction)
	}
	if pdf == nil || pdf.File == nil {
		t.Fatalf("Alice's file on Matrix should be an encrypted attachment: %+v", pdf)
	}
	data := r.hs.MediaBytes(string(pdf.File.URL))
	if bytes.Equal(data, doc) {
		t.Fatal("the file reached the homeserver unencrypted")
	}
	if err := pdf.File.DecryptInPlace(data); err != nil || !bytes.Equal(data, doc) {
		t.Fatalf("Charlie can't decrypt Alice's file: %v", err)
	}

	// The homeserver holds no plaintext from anyone.
	for _, e := range r.hs.Timeline(room.String()) {
		if e.Type == "m.room.message" || e.Type == "m.reaction" {
			t.Fatalf("plaintext on the homeserver: %+v", e)
		}
	}
}
