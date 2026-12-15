// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"hcp-bridges/discord/hcp"
	"hcp-bridges/discord/state"
)

// An add that committed before hcpd answered 500 is refused when the client
// tries it again ("already a member"); ensureMember sees the person is in
// and goes on, so the message isn't dropped.
func TestEnsureMemberAfterCommittedRetry(t *testing.T) {
	var mu sync.Mutex
	members := []hcp.Member{{Addr: "alice"}}
	posts := 0
	mux := http.NewServeMux()
	mux.HandleFunc("GET /conversations/c1", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		json.NewEncoder(w).Encode(hcp.Conversation{ID: "c1", Type: "group", Members: members})
	})
	mux.HandleFunc("POST /conversations/c1/members", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		posts++
		if posts == 1 {
			members = append(members, hcp.Member{Addr: "discord/42"}) // committed…
			w.WriteHeader(500)                                        // …but the answer was lost
			w.Write([]byte(`{"error":{"code":"internal","message":"internal error"}}`))
			return
		}
		w.WriteHeader(409)
		w.Write([]byte(`{"error":{"code":"conflict","message":"already a member"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := &Bridge{hcp: &hcp.Client{Base: srv.URL, Token: "t"}, self: hcp.Bridge{Owner: "alice", User: "*discord/alice"},
		convs: map[string]*hcp.Conversation{}}
	if err := b.ensureMember(context.Background(), &state.Portal{Channel: "100", Conv: "c1"}, "discord/42"); err != nil {
		t.Fatalf("ensureMember: %v", err)
	}
	if posts != 2 {
		t.Fatalf("%d adds, want 2 (the 500 tried once more)", posts)
	}
}
