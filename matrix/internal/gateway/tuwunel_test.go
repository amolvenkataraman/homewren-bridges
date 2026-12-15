// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build goolm

package gateway

// A run against a real homeserver (the owner's Tuwunel), skipped unless
// HCPM_TUWUNEL_URL and HCPM_TUWUNEL_TOKEN name a throwaway server and its
// registration token. It also needs DATABASE_URL for the real hcpd. With
// HCPM_TEST_CRYPTO_DB (the URL of an empty Postgres database) the gateway
// keeps its crypto state there, and the test restarts the gateway to check it
// persists. With HCPM_TUWUNEL_REMOTE_URL Charlie is on a second server that
// federates with the first.
//
// Alice links through the gateway; Charlie is an ordinary encrypting
// mautrix client. The servers and the crypto database must be fresh: Alice's
// localpart is her HCP username, and every run makes a new gateway key.

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"hcp-bridges/matrix/internal/hcp"
	"hcp-bridges/matrix/internal/mxid"
	"hcp-bridges/matrix/internal/store"
)

// registerMX registers a Matrix account with a registration token.
func registerMX(t *testing.T, ctx context.Context, hsURL, user, token string) *mautrix.Client {
	t.Helper()
	cli, err := mautrix.NewClient(hsURL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	req := &mautrix.ReqRegister[any]{Username: user, Password: user + "-pw-" + fmt.Sprint(time.Now().UnixNano()), InitialDeviceDisplayName: "test client"}
	for step := 0; step < 4; step++ {
		resp, uia, err := cli.Register(ctx, req)
		if err == nil && resp != nil {
			cli.UserID, cli.DeviceID, cli.AccessToken = resp.UserID, resp.DeviceID, resp.AccessToken
			return cli
		}
		if uia == nil {
			t.Fatalf("register %s: %v", user, err)
		}
		req.Auth = map[string]any{"type": nextStage(uia), "token": token, "session": uia.Session}
	}
	t.Fatalf("register %s: too many steps", user)
	return nil
}

// encryptingClient makes cli an encrypting client. It returns one /sync for
// it and what it has decrypted from from.
func encryptingClient(t *testing.T, ctx context.Context, cli *mautrix.Client, from id.UserID) (func(), *[]*event.Event, *map[id.EventID]bool) {
	t.Helper()
	cli.StateStore = mautrix.NewMemoryStateStore()
	syncer := cli.Syncer.(*mautrix.DefaultSyncer)
	syncer.OnEvent(cli.StateStoreSyncHandler)
	helper, err := cryptohelper.NewCryptoHelper(cli, []byte("charlie pickle key"), crypto.NewMemoryStore(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Init(ctx); err != nil {
		t.Fatal(err)
	}
	cli.Crypto = helper
	var got []*event.Event
	receipts := map[id.EventID]bool{} // events from receipts by from
	syncer.OnEvent(func(ctx context.Context, evt *event.Event) {
		if evt.Mautrix.EventSource&event.SourceDecrypted != 0 && evt.Sender == from {
			got = append(got, evt)
		}
		if evt.Type == event.EventRedaction && evt.Sender == from {
			got = append(got, evt)
		}
		if evt.Type == event.EphemeralEventReceipt {
			for ev, rs := range *evt.Content.AsReceipt() {
				if _, ok := rs[event.ReceiptTypeRead][from]; ok {
					receipts[ev] = true
				}
			}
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
	}, &got, &receipts
}

func (r *rig) until(what string, step func(), ok func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		r.pumpN(1)
		if step != nil {
			step()
		}
		if ok() {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (r *rig) findMsg(conv string, ok func(hcp.Message) bool) *hcp.Message {
	for _, m := range r.alice.history(conv) {
		if ok(m) {
			return &m
		}
	}
	return nil
}

func TestRealTuwunel(t *testing.T) {
	hsURL, regToken := os.Getenv("HCPM_TUWUNEL_URL"), os.Getenv("HCPM_TUWUNEL_TOKEN")
	if hsURL == "" || regToken == "" {
		t.Skip("HCPM_TUWUNEL_URL and HCPM_TUWUNEL_TOKEN are not set")
	}
	ctx := t.Context()
	var prov CryptoProvider = &Goolm{}
	if dbURL := os.Getenv("HCPM_TEST_CRYPTO_DB"); dbURL != "" {
		var err error
		if prov, err = NewCrypto(ctx, dbURL); err != nil {
			t.Fatal(err)
		}
	}
	r := newRigOn(t, prov, hsURL, regToken)
	var aliceID id.UserID
	r.st.View(func(d *store.Data) { aliceID = id.UserID(d.Accounts["alice"].UserID) })
	server := aliceID.Homeserver()
	t.Logf("Alice is %s, device %s", aliceID, r.gw.acct.cli.DeviceID)

	charlieURL := hsURL // HCPM_TUWUNEL_REMOTE_URL: Charlie on a second, federated server
	if u := os.Getenv("HCPM_TUWUNEL_REMOTE_URL"); u != "" {
		charlieURL = u
	}
	charlie := registerMX(t, ctx, charlieURL, "charlie", regToken)
	if err := charlie.SetDisplayName(ctx, "Charlie"); err != nil {
		t.Fatal(err)
	}
	charlieSync, got, receipts := encryptingClient(t, ctx, charlie, aliceID)
	charlieSync()
	ghost, err := mxid.Addr(charlie.UserID.String())
	if err != nil {
		t.Fatal(err)
	}
	servers := []string{serverHost(server)}
	if h := serverHost(charlie.UserID.Homeserver()); h != servers[0] {
		servers = append(servers, h)
		slices.Sort(servers)
	}
	t.Logf("Charlie is %s (%s); the lock should name %v", charlie.UserID, ghost, servers)

	// An encrypted room, Charlie inviting Alice.
	resp, err := charlie.CreateRoom(ctx, &mautrix.ReqCreateRoom{Name: "Tuwunel test", Invite: []id.UserID{aliceID}, InitialState: []*event.Event{{
		Type: event.StateEncryption, Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	room := resp.RoomID
	var conv string
	r.until("the portal", charlieSync, func() bool { conv = r.portalOf(room); return conv != "" })
	if c := r.alice.conv(conv); c.Title != "Tuwunel test" || c.Type != "group" {
		t.Fatalf("portal from the invite's stripped state: %q %q", c.Type, c.Title)
	}
	checkLock(t, r.alice.conv(conv), servers...)

	// Charlie → HCP, encrypted.
	hello, err := charlie.SendText(ctx, room, "hello from Tuwunel")
	if err != nil {
		t.Fatal(err)
	}
	var hm *hcp.Message
	r.until("Charlie's message in HCP", charlieSync, func() bool {
		hm = r.findMsg(conv, func(m hcp.Message) bool { return m.Body != nil && m.Body.Text == "hello from Tuwunel" })
		return hm != nil
	})
	if hm.From.Addr != ghost || hm.Origin == nil || hm.Origin.RemoteID != hello.EventID.String() {
		t.Fatalf("Charlie's message %+v", hm)
	}

	// HCP → Charlie, encrypted, as a reply.
	var mine hcp.Message
	r.alice.must("POST", "/conversations/"+conv+"/messages", map[string]any{"txn": "t1", "type": "msg.text",
		"body": map[string]string{"text": "hello Charlie"}, "reply_to": hm.ID}, &mine)
	var aliceEv id.EventID
	r.until("Charlie to decrypt Alice's reply", charlieSync, func() bool {
		for _, e := range *got {
			if e.Type == event.EventMessage && e.Content.AsMessage().Body == "hello Charlie" {
				aliceEv = e.ID
				return e.Content.AsMessage().RelatesTo.GetReplyTo() == hello.EventID
			}
		}
		return false
	})

	// Edits both ways.
	if _, err := charlie.SendMessageEvent(ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgText, Body: "* hello from Tuwunel, edited",
		NewContent: &event.MessageEventContent{MsgType: event.MsgText, Body: "hello from Tuwunel, edited"},
		RelatesTo:  (&event.RelatesTo{}).SetReplace(hello.EventID),
	}); err != nil {
		t.Fatal(err)
	}
	r.alice.must("PATCH", "/messages/"+mine.ID, map[string]any{"body": map[string]string{"text": "hello Charlie, edited"}}, nil)
	r.until("both edits", charlieSync, func() bool {
		m := r.alice.message(hm.ID)
		ok := m.Edited && m.Body != nil && m.Body.Text == "hello from Tuwunel, edited"
		for _, e := range *got {
			if e.Type == event.EventMessage && e.Content.AsMessage().NewContent != nil && e.Content.AsMessage().NewContent.Body == "hello Charlie, edited" {
				return ok
			}
		}
		return false
	})

	// Reactions both ways (mautrix sends Charlie's in the clear; the
	// gateway encrypts Alice's).
	if _, err := charlie.SendReaction(ctx, room, aliceEv, "👍"); err != nil {
		t.Fatal(err)
	}
	r.alice.must("PUT", "/messages/"+hm.ID+"/reactions/"+url.PathEscape("❤️"), nil, nil)
	r.until("both reactions", charlieSync, func() bool {
		if len(r.alice.message(mine.ID).Reactions["👍"]) != 1 {
			return false
		}
		for _, e := range *got {
			if e.Type == event.EventReaction && e.Content.AsReaction().RelatesTo.Key == "❤️" {
				return true
			}
		}
		return false
	})

	// Files both ways, as encrypted attachments.
	plain := []byte("a photo from Charlie, really")
	ef := attachment.NewEncryptedFile()
	cipher := append([]byte(nil), plain...)
	ef.EncryptInPlace(cipher)
	up, err := charlie.UploadMedia(ctx, mautrix.ReqUploadMedia{ContentBytes: cipher, ContentType: "application/octet-stream"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := charlie.SendMessageEvent(ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgFile, Body: "photo.txt", FileName: "photo.txt", Info: &event.FileInfo{MimeType: "text/plain"},
		File: &event.EncryptedFileInfo{EncryptedFile: *ef, URL: up.ContentURI.CUString()},
	}); err != nil {
		t.Fatal(err)
	}
	doc := []byte("%PDF-1.4 minutes from Alice")
	fid := r.alice.upload(doc, "application/pdf")
	r.alice.must("POST", "/conversations/"+conv+"/messages", map[string]any{"txn": "t2", "type": "msg.file",
		"files": []map[string]string{{"id": fid, "name": "minutes.pdf"}}}, nil)
	var pdf *event.MessageEventContent
	r.until("both files", charlieSync, func() bool {
		f := r.findMsg(conv, func(m hcp.Message) bool {
			return m.Type == "msg.file" && len(m.Files) == 1 && m.Files[0].Name == "photo.txt"
		})
		if f == nil || !bytes.Equal(r.alice.download(f.Files[0].ID), plain) {
			return false
		}
		for _, e := range *got {
			if c := e.Content.AsMessage(); e.Type == event.EventMessage && c.MsgType == event.MsgFile {
				pdf = c
				return true
			}
		}
		return false
	})
	if pdf.File == nil {
		t.Fatal("Alice's file went unencrypted")
	}
	uri, _ := pdf.File.URL.Parse()
	data, err := charlie.DownloadBytes(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	if err := pdf.File.DecryptInPlace(data); err != nil || !bytes.Equal(data, doc) {
		t.Fatalf("Charlie can't decrypt Alice's file: %v", err)
	}

	// Read markers both ways.
	if err := charlie.SendReceipt(ctx, room, aliceEv, event.ReceiptTypeRead, nil); err != nil {
		t.Fatal(err)
	}
	last := r.findMsg(conv, func(m hcp.Message) bool { return m.Type == "msg.file" && m.Origin != nil })
	r.alice.must("POST", "/conversations/"+conv+"/read", map[string]int64{"n": last.N}, nil)
	r.until("both read markers", charlieSync, func() bool {
		ok := false
		for _, m := range r.alice.conv(conv).Members {
			if m.Addr == ghost && m.ReadN >= mine.N {
				ok = true
			}
		}
		return ok && (*receipts)[id.EventID(last.Origin.RemoteID)]
	})

	// Deletes both ways.
	oops, err := charlie.SendText(ctx, room, "oops")
	if err != nil {
		t.Fatal(err)
	}
	r.until("Charlie's oops", charlieSync, func() bool {
		return r.findMsg(conv, func(m hcp.Message) bool { return m.Body != nil && m.Body.Text == "oops" }) != nil
	})
	if _, err := charlie.RedactEvent(ctx, room, oops.EventID); err != nil {
		t.Fatal(err)
	}
	r.alice.must("DELETE", "/messages/"+mine.ID, nil, nil)
	r.until("both deletes", charlieSync, func() bool {
		gone := r.findMsg(conv, func(m hcp.Message) bool {
			return m.Origin != nil && m.Origin.RemoteID == oops.EventID.String() && m.Deleted
		}) != nil
		for _, e := range *got {
			if e.Type == event.EventRedaction && (e.Redacts == aliceEv || e.Content.AsRedaction().Redacts == aliceEv) {
				return gone
			}
		}
		return false
	})

	// What the server holds: only ciphertext from both of them, apart from
	// Charlie's reaction (mautrix-go sends reactions in the clear).
	raw, err := mautrix.NewClient(charlieURL, charlie.UserID, charlie.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := raw.Messages(ctx, room, "", "", mautrix.DirectionBackward, nil, 200)
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]int{}
	for _, e := range msgs.Chunk {
		types[e.Type.Type]++
		if e.Type == event.EventMessage {
			t.Fatalf("plaintext message on the server from %s", e.Sender)
		}
		if e.Type == event.EventReaction && e.Sender == aliceID {
			t.Fatal("Alice's reaction is in the clear on the server")
		}
	}
	t.Logf("event types the server holds: %v", types)

	// Cross-signing and a recovery key, as `hcp-matrix recovery` does.
	if rk, err := r.gw.SetUpRecovery(ctx); err != nil {
		t.Logf("recovery: %v", err)
	} else {
		t.Logf("recovery key created (%d characters)", len(rk))
	}

	// Restart the gateway on the same stores: with a persistent crypto
	// database it still decrypts, and sends, without new keys.
	if os.Getenv("HCPM_TEST_CRYPTO_DB") == "" {
		return
	}
	r.gw.Close()
	prov2, err := NewCrypto(ctx, os.Getenv("HCPM_TEST_CRYPTO_DB"))
	if err != nil {
		t.Fatal(err)
	}
	box := r.gw.box
	r.gw = New(Config{Crypto: prov2, Homeserver: hsURL}, hcp.New(r.s.base+"/v1", r.token), r.st, box)
	t.Cleanup(r.gw.Close)
	if _, err := r.gw.Hello(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.gw.LoadAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := charlie.SendText(ctx, room, "after the restart"); err != nil {
		t.Fatal(err)
	}
	r.alice.say(conv, "still here")
	r.until("messages after a restart", charlieSync, func() bool {
		if r.findMsg(conv, func(m hcp.Message) bool { return m.Body != nil && m.Body.Text == "after the restart" }) == nil {
			return false
		}
		return slices.ContainsFunc(*got, func(e *event.Event) bool {
			return e.Type == event.EventMessage && e.Content.AsMessage().Body == "still here"
		})
	})
}
