// SPDX-License-Identifier: AGPL-3.0-or-later

// Package conformance checks that a bridge behaves as spec §10 says,
// against a real homewren. See README.md for how to point it at a bridge.
package conformance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The remote control's message (README.md).
type rmsg struct {
	ID        string              `json:"id"`
	Chat      string              `json:"chat"`
	From      string              `json:"from"`
	Name      string              `json:"name"`
	Text      string              `json:"text"`
	ReplyTo   string              `json:"reply_to,omitempty"`
	Files     []rfile             `json:"files,omitempty"`
	Edited    bool                `json:"edited"`
	Deleted   bool                `json:"deleted"`
	Reactions map[string][]string `json:"reactions,omitempty"`
}

type rfile struct {
	Name string `json:"name"`
	Mime string `json:"mime"`
	Data []byte `json:"data"`
}

// An HFCP message, as a person's app sees it.
type hmsg struct {
	ID   string `json:"id"`
	N    int64  `json:"n"`
	From struct {
		Addr string `json:"addr"`
	} `json:"from"`
	Body *struct {
		Text string `json:"text"`
	} `json:"body"`
	ReplyTo *string `json:"reply_to"`
	Files   []struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	} `json:"files"`
	Origin *struct {
		Net      string `json:"net"`
		RemoteID string `json:"remote_id"`
		Imported bool   `json:"imported"`
	} `json:"origin"`
	Edited    bool                `json:"edited"`
	Deleted   bool                `json:"deleted"`
	Reactions map[string][]string `json:"reactions"`
}

func (m hmsg) text() string {
	if m.Body == nil {
		return ""
	}
	return m.Body.Text
}

type conv struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Title    *string  `json:"title"`
	Request  string   `json:"request"`
	Tier     string   `json:"tier"`
	Features []string `json:"features"`
	Security struct {
		Level   string `json:"level"`
		Parties []struct {
			Kind string `json:"kind"`
		} `json:"parties"`
	} `json:"security"`
	Members []struct {
		Addr        string `json:"addr"`
		DisplayName string `json:"display_name"`
		Kind        string `json:"kind"`
	} `json:"members"`
	Bridges []struct {
		Net string `json:"net"`
	} `json:"bridges"`
}

type suite struct {
	t        *testing.T
	base     string
	alice    *person
	bob      *person
	bridge   struct{ ID, Net, Name, Owner, User string }
	token    string
	features []string
	unknown  string            // a target that is well-formed but names nobody (/remote/info)
	targets  map[string]string // remote-control user id → its target (text after "<net>/")
	r        *remote
	proc     *proc
	logs     string
	argv     []string
	environ  []string
	n        int
}

func (s *suite) has(f string) bool { return slices.Contains(s.features, f) }

// bridged reports whether addr is a bridged user of the bridge's network.
func (s *suite) bridged(addr string) bool { return strings.HasPrefix(addr, s.bridge.Net+"/") }

// asBridge is the bridge's own token, acting as actAs when set.
func (s *suite) asBridge(t *testing.T, actAs string) *person {
	return &person{t: t, base: s.base, token: s.token, actAs: actAs}
}

// user makes someone on the remote network and remembers their target.
func (s *suite) user(id, name, account string) {
	in := map[string]any{"id": id, "name": name}
	if account != "" {
		in["account"] = account
	}
	var out struct{ Target string }
	s.r.must("POST", "/remote/users", in, &out)
	if out.Target == "" {
		s.t.Fatalf("POST /remote/users %s answered no target", id)
	}
	s.targets[id] = out.Target
}

// need skips a check the bridge doesn't declare.
func (s *suite) need(t *testing.T, fs ...string) {
	for _, f := range fs {
		if !s.has(f) {
			t.Skipf("the bridge doesn't declare %q", f)
		}
	}
}

func (s *suite) startBridge(t *testing.T) {
	s.proc = start(t, s.logs, "bridge", s.argv, s.environ)
	waitHTTP(t, "the bridge's remote control", s.r.base+"/remote/info", s.proc)
}

// target is a bridge to check and how to register it.
type target struct {
	argv                []string
	net, name           string
	federated           bool
	reaches, overrideFs []string
}

// TestConformance checks the bridge in BRIDGE_CMD (README.md), or by
// default the reference loopback bridge.
func TestConformance(t *testing.T) {
	tg := target{argv: bridgeCmd, net: env("BRIDGE_NET", "loop"), name: env("BRIDGE_NAME", "Loop"),
		federated: os.Getenv("BRIDGE_FEDERATED") == "true"}
	if v := os.Getenv("BRIDGE_REACHES"); v != "" {
		tg.reaches = strings.Split(v, ",")
	}
	if v := os.Getenv("BRIDGE_FEATURES"); v != "" {
		tg.overrideFs = strings.Split(v, ",")
	}
	run(t, tg)
}

// TestConformanceDiscord checks the Discord bridge against its fake
// Discord, through its adapter (../discord/cmd/homewren-discord-conformance).
func TestConformanceDiscord(t *testing.T) {
	if os.Getenv("BRIDGE_CMD") != "" {
		t.Skip("BRIDGE_CMD names another bridge")
	}
	if discordErr != nil {
		t.Fatal(discordErr)
	}
	run(t, target{argv: []string{discordBin}, net: "discord", name: "Discord",
		reaches: []string{"discord.com", "gateway.discord.gg", "cdn.discordapp.com"}})
}

func run(t *testing.T, tg target) {
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("DATABASE_URL is not set")
	}
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	s := &suite{t: t, logs: t.TempDir(), targets: map[string]string{}}
	s.base = startHomewren(t)
	s.alice = login(t, s.base, "alice", "alice-password")
	s.bob = register(t, s.base, "bob")

	// Registration (§10.1): the admin sets the bridge up for Alice, its one
	// owner, and gets its token once. Admin-created bridges are approved,
	// refused hosts or not.
	var reg struct {
		Bridge struct{ ID, Net, Name, Owner, User string }
		Token  string
	}
	s.alice.must("POST", "/admin/bridges", map[string]any{"owner": "alice", "net": tg.net,
		"name": tg.name, "federated": tg.federated, "reaches": tg.reaches}, &reg)
	s.bridge, s.token = reg.Bridge, reg.Token
	if !strings.HasPrefix(reg.Token, "hfcp_bridge_") || s.bridge.Owner != "alice" || s.bridge.User != "*"+tg.net+"/alice" {
		t.Fatalf("registration: owner %q, user %q", s.bridge.Owner, s.bridge.User)
	}

	s.r = &remote{t: t, base: fmt.Sprintf("http://127.0.0.1:%d", port(t))}
	s.argv = tg.argv
	s.environ = append(os.Environ(), "HOMEWREN_URL="+s.base, "HOMEWREN_BRIDGE_TOKEN="+reg.Token,
		"BRIDGE_STATE_DIR="+filepath.Join(t.TempDir(), "state"), "REMOTE_CONTROL_ADDR="+strings.TrimPrefix(s.r.base, "http://"))
	s.startBridge(t)
	t.Cleanup(func() {
		s.proc.kill()
		if t.Failed() {
			t.Logf("bridge log:\n%s", s.proc.tail())
		}
	})
	var info struct {
		Name          string   `json:"name"`
		Features      []string `json:"features"`
		UnknownTarget string   `json:"unknown_target"`
	}
	s.r.must("GET", "/remote/info", nil, &info)
	s.features, s.unknown = info.Features, info.UnknownTarget
	if s.unknown == "" {
		s.unknown = "unknown-target-1"
	}
	if tg.overrideFs != nil {
		s.features = tg.overrideFs
	}
	t.Logf("bridge %q declares %v", info.Name, s.features)

	// The people on the other network.
	s.user("charlie", "Charlie", "")
	s.user("dave", "Dave", "")
	if s.has("act_as") {
		s.user("alice-acct", "Alice", "alice") // Alice's own account on the network
	}

	for _, c := range []struct {
		name string
		fn   func(*suite, *testing.T)
	}{
		{"registration", (*suite).registration},
		{"portal and lock", (*suite).portalAndLock},
		{"remote messages", (*suite).remoteMessages},
		{"messages to the remote network", (*suite).outgoing},
		{"act as", (*suite).actAs},
		{"owner scoping", (*suite).ownerScoping},
		{"open-chat", (*suite).openChat},
		{"labelled relay", (*suite).labels},
		{"members", (*suite).members},
		{"replies", (*suite).replies},
		{"edits", (*suite).edits},
		{"deletes", (*suite).deletes},
		{"reactions", (*suite).reactions},
		{"files", (*suite).files},
		{"status", (*suite).status},
		{"import", (*suite).importHistory},
		{"rate limits", (*suite).rateLimits},
		{"restart and replay", (*suite).restart},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The shared clients report failures to the check that's running.
			s.r.t, s.alice.t, s.bob.t = t, t, t
			defer func() { s.r.t, s.alice.t, s.bob.t = s.t, s.t, s.t }()
			c.fn(s, t)
		})
	}
}

// --- helpers ---

// chat makes a remote chat with Alice's account in it and waits for its portal.
func (s *suite) chat(t *testing.T, title string, history []map[string]any) (string, conv) {
	t.Helper()
	s.n++
	id := fmt.Sprintf("chat-%d", s.n)
	members := []string{"charlie"}
	if s.has("act_as") {
		members = append(members, "alice-acct")
	}
	body := map[string]any{"id": id, "title": title, "members": members}
	if history != nil {
		body["history"] = history
	}
	s.r.must("POST", "/remote/chats", body, nil)
	var c conv
	waitFor(t, "the portal "+title, func() bool {
		var list []conv
		s.alice.must("GET", "/conversations", nil, &list)
		for _, x := range list {
			if x.Title != nil && strings.Contains(*x.Title, title) {
				c = x
				return true
			}
		}
		return false
	})
	return id, c
}

func (s *suite) history(id string) []hmsg {
	var page struct{ Messages []hmsg }
	s.alice.must("GET", "/conversations/"+id+"/messages?limit=200", nil, &page)
	return page.Messages
}

// one waits for exactly one HFCP message with this text, and returns it.
func (s *suite) one(t *testing.T, convID, text string) hmsg {
	t.Helper()
	var got []hmsg
	waitFor(t, "HFCP message "+text, func() bool {
		got = got[:0]
		for _, m := range s.history(convID) {
			if m.text() == text {
				got = append(got, m)
			}
		}
		return len(got) > 0
	})
	if len(got) != 1 {
		t.Fatalf("%q arrived %d times", text, len(got))
	}
	return got[0]
}

func (s *suite) remoteMsgs(chat string) []rmsg {
	var ms []rmsg
	s.r.must("GET", "/remote/chats/"+chat+"/messages", nil, &ms)
	return ms
}

// rone waits for exactly one remote message matching ok.
func (s *suite) rone(t *testing.T, chat, what string, ok func(rmsg) bool) rmsg {
	t.Helper()
	var got []rmsg
	waitFor(t, "remote message "+what, func() bool {
		got = got[:0]
		for _, m := range s.remoteMsgs(chat) {
			if ok(m) {
				got = append(got, m)
			}
		}
		return len(got) > 0
	})
	if len(got) != 1 {
		t.Fatalf("%s arrived %d times on the remote network", what, len(got))
	}
	return got[0]
}

func hasText(text string) func(rmsg) bool {
	return func(m rmsg) bool { return strings.Contains(m.Text, text) }
}

func (s *suite) post(chat, from, text string, extra map[string]any) rmsg {
	in := map[string]any{"chat": chat, "from": from, "text": text}
	for k, v := range extra {
		in[k] = v
	}
	var m rmsg
	s.r.must("POST", "/remote/messages", in, &m)
	return m
}

func (s *suite) say(convID, text string, extra map[string]any) hmsg {
	s.n++
	in := map[string]any{"txn": fmt.Sprintf("conf-%d", s.n), "type": "msg.text", "body": map[string]string{"text": text}}
	for k, v := range extra {
		in[k] = v
	}
	var m hmsg
	s.alice.must("POST", "/conversations/"+convID+"/messages", in, &m)
	return m
}

func (s *suite) cursor() int64 {
	var sy struct{ Seq int64 }
	s.alice.must("GET", "/sync?limit=1", nil, &sy)
	return sy.Seq
}

// statusOf waits for a msg.status report for a message in Alice's feed.
func (s *suite) statusOf(t *testing.T, after int64, msgID string) (string, string) {
	t.Helper()
	var status, reason string
	waitFor(t, "msg.status for "+msgID, func() bool {
		var feed struct {
			Events []struct {
				Type string
				Data json.RawMessage
			}
		}
		s.alice.must("GET", fmt.Sprintf("/events?after=%d", after), nil, &feed)
		for _, e := range feed.Events {
			var d struct{ Message, Status, Reason string }
			json.Unmarshal(e.Data, &d)
			if e.Type == "msg.status" && d.Message == msgID {
				status, reason = d.Status, d.Reason
				return true
			}
		}
		return false
	})
	return status, reason
}

// --- the checks ---

func (s *suite) registration(t *testing.T) {
	var list []struct {
		ID       string
		Features []string
		Owner    string
		User     string
	}
	s.alice.must("GET", "/admin/bridges", nil, &list)
	if len(list) != 1 || list[0].ID != s.bridge.ID || len(list[0].Features) == 0 || list[0].Owner != "alice" {
		t.Fatalf("admin list: %+v", list)
	}
	// The bridge learns who it works for from GET /bridge.
	var self struct{ ID, Net, Owner, User, Device string }
	s.asBridge(t, "").must("GET", "/bridge", nil, &self)
	if self.ID != s.bridge.ID || self.Owner != "alice" || self.Net != s.bridge.Net || self.Device == "" {
		t.Fatalf("GET /bridge: %+v", self)
	}
	// Only an admin sets one up for someone else; the bridge's own token can't use admin endpoints.
	if _, err := s.bob.call("POST", "/admin/bridges", map[string]any{"owner": "bob", "net": "x", "name": "X", "federated": false}, nil); err == nil {
		t.Fatal("a non-admin set up a bridge through the admin endpoint")
	}
	if st, _ := s.asBridge(t, "").call("GET", "/admin/bridges", nil, nil); st != 403 {
		t.Fatalf("bridge token on admin endpoints: %d", st)
	}
	// Usernames never contain "/" or "*" (§3.1), so nobody can sign up as
	// a bridged user or a bridge's own user.
	anon := &person{t: t, base: s.base}
	for _, name := range []string{s.bridge.Net + "/dave", "*" + s.bridge.Net + "/dave", "*dave"} {
		st, code := anon.refused("POST", "/auth/register", map[string]string{"username": name,
			"password": "dave-password-1", "display_name": "Dave"})
		if st != 400 || code != "bad_request" {
			t.Fatalf("signing up as %q: %d %s", name, st, code)
		}
	}
}

func (s *suite) portalAndLock(t *testing.T) {
	_, c := s.chat(t, "Lock check", nil)
	if c.Tier != "external" || len(c.Bridges) == 0 || c.Bridges[0].Net != s.bridge.Net {
		t.Fatalf("portal: tier %q bridges %+v", c.Tier, c.Bridges)
	}
	if !slices.Contains([]string{"platform", "middleman", "compromised"}, c.Security.Level) {
		t.Fatalf("a bridged conversation's lock is %q", c.Security.Level)
	}
	party := false
	for _, p := range c.Security.Parties {
		party = party || p.Kind == "bridge"
	}
	if !party {
		t.Fatalf("no bridge party: %+v", c.Security)
	}
	// Features are narrowed to what the bridge carries; read markers only if it does.
	var list []struct{ Features []string }
	s.alice.must("GET", "/admin/bridges", nil, &list)
	for _, f := range c.Features {
		if f != "search" && !slices.Contains(list[0].Features, f) {
			t.Fatalf("conversation feature %q isn't one the bridge carries (%v)", f, list[0].Features)
		}
	}
	// Alice's other conversations keep their lock.
	var d conv
	s.alice.must("POST", "/conversations", map[string]any{"type": "direct", "members": []string{"bob"}}, &d)
	if d.Security.Level != "local" || d.Tier == "external" {
		t.Fatalf("a household conversation changed: %+v", d.Security)
	}
}

func (s *suite) remoteMessages(t *testing.T) {
	chat, c := s.chat(t, "Remote messages", nil)
	s.post(chat, "charlie", "Hello from Charlie", nil)
	m := s.one(t, c.ID, "Hello from Charlie")
	if !s.bridged(m.From.Addr) || m.Origin == nil || m.Origin.Net != s.bridge.Net || m.Origin.RemoteID == "" {
		t.Fatalf("remote message: %+v %+v", m, m.Origin)
	}
	// Charlie is a bridged member of the portal (at the latest once he speaks).
	var now conv
	s.alice.must("GET", "/conversations/"+c.ID, nil, &now)
	charlie := false
	for _, m := range now.Members {
		if strings.Contains(m.DisplayName, "Charlie") {
			charlie = m.Kind == "bridged" && s.bridged(m.Addr)
		}
	}
	if !charlie {
		t.Fatalf("Charlie isn't a bridged member: %+v", now.Members)
	}
	// Order is kept.
	for i := range 5 {
		s.post(chat, "charlie", fmt.Sprintf("in order %d", i), nil)
	}
	s.one(t, c.ID, "in order 4")
	var seen []string
	for _, h := range s.history(c.ID) {
		if strings.HasPrefix(h.text(), "in order") {
			seen = append(seen, h.text())
		}
	}
	if strings.Join(seen, ",") != "in order 0,in order 1,in order 2,in order 3,in order 4" {
		t.Fatalf("order: %v", seen)
	}
}

func (s *suite) outgoing(t *testing.T) {
	chat, c := s.chat(t, "Outgoing", nil)
	s.say(c.ID, "Hi from home", nil)
	m := s.rone(t, chat, "Hi from home", hasText("Hi from home"))
	if !strings.Contains(strings.ToLower(m.Name+m.Text), "alice") && m.From != "alice-acct" {
		t.Fatalf("the remote side can't tell it was Alice: %+v", m)
	}
	// The bridge's own echoes don't come back.
	for _, h := range s.history(c.ID) {
		if strings.Contains(h.text(), "Hi from home") && h.From.Addr != "alice" {
			t.Fatalf("echo: %+v", h)
		}
	}
}

func (s *suite) actAs(t *testing.T) {
	s.need(t, "act_as")
	chat, c := s.chat(t, "Act as", nil)
	s.post(chat, "alice-acct", "Sent from Alice's own account", nil)
	m := s.one(t, c.ID, "Sent from Alice's own account")
	if m.From.Addr != "alice" || m.Origin == nil || m.Origin.Net != s.bridge.Net {
		t.Fatalf("acting as Alice: %+v", m)
	}
	s.say(c.ID, "Alice at home", nil)
	if r := s.rone(t, chat, "Alice at home", hasText("Alice at home")); r.From != "alice-acct" {
		t.Fatalf("Alice's message went out as %q, not her account", r.From)
	}
	// Her own message never echoes back.
	if n := strings.Count(fmt.Sprint(s.remoteMsgs(chat)), "Sent from Alice's own account"); n != 1 {
		t.Fatalf("echoed: %d", n)
	}
}

// ownerScoping checks the server's side of one owner (§10.2), whatever the
// bridge: its token sees only Alice's portals, and acts only as Alice and
// the network's people, only in those portals.
func (s *suite) ownerScoping(t *testing.T) {
	chat, portal := s.chat(t, "Scoping", nil)
	s.post(chat, "charlie", "Charlie in the scoping portal", nil)
	charlie := s.one(t, portal.ID, "Charlie in the scoping portal").From.Addr

	br := s.asBridge(t, "")
	var before struct{ Seq int64 }
	br.must("GET", "/sync?limit=1", nil, &before)

	// Bob, at home but not the owner: a chat with Alice, and one of his own.
	var withAlice, own conv
	s.bob.must("POST", "/conversations", map[string]any{"type": "direct", "members": []string{"alice"}}, &withAlice)
	s.bob.must("POST", "/conversations", map[string]any{"type": "group", "title": "Bob's notes", "members": []string{}}, &own)
	for i, c := range []string{withAlice.ID, own.ID} {
		s.bob.must("POST", "/conversations/"+c+"/messages", map[string]any{"txn": fmt.Sprintf("scope-%d", i), "type": "msg.text",
			"body": map[string]string{"text": "Not for the bridge"}}, nil)
	}
	hidden := []string{withAlice.ID, own.ID}

	// Not in its feed, its snapshot or its list, and not found by id.
	for _, path := range []string{fmt.Sprintf("/events?after=%d&timeout=0", before.Seq), "/sync", "/conversations"} {
		st, body, err := br.raw("GET", path, nil)
		if err != nil || st != 200 {
			t.Fatalf("GET %s as the bridge: %d %v", path, st, err)
		}
		for _, id := range hidden {
			if bytes.Contains(body, []byte(id)) {
				t.Fatalf("the bridge's GET %s shows Bob's conversation %s", path, id)
			}
		}
	}
	for _, id := range hidden {
		if st, _ := br.refused("GET", "/conversations/"+id, nil); st != 404 {
			t.Fatalf("GET /conversations/{Bob's} as the bridge: %d, not 404", st)
		}
	}

	say := func(as, conv string) (int, string) {
		s.n++
		return s.asBridge(t, as).refused("POST", "/conversations/"+conv+"/messages", map[string]any{
			"txn": fmt.Sprintf("scope-act-%d", s.n), "type": "msg.text", "body": map[string]string{"text": "should be refused"}})
	}
	// Acting as Bob, even in Alice's portal: he isn't the owner.
	if st, code := say("bob", portal.ID); st != 403 || code != "bridge.act_as" {
		t.Fatalf("acting as Bob: %d %s", st, code)
	}
	// Acting as a bridged user outside its portals.
	if st, code := say(charlie, withAlice.ID); st != 403 || code != "bridge.act_as" {
		t.Fatalf("acting as %s outside a portal: %d %s", charlie, st, code)
	}
	// It can't look people up.
	if st, _ := br.refused("GET", "/lookup?addr=bob", nil); st != 403 {
		t.Fatalf("GET /lookup as the bridge: %d, not 403", st)
	}
	for _, h := range s.history(portal.ID) {
		if h.text() == "should be refused" {
			t.Fatal("a refused act-as send arrived")
		}
	}
}

// openChat: Alice types <net>/<target> in New chat (§10.5), and the bridge
// opens the portal.
func (s *suite) openChat(t *testing.T) {
	s.need(t, "open")
	addr := s.bridge.Net + "/" + s.targets["dave"]

	// Lookup says it goes through her bridge, without asking it.
	var look struct {
		Options []struct {
			Trust     string `json:"trust"`
			Available bool   `json:"available"`
			Bridge    *struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"bridge"`
		} `json:"options"`
	}
	s.alice.must("GET", "/lookup?addr="+url.QueryEscape(addr), nil, &look)
	if len(look.Options) != 1 || look.Options[0].Trust != "bridge" || !look.Options[0].Available || look.Options[0].Bridge == nil ||
		look.Options[0].Bridge.Name != s.bridge.Name || look.Options[0].Bridge.ID != s.bridge.ID {
		t.Fatalf("lookup %s: %+v", addr, look)
	}

	var c conv
	if st, err := s.alice.call("POST", "/conversations", map[string]any{"target": addr}, &c); err != nil || st != 200 {
		t.Fatalf("opening %s: %d %v", addr, st, err)
	}
	dave := ""
	for _, m := range c.Members {
		if m.Kind == "bridged" && s.bridged(m.Addr) && strings.Contains(m.DisplayName, "Dave") {
			dave = m.Addr
		}
	}
	if c.Type != "direct" || dave == "" || len(c.Bridges) == 0 || c.Bridges[0].Net != s.bridge.Net {
		t.Fatalf("opened %s: type %q members %+v bridges %+v", addr, c.Type, c.Members, c.Bridges)
	}
	// Messages flow both ways ("@dave" is the direct chat in the remote control).
	s.post("@dave", "dave", "Dave answers directly", nil)
	if m := s.one(t, c.ID, "Dave answers directly"); m.From.Addr != dave {
		t.Fatalf("Dave's direct message is from %q", m.From.Addr)
	}
	s.say(c.ID, "Alice writes to Dave", nil)
	m := s.rone(t, "@dave", "Alice writes to Dave", hasText("Alice writes to Dave"))
	if !strings.Contains(strings.ToLower(m.Name+m.Text), "alice") && m.From != "alice-acct" {
		t.Fatalf("Dave can't tell it was Alice: %+v", m)
	}
	// Opening again finds the same conversation.
	var again conv
	s.alice.must("POST", "/conversations", map[string]any{"target": addr}, &again)
	if again.ID != c.ID {
		t.Fatalf("opening again made %s, not %s", again.ID, c.ID)
	}
	// Nobody there, and a network Alice has no bridge for.
	if st, code := s.alice.refused("POST", "/conversations", map[string]any{"target": s.bridge.Net + "/" + s.unknown}); st != 404 || code != "bridge.not_found" {
		t.Fatalf("opening an unknown target: %d %s", st, code)
	}
	if st, code := s.alice.refused("POST", "/conversations", map[string]any{"target": "nonet/someone"}); st != 404 || code != "bridge.none" {
		t.Fatalf("opening on a network without a bridge: %d %s", st, code)
	}

	// Alice asked, so her rules for strangers don't hold the portal as a
	// request: the bridge names the bridge.open it answers ("open").
	var rules struct {
		Networks []struct {
			Network   string `json:"network"`
			Strangers string `json:"strangers"`
		} `json:"networks"`
	}
	s.alice.must("GET", "/me/contact-rules", nil, &rules)
	was := ""
	for _, n := range rules.Networks {
		if n.Network == s.bridge.Net {
			was = n.Strangers
		}
	}
	if was == "" {
		t.Fatalf("no contact rules for %s: %+v", s.bridge.Net, rules)
	}
	setStrangers := func(v string) {
		s.alice.must("PATCH", "/me/contact-rules", map[string]any{"networks": map[string]any{s.bridge.Net: map[string]string{"strangers": v}}}, nil)
	}
	setStrangers("requests")
	defer setStrangers(was)
	s.user("erin", "Erin", "")
	var e conv
	s.alice.must("POST", "/conversations", map[string]any{"target": s.bridge.Net + "/" + s.targets["erin"]}, &e)
	if e.Request != "" || e.Type != "direct" {
		t.Fatalf("opening a stranger with strangers: requests made type %q, request %q", e.Type, e.Request)
	}
	var reqs []struct{ Conv string }
	s.alice.must("GET", "/requests", nil, &reqs)
	for _, r := range reqs {
		if r.Conv == e.ID {
			t.Fatal("the portal Alice opened is held as a request")
		}
	}

	if !s.has("open_group") {
		return
	}
	// A group chat the bridge hasn't linked becomes a group portal when opened by its target.
	s.n++
	id := fmt.Sprintf("chat-%d", s.n)
	var out struct{ Target string }
	s.r.must("POST", "/remote/chats", map[string]any{"id": id, "title": "Opened group", "members": []string{"charlie"}, "portal": false}, &out)
	if out.Target == "" {
		t.Fatal("POST /remote/chats answered no target")
	}
	var g conv
	s.alice.must("POST", "/conversations", map[string]any{"target": s.bridge.Net + "/" + out.Target}, &g)
	if g.Type != "group" || len(g.Bridges) == 0 || g.Bridges[0].Net != s.bridge.Net {
		t.Fatalf("opened group: type %q bridges %+v", g.Type, g.Bridges)
	}
	s.post(id, "charlie", "Charlie in the opened group", nil)
	s.one(t, g.ID, "Charlie in the opened group")
	s.say(g.ID, "Alice in the opened group", nil)
	s.rone(t, id, "Alice in the opened group", hasText("Alice in the opened group"))
}

// labels: Alice adds Bob to a group portal; the bridge relays his messages
// labelled with his name, never as anyone's account (§10.6).
func (s *suite) labels(t *testing.T) {
	s.need(t, "labels")
	var self struct {
		RelaysHousehold bool `json:"relays_household"`
	}
	s.asBridge(t, "").must("GET", "/bridge", nil, &self)
	if !self.RelaysHousehold {
		t.Fatal("the bridge declares labels but not relays_household")
	}
	chat, c := s.chat(t, "Labels", nil)
	s.alice.must("POST", "/conversations/"+c.ID+"/members", map[string]any{"addr": "bob"}, nil)
	s.n++
	s.bob.must("POST", "/conversations/"+c.ID+"/messages", map[string]any{"txn": fmt.Sprintf("conf-%d", s.n), "type": "msg.text",
		"body": map[string]string{"text": "Bob joins in"}}, nil)
	m := s.rone(t, chat, "Bob's message", hasText("Bob joins in"))
	if m.Name != "Bob" || m.From == "alice-acct" {
		t.Fatalf("Bob's message went out as from %q, name %q", m.From, m.Name)
	}
	// And it doesn't echo back.
	if n := len(slices.DeleteFunc(s.history(c.ID), func(h hmsg) bool { return h.text() != "Bob joins in" })); n != 1 {
		t.Fatalf("Bob's message is in the portal %d times", n)
	}
}

func (s *suite) members(t *testing.T) {
	s.need(t, "members")
	chat, c := s.chat(t, "Members", nil)
	s.r.must("POST", "/remote/chats/"+chat+"/members", map[string]any{"user": "dave"}, nil)
	in := func() bool {
		var now conv
		s.alice.must("GET", "/conversations/"+c.ID, nil, &now)
		for _, m := range now.Members {
			if strings.Contains(m.DisplayName, "Dave") {
				return true
			}
		}
		return false
	}
	waitFor(t, "Dave to join", in)
	s.r.must("DELETE", "/remote/chats/"+chat+"/members/dave", nil, nil)
	waitFor(t, "Dave to leave", func() bool { return !in() })
}

func (s *suite) replies(t *testing.T) {
	if !s.has("replies_in") {
		s.need(t, "replies")
	}
	chat, c := s.chat(t, "Replies", nil)
	q := s.post(chat, "charlie", "Question from Charlie", nil)
	hq := s.one(t, c.ID, "Question from Charlie")
	s.post(chat, "charlie", "Charlie follows up", map[string]any{"reply_to": q.ID})
	if r := s.one(t, c.ID, "Charlie follows up"); r.ReplyTo == nil || *r.ReplyTo != hq.ID {
		t.Fatalf("remote reply: %+v", r.ReplyTo)
	}
	s.say(c.ID, "Alice answers", map[string]any{"reply_to": hq.ID})
	r := s.rone(t, chat, "Alice answers", hasText("Alice answers"))
	if !s.has("replies") {
		return // "replies_in": the network can't take replies from the bridge (Discord's webhooks quote instead)
	}
	if r.ReplyTo != q.ID {
		t.Fatalf("reply to the remote network points at %q, not %q", r.ReplyTo, q.ID)
	}
}

func (s *suite) edits(t *testing.T) {
	s.need(t, "edit")
	chat, c := s.chat(t, "Edits", nil)
	r := s.post(chat, "charlie", "Charlie's first draft", nil)
	h := s.one(t, c.ID, "Charlie's first draft")
	s.r.must("PATCH", "/remote/messages/"+r.ID, map[string]any{"text": "Charlie's final words"}, nil)
	waitFor(t, "the remote edit", func() bool {
		var m hmsg
		s.alice.must("GET", "/messages/"+h.ID, nil, &m)
		return m.Edited && m.text() == "Charlie's final words"
	})
	a := s.say(c.ID, "Alice's first draft", nil)
	s.rone(t, chat, "Alice's draft", hasText("Alice's first draft"))
	s.alice.must("PATCH", "/messages/"+a.ID, map[string]any{"body": map[string]string{"text": "Alice's final words"}}, nil)
	s.rone(t, chat, "Alice's edit", func(m rmsg) bool { return m.Edited && strings.Contains(m.Text, "Alice's final words") })
}

func (s *suite) deletes(t *testing.T) {
	s.need(t, "delete")
	chat, c := s.chat(t, "Deletes", nil)
	r := s.post(chat, "charlie", "Charlie regrets this", nil)
	h := s.one(t, c.ID, "Charlie regrets this")
	s.r.must("DELETE", "/remote/messages/"+r.ID, nil, nil)
	waitFor(t, "the remote delete", func() bool {
		var m hmsg
		s.alice.must("GET", "/messages/"+h.ID, nil, &m)
		return m.Deleted && m.text() == ""
	})
	a := s.say(c.ID, "Alice regrets this", nil)
	ra := s.rone(t, chat, "Alice's message", hasText("Alice regrets this"))
	s.alice.must("DELETE", "/messages/"+a.ID, nil, nil)
	waitFor(t, "the delete to reach the remote network", func() bool {
		for _, m := range s.remoteMsgs(chat) {
			if m.ID == ra.ID {
				return m.Deleted
			}
		}
		return false
	})
}

func (s *suite) reactions(t *testing.T) {
	s.need(t, "reactions")
	chat, c := s.chat(t, "Reactions", nil)
	r := s.post(chat, "charlie", "React to this", nil)
	h := s.one(t, c.ID, "React to this")
	key := "👍"
	s.r.must("PUT", "/remote/messages/"+r.ID+"/reactions/"+url.PathEscape(key)+"/charlie", nil, nil)
	waitFor(t, "Charlie's reaction", func() bool {
		var m hmsg
		s.alice.must("GET", "/messages/"+h.ID, nil, &m)
		return len(m.Reactions[key]) == 1 && s.bridged(m.Reactions[key][0])
	})
	s.alice.must("PUT", "/messages/"+h.ID+"/reactions/"+url.PathEscape("🎉"), nil, nil)
	s.rone(t, chat, "Alice's reaction", func(m rmsg) bool { return m.ID == r.ID && len(m.Reactions["🎉"]) == 1 })
	s.alice.must("DELETE", "/messages/"+h.ID+"/reactions/"+url.PathEscape("🎉"), nil, nil)
	s.rone(t, chat, "Alice's reaction removed", func(m rmsg) bool { return m.ID == r.ID && len(m.Reactions["🎉"]) == 0 })
	s.r.must("DELETE", "/remote/messages/"+r.ID+"/reactions/"+url.PathEscape(key)+"/charlie", nil, nil)
	waitFor(t, "Charlie's reaction removed", func() bool {
		var m hmsg
		s.alice.must("GET", "/messages/"+h.ID, nil, &m)
		return len(m.Reactions[key]) == 0
	})
}

func (s *suite) files(t *testing.T) {
	s.need(t, "files")
	chat, c := s.chat(t, "Files", nil)
	data := []byte("the shopping list, as a file\n")
	s.post(chat, "charlie", "A file from Charlie", map[string]any{"files": []rfile{{Name: "list.txt", Mime: "text/plain", Data: data}}})
	h := s.one(t, c.ID, "A file from Charlie")
	if len(h.Files) != 1 || h.Files[0].Name != "list.txt" || !bytes.Equal(s.alice.download(h.Files[0].URL), data) {
		t.Fatalf("file from the remote network: %+v", h.Files)
	}
	photo := []byte("not really a photo, but bytes all the same")
	id := s.alice.upload(photo, "application/octet-stream")
	s.n++
	s.alice.must("POST", "/conversations/"+c.ID+"/messages", map[string]any{"txn": fmt.Sprintf("conf-%d", s.n), "type": "msg.file",
		"files": []map[string]string{{"id": id, "name": "photo.bin"}}}, nil)
	r := s.rone(t, chat, "Alice's file", func(m rmsg) bool { return len(m.Files) == 1 && m.Files[0].Name == "photo.bin" })
	if !bytes.Equal(r.Files[0].Data, photo) {
		t.Fatal("the file's bytes changed on the way out")
	}
}

func (s *suite) status(t *testing.T) {
	s.need(t, "status")
	chat, c := s.chat(t, "Status", nil)
	after := s.cursor()
	ok := s.say(c.ID, "This one arrives", nil)
	if st, _ := s.statusOf(t, after, ok.ID); st != "sent" {
		t.Fatalf("status %q", st)
	}
	s.rone(t, chat, "the delivered message", hasText("This one arrives"))
	s.r.must("POST", "/remote/fail-next", map[string]any{"count": 1}, nil)
	after = s.cursor()
	bad := s.say(c.ID, "This one is refused", nil)
	if st, reason := s.statusOf(t, after, bad.ID); st != "failed" || reason == "" {
		t.Fatalf("status %q, reason %q", st, reason)
	}
}

func (s *suite) importHistory(t *testing.T) {
	s.need(t, "import")
	_, c := s.chat(t, "Import", []map[string]any{{"from": "charlie", "text": "Said long ago"}, {"from": "charlie", "text": "Said a while ago"}})
	s.one(t, c.ID, "Said a while ago")
	h := s.history(c.ID)
	if len(h) < 2 || h[0].text() != "Said long ago" || h[1].text() != "Said a while ago" || h[0].Origin == nil || !h[0].Origin.Imported {
		t.Fatalf("imported history: %+v", h)
	}
}

func (s *suite) rateLimits(t *testing.T) {
	// homewren runs with a small per-bridge limit (harness_test.go), so a burst
	// from the remote network meets rate_limited; nothing may be lost or doubled.
	chat, c := s.chat(t, "Burst", nil)
	const n = 60
	for i := range n {
		s.post(chat, "charlie", fmt.Sprintf("burst %02d", i), nil)
	}
	s.one(t, c.ID, fmt.Sprintf("burst %02d", n-1))
	var seen []string
	for _, h := range s.history(c.ID) {
		if strings.HasPrefix(h.text(), "burst ") {
			seen = append(seen, h.text())
		}
	}
	if len(seen) != n || !slices.IsSorted(seen) {
		t.Fatalf("%d of %d burst messages, in order: %v", len(seen), n, slices.IsSorted(seen))
	}
}

func (s *suite) restart(t *testing.T) {
	s.need(t, "restart")
	chat, c := s.chat(t, "Restart", nil)
	s.post(chat, "charlie", "before the crash", nil)
	s.one(t, c.ID, "before the crash")

	// Down: what's said at home waits in the feed.
	s.proc.kill()
	for i := range 3 {
		s.say(c.ID, fmt.Sprintf("while it was down %d", i), nil)
	}
	s.startBridge(t)
	for i := range 3 {
		s.rone(t, chat, "a message from while it was down", hasText(fmt.Sprintf("while it was down %d", i)))
	}
	s.post(chat, "charlie", "after the restart", nil)
	s.one(t, c.ID, "after the restart")

	// Crashes in the middle of work, both ways: everything arrives once.
	for i := range 10 {
		s.post(chat, "charlie", fmt.Sprintf("mid-crash remote %d", i), nil)
		s.say(c.ID, fmt.Sprintf("mid-crash home %d", i), nil)
	}
	s.proc.kill()
	s.startBridge(t)
	for i := range 10 {
		s.one(t, c.ID, fmt.Sprintf("mid-crash remote %d", i))
		s.rone(t, chat, "a message from the crash", hasText(fmt.Sprintf("mid-crash home %d", i)))
	}
	s.one(t, c.ID, "before the crash")
}
