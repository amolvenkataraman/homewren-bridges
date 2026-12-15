// SPDX-License-Identifier: AGPL-3.0-or-later

// Command fakehs runs the fake Matrix homeserver (internal/fakes) as a
// separate process, for load tests (hcp/tools/loadtest -only bridge-…). It
// never talks to a real homeserver. The gateways register their owners'
// accounts on it with its registration token ("let-me-in"); the remote
// people are ordinary mautrix clients inside this process, so their side's
// costs (including Olm and Megolm in encrypted rooms) stay on this
// process's cores. A JSON control API on -listen (a loopback address):
//
//	GET  /info                              → {url, name, reg_token}
//	POST /rooms {owner, remotes, encrypted, name} → {room, users}   a remote person makes a room and invites the owner; it returns once the owner's gateway has joined
//	POST /rooms/{room}/say {user, text, file_bytes?} → {event}     a remote person posts (encrypted in an encrypted room)
//	GET  /received?after=N                   → {next, items}         what owners' gateways posted, with arrival times (decrypted by a remote member in encrypted rooms)
//	GET  /messages?room=                     → [{event, sender, body}]  a room's plaintext messages
//	GET  /stats                              → {sent_by_type}          events clients sent, by type and by side (gateway or remote people)
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"hcp-bridges/matrix/internal/fakes"
)

// Remote people's names (test names are first names only).
var names = []string{"judy", "kevin", "laura", "mike", "nina", "oscar", "peggy", "quinn", "rita", "sam",
	"tina", "uma", "victor", "wendy", "xena", "yusuf", "zoe", "amir", "bella", "carlos"}

const remoteServer = "remote.example"

type item struct {
	Room   string `json:"room"`
	Sender string `json:"sender"`
	Body   string `json:"body"`
	At     int64  `json:"at"` // unix ns when it arrived (or was decrypted)
	Size   int    `json:"size,omitempty"`
	Type   string `json:"type"`
}

type remote struct {
	cli    *mautrix.Client
	crypto bool
}

type server struct {
	ctx context.Context
	hs  *fakes.Homeserver

	mu      sync.Mutex
	remotes map[string]*remote // "plain/judy", "e2ee/judy"
	isRemo  map[string]bool    // Matrix IDs of remote people
	encRoom map[string]bool
	got     []item
	seen    map[string]bool // decrypted event IDs already recorded
	types   map[string]int  // events clients sent, by type (encrypted rooms carry only m.room.encrypted)
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *server) record(it item) {
	s.mu.Lock()
	s.got = append(s.got, it)
	s.mu.Unlock()
}

// onSend records owners' plaintext sends as they reach the homeserver.
func (s *server) onSend(room, sender, typ string, content []byte) {
	s.mu.Lock()
	remo := s.isRemo[sender]
	from := " from the gateway"
	if remo {
		from = " from remote people"
	}
	s.types[typ+from]++
	s.mu.Unlock()
	if typ != "m.room.message" {
		return
	}
	if remo {
		return
	}
	var c struct {
		Body string `json:"body"`
		Info struct {
			Size int `json:"size"`
		} `json:"info"`
		MsgType string `json:"msgtype"`
	}
	json.Unmarshal(content, &c)
	s.record(item{Room: room, Sender: sender, Body: c.Body, At: time.Now().UnixNano(), Size: c.Info.Size, Type: c.MsgType})
}

// client returns the remote person name, plain or encrypting, logging in
// (and for encryption, starting a /sync loop) the first time.
func (s *server) client(name string, crypto bool) (*remote, error) {
	key := "plain/" + name
	server := remoteServer
	if crypto {
		key, server = "e2ee/"+name, "secure."+remoteServer
	}
	s.mu.Lock()
	r := s.remotes[key]
	s.mu.Unlock()
	if r != nil {
		return r, nil
	}
	uid := "@" + name + ":" + server
	s.hs.AddUser(uid, "pw-"+name)
	s.hs.SetDisplayName(uid, strings.ToUpper(name[:1])+name[1:])
	cli, err := mautrix.NewClient(s.hs.Server.URL, "", "")
	if err != nil {
		return nil, err
	}
	if _, err := cli.Login(s.ctx, &mautrix.ReqLogin{Type: mautrix.AuthTypePassword,
		Identifier: mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: uid},
		Password:   "pw-" + name, StoreCredentials: true}); err != nil {
		return nil, err
	}
	r = &remote{cli: cli, crypto: crypto}
	if crypto {
		if err := s.startCrypto(cli); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	if old := s.remotes[key]; old != nil {
		s.mu.Unlock()
		return old, nil
	}
	s.remotes[key] = r
	s.isRemo[uid] = true
	s.mu.Unlock()
	return r, nil
}

func (s *server) makeRoom(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Owner     string `json:"owner"`
		Remotes   int    `json:"remotes"`
		Encrypted bool   `json:"encrypted"`
		Name      string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Owner == "" {
		http.Error(w, "owner is required", 400)
		return
	}
	in.Remotes = min(max(in.Remotes, 1), len(names))
	var rs []*remote
	for i := 0; i < in.Remotes; i++ {
		rm, err := s.client(names[i], in.Encrypted)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		rs = append(rs, rm)
	}
	req := &mautrix.ReqCreateRoom{Name: in.Name, Invite: []id.UserID{id.UserID(in.Owner)}}
	if in.Encrypted {
		req.InitialState = []*event.Event{{Type: event.StateEncryption,
			Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}}}}
	}
	resp, err := rs[0].cli.CreateRoom(s.ctx, req)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	room := resp.RoomID
	s.mu.Lock()
	s.encRoom[room.String()] = in.Encrypted
	s.mu.Unlock()
	users := []string{rs[0].cli.UserID.String()}
	for _, rm := range rs[1:] {
		if _, err := rs[0].cli.InviteUser(s.ctx, room, &mautrix.ReqInviteUser{UserID: rm.cli.UserID}); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if _, err := rm.cli.JoinRoomByID(s.ctx, room); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if in.Encrypted {
			// A real homeserver hands a joining client the room's state; the
			// fake's /sync doesn't, so tell the client the room is encrypted,
			// or it would send in plaintext.
			if err := rm.cli.StateStore.SetEncryptionEvent(s.ctx, room, &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}
		users = append(users, rm.cli.UserID.String())
	}
	// Wait for the owner's gateway to accept the invitation.
	deadline := time.Now().Add(90 * time.Second)
	for s.hs.Membership(room.String(), in.Owner) != "join" {
		if time.Now().After(deadline) {
			http.Error(w, "the owner's gateway never joined "+room.String(), 504)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	if in.Encrypted {
		// Every encrypting member must see the owner join before it shares
		// its Megolm session, or the gateway can't decrypt.
		for _, rm := range rs {
			for !joined(s.ctx, rm.cli, room, id.UserID(in.Owner)) {
				if time.Now().After(deadline) {
					http.Error(w, "remote clients never saw the owner join", 504)
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	reply(w, map[string]any{"room": room, "users": users})
}

func joined(ctx context.Context, cli *mautrix.Client, room id.RoomID, user id.UserID) bool {
	m, err := cli.StateStore.GetMember(ctx, room, user)
	return err == nil && m != nil && m.Membership == event.MembershipJoin
}

func (s *server) say(w http.ResponseWriter, r *http.Request) {
	room := id.RoomID(r.PathValue("room"))
	var in struct {
		User      int    `json:"user"`
		Text      string `json:"text"`
		FileBytes int    `json:"file_bytes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	s.mu.Lock()
	enc, ok := s.encRoom[room.String()]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown room", 404)
		return
	}
	rm, err := s.client(names[in.User%len(names)], enc)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var content *event.MessageEventContent
	if in.FileBytes > 0 {
		content, err = s.fileContent(rm, enc, in.Text, in.FileBytes)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	} else {
		content = &event.MessageEventContent{MsgType: event.MsgText, Body: in.Text}
	}
	resp, err := rm.cli.SendMessageEvent(r.Context(), room, event.EventMessage, content)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	reply(w, map[string]string{"event": resp.EventID.String()})
}

func png(n int) []byte {
	b := make([]byte, n)
	copy(b, "\x89PNG\r\n\x1a\n")
	for i := 8; i < n; i++ {
		b[i] = byte(i * 7)
	}
	return b
}

func (s *server) received(w http.ResponseWriter, r *http.Request) {
	var after int
	fmt.Sscan(r.URL.Query().Get("after"), &after)
	s.mu.Lock()
	after = min(max(after, 0), len(s.got))
	items := append([]item(nil), s.got[after:]...)
	next := len(s.got)
	s.mu.Unlock()
	reply(w, map[string]any{"next": next, "items": items})
}

func (s *server) messages(w http.ResponseWriter, r *http.Request) {
	type out struct {
		Event  string `json:"event"`
		Sender string `json:"sender"`
		Body   string `json:"body"`
	}
	list := []out{}
	for _, e := range s.hs.Timeline(r.URL.Query().Get("room")) {
		if e.Type != "m.room.message" {
			continue
		}
		b, _ := e.Content["body"].(string)
		list = append(list, out{e.ID, e.Sender, b})
	}
	reply(w, list)
}

func main() {
	listen := flag.String("listen", "127.0.0.1:18502", "control address (loopback only)")
	name := flag.String("name", "home.example", "the homeserver's server name")
	flag.Parse()
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || (host != "127.0.0.1" && host != "localhost") {
		log.Fatal("-listen must be a loopback address")
	}
	s := &server{ctx: context.Background(), hs: fakes.New(*name), remotes: map[string]*remote{},
		isRemo: map[string]bool{}, encRoom: map[string]bool{}, seen: map[string]bool{}, types: map[string]int{}}
	s.hs.OnSend = s.onSend
	mux := http.NewServeMux()
	mux.HandleFunc("GET /info", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]string{"url": s.hs.Server.URL, "name": s.hs.Name, "reg_token": s.hs.RegToken})
	})
	mux.HandleFunc("POST /rooms", s.makeRoom)
	mux.HandleFunc("POST /rooms/{room}/say", s.say)
	mux.HandleFunc("GET /received", s.received)
	mux.HandleFunc("GET /messages", s.messages)
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		reply(w, map[string]any{"sent_by_type": s.types})
	})
	log.Printf("fakehs %s at %s, control on %s", *name, s.hs.Server.URL, *listen)
	log.Fatal(http.ListenAndServe(*listen, mux))
}
