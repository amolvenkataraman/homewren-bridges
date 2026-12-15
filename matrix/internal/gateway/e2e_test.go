// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

// End to end against the real hcpd: hcpd is built from ../../../../hcp (or
// $HCPD_SRC) and run as a subprocess against its own database, created and
// dropped with psql, as in the Discord bridge's TestBridgeEndToEnd. The fake
// homeserver stands in for Matrix. These tests need DATABASE_URL, as hcpd's
// own tests do, and are skipped without it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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

var (
	hcpdBin  string
	buildErr error
	dbSerial atomic.Int64
)

func TestMain(m *testing.M) {
	code := func() int {
		if os.Getenv("DATABASE_URL") == "" {
			return m.Run()
		}
		dir, err := os.MkdirTemp("", "hcpd-bin-")
		if err != nil {
			buildErr = err
			return m.Run()
		}
		defer os.RemoveAll(dir)
		src := os.Getenv("HCPD_SRC")
		if src == "" {
			src, _ = filepath.Abs(filepath.Join("..", "..", "..", "..", "hcp"))
		}
		hcpdBin = filepath.Join(dir, "hcpd")
		cmd := exec.Command("go", "build", "-o", hcpdBin, "./cmd/hcpd")
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GOFLAGS=-modcacherw", "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("building hcpd in %s: %v\n%s", src, err, out)
		}
		return m.Run()
	}()
	os.Exit(code)
}

// hcpdServer is one hcpd process with its own database.
type hcpdServer struct {
	t    *testing.T
	base string // http://127.0.0.1:port
}

func psql(t *testing.T, sql string) {
	t.Helper()
	u, err := url.Parse(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/postgres"
	out, err := exec.Command("psql", u.String(), "-v", "ON_ERROR_STOP=1", "-q", "-c", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %s: %v\n%s", sql, err, out)
	}
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startHCPD starts hcpd with an admin account "alice" (password "alice-password").
func startHCPD(t *testing.T) *hcpdServer {
	t.Helper()
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("DATABASE_URL is not set")
	}
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql is needed to make the test database")
	}
	name := fmt.Sprintf("hcp_matrix_e2e_%d_%d", os.Getpid(), dbSerial.Add(1))
	psql(t, "DROP DATABASE IF EXISTS "+name)
	psql(t, "CREATE DATABASE "+name)
	t.Cleanup(func() { psql(t, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, _ := url.Parse(os.Getenv("DATABASE_URL"))
	u.Path = "/" + name
	port := freePort(t)
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	env := append(os.Environ(),
		"DATABASE_URL="+u.String(),
		"HCP_CALLS=off", // a live hcpd may hold the media port
		fmt.Sprintf("HCP_LISTEN=127.0.0.1:%d", port),
		"HCP_DATA_DIR="+t.TempDir(),
		"HCP_PUBLIC_URL="+base,
	)
	admin := exec.Command(hcpdBin, "-create-admin", "alice")
	admin.Env, admin.Stdin = env, strings.NewReader("alice-password\n")
	if out, err := admin.CombinedOutput(); err != nil {
		t.Fatalf("create admin: %v\n%s", err, out)
	}
	cmd := exec.Command(hcpdBin, "-insecure-plaintext-for-testing")
	cmd.Env = env
	logf, _ := os.Create(filepath.Join(t.TempDir(), "hcpd.log"))
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill() // by PID: this process only
		cmd.Wait()
		logf.Close()
		if t.Failed() {
			b, _ := os.ReadFile(logf.Name())
			s := string(b)
			if len(s) > 4000 {
				s = s[len(s)-4000:]
			}
			t.Logf("hcpd log:\n%s", s)
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := http.Get(base + "/.well-known/hcp")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("hcpd didn't start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return &hcpdServer{t: t, base: base}
}

// person is a signed-in HCP account using an HCP app.
type person struct {
	s     *hcpdServer
	addr  string
	token string
}

func (s *hcpdServer) login(user, password string) *person {
	p := &person{s: s, addr: user}
	var out struct {
		Token string `json:"token"`
	}
	p.must("POST", "/auth/login", map[string]string{"username": user, "password": password}, &out)
	p.token = out.Token
	return p
}

func (s *hcpdServer) register(user string) *person {
	(&person{s: s}).must("POST", "/auth/register", map[string]string{"username": user, "password": user + "-password",
		"display_name": strings.ToUpper(user[:1]) + user[1:]}, nil)
	return s.login(user, user+"-password")
}

func (p *person) call(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, p.s.base+"/v1"+path, body)
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 400 {
		return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (p *person) must(method, path string, in, out any) {
	p.s.t.Helper()
	if err := p.call(method, path, in, out); err != nil {
		p.s.t.Fatal(err)
	}
}

func (p *person) upload(data []byte, ctype string) string {
	req, _ := http.NewRequest("POST", p.s.base+"/v1/media", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", ctype)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.s.t.Fatal(err)
	}
	defer res.Body.Close()
	var f struct {
		ID string `json:"id"`
	}
	json.NewDecoder(res.Body).Decode(&f)
	if f.ID == "" {
		p.s.t.Fatalf("upload: %d", res.StatusCode)
	}
	return f.ID
}

func (p *person) download(fileID string) []byte {
	req, _ := http.NewRequest("GET", p.s.base+"/v1/media/"+fileID, nil)
	req.Header.Set("Authorization", "Bearer "+p.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.s.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		p.s.t.Fatalf("download %s: %d", fileID, res.StatusCode)
	}
	return b
}

func (p *person) say(conv, text string) hcp.Message {
	var m hcp.Message
	p.must("POST", "/conversations/"+conv+"/messages", map[string]any{"txn": fmt.Sprintf("t%d", time.Now().UnixNano()),
		"type": "msg.text", "body": map[string]string{"text": text}}, &m)
	return m
}

func (p *person) history(conv string) []hcp.Message {
	var h struct{ Messages []hcp.Message }
	p.must("GET", "/conversations/"+conv+"/messages?limit=200", nil, &h)
	return h.Messages
}

func (p *person) message(id string) hcp.Message {
	var m hcp.Message
	p.must("GET", "/messages/"+id, nil, &m)
	return m
}

func (p *person) conv(id string) hcp.Conversation {
	var c hcp.Conversation
	p.must("GET", "/conversations/"+id, nil, &c)
	return c
}

// statuses returns the msg.status events after a feed position.
func (p *person) statuses(after int64) []map[string]any {
	var r struct {
		Events []hcp.Event `json:"events"`
	}
	p.must("GET", fmt.Sprintf("/events?after=%d&timeout=0", after), nil, &r)
	var out []map[string]any
	for _, ev := range r.Events {
		if ev.Type == "msg.status" {
			var d map[string]any
			json.Unmarshal(ev.Data, &d)
			out = append(out, d)
		}
	}
	return out
}

func (p *person) seq() int64 {
	var r struct {
		Seq int64 `json:"seq"`
	}
	p.must("GET", "/sync?limit=1", nil, &r)
	return r.Seq
}

type testLog struct{ t *testing.T }

func (w testLog) Write(b []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(b)))
	return len(b), nil
}

// testLogger shows the gateway's warnings in the test's log.
func testLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(testLog{t}, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// rig is hcpd, the fake homeserver and the gateway, pumped by hand so every
// step is deterministic.
type rig struct {
	t      *testing.T
	ctx    context.Context
	s      *hcpdServer
	alice  *person
	bob    *person
	hs     *fakes.Homeserver
	gw     *Gateway
	st     *store.Store
	bridge hcp.Bridge
	token  string
}

func newRig(t *testing.T, crypto CryptoProvider) *rig {
	return newRigOn(t, crypto, "", "")
}

// newRigOn runs the gateway against a homeserver at hsURL (registering Alice
// with regToken), or against the fake homeserver when hsURL is "".
func newRigOn(t *testing.T, crypto CryptoProvider, hsURL, regToken string) *rig {
	r := &rig{t: t, ctx: t.Context(), s: startHCPD(t)}
	r.alice = r.s.login("alice", "alice-password")
	r.alice.must("PATCH", "/me", map[string]string{"display_name": "Alice"}, nil)
	r.bob = r.s.register("bob")
	// Alice sets up her own Matrix bridge (§10.1). Her homeserver isn't a
	// refused host, so it needs no admin approval.
	var reg struct {
		Bridge hcp.Bridge
		Token  string
	}
	r.alice.must("POST", "/me/bridges", map[string]any{"net": "matrix", "name": "Matrix", "federated": true,
		"reaches": []string{"home.example"}}, &reg)
	r.bridge, r.token = reg.Bridge, reg.Token
	if r.bridge.Owner != "alice" || r.bridge.User != "*matrix/alice" || r.bridge.NeedsApproval {
		t.Fatalf("bridge %+v", r.bridge)
	}

	if hsURL == "" {
		r.hs = fakes.NewHomeserver(t, "home.example")
		hsURL, regToken = r.hs.Server.URL, r.hs.RegToken
	}
	box, err := secret.Parse(secret.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	r.st = store.Memory()
	r.gw = New(Config{Crypto: crypto, Log: testLogger(t), Homeserver: hsURL}, hcp.New(r.s.base+"/v1", r.token), r.st, box)
	t.Cleanup(r.gw.Close)
	if _, err := r.gw.Hello(r.ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.gw.LoadRefused(r.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.gw.Register(r.ctx, hsURL, regToken); err != nil {
		t.Fatal(err)
	}
	if err := r.gw.LoadAccounts(r.ctx); err != nil {
		t.Fatal(err)
	}
	r.pump()
	return r
}

func (r *rig) pump() {
	r.t.Helper()
	r.pumpN(4)
}

func (r *rig) pumpN(n int) {
	r.t.Helper()
	for i := 0; i < n; i++ {
		if err := r.gw.SyncOnce(r.ctx, 0); err != nil && !errors.Is(err, errNoAccount) {
			r.t.Fatalf("matrix sync: %v", err)
		}
		if err := r.gw.PollHCP(r.ctx, 0); err != nil {
			r.t.Fatalf("hcp poll: %v", err)
		}
	}
}

func (r *rig) portalOf(room id.RoomID) string {
	var conv string
	r.st.View(func(d *store.Data) {
		if p := d.Portals[room.String()]; p != nil {
			conv = p.ConvID
		}
	})
	return conv
}

// checkLock: the portal is tier external, with a yellow platform lock
// naming the Matrix bridge and each remote server (§10.7).
func checkLock(t *testing.T, c hcp.Conversation, servers ...string) {
	t.Helper()
	if c.Tier != "external" || c.Security == nil || c.Security.Level != "platform" {
		t.Fatalf("portal tier %q lock %+v", c.Tier, c.Security)
	}
	if len(c.Bridges) != 1 || c.Bridges[0].Net != "matrix" || !c.Bridges[0].Federated || strings.Join(c.Bridges[0].Servers, ",") != strings.Join(servers, ",") {
		t.Fatalf("bridges %+v, want servers %v", c.Bridges, servers)
	}
	named := map[string]bool{}
	bridge := false
	for _, p := range c.Security.Parties {
		switch p.Kind {
		case "bridge":
			bridge = p.Name == "Matrix" && p.Level == "platform"
		case "network":
			if p.Level == "platform" {
				named[p.Name] = true
			}
		}
	}
	for _, s := range servers {
		if !named[s] {
			t.Fatalf("lock doesn't name %s: %+v", s, c.Security.Parties)
		}
	}
	if !bridge {
		t.Fatalf("lock doesn't name the Matrix bridge: %+v", c.Security.Parties)
	}
	for _, f := range []string{"edit", "delete", "reactions", "replies", "read", "files"} {
		if !slices.Contains(c.Features, f) {
			t.Fatalf("feature %s missing: %v", f, c.Features)
		}
	}
}

func msgByText(t *testing.T, msgs []hcp.Message, text string) hcp.Message {
	t.Helper()
	for _, m := range msgs {
		if m.Body != nil && m.Body.Text == text {
			return m
		}
	}
	t.Fatalf("no message %q in %d messages", text, len(msgs))
	return hcp.Message{}
}

// The gateway against the real hcpd, with the fake homeserver as Matrix:
// the lock, text, replies, edits, reactions, read markers, files, deletes
// (a moderator's too), Bob's messages relayed labelled, invitations held as
// requests, "matrix/…" in New chat and the owner's commands.
func TestGatewayEndToEnd(t *testing.T) {
	r := newRig(t, nil)
	charlie := r.hs.Client(t, charlieMX)
	r.hs.SetDisplayName(charlieMX, "Charlie")
	dave := r.hs.Client(t, daveMX)
	r.hs.SetDisplayName(daveMX, "Dave")

	// An invitation to Alice's account: she owns the bridge, so consent is
	// implicit and the portal opens at once.
	resp, err := charlie.CreateRoom(r.ctx, &mautrix.ReqCreateRoom{Name: "Book club", Invite: []id.UserID{aliceMX}})
	if err != nil {
		t.Fatal(err)
	}
	room := resp.RoomID
	r.pump()
	conv := r.portalOf(room)
	if conv == "" || r.hs.Membership(room.String(), aliceMX) != "join" {
		t.Fatal("no portal for the invitation")
	}
	c := r.alice.conv(conv)
	if c.Type != "group" || c.Title != "Book club" {
		t.Fatalf("portal %+v", c)
	}
	checkLock(t, c, "home.example", "remote.example")

	// Dave joins on Matrix: he appears in HCP.
	if _, err := charlie.InviteUser(r.ctx, room, &mautrix.ReqInviteUser{UserID: daveMX}); err != nil {
		t.Fatal(err)
	}
	if _, err := dave.JoinRoomByID(r.ctx, room); err != nil {
		t.Fatal(err)
	}
	r.pump()
	members := map[string]string{}
	for _, m := range r.alice.conv(conv).Members {
		members[m.Addr] = m.Kind
	}
	if _, ok := members["alice"]; !ok || members[charlieG] != "bridged" || members[daveG] != "bridged" {
		t.Fatalf("members %v", members)
	}

	// Matrix → HCP: text with formatting.
	ev, err := charlie.SendMessageEvent(r.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgText, Body: "hello **all**", Format: event.FormatHTML, FormattedBody: "hello <strong>all</strong>",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.pump()
	hello := msgByText(t, r.alice.history(conv), "hello all")
	if hello.From.Addr != charlieG || len(hello.Body.Spans) != 1 || hello.Body.Spans[0].T != "bold" ||
		hello.Origin == nil || hello.Origin.Net != "matrix" || hello.Origin.RemoteID != ev.EventID.String() || hello.Origin.RemoteFrom != charlieMX {
		t.Fatalf("bridged message %+v", hello)
	}

	// HCP → Matrix: Alice answers, as a reply; the status names the event.
	seq0 := r.alice.seq()
	var mine hcp.Message
	r.alice.must("POST", "/conversations/"+conv+"/messages", map[string]any{"txn": "a1", "type": "msg.text",
		"body": map[string]string{"text": "hi Charlie"}, "reply_to": hello.ID}, &mine)
	r.pump()
	out := matrixMsgs(r.hs, room, aliceMX)
	if len(out) != 1 || out[0].Content["body"] != "hi Charlie" {
		t.Fatalf("Alice on Matrix: %+v", out)
	}
	if rel := out[0].Content["m.relates_to"].(map[string]any)["m.in_reply_to"].(map[string]any); rel["event_id"] != ev.EventID.String() {
		t.Fatalf("reply relation %v", rel)
	}
	aliceEv := id.EventID(out[0].ID)
	if st := r.alice.statuses(seq0); len(st) != 1 || st[0]["message"] != mine.ID || st[0]["status"] != "sent" || st[0]["bridge"] != r.bridge.ID {
		t.Fatalf("statuses %+v", st)
	}
	if m, err := r.gw.hcp.MessageByRemoteID(r.ctx, conv, aliceEv.String()); err != nil || m.ID != mine.ID {
		t.Fatalf("hcpd doesn't know Alice's message by its event: %v %+v", err, m)
	}

	// Matrix → HCP: Charlie replies to Alice.
	if _, err := charlie.SendMessageEvent(r.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgText, Body: "> <@alice:home.example> hi Charlie\n\nhow are you?", RelatesTo: (&event.RelatesTo{}).SetReplyTo(aliceEv),
	}); err != nil {
		t.Fatal(err)
	}
	r.pump()
	if m := msgByText(t, r.alice.history(conv), "how are you?"); m.ReplyTo != mine.ID {
		t.Fatalf("reply_to %q, want %q", m.ReplyTo, mine.ID)
	}

	// Edits both ways.
	if _, err := charlie.SendMessageEvent(r.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgText, Body: "* hello everyone",
		NewContent: &event.MessageEventContent{MsgType: event.MsgText, Body: "hello everyone"},
		RelatesTo:  (&event.RelatesTo{}).SetReplace(ev.EventID),
	}); err != nil {
		t.Fatal(err)
	}
	r.alice.must("PATCH", "/messages/"+mine.ID, map[string]any{"body": map[string]string{"text": "hi Charlie!"}}, nil)
	r.pump()
	if m := r.alice.message(hello.ID); m.Body.Text != "hello everyone" || !m.Edited {
		t.Fatalf("after Charlie's edit: %+v", m)
	}
	edited := false
	for _, e := range eventsOfType(r.hs, room, "m.room.message", aliceMX) {
		if nc, _ := e.Content["m.new_content"].(map[string]any); nc != nil && nc["body"] == "hi Charlie!" {
			edited = true
		}
	}
	if !edited {
		t.Fatal("Alice's edit didn't reach Matrix")
	}

	// Reactions both ways.
	if _, err := charlie.SendReaction(r.ctx, room, aliceEv, "👍"); err != nil {
		t.Fatal(err)
	}
	r.alice.must("PUT", "/messages/"+hello.ID+"/reactions/"+url.PathEscape("❤️"), nil, nil)
	r.pump()
	if got := r.alice.message(mine.ID).Reactions["👍"]; len(got) != 1 || got[0] != charlieG {
		t.Fatalf("Charlie's reaction in HCP: %v", r.alice.message(mine.ID).Reactions)
	}
	reacts := eventsOfType(r.hs, room, "m.reaction", aliceMX)
	if len(reacts) != 1 || reacts[0].Content["m.relates_to"].(map[string]any)["key"] != "❤️" {
		t.Fatalf("Alice's reaction on Matrix: %+v", reacts)
	}

	// Read markers both ways.
	if err := charlie.SendReceipt(r.ctx, room, aliceEv, event.ReceiptTypeRead, nil); err != nil {
		t.Fatal(err)
	}
	last := msgByText(t, r.alice.history(conv), "how are you?")
	r.alice.must("POST", "/conversations/"+conv+"/read", map[string]int64{"n": last.N}, nil)
	r.pump()
	for _, m := range r.alice.conv(conv).Members {
		if m.Addr == charlieG && m.ReadN < mine.N {
			t.Fatalf("Charlie's read marker %d, want ≥ %d", m.ReadN, mine.N)
		}
	}
	if got := r.hs.Receipts(room.String())[aliceMX]; got != last.Origin.RemoteID {
		t.Fatalf("Alice's receipt on %q, want %q", got, last.Origin.RemoteID)
	}

	// Files both ways.
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 200)...)
	uri := r.hs.UploadRaw(png, "image/png")
	if _, err := charlie.SendMessageEvent(r.ctx, room, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgImage, Body: "sunset!", FileName: "sunset.png", URL: id.ContentURIString(uri), Info: &event.FileInfo{MimeType: "image/png"},
	}); err != nil {
		t.Fatal(err)
	}
	doc := []byte("%PDF-1.4 minutes of the book club")
	fid := r.alice.upload(doc, "application/pdf")
	r.alice.must("POST", "/conversations/"+conv+"/messages", map[string]any{"txn": "f1", "type": "msg.file",
		"files": []map[string]string{{"id": fid, "name": "minutes.pdf"}}}, nil)
	r.pump()
	photo := msgByText(t, r.alice.history(conv), "sunset!")
	if photo.Type != "msg.file" || len(photo.Files) != 1 || photo.Files[0].Name != "sunset.png" || !bytes.Equal(r.alice.download(photo.Files[0].ID), png) {
		t.Fatalf("photo in HCP %+v", photo)
	}
	var pdf *fakes.Event
	for _, e := range matrixMsgs(r.hs, room, aliceMX) {
		if e.Content["filename"] == "minutes.pdf" {
			pdf = &e
		}
	}
	if pdf == nil || pdf.Content["msgtype"] != "m.file" || !bytes.Equal(r.hs.MediaBytes(pdf.Content["url"].(string)), doc) {
		t.Fatalf("file on Matrix %+v", pdf)
	}

	// Bob has no Matrix account: Alice adds him (the bridge relays the
	// household), and his message goes out through her account, labelled.
	r.alice.must("POST", "/conversations/"+conv+"/members", map[string]string{"addr": "bob"}, nil)
	r.pump()
	seq1 := r.bob.seq()
	bobMsg := r.bob.say(conv, "hello from HCP")
	r.pump()
	st := r.bob.statuses(seq1)
	if len(st) != 1 || st[0]["message"] != bobMsg.ID || st[0]["status"] != "sent" {
		t.Fatalf("Bob's status %+v", st)
	}
	labelledOK := false
	for _, e := range matrixMsgs(r.hs, room, aliceMX) {
		if e.Content["body"] == "Bob: hello from HCP" && e.Content["formatted_body"] == "<strong>Bob</strong>: hello from HCP" {
			labelledOK = true
		}
	}
	if !labelledOK {
		t.Fatal("Bob's message didn't reach Matrix labelled")
	}

	// Deletes both ways, and a moderator's redaction of Dave's message.
	spam := text(dave, r.ctx, t, room, "buy now")
	byCharlie := text(charlie, r.ctx, t, room, "oops, wrong room")
	gone := r.alice.say(conv, "never mind")
	r.pump()
	goneEv := ""
	for _, e := range matrixMsgs(r.hs, room, aliceMX) {
		if e.Content["body"] == "never mind" {
			goneEv = e.ID
		}
	}
	if _, err := charlie.RedactEvent(r.ctx, room, spam); err != nil {
		t.Fatal(err)
	}
	if _, err := charlie.RedactEvent(r.ctx, room, byCharlie); err != nil {
		t.Fatal(err)
	}
	r.alice.must("DELETE", "/messages/"+gone.ID, nil, nil)
	r.pump()
	for _, m := range r.alice.history(conv) {
		if m.Origin != nil && (m.Origin.RemoteID == spam.String() || m.Origin.RemoteID == byCharlie.String()) && !m.Deleted {
			t.Fatalf("redacted on Matrix but not deleted in HCP: %+v", m)
		}
	}
	redacted := false
	for _, e := range eventsOfType(r.hs, room, "m.room.redaction", aliceMX) {
		if e.Redacts == goneEv || e.Content["redacts"] == goneEv {
			redacted = true
		}
	}
	if !redacted {
		t.Fatal("Alice's delete didn't redact on Matrix")
	}

	// No echoes: every Matrix message is in HCP once, and vice versa.
	r.pump()
	seen := map[string]int{}
	for _, m := range r.alice.history(conv) {
		if m.Origin != nil {
			seen[m.Origin.RemoteID]++
		}
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("Matrix event %s is in HCP %d times", k, n)
		}
	}

	// An invitation from a stranger, with Alice's rules holding them as
	// requests: she sees it in Requests, and her account joins only after
	// she accepts.
	r.alice.must("PATCH", "/me/contact-rules", map[string]any{"networks": map[string]any{"matrix": map[string]any{"strangers": "requests", "contacts": false}}}, nil)
	resp2, err := dave.CreateRoom(r.ctx, &mautrix.ReqCreateRoom{Name: "Party", Invite: []id.UserID{aliceMX}})
	if err != nil {
		t.Fatal(err)
	}
	party := resp2.RoomID
	r.pump()
	pconv := r.portalOf(party)
	var reqs []struct {
		Conv hcp.Conversation
		From struct{ Addr string }
	}
	r.alice.must("GET", "/requests", nil, &reqs)
	if pconv == "" || len(reqs) != 1 || reqs[0].Conv.ID != pconv || reqs[0].Conv.Title != "Party" || r.hs.Membership(party.String(), aliceMX) != "invite" {
		t.Fatalf("want a request for Party, got conv %q requests %+v membership %q", pconv, reqs, r.hs.Membership(party.String(), aliceMX))
	}
	r.alice.must("POST", "/requests/"+pconv+"/accept", nil, nil)
	r.pump()
	if r.hs.Membership(party.String(), aliceMX) != "join" {
		t.Fatal("Alice's account didn't join after she accepted")
	}
	text(dave, r.ctx, t, party, "welcome to the party")
	r.pump()
	if m := msgByText(t, r.alice.history(pconv), "welcome to the party"); m.From.Addr != daveG {
		t.Fatalf("after accepting: %+v", m)
	}
	r.alice.say(pconv, "thanks Dave")
	r.pump()
	if out := matrixMsgs(r.hs, party, aliceMX); len(out) != 1 || out[0].Content["body"] != "thanks Dave" {
		t.Fatalf("Alice in the party room: %+v", out)
	}

	// "matrix/charlie:remote.example" in New chat: hcpd asks the bridge,
	// which opens a DM with Charlie and answers with its portal (§10.5).
	// hcpd waits for the answer, so the gateway runs meanwhile.
	// Alice holds Matrix strangers as requests by now, but she asks for
	// this chat herself: the portal names her request ("open"), so her
	// rules don't stop it.
	pollCtx, stopPoll := context.WithCancel(r.ctx)
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		for pollCtx.Err() == nil {
			if err := r.gw.PollHCP(pollCtx, 1); err != nil && pollCtx.Err() == nil {
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
	var dm hcp.Conversation
	errDM := r.alice.call("POST", "/conversations", map[string]any{"target": "matrix/charlie:remote.example"}, &dm)
	err = r.alice.call("POST", "/conversations", map[string]any{"target": "matrix/nobody:remote.example"}, nil)
	err2 := r.alice.call("POST", "/conversations", map[string]any{"target": "matrix/#club:remote.example"}, nil)
	stopPoll()
	<-pumped
	if errDM != nil {
		t.Fatal(errDM)
	}
	if dm.Type != "direct" || len(dm.Bridges) != 1 || dm.Bridges[0].Net != "matrix" {
		t.Fatalf("the DM from New chat: %+v", dm)
	}
	if err == nil || !strings.Contains(err.Error(), "bridge.not_found") {
		t.Fatalf("an unknown Matrix user: %v", err)
	}
	if err2 == nil || !strings.Contains(err2.Error(), "bridge.not_allowed") {
		t.Fatalf("a room alias: %v", err2)
	}
	var dmRoom string
	r.st.View(func(d *store.Data) { dmRoom = d.PortalByConv(dm.ID).RoomID })
	if r.hs.Membership(dmRoom, charlieMX) != "invite" {
		t.Fatal("Charlie wasn't invited to the DM")
	}

	// Alice's chat with her bridge's own user: commands, answered once.
	var chat hcp.Conversation
	r.alice.must("POST", "/conversations", map[string]any{"type": "direct", "members": []string{"*matrix/alice"}}, &chat)
	r.alice.say(chat.ID, "status")
	r.pump()
	if m := r.alice.history(chat.ID); len(m) != 2 || m[1].From.Addr != "*matrix/alice" || !strings.Contains(m[1].Body.Text, "Logged in as "+aliceMX) {
		t.Fatalf("status answer: %+v", m)
	}
	// Bob can't reach Alice's bridge.
	if err := r.bob.call("POST", "/conversations", map[string]any{"type": "direct", "members": []string{"*matrix/alice"}}, nil); err == nil {
		t.Fatal("Bob opened a chat with Alice's bridge")
	}
}
