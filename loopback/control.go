// SPDX-License-Identifier: AGPL-3.0-or-later

package loopback

// Loop's remote control: a small HTTP API that plays "the people on the
// other network". It is the protocol the conformance suite speaks
// (../conformance/README.md), so any bridge can be tested the same way by
// putting the same API in front of its own fake network.
//
// It listens only on a loopback address and has no authentication: it is a
// test fixture, never something to expose.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
)

// Conformance lists what this bridge supports, by the suite's names.
// "act_as" is the owner's own account on Loop; "open" and "open_group" are
// chats opened from home (loop/<user id>, loop/<chat id>); "labels" is the
// labelled relay of other household members' messages.
var Conformance = []string{"messages", "members", "edit", "delete", "reactions", "replies", "files", "status", "import",
	"act_as", "restart", "open", "open_group", "labels"}

func serveControl(ctx context.Context, b *Bridge, addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("the remote control listens only on a loopback address, not %q", addr)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: controlMux(b)}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return ctx.Err()
}

func controlMux(b *Bridge) *http.ServeMux {
	n := b.Loop
	m := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if v == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(w).Encode(v)
	}
	read := func(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }

	m.HandleFunc("GET /remote/info", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"name": "loopback", "net": b.self.Net, "features": Conformance}, nil)
	})
	m.HandleFunc("POST /remote/users", func(w http.ResponseWriter, r *http.Request) {
		var u User
		if err := read(r, &u); err != nil {
			reply(w, nil, err)
			return
		}
		if u.Account != "" && u.Account != b.self.Owner {
			reply(w, nil, fmt.Errorf("only the bridge's owner (%s) has an account the bridge acts as", b.self.Owner))
			return
		}
		// target: what the owner types after "loop/" to open a chat with them.
		reply(w, map[string]string{"target": u.ID}, n.AddUser(u))
	})
	m.HandleFunc("POST /remote/chats", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Chat
			History []Message `json:"history"`
			Portal  *bool     `json:"portal"` // false: the owner isn't in it until they open it
		}
		if err := read(r, &in); err != nil {
			reply(w, nil, err)
			return
		}
		link := in.Portal == nil || *in.Portal
		reply(w, map[string]string{"target": in.ID}, n.CreateChat(in.Chat, in.History, link))
	})
	m.HandleFunc("POST /remote/chats/{chat}/members", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ User string }
		if err := read(r, &in); err != nil {
			reply(w, nil, err)
			return
		}
		reply(w, nil, n.Join(r.PathValue("chat"), in.User))
	})
	m.HandleFunc("DELETE /remote/chats/{chat}/members/{user}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, n.Leave(r.PathValue("chat"), r.PathValue("user")))
	})
	m.HandleFunc("GET /remote/chats/{chat}/messages", func(w http.ResponseWriter, r *http.Request) {
		ms := n.Messages(r.PathValue("chat"))
		if ms == nil {
			ms = []Message{}
		}
		reply(w, ms, nil)
	})
	m.HandleFunc("POST /remote/messages", func(w http.ResponseWriter, r *http.Request) {
		var in Message
		if err := read(r, &in); err != nil {
			reply(w, nil, err)
			return
		}
		out, err := n.Post(in)
		reply(w, out, err)
	})
	m.HandleFunc("PATCH /remote/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Text string }
		if err := read(r, &in); err != nil {
			reply(w, nil, err)
			return
		}
		reply(w, nil, n.Edit(r.PathValue("id"), in.Text))
	})
	m.HandleFunc("DELETE /remote/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, n.Delete(r.PathValue("id")))
	})
	m.HandleFunc("PUT /remote/messages/{id}/reactions/{key}/{user}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, n.React(r.PathValue("id"), r.PathValue("user"), r.PathValue("key"), true))
	})
	m.HandleFunc("DELETE /remote/messages/{id}/reactions/{key}/{user}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, n.React(r.PathValue("id"), r.PathValue("user"), r.PathValue("key"), false))
	})
	m.HandleFunc("POST /remote/fail-next", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Count int }
		if err := read(r, &in); err != nil {
			reply(w, nil, err)
			return
		}
		reply(w, nil, n.FailNext(in.Count))
	})
	return m
}
