// SPDX-License-Identifier: AGPL-3.0-or-later

// Command fakediscord runs fake Discords (package fakediscord) as a
// separate process, for load tests (homewren/tools/loadtest -only bridge-…). It
// never talks to the real Discord: each fake is a loopback server with its
// own bot, one guild and the channels and users asked for, and a small JSON
// control API on -listen (a loopback address) drives the Discord side:
//
//	POST /fakes                {channels, users}           → {id, api, gateway, cdn, token, channels, users}
//	POST /fakes/{id}/say       {channel, user, text, file_bytes?} → {id}   a Discord user posts
//	GET  /fakes/{id}/received?after=N  → {next, items}  what the bridge posted, with arrival times
//	GET  /fakes/{id}/messages?channel= → [{id, content, author}]  every message in a channel
//
// Messages a load test sends carry "t=<unix ns>" so either end can time them.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/fakediscord"
)

// Remote people's names (test names are first names only).
var names = []string{"judy", "kevin", "laura", "mike", "nina", "oscar", "peggy", "quinn", "rita", "sam",
	"tina", "uma", "victor", "wendy", "xena", "yusuf", "zoe", "amir", "bella", "carlos"}

type received struct {
	Channel string `json:"channel"`
	Content string `json:"content"`
	At      int64  `json:"at"` // unix ns when the fake stored it
	Files   []int  `json:"files,omitempty"`
	Webhook bool   `json:"webhook"`
}

type instance struct {
	f        *fakediscord.Fake
	channels []discordapi.Channel
	users    []discordapi.User

	mu   sync.Mutex
	got  []received
	sent int64
}

type server struct {
	mu    sync.Mutex
	fakes []*instance
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *server) get(w http.ResponseWriter, r *http.Request) *instance {
	i, err := strconv.Atoi(r.PathValue("id"))
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil || i < 0 || i >= len(s.fakes) {
		http.Error(w, "no such fake", 404)
		return nil
	}
	return s.fakes[i]
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var in struct{ Channels, Users int }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	in.Users = min(max(in.Users, 1), len(names))
	inst := &instance{f: fakediscord.New()}
	inst.f.HeartbeatMS = 41250
	inst.f.OnCreate = func(m discordapi.Message) {
		rc := received{Channel: m.ChannelID, Content: m.Content, At: time.Now().UnixNano(), Webhook: m.WebhookID != ""}
		for _, a := range m.Attachments {
			rc.Files = append(rc.Files, int(a.Size))
		}
		inst.mu.Lock()
		inst.got = append(inst.got, rc)
		inst.mu.Unlock()
	}
	for c := 0; c < in.Channels; c++ {
		inst.channels = append(inst.channels, inst.f.AddChannel(fmt.Sprintf("busy-%d", c+1)))
	}
	for u := 0; u < in.Users; u++ {
		n := names[u]
		inst.users = append(inst.users, inst.f.NewUser(n, string(n[0]-32)+n[1:]))
	}
	s.mu.Lock()
	id := len(s.fakes)
	s.fakes = append(s.fakes, inst)
	s.mu.Unlock()
	var chs, us []string
	for _, c := range inst.channels {
		chs = append(chs, c.ID)
	}
	for _, u := range inst.users {
		us = append(us, u.ID)
	}
	reply(w, map[string]any{"id": id, "api": inst.f.API(), "gateway": inst.f.GatewayURL(), "cdn": inst.f.CDN(),
		"token": inst.f.Token, "channels": chs, "users": us})
}

// file makes n bytes that look like a PNG to anyone sniffing the header.
func file(n int) []byte {
	b := bytes.Repeat([]byte{0x5a}, n)
	copy(b, "\x89PNG\r\n\x1a\n")
	return b
}

func (s *server) say(w http.ResponseWriter, r *http.Request) {
	inst := s.get(w, r)
	if inst == nil {
		return
	}
	var in struct {
		Channel   string `json:"channel"`
		User      int    `json:"user"`
		Text      string `json:"text"`
		FileBytes int    `json:"file_bytes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	u := inst.users[in.User%len(inst.users)]
	var opts []fakediscord.SayOpt
	if in.FileBytes > 0 {
		opts = append(opts, fakediscord.Attach("photo.png", "image/png", file(in.FileBytes)))
	}
	m := inst.f.Say(in.Channel, u, in.Text, opts...)
	reply(w, map[string]string{"id": m.ID})
}

func (s *server) received(w http.ResponseWriter, r *http.Request) {
	inst := s.get(w, r)
	if inst == nil {
		return
	}
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	inst.mu.Lock()
	after = min(max(after, 0), len(inst.got))
	items := append([]received(nil), inst.got[after:]...)
	next := len(inst.got)
	inst.mu.Unlock()
	reply(w, map[string]any{"next": next, "items": items})
}

func (s *server) messages(w http.ResponseWriter, r *http.Request) {
	inst := s.get(w, r)
	if inst == nil {
		return
	}
	type out struct {
		ID      string `json:"id"`
		Content string `json:"content"`
		Author  string `json:"author"`
		Webhook bool   `json:"webhook"`
	}
	list := []out{}
	for _, m := range inst.f.Messages(r.URL.Query().Get("channel")) {
		list = append(list, out{m.ID, m.Content, m.Author.ID, m.WebhookID != ""})
	}
	reply(w, list)
}

func main() {
	listen := flag.String("listen", "127.0.0.1:18501", "control address (loopback only)")
	flag.Parse()
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || (host != "127.0.0.1" && host != "localhost") {
		log.Fatal("-listen must be a loopback address")
	}
	s := &server{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /fakes", s.create)
	mux.HandleFunc("POST /fakes/{id}/say", s.say)
	mux.HandleFunc("GET /fakes/{id}/received", s.received)
	mux.HandleFunc("GET /fakes/{id}/messages", s.messages)
	log.Printf("fakediscord control on %s", *listen)
	log.Fatal(http.ListenAndServe(*listen, mux))
}
