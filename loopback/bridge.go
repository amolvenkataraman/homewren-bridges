// SPDX-License-Identifier: AGPL-3.0-or-later

// Package loopback is the reference HFCP bridge (spec §10). It bridges to
// Loop, an imaginary network that lives inside the bridge's own process
// (network.go), so every part of the Bridges profile can be exercised and
// read without any real network, account or company.
//
// A bridge belongs to one person at home, its owner (spec §10): it mirrors
// the owner's chats on Loop, acts as the owner and as the people of Loop,
// and sees nothing else of the household.
//
// The shape is the one every bridge has (spec §10.8):
//
//	HFCP feed   ──hfcpLoop──▶  relay to the network, then report msg status;
//	                         answer bridge.open (the owner typed loop/<id>)
//	network    ──loopLoop─▶  bridged user + portal, then send with
//	                         HFCP-Act-As, txn from the remote id, and origin
//
// Both loops read a stream after a stored cursor, and every write is
// idempotent (txn on the HFCP side, a nonce on the network side), so a
// crash at any point is repaired by reading the same events again.
// The bridge keeps no mapping tables: the server remembers each portal's and
// message's remote_id (§10.3–10.4), and Loop remembers the nonce.
package loopback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Features are what the bridge carries to Loop (spec §10.1). Loop has no
// read receipts, so not "read".
var Features = []string{"edit", "delete", "reactions", "replies", "files"}

const maxFile = 10 << 20 // per file, both ways

// Config is the bridge's configuration.
type Config struct {
	HFCPURL     string // the API base, such as https://chat.home.example/v1
	Token       string // the bridge token, hfcp_bridge_…
	StateDir    string // where the cursors (and Loop itself) are kept
	ControlAddr string // optional: serve Loop's remote control here (control.go)
	Log         *log.Logger
	HTTP        *http.Client
}

// Bridge is one running bridge.
type Bridge struct {
	cfg  Config
	hfcp *hfcpClient
	Loop *Network
	self hfcpBridge
	log  *log.Logger

	mu     sync.Mutex
	saveMu sync.Mutex // one writer of bridge.json at a time (both loops save)
	state  struct {
		HFCPCursor int64 `json:"HCPCursor"` // the name existing bridge.json files use
		LoopCursor int64
	}
	portals map[string]string    // Loop chat → HFCP conversation
	chats   map[string]string    // HFCP conversation → Loop chat
	convs   map[string]*hfcpConv // conversations, for display names
}

// New opens the bridge's state; Run starts it.
func New(cfg Config) (*Bridge, error) {
	if cfg.HFCPURL == "" || cfg.Token == "" || cfg.StateDir == "" {
		return nil, errors.New("the HFCP URL, the bridge token and a state directory are required")
	}
	// The token must never cross the network in the clear.
	if u, err := url.Parse(cfg.HFCPURL); err != nil || (u.Scheme != "https" &&
		!(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"))) {
		return nil, errors.New("the HFCP URL must be https (plain http only to this machine, for testing)")
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	if cfg.Log == nil {
		cfg.Log = log.Default()
	}
	if cfg.HTTP == nil {
		cfg.HTTP = http.DefaultClient
	}
	loop, err := OpenNetwork(filepath.Join(cfg.StateDir, "loop.json"))
	if err != nil {
		return nil, err
	}
	b := &Bridge{cfg: cfg, Loop: loop, log: cfg.Log,
		hfcp:    &hfcpClient{base: strings.TrimRight(cfg.HFCPURL, "/"), token: cfg.Token, http: cfg.HTTP},
		portals: map[string]string{}, chats: map[string]string{}, convs: map[string]*hfcpConv{}}
	if data, err := os.ReadFile(b.statePath()); err == nil {
		if err := json.Unmarshal(data, &b.state); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (b *Bridge) statePath() string { return filepath.Join(b.cfg.StateDir, "bridge.json") }

func (b *Bridge) saveState() error {
	b.saveMu.Lock()
	defer b.saveMu.Unlock()
	b.mu.Lock()
	data, _ := json.Marshal(&b.state)
	b.mu.Unlock()
	tmp := b.statePath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.statePath())
}

// Run bridges until ctx ends or something fatal happens.
func (b *Bridge) Run(ctx context.Context) error {
	// Who am I? The server says: network name, owner, own user, device.
	if err := b.hfcp.do(ctx, "GET", "/bridge", "", nil, &b.self); err != nil {
		return fmt.Errorf("hfcp: %w", err)
	}
	// What it carries, and that it relays other household members'
	// messages labelled with their names (§10.6).
	if err := b.hfcp.do(ctx, "PATCH", "/bridge", "", map[string]any{"features": Features, "relays_household": true}, &b.self); err != nil {
		return fmt.Errorf("hfcp: declaring features: %w", err)
	}
	if b.state.HFCPCursor == 0 {
		// A new bridge relays what's new, not the past.
		var s struct {
			Seq int64 `json:"seq"`
		}
		if err := b.hfcp.do(ctx, "GET", "/sync?limit=1", "", nil, &s); err != nil {
			return err
		}
		b.state.HFCPCursor = s.Seq
		if err := b.saveState(); err != nil {
			return err
		}
	}
	// Find the portals of chats already linked (the server remembers them).
	for _, chat := range b.Loop.Chats() {
		var c hfcpConv
		err := b.hfcp.do(ctx, "GET", "/bridge/conversations?remote_id="+url.QueryEscape(chat), "", nil, &c)
		if err == nil {
			b.remember(chat, c.ID)
		} else if !isCode(err, "not_found") {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 3)
	if b.cfg.ControlAddr != "" {
		go func() { errs <- serveControl(ctx, b, b.cfg.ControlAddr) }()
	}
	go func() { errs <- b.loopLoop(ctx) }()
	go func() { errs <- b.hfcpLoop(ctx) }()
	b.log.Printf("bridging %s to Loop for %s", b.self.Net, b.self.Owner)
	return <-errs
}

func (b *Bridge) remember(chat, conv string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.portals[chat], b.chats[conv] = conv, chat
}

func (b *Bridge) portal(chat string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.portals[chat]
}

func (b *Bridge) chatOf(conv string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.chats[conv]
}

// retry runs fn until it succeeds or the error is not worth retrying.
// Network trouble and server errors are retried; protocol refusals are
// logged and skipped, so one bad event can't stop the bridge.
func (b *Bridge) retry(ctx context.Context, what string, fn func() error) error {
	for wait := 500 * time.Millisecond; ; wait = min(wait*2, 30*time.Second) {
		err := fn()
		var he *HFCPError
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &he) && he.Status == 401:
			return fmt.Errorf("the server refused the bridge token: %w", err)
		case errors.As(err, &he) && he.Status < 500:
			b.log.Printf("%s: %v (skipped)", what, err)
			return nil
		}
		b.log.Printf("%s: %v (retrying)", what, err)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ===== Loop → HFCP =====

func (b *Bridge) loopLoop(ctx context.Context) error {
	for {
		evs, err := b.Loop.Events(ctx, int(b.state.LoopCursor))
		if err != nil {
			return err
		}
		for _, e := range evs {
			if err := b.retry(ctx, "loop "+e.Kind+" "+e.Message, func() error { return b.fromLoop(ctx, e) }); err != nil {
				return err
			}
			b.mu.Lock()
			b.state.LoopCursor = int64(e.Seq)
			b.mu.Unlock()
			if err := b.saveState(); err != nil {
				return err
			}
		}
	}
}

func (b *Bridge) fromLoop(ctx context.Context, e Event) error {
	if e.Kind == "chat" {
		_, err := b.link(ctx, e.Chat, "")
		return err
	}
	conv := b.portal(e.Chat)
	if conv == "" {
		return nil // not a chat the owner's account is in
	}
	switch e.Kind {
	case "join":
		addr, err := b.addrOf(ctx, e.User)
		if err != nil {
			return err
		}
		// Acting as the owner, who keeps the portal's members (§10.4).
		return b.hfcp.do(ctx, "POST", "/conversations/"+conv+"/members", b.self.Owner, map[string]string{"addr": addr}, nil)
	case "leave":
		addr, err := b.addrOf(ctx, e.User)
		if err != nil {
			return err
		}
		// Addresses contain "/": always escape them in a path.
		err = b.hfcp.do(ctx, "DELETE", "/conversations/"+conv+"/members/"+url.PathEscape(addr), b.self.Owner, nil, nil)
		if isCode(err, "not_found") {
			return nil
		}
		return err
	case "message":
		m, ok := b.Loop.Message(e.Message)
		if !ok {
			return nil
		}
		return b.sendIn(ctx, conv, m)
	}
	// Edits, deletes and reactions act on an HFCP message the server finds
	// by its remote id.
	id, err := b.hfcpID(ctx, conv, e.Message)
	if err != nil || id == "" {
		return err
	}
	who, err := b.addrOf(ctx, e.User)
	if err != nil {
		return err
	}
	switch e.Kind {
	case "edit":
		m, _ := b.Loop.Message(e.Message)
		return b.hfcp.do(ctx, "PATCH", "/messages/"+id, who, map[string]any{"body": map[string]string{"text": m.Text}}, nil)
	case "delete":
		err = b.hfcp.do(ctx, "DELETE", "/messages/"+id, who, nil, nil)
	case "react":
		err = b.hfcp.do(ctx, "PUT", "/messages/"+id+"/reactions/"+url.PathEscape(e.Key), who, nil, nil)
	case "unreact":
		err = b.hfcp.do(ctx, "DELETE", "/messages/"+id+"/reactions/"+url.PathEscape(e.Key), who, nil, nil)
	}
	if isCode(err, "not_found") {
		return nil // already gone
	}
	return err
}

// addrOf is the HFCP address for a Loop account: the owner, for the
// owner's own account, or else the bridged user "loop/<id>" (§10.3), made or
// refreshed here.
func (b *Bridge) addrOf(ctx context.Context, id string) (string, error) {
	u, ok := b.Loop.User(id)
	if !ok {
		return "", fmt.Errorf("no Loop user %q", id)
	}
	if u.Account != "" && u.Account == b.self.Owner {
		return b.self.Owner, nil
	}
	// Loop ids are already lowercase [a-z0-9-], so the address is simply
	// the id after the network's name. Bridged users are shared by every
	// Loop bridge on the server: the last one to set the name wins.
	addr := b.self.Net + "/" + id
	err := b.hfcp.do(ctx, "PUT", "/bridge/users/"+url.PathEscape(addr), "", map[string]string{
		"display_name": u.Name, "remote_id": id, "remote": "loop:" + id}, nil)
	return addr, err
}

// link makes (or finds) the portal for a chat the owner's account is in,
// and imports what was said there before (§10.4 backfill). It returns the
// portal's id. open is the bridge.open request it answers, if any.
func (b *Bridge) link(ctx context.Context, id, open string) (string, error) {
	chat, ok := b.Loop.Chat(id)
	if !ok || !chat.Linked {
		return "", nil
	}
	members := []string{}
	for _, m := range chat.Members {
		addr, err := b.addrOf(ctx, m)
		if err != nil {
			return "", err
		}
		if addr != b.self.Owner { // the owner is always a member
			members = append(members, addr)
		}
	}
	// A direct chat is a direct portal: the owner and one bridged user.
	in := map[string]any{"type": "group", "title": chat.Title, "members": members, "remote_id": chat.ID}
	if chat.Direct != "" {
		in = map[string]any{"type": "direct", "members": members, "remote_id": chat.ID}
	}
	// Opened by the owner from home: naming the request tells the server
	// the owner asked, so their rules for strangers don't hold it as a
	// request (§10.5). Every bridge must send it when answering bridge.open.
	if open != "" {
		in["open"] = open
	}
	// The same remote_id again returns the same portal, so this is safe
	// to repeat.
	var c hfcpConv
	if err := b.hfcp.do(ctx, "POST", "/bridge/conversations", "", in, &c); err != nil {
		return "", err
	}
	b.remember(chat.ID, c.ID)
	var batch []map[string]any
	for _, m := range b.Loop.Messages(chat.ID) {
		if !m.History || m.Deleted {
			continue
		}
		in, err := b.message(ctx, c.ID, m)
		if err != nil {
			return "", err
		}
		if in == nil {
			continue
		}
		in["as"], _ = b.addrOf(ctx, m.From)
		delete(in, "reply_to") // the batch can't point into itself
		batch = append(batch, in)
	}
	for len(batch) > 0 {
		n := min(len(batch), 100)
		err := b.hfcp.do(ctx, "POST", "/bridge/conversations/"+c.ID+"/import", "", map[string]any{"messages": batch[:n]}, nil)
		if isCode(err, "conflict.import") {
			break // live messages came first (a restart after linking): the past stays on Loop
		}
		if err != nil {
			return "", err
		}
		batch = batch[n:]
	}
	return c.ID, nil
}

// message builds a send (or import) for a Loop message: a txn and origin
// from its id, its time, its reply and its files.
func (b *Bridge) message(ctx context.Context, conv string, m Message) (map[string]any, error) {
	in := map[string]any{
		"txn":    "loop:" + m.ID, // a retry, or a replay after a crash, returns the original
		"origin": hfcpOrigin{Net: b.self.Net, RemoteID: m.ID, RemoteFrom: m.From},
		"sent":   m.Sent,
	}
	if m.ReplyTo != "" {
		if id, err := b.hfcpID(ctx, conv, m.ReplyTo); err != nil {
			return nil, err
		} else if id != "" {
			in["reply_to"] = id
		}
	}
	var files []hfcpFile
	for _, f := range m.Files {
		id, err := b.hfcp.upload(ctx, f.Data, f.Mime)
		if err != nil {
			return nil, err
		}
		files = append(files, hfcpFile{ID: id, Name: f.Name})
	}
	switch {
	case m.Text != "":
		in["type"], in["body"] = "msg.text", map[string]string{"text": m.Text}
	case len(files) > 0:
		in["type"] = "msg.file"
	default:
		return nil, nil
	}
	if len(files) > 0 {
		in["files"] = files
	}
	return in, nil
}

func (b *Bridge) sendIn(ctx context.Context, conv string, m Message) error {
	in, err := b.message(ctx, conv, m)
	if err != nil || in == nil {
		return err
	}
	who, err := b.addrOf(ctx, m.From)
	if err != nil {
		return err
	}
	return b.hfcp.do(ctx, "POST", "/conversations/"+conv+"/messages", who, in, nil)
}

// hfcpID finds the HFCP message for a Loop message; "" if there is none.
// The server knows both directions: remote ids of messages that came from
// Loop, and those the bridge reported with "sent" (sendOut).
func (b *Bridge) hfcpID(ctx context.Context, conv, loopID string) (string, error) {
	var m hfcpMessage
	err := b.hfcp.do(ctx, "GET", "/bridge/messages?conv="+url.QueryEscape(conv)+"&remote_id="+url.QueryEscape(loopID), "", nil, &m)
	if isCode(err, "not_found") {
		return "", nil
	}
	return m.ID, err
}

// ===== Opening a chat from home (§10.5) =====

// open answers a bridge.open: the owner typed loop/<target> in New chat.
// A Loop user's id opens the direct chat with them, a group chat's id
// joins it; either way the answer names the portal. Anything else is
// bridge.not_found. homewren waits for the answer, so this must be quick.
func (b *Bridge) open(ctx context.Context, data json.RawMessage) error {
	var o struct {
		ID        string    `json:"id"`
		Target    string    `json:"target"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(data, &o); err != nil {
		return err
	}
	if time.Now().After(o.ExpiresAt) {
		return nil // the person already had an answer (a replay after a restart)
	}
	answer := map[string]any{}
	fail := func(code, msg string) {
		answer["error"] = map[string]string{"code": code, "message": msg}
	}
	target := strings.ToLower(strings.TrimSpace(o.Target))
	if u, ok := b.Loop.User(target); ok && u.Account == b.self.Owner {
		fail("bridge.not_allowed", "That is your own Loop account.")
	} else if chat, ok, err := b.Loop.Open(target); err != nil {
		return err
	} else if !ok {
		fail("bridge.not_found", "Nobody and no chat on Loop is called "+o.Target+".")
	} else if conv, err := b.link(ctx, chat.ID, o.ID); err != nil {
		var he *HFCPError
		if !errors.As(err, &he) || he.Status >= 500 {
			return err // retried
		}
		fail(he.Code, he.Message) // such as reach.denied: the owner's rules refuse them
	} else {
		answer["conv"] = conv
	}
	err := b.hfcp.do(ctx, "POST", "/bridge/opens/"+url.PathEscape(o.ID), "", answer, nil)
	if isCode(err, "not_found") {
		return nil // expired meanwhile
	}
	return err
}

// ===== HFCP → Loop =====

func (b *Bridge) hfcpLoop(ctx context.Context) error {
	for {
		var feed struct {
			Next   int64       `json:"next"`
			Events []hfcpEvent `json:"events"`
		}
		after := b.state.HFCPCursor
		err := b.hfcp.do(ctx, "GET", fmt.Sprintf("/events?after=%d&timeout=30", after), "", nil, &feed)
		if err != nil {
			var he *HFCPError
			if ctx.Err() != nil {
				return ctx.Err()
			} else if errors.As(err, &he) && he.Status == 401 {
				return fmt.Errorf("the server refused the bridge token: %w", err)
			}
			b.log.Printf("hfcp events: %v", err)
			select {
			case <-time.After(2 * time.Second):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		for _, ev := range feed.Events {
			if err := b.retry(ctx, "hfcp "+ev.Type, func() error { return b.fromHFCP(ctx, ev) }); err != nil {
				return err
			}
		}
		if feed.Next > after {
			b.mu.Lock()
			b.state.HFCPCursor = feed.Next
			b.mu.Unlock()
			if err := b.saveState(); err != nil {
				return err
			}
		}
	}
}

// echo reports messages the bridge itself put into HFCP: everything it
// sends carries its device (§10.2), and its network's origin.
func (b *Bridge) echo(m *hfcpMessage) bool {
	return m.From.Device == b.self.Device || (m.Origin != nil && m.Origin.Net == b.self.Net)
}

// bridged reports whether an address is one of Loop's people at home.
func (b *Bridge) bridged(addr string) bool { return strings.HasPrefix(addr, b.self.Net+"/") }

func (b *Bridge) fromHFCP(ctx context.Context, ev hfcpEvent) error {
	chat := b.chatOf(ev.Conv)
	switch ev.Type {
	case "bridge.open":
		return b.open(ctx, ev.Data)
	case "bridge.request":
		// The owner answered a chat that began as an invitation (§10.4).
		// Loop has no invitations, so it never asks.
		return nil
	case "member.added", "member.removed", "conv.updated":
		b.mu.Lock()
		delete(b.convs, ev.Conv)
		b.mu.Unlock()
		return nil
	case "msg.new", "msg.edited":
		var m hfcpMessage
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return err
		}
		if chat == "" || b.echo(&m) || m.Deleted {
			return nil
		}
		if ev.Type == "msg.new" {
			return b.sendOut(ctx, ev.Conv, chat, &m)
		}
		if lm, ok := b.Loop.ByNonce(m.ID); ok && m.Body != nil {
			return b.Loop.BridgeEdit(lm.ID, m.Body.Text)
		}
	case "msg.deleted":
		var m hfcpMessage
		json.Unmarshal(ev.Data, &m)
		if lm, ok := b.Loop.ByNonce(m.ID); ok && chat != "" {
			return b.Loop.BridgeDelete(lm.ID)
		}
		// A Loop message deleted at home: the server has purged it, origin
		// and all, so the bridge can't name it. Apps say a remote copy may
		// remain (§10.6).
	case "reaction.added", "reaction.removed":
		var r struct{ Message, Key, Addr string }
		json.Unmarshal(ev.Data, &r)
		if chat == "" || b.bridged(r.Addr) {
			return nil
		}
		loopID, err := b.loopID(ctx, r.Message)
		if err != nil || loopID == "" {
			return err
		}
		who := r.Addr + " (HFCP)"
		if u, ok := b.ownAccount(r.Addr); ok {
			who = u.ID // the owner's own account; an echo of theirs is a no-op
		}
		return b.Loop.BridgeReact(loopID, who, r.Key, ev.Type == "reaction.added")
	}
	return nil
}

// loopID is the Loop message an HFCP message stands for, if any.
func (b *Bridge) loopID(ctx context.Context, hfcpID string) (string, error) {
	if lm, ok := b.Loop.ByNonce(hfcpID); ok {
		return lm.ID, nil
	}
	var m hfcpMessage
	switch err := b.hfcp.do(ctx, "GET", "/messages/"+url.PathEscape(hfcpID), "", nil, &m); {
	case isCode(err, "not_found"):
		return "", nil
	case err != nil:
		return "", err
	case m.Origin == nil || m.Origin.Net != b.self.Net:
		return "", nil // a household message the bridge never relayed
	}
	return m.Origin.RemoteID, nil
}

// ownAccount finds the owner's own Loop account, for addr. Nobody else
// at home has one: the bridge never acts as anyone but its owner.
func (b *Bridge) ownAccount(addr string) (User, bool) {
	if addr != b.self.Owner {
		return User{}, false
	}
	return b.Loop.UserByAccount(addr)
}

// sendOut relays a message from home to Loop and reports the outcome
// (§10.4 delivery status). The owner's goes out as their own Loop account
// when they have one. Everyone else's, other household members' included
// (labelled relay, §10.6), is posted by the bridge labelled with the
// sender's display name.
func (b *Bridge) sendOut(ctx context.Context, conv, chat string, m *hfcpMessage) error {
	out := Message{Chat: chat, From: "bridge", Name: b.name(ctx, conv, m.From.Addr)}
	if u, ok := b.ownAccount(m.From.Addr); ok {
		out.From, out.Name = u.ID, ""
	}
	if m.Body != nil {
		out.Text = m.Body.Text
	}
	if m.ReplyTo != nil {
		id, err := b.loopID(ctx, *m.ReplyTo)
		if err != nil {
			return err
		}
		out.ReplyTo = id
	}
	for _, f := range m.Files {
		data, err := b.hfcp.download(ctx, f.URL, maxFile)
		if err != nil {
			return b.status(ctx, m.ID, "failed", f.Name+": "+err.Error(), "")
		}
		out.Files = append(out.Files, File{Name: f.Name, Mime: f.Mime, Data: data})
	}
	lm, err := b.Loop.BridgePost(out, m.ID)
	if err != nil {
		return b.status(ctx, m.ID, "failed", err.Error(), "")
	}
	// "sent" with Loop's id: the server remembers it for GET /bridge/messages.
	return b.status(ctx, m.ID, "sent", "", lm.ID)
}

func (b *Bridge) status(ctx context.Context, msg, status, reason, remoteID string) error {
	body := map[string]any{"status": status}
	if reason != "" {
		body["reason"] = reason
	}
	if remoteID != "" {
		body["remote_id"] = remoteID
	}
	return b.hfcp.do(ctx, "POST", "/bridge/messages/"+url.PathEscape(msg)+"/status", "", body, nil)
}

// name is a member's display name, for messages the bridge posts for them.
func (b *Bridge) name(ctx context.Context, conv, addr string) string {
	b.mu.Lock()
	c := b.convs[conv]
	b.mu.Unlock()
	if c == nil {
		c = &hfcpConv{}
		if err := b.hfcp.do(ctx, "GET", "/conversations/"+conv, "", nil, c); err != nil {
			return addr
		}
		b.mu.Lock()
		b.convs[conv] = c
		b.mu.Unlock()
	}
	for _, m := range c.Members {
		if m.Addr == addr {
			return m.DisplayName
		}
	}
	return addr
}
