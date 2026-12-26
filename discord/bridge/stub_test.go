// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"homewren-bridges/discord/bridge"
	"homewren-bridges/discord/fakediscord"
)

// stubHFCP is just enough of an HFCP server for the bridge's open-chat and DM
// paths, without homewren: it hands out bridge.open events and records what the
// bridge does. The end-to-end tests check the same against a real homewren.
type stubHFCP struct {
	srv *httptest.Server

	mu      sync.Mutex
	events  []map[string]any
	answers map[string]map[string]any      // open id → answer
	convs   map[string]map[string]any      // remote_id → POST /bridge/conversations body
	sent    []map[string]any               // messages posted, with "as"
	users   map[string]map[string]any      // addr → PUT body
	patch   map[string]any                 // PATCH /bridge
	members map[string][]map[string]string // conv → members
}

func newStubHFCP(t *testing.T) *stubHFCP {
	s := &stubHFCP{answers: map[string]map[string]any{}, convs: map[string]map[string]any{}, users: map[string]map[string]any{}, members: map[string][]map[string]string{}}
	j := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(v)
	}
	body := func(r *http.Request) map[string]any {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		return m
	}
	bridgeObj := map[string]any{"id": "b_1", "net": "discord", "name": "Discord", "owner": "alice", "user": "*discord/alice", "features": []string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/bridge", func(w http.ResponseWriter, r *http.Request) { j(w, 200, bridgeObj) })
	mux.HandleFunc("PATCH /v1/bridge", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.patch = body(r)
		s.mu.Unlock()
		j(w, 200, bridgeObj)
	})
	mux.HandleFunc("GET /v1/sync", func(w http.ResponseWriter, r *http.Request) { j(w, 200, map[string]any{"seq": 0}) })
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		var after int
		fmt.Sscan(r.URL.Query().Get("after"), &after)
		deadline := time.Now().Add(2 * time.Second)
		for {
			s.mu.Lock()
			if len(s.events) > after {
				evs := s.events[after:]
				s.mu.Unlock()
				j(w, 200, map[string]any{"next": len(s.events), "events": evs})
				return
			}
			s.mu.Unlock()
			if time.Now().After(deadline) || r.Context().Err() != nil {
				j(w, 200, map[string]any{"next": after, "events": []any{}})
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	mux.HandleFunc("PUT /v1/bridge/users/{addr}", func(w http.ResponseWriter, r *http.Request) {
		addr := r.PathValue("addr")
		s.mu.Lock()
		s.users[addr] = body(r)
		s.mu.Unlock()
		j(w, 201, map[string]any{"id": "u_" + addr, "addr": addr, "display_name": "x"})
	})
	mux.HandleFunc("POST /v1/bridge/conversations", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		rid := b["remote_id"].(string)
		id := "c_" + rid
		ms := []map[string]string{{"addr": "alice", "display_name": "Alice"}}
		for _, m := range b["members"].([]any) {
			ms = append(ms, map[string]string{"addr": m.(string), "display_name": m.(string)})
		}
		s.mu.Lock()
		s.convs[rid] = b
		s.members[id] = ms
		s.mu.Unlock()
		j(w, 201, map[string]any{"id": id, "type": b["type"], "members": ms})
	})
	mux.HandleFunc("GET /v1/conversations/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		ms := s.members[r.PathValue("id")]
		s.mu.Unlock()
		j(w, 200, map[string]any{"id": r.PathValue("id"), "type": "direct", "members": ms})
	})
	mux.HandleFunc("POST /v1/conversations/{id}/messages", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		b["as"], b["conv"] = r.Header.Get("HFCP-Act-As"), r.PathValue("id")
		s.mu.Lock()
		s.sent = append(s.sent, b)
		n := len(s.sent)
		s.mu.Unlock()
		j(w, 201, map[string]any{"id": fmt.Sprintf("m_%d", n)})
	})
	mux.HandleFunc("POST /v1/bridge/messages/{id}/status", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("POST /v1/media", func(w http.ResponseWriter, r *http.Request) {
		j(w, 201, map[string]any{"id": "sha256:00", "mime": "image/png", "size": 1})
	})
	mux.HandleFunc("POST /v1/bridge/opens/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.answers[r.PathValue("id")] = body(r)
		s.mu.Unlock()
		w.WriteHeader(204)
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stubHFCP) open(id, target string, expires time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, map[string]any{"seq": len(s.events) + 1, "type": "bridge.open", "conv": nil,
		"data": map[string]any{"id": id, "target": target, "addr": "discord/" + target, "by": "alice", "expires_at": expires.Format(time.RFC3339)}})
}

func (s *stubHFCP) answer(t *testing.T, id string) map[string]any {
	t.Helper()
	var a map[string]any
	waitFor(t, "the answer to "+id, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		a = s.answers[id]
		return a != nil
	})
	return a
}

func errCode(a map[string]any) string {
	if e, ok := a["error"].(map[string]any); ok {
		return e["code"].(string)
	}
	return ""
}

// Open-chat and DMs against the stub: the answers, the portals' shapes,
// invited_by on a stranger's first DM, and relays_household.
func TestOpenChatStub(t *testing.T) {
	h := newStubHFCP(t)
	fake := fakediscord.New()
	t.Cleanup(fake.Close)
	general := fake.AddChannel("general")
	charlie := fake.NewUser("charlie", "Charlie")
	eve := fake.NewStranger("eve", "Eve")
	frank := fake.NewUser("frank", "Frank")
	b, err := bridge.New(bridge.Config{
		HFCPURL: h.srv.URL + "/v1", HFCPToken: "hfcp_bridge_test", DiscordToken: fake.Token,
		DiscordAPI: fake.API(), DiscordCDN: []string{fake.CDN()},
		State: filepath.Join(t.TempDir(), "state.json"), MinBackoff: 20 * time.Millisecond,
	}, log.New(testLog{t}, "bridge: ", 0))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, "the bridge on Discord", fake.Live)

	h.open("o_chan", general.ID, time.Now().Add(20*time.Second))
	if a := h.answer(t, "o_chan"); a["conv"] != "c_"+general.ID {
		t.Fatalf("channel answer %v", a)
	}
	h.open("o_user", "<@"+charlie.ID+">", time.Now().Add(20*time.Second))
	a := h.answer(t, "o_user")
	dm, _ := fake.DMChannel(charlie.ID)
	if dm.ID == "" || a["conv"] != "c_"+dm.ID {
		t.Fatalf("user answer %v (DM %q)", a, dm.ID)
	}
	h.open("o_eve", eve.ID, time.Now().Add(20*time.Second))
	h.open("o_none", "99999999999999999", time.Now().Add(20*time.Second))
	h.open("o_bad", "general", time.Now().Add(20*time.Second))
	h.open("o_late", charlie.ID, time.Now().Add(-time.Second))
	for id, want := range map[string]string{"o_eve": "bridge.not_allowed", "o_none": "bridge.not_found", "o_bad": "bad_request"} {
		if a := h.answer(t, id); errCode(a) != want {
			t.Errorf("%s: %v, want %s", id, a, want)
		}
	}
	h.mu.Lock()
	late := h.answers["o_late"]
	grp, direct := h.convs[general.ID], h.convs[dm.ID]
	user := h.users["discord/"+charlie.ID]
	relays := h.patch["relays_household"]
	h.mu.Unlock()
	if late != nil {
		t.Errorf("answered an expired open: %v", late)
	}
	if grp["type"] != "group" || grp["title"] != "#general" || grp["owner"] != nil || grp["open"] != "o_chan" {
		t.Errorf("group portal %v", grp)
	}
	if direct["type"] != "direct" || fmt.Sprint(direct["members"]) != "[discord/"+charlie.ID+"]" || direct["invited_by"] != nil || direct["open"] != "o_user" {
		t.Errorf("direct portal %v", direct)
	}
	if user["remote_id"] != charlie.ID || user["remote"] != "charlie" {
		t.Errorf("bridged user %v", user)
	}
	if relays != true {
		t.Errorf("relays_household %v", relays)
	}

	// Charlie answers in the DM; Frank writes first: his DM is his invitation.
	fake.SayDM(charlie, "hi Alice")
	fake.SayDM(frank, "hi, it's Frank")
	waitFor(t, "both DMs at home", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.sent) == 2
	})
	h.mu.Lock()
	fdm := h.convs[func() string { c, _ := fake.DMChannel(frank.ID); return c.ID }()]
	if fdm["invited_by"] != "discord/"+frank.ID || fdm["open"] != nil {
		t.Errorf("Frank's portal %v", fdm)
	}
	for _, m := range h.sent {
		if !strings.HasPrefix(m["as"].(string), "discord/") || m["txn"] == nil || m["origin"] == nil {
			t.Errorf("relayed DM %v", m)
		}
	}
	h.mu.Unlock()

	// HFCP → the DM: the bot posts the owner's text plain; anyone else's
	// (not normally in a direct portal) with their name in front.
	conv := "c_" + dm.ID
	h.mu.Lock()
	h.members[conv] = append(h.members[conv], map[string]string{"addr": "bob", "display_name": "Bob"})
	h.events = append(h.events, map[string]any{"seq": len(h.events) + 1, "type": "member.added", "conv": conv, "data": map[string]any{"addr": "bob"}})
	h.mu.Unlock()
	h.msg(conv, "m_alice", "alice", "hi Charlie")
	h.msg(conv, "m_bob", "bob", "and hi from Bob")
	waitFor(t, "both on Discord", func() bool {
		var got []string
		for _, m := range fake.Messages(dm.ID) {
			if m.Author.ID == fake.Bot.ID {
				got = append(got, m.Content)
			}
		}
		return fmt.Sprint(got) == "[hi Charlie **Bob**: and hi from Bob]"
	})
}

// msg puts a household member's message into the feed.
func (s *stubHFCP) msg(conv, id, from, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, map[string]any{"seq": len(s.events) + 1, "type": "msg.new", "conv": conv,
		"data": map[string]any{"id": id, "conv": conv, "from": map[string]string{"addr": from, "device": "d_x"},
			"type": "msg.text", "body": map[string]string{"text": text}}})
}
