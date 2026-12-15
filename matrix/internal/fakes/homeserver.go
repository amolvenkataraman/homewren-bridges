// SPDX-License-Identifier: AGPL-3.0-or-later

// Package fakes holds in-process stand-ins for a Matrix homeserver and for
// hcpd, for tests. They implement just enough of each API, with the same
// shapes and rules, to drive the gateway end to end.
package fakes

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

// Homeserver is a single fake Matrix homeserver. It stands in for the
// owner's Tuwunel and, for simplicity, also hosts the "remote" users (their
// IDs name other servers, as if federation had brought them in).
type Homeserver struct {
	Server   *httptest.Server
	Name     string // server name, such as home.example
	RegToken string // registration token for m.login.registration_token
	// OnSend, if set, is called with each room event a client sends
	// (PUT …/send), outside the lock (load tests time deliveries with it).
	OnSend func(roomID, sender, typ string, content []byte)

	mu       sync.Mutex
	down     bool // answer every client request with 503 (SetDown)
	wake     chan struct{}
	pos      int
	lastTS   int64
	users    map[string]string // user ID → password
	sessions map[string]session
	rooms    map[string]*room
	stream   []*item
	txns     map[string]string // token|room|txn → event ID
	media    map[string]mediaItem
	n        int

	devKeys  map[string]map[string]json.RawMessage
	otks     map[string]map[string]map[string]json.RawMessage
	xsigning map[string]map[string]json.RawMessage // user → master/self_signing/user_signing
	acctData map[string]map[string]json.RawMessage
}

type session struct{ user, device string }

type room struct {
	id      string
	members map[string]string // user → membership
	state   map[string]map[string]*fevent
}

type mediaItem struct {
	data  []byte
	ctype string
}

// fevent is an event in client format.
type fevent struct {
	Type     string          `json:"type"`
	EventID  string          `json:"event_id,omitempty"`
	Sender   string          `json:"sender"`
	TS       int64           `json:"origin_server_ts,omitempty"`
	Content  json.RawMessage `json:"content"`
	StateKey *string         `json:"state_key,omitempty"`
	Redacts  string          `json:"redacts,omitempty"`
	Unsigned map[string]any  `json:"unsigned,omitempty"`
}

type item struct {
	pos       int
	room      string // room event, or ephemeral when ephemeral is set
	ephemeral bool
	toUser    string // to-device target
	toDevice  string
	evt       *fevent
	txnToken  string // token that sent it, for unsigned.transaction_id
	txnID     string
}

// NewHomeserver starts a fake homeserver, closed when the test ends.
func NewHomeserver(t testing.TB, name string) *Homeserver {
	hs := New(name)
	t.Cleanup(hs.Server.Close)
	return hs
}

// New starts a fake homeserver outside a test (the load tests' fakehs);
// close hs.Server when done.
func New(name string) *Homeserver {
	hs := &Homeserver{
		Name: name, RegToken: "let-me-in",
		wake: make(chan struct{}), users: map[string]string{}, sessions: map[string]session{},
		rooms: map[string]*room{}, txns: map[string]string{}, media: map[string]mediaItem{},
		devKeys: map[string]map[string]json.RawMessage{}, otks: map[string]map[string]map[string]json.RawMessage{},
		xsigning: map[string]map[string]json.RawMessage{}, acctData: map[string]map[string]json.RawMessage{},
	}
	mux := http.NewServeMux()
	c := "/_matrix/client/v3"
	mux.HandleFunc("GET /_matrix/client/versions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"versions": []string{"v1.11", "v1.12"}})
	})
	mux.HandleFunc("POST "+c+"/register", hs.register)
	mux.HandleFunc("POST "+c+"/login", hs.login)
	mux.HandleFunc("GET "+c+"/account/whoami", hs.auth(hs.whoami))
	mux.HandleFunc("GET "+c+"/sync", hs.auth(hs.sync))
	mux.HandleFunc("POST "+c+"/createRoom", hs.auth(hs.createRoom))
	mux.HandleFunc("POST "+c+"/rooms/{room}/invite", hs.auth(hs.membership("invite")))
	mux.HandleFunc("POST "+c+"/rooms/{room}/kick", hs.auth(hs.membership("kick")))
	mux.HandleFunc("POST "+c+"/rooms/{room}/leave", hs.auth(hs.membership("leave")))
	mux.HandleFunc("POST "+c+"/rooms/{room}/join", hs.auth(hs.membership("join")))
	mux.HandleFunc("POST "+c+"/join/{room}", hs.auth(hs.membership("join")))
	mux.HandleFunc("PUT "+c+"/rooms/{room}/send/{type}/{txn}", hs.auth(hs.send))
	mux.HandleFunc("PUT "+c+"/rooms/{room}/state/{type}/{key...}", hs.auth(hs.putState))
	mux.HandleFunc("GET "+c+"/rooms/{room}/state/{type}/{key...}", hs.auth(hs.getState))
	mux.HandleFunc("PUT "+c+"/rooms/{room}/redact/{event}/{txn}", hs.auth(hs.redact))
	mux.HandleFunc("GET "+c+"/rooms/{room}/joined_members", hs.auth(hs.joinedMembers))
	mux.HandleFunc("GET "+c+"/rooms/{room}/members", hs.auth(hs.members))
	mux.HandleFunc("POST "+c+"/rooms/{room}/receipt/{rtype}/{event}", hs.auth(hs.receipt))
	mux.HandleFunc("PUT "+c+"/rooms/{room}/typing/{user}", hs.auth(func(w http.ResponseWriter, r *http.Request, s session) { writeJSON(w, 200, map[string]any{}) }))
	mux.HandleFunc("POST "+c+"/logout", hs.auth(hs.logout))
	mux.HandleFunc("GET "+c+"/profile/{user}", hs.auth(hs.getProfile))
	mux.HandleFunc("GET "+c+"/profile/{user}/displayname", hs.auth(hs.getDisplayName))
	mux.HandleFunc("PUT "+c+"/profile/{user}/displayname", hs.auth(hs.putDisplayName))
	mux.HandleFunc("POST /_matrix/media/v3/upload", hs.auth(hs.upload))
	mux.HandleFunc("GET /_matrix/client/v1/media/download/{server}/{media}", hs.auth(hs.download))
	// End-to-end encryption plumbing.
	mux.HandleFunc("POST "+c+"/keys/upload", hs.auth(hs.keysUpload))
	mux.HandleFunc("POST "+c+"/keys/query", hs.auth(hs.keysQuery))
	mux.HandleFunc("POST "+c+"/keys/claim", hs.auth(hs.keysClaim))
	mux.HandleFunc("PUT "+c+"/sendToDevice/{type}/{txn}", hs.auth(hs.sendToDevice))
	mux.HandleFunc("POST "+c+"/keys/device_signing/upload", hs.auth(hs.deviceSigningUpload))
	mux.HandleFunc("POST "+c+"/keys/signatures/upload", hs.auth(func(w http.ResponseWriter, r *http.Request, s session) {
		writeJSON(w, 200, map[string]any{"failures": map[string]any{}})
	}))
	mux.HandleFunc("PUT "+c+"/user/{user}/account_data/{type}", hs.auth(hs.putAccountData))
	mux.HandleFunc("GET "+c+"/user/{user}/account_data/{type}", hs.auth(hs.getAccountData))
	mux.HandleFunc("GET "+c+"/room_keys/version", hs.auth(func(w http.ResponseWriter, r *http.Request, s session) { mxErr(w, 404, "M_NOT_FOUND", "no backup") }))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mxErr(w, 404, "M_UNRECOGNIZED", "fake homeserver: "+r.Method+" "+r.URL.Path)
	})
	hs.Server = httptest.NewServer(mux)
	return hs
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func mxErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"errcode": code, "error": msg})
}

func (hs *Homeserver) auth(fn func(http.ResponseWriter, *http.Request, session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		hs.mu.Lock()
		s, ok := hs.sessions[tok]
		down := hs.down
		hs.mu.Unlock()
		if down {
			mxErr(w, 503, "M_UNKNOWN", "fake homeserver is down")
			return
		}
		if !ok {
			mxErr(w, 401, "M_UNKNOWN_TOKEN", "unknown token")
			return
		}
		fn(w, r, s)
	}
}

func token(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// AddUser creates an account directly (test setup).
func (hs *Homeserver) AddUser(userID, password string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.users[userID] = password
}

// Client logs a user in and returns an ordinary mautrix client for it, for
// tests that play remote Matrix people.
func (hs *Homeserver) Client(t testing.TB, userID string) *mautrix.Client {
	t.Helper()
	hs.mu.Lock()
	if _, ok := hs.users[userID]; !ok {
		hs.users[userID] = "pw"
	}
	pw := hs.users[userID]
	hs.mu.Unlock()
	cli, err := mautrix.NewClient(hs.Server.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Login(t.Context(), &mautrix.ReqLogin{Type: mautrix.AuthTypePassword,
		Identifier: mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: userID},
		Password:   pw, StoreCredentials: true}); err != nil {
		t.Fatal(err)
	}
	return cli
}

func (hs *Homeserver) newSession(user string) (string, string) {
	hs.n++
	tok := fmt.Sprintf("tok%d", hs.n)
	dev := fmt.Sprintf("DEV%d", hs.n)
	hs.sessions[tok] = session{user, dev}
	return tok, dev
}

func (hs *Homeserver) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string         `json:"username"`
		Password string         `json:"password"`
		Auth     map[string]any `json:"auth"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Auth == nil {
		writeJSON(w, 401, map[string]any{"session": "s1", "flows": []any{map[string]any{"stages": []string{"m.login.registration_token"}}}})
		return
	}
	if req.Auth["type"] != "m.login.registration_token" || req.Auth["token"] != hs.RegToken {
		writeJSON(w, 401, map[string]any{"session": "s1", "errcode": "M_FORBIDDEN", "error": "bad token",
			"flows": []any{map[string]any{"stages": []string{"m.login.registration_token"}}}})
		return
	}
	hs.mu.Lock()
	defer hs.mu.Unlock()
	uid := "@" + req.Username + ":" + hs.Name
	if _, ok := hs.users[uid]; ok {
		mxErr(w, 400, "M_USER_IN_USE", "taken")
		return
	}
	hs.users[uid] = req.Password
	tok, dev := hs.newSession(uid)
	writeJSON(w, 200, map[string]string{"user_id": uid, "access_token": tok, "device_id": dev})
}

func (hs *Homeserver) login(w http.ResponseWriter, r *http.Request) {
	var req mautrix.ReqLogin
	_ = json.NewDecoder(r.Body).Decode(&req)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	uid := req.Identifier.User
	if !strings.HasPrefix(uid, "@") {
		uid = "@" + uid + ":" + hs.Name
	}
	if pw, ok := hs.users[uid]; !ok || pw != req.Password {
		mxErr(w, 403, "M_FORBIDDEN", "wrong password")
		return
	}
	tok, dev := hs.newSession(uid)
	if req.DeviceID != "" {
		dev = string(req.DeviceID)
		hs.sessions[tok] = session{uid, dev}
	}
	writeJSON(w, 200, map[string]string{"user_id": uid, "access_token": tok, "device_id": dev})
}

func (hs *Homeserver) whoami(w http.ResponseWriter, r *http.Request, s session) {
	writeJSON(w, 200, map[string]string{"user_id": s.user, "device_id": s.device})
}

// append adds a room event; callers hold hs.mu.
func (hs *Homeserver) append(roomID string, e *fevent, tok, txn string) *item {
	hs.pos++
	hs.n++
	ts := time.Now().UnixMilli()
	if ts <= hs.lastTS {
		ts = hs.lastTS + 1
	}
	hs.lastTS = ts
	e.TS = ts
	e.EventID = fmt.Sprintf("$e%d", hs.n)
	it := &item{pos: hs.pos, room: roomID, evt: e, txnToken: tok, txnID: txn}
	hs.stream = append(hs.stream, it)
	if e.StateKey != nil {
		rm := hs.rooms[roomID]
		if rm.state[e.Type] == nil {
			rm.state[e.Type] = map[string]*fevent{}
		}
		rm.state[e.Type][*e.StateKey] = e
		if e.Type == "m.room.member" {
			var mc struct {
				Membership string `json:"membership"`
			}
			_ = json.Unmarshal(e.Content, &mc)
			rm.members[*e.StateKey] = mc.Membership
		}
	}
	close(hs.wake)
	hs.wake = make(chan struct{})
	return it
}

func str(s string) *string { return &s }

func raw(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func (hs *Homeserver) createRoom(w http.ResponseWriter, r *http.Request, s session) {
	var req struct {
		Name         string            `json:"name"`
		Invite       []string          `json:"invite"`
		IsDirect     bool              `json:"is_direct"`
		InitialState []json.RawMessage `json:"initial_state"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.n++
	roomID := fmt.Sprintf("!r%d:%s", hs.n, hs.Name)
	hs.rooms[roomID] = &room{id: roomID, members: map[string]string{}, state: map[string]map[string]*fevent{}}
	hs.append(roomID, &fevent{Type: "m.room.create", Sender: s.user, StateKey: str(""), Content: raw(map[string]any{"room_version": "12"})}, "", "")
	hs.append(roomID, &fevent{Type: "m.room.member", Sender: s.user, StateKey: str(s.user), Content: raw(map[string]any{"membership": "join"})}, "", "")
	for _, st := range req.InitialState {
		var e fevent
		_ = json.Unmarshal(st, &e)
		if e.StateKey == nil {
			e.StateKey = str("")
		}
		e.Sender = s.user
		hs.append(roomID, &e, "", "")
	}
	if req.Name != "" {
		hs.append(roomID, &fevent{Type: "m.room.name", Sender: s.user, StateKey: str(""), Content: raw(map[string]string{"name": req.Name})}, "", "")
	}
	for _, u := range req.Invite {
		hs.append(roomID, &fevent{Type: "m.room.member", Sender: s.user, StateKey: str(u), Content: raw(map[string]any{"membership": "invite", "is_direct": req.IsDirect})}, "", "")
	}
	writeJSON(w, 200, map[string]string{"room_id": roomID})
}

func (hs *Homeserver) membership(kind string) func(http.ResponseWriter, *http.Request, session) {
	return func(w http.ResponseWriter, r *http.Request, s session) {
		var req struct {
			UserID string `json:"user_id"`
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		roomID := r.PathValue("room")
		hs.mu.Lock()
		defer hs.mu.Unlock()
		rm := hs.rooms[roomID]
		if rm == nil {
			mxErr(w, 404, "M_NOT_FOUND", "no room")
			return
		}
		target, membership := s.user, kind
		switch kind {
		case "invite":
			target = req.UserID
			if rm.members[s.user] != "join" {
				mxErr(w, 403, "M_FORBIDDEN", "not in room")
				return
			}
		case "kick":
			target, membership = req.UserID, "leave"
		case "join":
			if m := rm.members[s.user]; m != "invite" && m != "join" {
				mxErr(w, 403, "M_FORBIDDEN", "not invited")
				return
			}
		}
		if kind != "kick" && rm.members[target] == membership {
			writeJSON(w, 200, map[string]string{"room_id": roomID})
			return
		}
		content := map[string]any{"membership": membership}
		if kind == "join" || kind == "invite" {
			if dn, ok := hs.displayNameLocked(target); ok {
				content["displayname"] = dn
			}
		}
		hs.append(roomID, &fevent{Type: "m.room.member", Sender: s.user, StateKey: str(target), Content: raw(content)}, "", "")
		writeJSON(w, 200, map[string]string{"room_id": roomID})
	}
}

func (hs *Homeserver) send(w http.ResponseWriter, r *http.Request, s session) {
	roomID, typ, txn := r.PathValue("room"), r.PathValue("type"), r.PathValue("txn")
	body, _ := io.ReadAll(r.Body)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	key := token(r) + "|" + roomID + "|" + txn
	if ev, ok := hs.txns[key]; ok {
		writeJSON(w, 200, map[string]string{"event_id": ev})
		return
	}
	rm := hs.rooms[roomID]
	if rm == nil || rm.members[s.user] != "join" {
		mxErr(w, 403, "M_FORBIDDEN", "not in room")
		return
	}
	it := hs.append(roomID, &fevent{Type: typ, Sender: s.user, Content: body}, token(r), txn)
	hs.txns[key] = it.evt.EventID
	if hs.OnSend != nil {
		hs.mu.Unlock()
		hs.OnSend(roomID, s.user, typ, body)
		hs.mu.Lock()
	}
	writeJSON(w, 200, map[string]string{"event_id": it.evt.EventID})
}

func (hs *Homeserver) putState(w http.ResponseWriter, r *http.Request, s session) {
	roomID, typ, key := r.PathValue("room"), r.PathValue("type"), r.PathValue("key")
	body, _ := io.ReadAll(r.Body)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	rm := hs.rooms[roomID]
	if rm == nil || rm.members[s.user] != "join" {
		mxErr(w, 403, "M_FORBIDDEN", "not in room")
		return
	}
	it := hs.append(roomID, &fevent{Type: typ, Sender: s.user, StateKey: str(key), Content: body}, token(r), "")
	writeJSON(w, 200, map[string]string{"event_id": it.evt.EventID})
}

func (hs *Homeserver) getState(w http.ResponseWriter, r *http.Request, s session) {
	roomID, typ, key := r.PathValue("room"), r.PathValue("type"), r.PathValue("key")
	hs.mu.Lock()
	defer hs.mu.Unlock()
	rm := hs.rooms[roomID]
	if rm == nil || rm.members[s.user] != "join" {
		mxErr(w, 403, "M_FORBIDDEN", "not in room")
		return
	}
	e := rm.state[typ][key]
	if e == nil {
		mxErr(w, 404, "M_NOT_FOUND", "no state")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(e.Content)
}

func (hs *Homeserver) redact(w http.ResponseWriter, r *http.Request, s session) {
	roomID, target, txn := r.PathValue("room"), r.PathValue("event"), r.PathValue("txn")
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	key := token(r) + "|" + roomID + "|redact|" + txn
	if ev, ok := hs.txns[key]; ok {
		writeJSON(w, 200, map[string]string{"event_id": ev})
		return
	}
	rm := hs.rooms[roomID]
	if rm == nil || rm.members[s.user] != "join" {
		mxErr(w, 403, "M_FORBIDDEN", "not in room")
		return
	}
	var orig *fevent
	for _, it := range hs.stream {
		if it.evt != nil && it.evt.EventID == target {
			orig = it.evt
		}
	}
	if orig == nil {
		mxErr(w, 404, "M_NOT_FOUND", "no event")
		return
	}
	if orig.Sender != s.user && rm.state["m.room.create"][""].Sender != s.user {
		mxErr(w, 403, "M_FORBIDDEN", "not allowed to redact")
		return
	}
	if body == nil {
		body = map[string]any{}
	}
	body["redacts"] = target // room v11+: in content
	it := hs.append(roomID, &fevent{Type: "m.room.redaction", Sender: s.user, Content: raw(body), Redacts: target}, token(r), txn)
	orig.Content = raw(map[string]any{})
	hs.txns[key] = it.evt.EventID
	writeJSON(w, 200, map[string]string{"event_id": it.evt.EventID})
}

func (hs *Homeserver) displayNameLocked(user string) (string, bool) {
	ad := hs.acctData[user]
	if ad == nil {
		return "", false
	}
	v, ok := ad["_displayname"]
	if !ok {
		return "", false
	}
	var s string
	_ = json.Unmarshal(v, &s)
	return s, true
}

func (hs *Homeserver) joinedMembers(w http.ResponseWriter, r *http.Request, s session) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	rm := hs.rooms[r.PathValue("room")]
	if rm == nil || rm.members[s.user] != "join" {
		mxErr(w, 403, "M_FORBIDDEN", "not in room")
		return
	}
	joined := map[string]any{}
	for u, m := range rm.members {
		if m == "join" {
			dn, _ := hs.displayNameLocked(u)
			joined[u] = map[string]string{"display_name": dn}
		}
	}
	writeJSON(w, 200, map[string]any{"joined": joined})
}

func (hs *Homeserver) members(w http.ResponseWriter, r *http.Request, s session) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	rm := hs.rooms[r.PathValue("room")]
	if rm == nil {
		mxErr(w, 403, "M_FORBIDDEN", "not in room")
		return
	}
	var chunk []*fevent
	for _, e := range rm.state["m.room.member"] {
		chunk = append(chunk, e)
	}
	writeJSON(w, 200, map[string]any{"chunk": chunk})
}

func (hs *Homeserver) receipt(w http.ResponseWriter, r *http.Request, s session) {
	roomID, rtype, ev := r.PathValue("room"), r.PathValue("rtype"), r.PathValue("event")
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.pos++
	content := map[string]any{ev: map[string]any{rtype: map[string]any{s.user: map[string]int64{"ts": time.Now().UnixMilli()}}}}
	hs.stream = append(hs.stream, &item{pos: hs.pos, room: roomID, ephemeral: true, evt: &fevent{Type: "m.receipt", Content: raw(content)}})
	close(hs.wake)
	hs.wake = make(chan struct{})
	writeJSON(w, 200, map[string]any{})
}

// SetDown makes the homeserver answer every authenticated request with 503,
// as when it can't be reached.
func (hs *Homeserver) SetDown(down bool) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.down = down
}

func (hs *Homeserver) logout(w http.ResponseWriter, r *http.Request, s session) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	delete(hs.sessions, token(r))
	writeJSON(w, 200, map[string]any{})
}

// getProfile answers for any user who has an account or a profile, and
// M_NOT_FOUND for anyone else.
func (hs *Homeserver) getProfile(w http.ResponseWriter, r *http.Request, s session) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	user := r.PathValue("user")
	dn, named := hs.displayNameLocked(user)
	if _, ok := hs.users[user]; !ok && !named {
		mxErr(w, 404, "M_NOT_FOUND", "no such user")
		return
	}
	out := map[string]string{}
	if named {
		out["displayname"] = dn
	}
	writeJSON(w, 200, out)
}

func (hs *Homeserver) getDisplayName(w http.ResponseWriter, r *http.Request, s session) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	dn, ok := hs.displayNameLocked(r.PathValue("user"))
	if !ok {
		mxErr(w, 404, "M_NOT_FOUND", "no profile")
		return
	}
	writeJSON(w, 200, map[string]string{"displayname": dn})
}

func (hs *Homeserver) putDisplayName(w http.ResponseWriter, r *http.Request, s session) {
	var req struct {
		DisplayName string `json:"displayname"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	hs.SetDisplayName(s.user, req.DisplayName)
	writeJSON(w, 200, map[string]any{})
}

// SetDisplayName sets a user's profile name (shown in later joins).
func (hs *Homeserver) SetDisplayName(user, name string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.acctData[user] == nil {
		hs.acctData[user] = map[string]json.RawMessage{}
	}
	hs.acctData[user]["_displayname"] = raw(name)
}

func (hs *Homeserver) upload(w http.ResponseWriter, r *http.Request, s session) {
	data, _ := io.ReadAll(r.Body)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.n++
	mid := fmt.Sprintf("m%d", hs.n)
	hs.media[mid] = mediaItem{data, r.Header.Get("Content-Type")}
	writeJSON(w, 200, map[string]string{"content_uri": "mxc://" + hs.Name + "/" + mid})
}

func (hs *Homeserver) download(w http.ResponseWriter, r *http.Request, s session) {
	hs.mu.Lock()
	m, ok := hs.media[r.PathValue("media")]
	hs.mu.Unlock()
	if !ok || r.PathValue("server") != hs.Name {
		mxErr(w, 404, "M_NOT_FOUND", "no media")
		return
	}
	w.Header().Set("Content-Type", m.ctype)
	_, _ = w.Write(m.data)
}

// UploadRaw stores media directly (test setup) and returns its mxc URI.
func (hs *Homeserver) UploadRaw(data []byte, ctype string) string {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.n++
	mid := fmt.Sprintf("m%d", hs.n)
	hs.media[mid] = mediaItem{data, ctype}
	return "mxc://" + hs.Name + "/" + mid
}

// MediaBytes returns stored media by mxc URI.
func (hs *Homeserver) MediaBytes(mxc string) []byte {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	i := strings.LastIndexByte(mxc, '/')
	return hs.media[mxc[i+1:]].data
}

// Event is a room event as tests see it.
type Event struct {
	ID      string
	Type    string
	Sender  string
	Content map[string]any
	Redacts string
}

// Timeline returns a room's events in order.
func (hs *Homeserver) Timeline(roomID string) []Event {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	var out []Event
	for _, it := range hs.stream {
		if it.room != roomID || it.ephemeral || it.evt == nil {
			continue
		}
		var c map[string]any
		_ = json.Unmarshal(it.evt.Content, &c)
		out = append(out, Event{ID: it.evt.EventID, Type: it.evt.Type, Sender: it.evt.Sender, Content: c, Redacts: it.evt.Redacts})
	}
	return out
}

// Receipts returns the m.read receipts sent in a room, as user → event.
func (hs *Homeserver) Receipts(roomID string) map[string]string {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	out := map[string]string{}
	for _, it := range hs.stream {
		if it.room != roomID || !it.ephemeral {
			continue
		}
		var c map[string]map[string]map[string]any
		_ = json.Unmarshal(it.evt.Content, &c)
		for ev, types := range c {
			for u := range types["m.read"] {
				out[u] = ev
			}
		}
	}
	return out
}

// Membership returns a user's membership in a room.
func (hs *Homeserver) Membership(roomID, user string) string {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if rm := hs.rooms[roomID]; rm != nil {
		return rm.members[user]
	}
	return ""
}

func (hs *Homeserver) sync(w http.ResponseWriter, r *http.Request, s session) {
	since, _ := strconv.Atoi(r.URL.Query().Get("since"))
	timeout, _ := strconv.Atoi(r.URL.Query().Get("timeout"))
	if timeout > 2000 {
		timeout = 2000
	}
	deadline := time.Now().Add(time.Duration(timeout) * time.Millisecond)
	tok := token(r)
	for {
		hs.mu.Lock()
		resp, any := hs.buildSync(s, tok, since)
		wake := hs.wake
		hs.mu.Unlock()
		if any || time.Now().After(deadline) {
			writeJSON(w, 200, resp)
			return
		}
		select {
		case <-wake:
		case <-time.After(time.Until(deadline)):
		case <-r.Context().Done():
			return
		}
	}
}

func (hs *Homeserver) buildSync(s session, tok string, since int) (map[string]any, bool) {
	join := map[string]any{}
	invite := map[string]any{}
	var toDevice []any
	found := false
	type jr struct{ timeline, ephemeral []any }
	joined := map[string]*jr{}
	// Positions only grow along the stream: start after since.
	start := sort.Search(len(hs.stream), func(i int) bool { return hs.stream[i].pos > since })
	for _, it := range hs.stream[start:] {
		if it.toUser != "" {
			if it.toUser == s.user && it.toDevice == s.device {
				toDevice = append(toDevice, it.evt)
				found = true
			}
			continue
		}
		rm := hs.rooms[it.room]
		if rm == nil {
			continue
		}
		membership := rm.members[s.user]
		if membership == "invite" && it.evt.Type == "m.room.member" && it.evt.StateKey != nil && *it.evt.StateKey == s.user {
			strip := []any{map[string]any{"type": it.evt.Type, "sender": it.evt.Sender, "state_key": s.user, "content": it.evt.Content, "event_id": it.evt.EventID, "origin_server_ts": it.evt.TS}}
			if n := rm.state["m.room.name"][""]; n != nil {
				strip = append(strip, map[string]any{"type": "m.room.name", "sender": n.Sender, "state_key": "", "content": n.Content})
			}
			invite[it.room] = map[string]any{"invite_state": map[string]any{"events": strip}}
			found = true
			continue
		}
		if membership != "join" && !(it.evt.Type == "m.room.member" && it.evt.StateKey != nil && *it.evt.StateKey == s.user) {
			continue
		}
		r := joined[it.room]
		if r == nil {
			r = &jr{}
			joined[it.room] = r
		}
		if it.ephemeral {
			r.ephemeral = append(r.ephemeral, it.evt)
		} else {
			e := *it.evt
			if it.txnToken == tok && it.txnID != "" {
				e.Unsigned = map[string]any{"transaction_id": it.txnID}
			}
			r.timeline = append(r.timeline, &e)
		}
		found = true
	}
	for roomID, r := range joined {
		join[roomID] = map[string]any{
			"timeline":  map[string]any{"events": nonNil(r.timeline), "limited": false},
			"ephemeral": map[string]any{"events": nonNil(r.ephemeral)},
			"state":     map[string]any{"events": []any{}},
		}
	}
	otk := len(hs.otks[s.user][s.device])
	resp := map[string]any{
		"next_batch":                       strconv.Itoa(hs.pos),
		"rooms":                            map[string]any{"join": join, "invite": invite, "leave": map[string]any{}},
		"to_device":                        map[string]any{"events": nonNil(toDevice)},
		"device_one_time_keys_count":       map[string]int{"signed_curve25519": otk},
		"device_unused_fallback_key_types": []string{"signed_curve25519"},
	}
	return resp, found
}

func nonNil(v []any) []any {
	if v == nil {
		return []any{}
	}
	return v
}

func (hs *Homeserver) keysUpload(w http.ResponseWriter, r *http.Request, s session) {
	var req struct {
		DeviceKeys  json.RawMessage            `json:"device_keys"`
		OneTimeKeys map[string]json.RawMessage `json:"one_time_keys"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if len(req.DeviceKeys) > 0 && string(req.DeviceKeys) != "null" {
		if hs.devKeys[s.user] == nil {
			hs.devKeys[s.user] = map[string]json.RawMessage{}
		}
		hs.devKeys[s.user][s.device] = req.DeviceKeys
	}
	if hs.otks[s.user] == nil {
		hs.otks[s.user] = map[string]map[string]json.RawMessage{}
	}
	if hs.otks[s.user][s.device] == nil {
		hs.otks[s.user][s.device] = map[string]json.RawMessage{}
	}
	for k, v := range req.OneTimeKeys {
		hs.otks[s.user][s.device][k] = v
	}
	writeJSON(w, 200, map[string]any{"one_time_key_counts": map[string]int{"signed_curve25519": len(hs.otks[s.user][s.device])}})
}

func (hs *Homeserver) keysQuery(w http.ResponseWriter, r *http.Request, s session) {
	var req struct {
		DeviceKeys map[string][]string `json:"device_keys"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	dk := map[string]any{}
	master, self, usr := map[string]any{}, map[string]any{}, map[string]any{}
	for u := range req.DeviceKeys {
		devs := map[string]json.RawMessage{}
		for d, k := range hs.devKeys[u] {
			devs[d] = k
		}
		dk[u] = devs
		if x := hs.xsigning[u]; x != nil {
			if v, ok := x["master"]; ok {
				master[u] = v
			}
			if v, ok := x["self_signing"]; ok {
				self[u] = v
			}
			if v, ok := x["user_signing"]; ok && u == s.user {
				usr[u] = v
			}
		}
	}
	writeJSON(w, 200, map[string]any{"device_keys": dk, "master_keys": master, "self_signing_keys": self, "user_signing_keys": usr, "failures": map[string]any{}})
}

func (hs *Homeserver) keysClaim(w http.ResponseWriter, r *http.Request, s session) {
	var req struct {
		OneTimeKeys map[string]map[string]string `json:"one_time_keys"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	out := map[string]any{}
	for u, devs := range req.OneTimeKeys {
		ud := map[string]any{}
		for d := range devs {
			keys := hs.otks[u][d]
			ids := make([]string, 0, len(keys))
			for k := range keys {
				ids = append(ids, k)
			}
			sort.Strings(ids)
			if len(ids) > 0 {
				ud[d] = map[string]json.RawMessage{ids[0]: keys[ids[0]]}
				delete(keys, ids[0])
			}
		}
		out[u] = ud
	}
	writeJSON(w, 200, map[string]any{"one_time_keys": out, "failures": map[string]any{}})
}

func (hs *Homeserver) sendToDevice(w http.ResponseWriter, r *http.Request, s session) {
	var req struct {
		Messages map[string]map[string]json.RawMessage `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	typ := r.PathValue("type")
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for u, devs := range req.Messages {
		for d, c := range devs {
			targets := []string{d}
			if d == "*" {
				targets = targets[:0]
				for dev := range hs.devKeys[u] {
					targets = append(targets, dev)
				}
			}
			for _, dev := range targets {
				hs.pos++
				hs.stream = append(hs.stream, &item{pos: hs.pos, toUser: u, toDevice: dev, evt: &fevent{Type: typ, Sender: s.user, Content: c}})
			}
		}
	}
	close(hs.wake)
	hs.wake = make(chan struct{})
	writeJSON(w, 200, map[string]any{})
}

func (hs *Homeserver) deviceSigningUpload(w http.ResponseWriter, r *http.Request, s session) {
	var req map[string]json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&req)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.xsigning[s.user] == nil {
		hs.xsigning[s.user] = map[string]json.RawMessage{}
	}
	for _, k := range []string{"master_key", "self_signing_key", "user_signing_key"} {
		if v, ok := req[k]; ok {
			hs.xsigning[s.user][strings.TrimSuffix(k, "_key")] = v
		}
	}
	writeJSON(w, 200, map[string]any{})
}

func (hs *Homeserver) putAccountData(w http.ResponseWriter, r *http.Request, s session) {
	body, _ := io.ReadAll(r.Body)
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.acctData[s.user] == nil {
		hs.acctData[s.user] = map[string]json.RawMessage{}
	}
	hs.acctData[s.user][r.PathValue("type")] = body
	writeJSON(w, 200, map[string]any{})
}

func (hs *Homeserver) getAccountData(w http.ResponseWriter, r *http.Request, s session) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	v, ok := hs.acctData[s.user][r.PathValue("type")]
	if !ok {
		mxErr(w, 404, "M_NOT_FOUND", "no account data")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(v)
}

// UserIDs is a helper for tests that build Matrix IDs.
func UserIDs(ids ...string) []id.UserID {
	out := make([]id.UserID, len(ids))
	for i, s := range ids {
		out[i] = id.UserID(s)
	}
	return out
}
