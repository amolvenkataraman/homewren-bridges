// SPDX-License-Identifier: AGPL-3.0-or-later

// Command homewren-discord-conformance runs the Discord bridge against the fake
// Discord (package fakediscord) and puts the conformance suite's remote
// control (../../../conformance/README.md) in front of it. It is for tests
// only: it never talks to the real Discord.
//
// Environment, as the suite sets it: HOMEWREN_URL, HOMEWREN_BRIDGE_TOKEN,
// BRIDGE_STATE_DIR and REMOTE_CONTROL_ADDR (a loopback address).
//
// The fake Discord lives in this process's memory, so this adapter doesn't
// declare "restart"; nor "import", "act_as" or "members", which the Discord
// bridge doesn't do (it adds Discord people when they first speak), nor
// "status", which needs a Discord that refuses a post for good.
//
// It declares "open" (discord/<user id> opens a DM portal), "open_group"
// (discord/<channel id> links a channel) and "labels" (household members
// are relayed under their names). A remote user's targets are their
// snowflakes; the direct chat with suite user X is chat "@X", the bot's DM
// channel with them. What the bridge posts for someone at home comes back as
// from "bridge" with their name: the webhook's username in a channel, or the
// "**Name**: " prefix of a bot post (taken off the text). In a DM the bot
// speaks for the owner, so its unlabelled posts there carry the owner's
// address as the name.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"homewren-bridges/discord/bridge"
	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/fakediscord"
	"homewren-bridges/discord/hfcp"
)

// Replies only come in: Discord webhooks can't reply, so the bridge quotes
// the message an HFCP reply answers ("replies_in").
var features = []string{"messages", "edit", "delete", "reactions", "replies_in", "files", "open", "open_group", "labels"}

// unknownTarget is a well-formed snowflake that names nobody.
const unknownTarget = "99999999999999999"

// The suite's message and file shapes.
type rfile struct {
	Name string `json:"name"`
	Mime string `json:"mime"`
	Data []byte `json:"data"`
}

type rmsg struct {
	ID        string              `json:"id"`
	Chat      string              `json:"chat"`
	From      string              `json:"from"`
	Name      string              `json:"name,omitempty"`
	Text      string              `json:"text"`
	ReplyTo   string              `json:"reply_to,omitempty"`
	Files     []rfile             `json:"files,omitempty"`
	Edited    bool                `json:"edited"`
	Deleted   bool                `json:"deleted"`
	Reactions map[string][]string `json:"reactions,omitempty"`
}

type adapter struct {
	fake *fakediscord.Fake
	b    *bridge.Bridge

	mu     sync.Mutex
	users  map[string]discordapi.User // suite id → Discord user
	ids    map[string]string          // Discord user id → suite id
	chats  map[string]string          // suite group chat → channel id
	seen   map[string][]rmsg          // channel → messages seen, to report deletes
	cdnURL string
	owner  string // the bridge's owner, from GET /bridge
}

func main() {
	ctl := os.Getenv("REMOTE_CONTROL_ADDR")
	host, _, err := net.SplitHostPort(ctl)
	if err != nil || (host != "127.0.0.1" && host != "localhost") {
		log.Fatal("REMOTE_CONTROL_ADDR must be a loopback address")
	}
	fake := fakediscord.New()
	defer fake.Close()
	dir := os.Getenv("BRIDGE_STATE_DIR")
	os.MkdirAll(dir, 0o700)
	b, err := bridge.New(bridge.Config{
		HFCPURL: os.Getenv("HOMEWREN_URL"), HFCPToken: os.Getenv("HOMEWREN_BRIDGE_TOKEN"), DiscordToken: fake.Token,
		DiscordAPI: fake.API(), DiscordGateway: fake.GatewayURL(), DiscordCDN: []string{fake.CDN()},
		State: filepath.Join(dir, "discord-state.json"), MinBackoff: 20 * time.Millisecond,
	}, log.New(os.Stderr, "discord: ", log.LstdFlags))
	if err != nil {
		log.Fatal(err)
	}
	a := &adapter{fake: fake, b: b, users: map[string]discordapi.User{}, ids: map[string]string{fake.Bot.ID: "bridge"},
		chats: map[string]string{}, seen: map[string][]rmsg{}}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		if err := b.Run(ctx); err != nil && ctx.Err() == nil {
			log.Fatal(err)
		}
	}()
	srv := &http.Server{Addr: ctl, Handler: a.mux(ctx)}
	go func() { <-ctx.Done(); srv.Close() }()
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func (a *adapter) mux(ctx context.Context) *http.ServeMux {
	m := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if v == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	m.HandleFunc("GET /remote/info", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"name": "discord (fake Discord)", "features": features, "unknown_target": unknownTarget}, nil)
	})
	m.HandleFunc("POST /remote/users", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ ID, Name, Account string }
		json.NewDecoder(r.Body).Decode(&in)
		if in.Account != "" {
			reply(w, nil, fmt.Errorf("the Discord bridge has no linked accounts"))
			return
		}
		u := a.fake.NewUser(in.ID, in.Name)
		a.mu.Lock()
		a.users[in.ID], a.ids[u.ID] = u, in.ID
		a.mu.Unlock()
		reply(w, map[string]string{"target": u.ID}, nil)
	})
	m.HandleFunc("POST /remote/chats", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID, Title string
			History   []any
			Portal    *bool
		}
		json.NewDecoder(r.Body).Decode(&in)
		if len(in.History) > 0 {
			reply(w, nil, fmt.Errorf("the Discord bridge doesn't import history"))
			return
		}
		ch := a.fake.AddChannel(in.Title)
		a.mu.Lock()
		a.chats[in.ID] = ch.ID
		a.mu.Unlock()
		if in.Portal == nil || *in.Portal {
			if err := a.b.Link(ctx, ch.ID); err != nil { // the one hook (bridge/conformance_hook.go)
				reply(w, nil, err)
				return
			}
		}
		reply(w, map[string]string{"target": ch.ID}, nil)
	})
	m.HandleFunc("GET /remote/chats/{chat}/messages", func(w http.ResponseWriter, r *http.Request) {
		reply(w, a.list(r.PathValue("chat")), nil)
	})
	m.HandleFunc("POST /remote/messages", func(w http.ResponseWriter, r *http.Request) {
		var in rmsg
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			reply(w, nil, err)
			return
		}
		a.mu.Lock()
		u, ok := a.users[in.From]
		ch := a.chats[in.Chat]
		a.mu.Unlock()
		if !ok {
			reply(w, nil, fmt.Errorf("no user %q", in.From))
			return
		}
		var opts []fakediscord.SayOpt
		if in.ReplyTo != "" {
			opts = append(opts, fakediscord.Reply(in.ReplyTo))
		}
		for _, f := range in.Files {
			opts = append(opts, fakediscord.Attach(f.Name, f.Mime, f.Data))
		}
		var dm discordapi.Message
		switch {
		case strings.HasPrefix(in.Chat, "@"): // the direct chat with a user
			if in.Chat[1:] != in.From {
				reply(w, nil, fmt.Errorf("only %s writes in %s", in.Chat[1:], in.Chat))
				return
			}
			dm = a.fake.SayDM(u, in.Text, opts...)
		case ch != "":
			dm = a.fake.Say(ch, u, in.Text, opts...)
		default:
			reply(w, nil, fmt.Errorf("no chat %q", in.Chat))
			return
		}
		reply(w, rmsg{ID: dm.ID, Chat: in.Chat, From: in.From, Text: dm.Content}, nil)
	})
	m.HandleFunc("PATCH /remote/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Text string }
		json.NewDecoder(r.Body).Decode(&in)
		a.fake.Edit(r.PathValue("id"), in.Text)
		reply(w, nil, nil)
	})
	m.HandleFunc("DELETE /remote/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.fake.Delete(r.PathValue("id"))
		reply(w, nil, nil)
	})
	react := func(add bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			a.mu.Lock()
			u := a.users[r.PathValue("user")]
			a.mu.Unlock()
			a.fake.React(r.PathValue("id"), u, r.PathValue("key"), add)
			reply(w, nil, nil)
		}
	}
	m.HandleFunc("PUT /remote/messages/{id}/reactions/{key}/{user}", react(true))
	m.HandleFunc("DELETE /remote/messages/{id}/reactions/{key}/{user}", react(false))
	return m
}

// channel is the Discord channel behind a suite chat: a group chat's, or
// for "@X" the bot's DM channel with X ("" while there is none).
func (a *adapter) channel(chat string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.HasPrefix(chat, "@") {
		u, ok := a.users[chat[1:]]
		if !ok {
			return ""
		}
		c, _ := a.fake.DMChannel(u.ID)
		return c.ID
	}
	return a.chats[chat]
}

// label is the "**Name**: " the bot puts before someone's text.
var label = regexp.MustCompile(`^\*\*((?:\\.|[^*\\])+)\*\*: `)

var escaped = regexp.MustCompile(`\\(.)`)

func unescape(s string) string { return escaped.ReplaceAllString(s, "$1") }

// list is a channel's messages in the suite's shape. The fake forgets
// deleted messages; the adapter remembers them, so a delete shows.
func (a *adapter) list(chat string) []rmsg {
	ch := a.channel(chat)
	if ch == "" {
		return []rmsg{}
	}
	now := map[string]rmsg{}
	var order []string
	for _, dm := range a.fake.Messages(ch) {
		m := rmsg{ID: dm.ID, Chat: chat, Text: dm.Content, Edited: dm.EditedTimestamp != nil}
		a.mu.Lock()
		m.From = a.ids[dm.Author.ID]
		a.mu.Unlock()
		switch {
		case dm.WebhookID != "":
			m.From, m.Name = "bridge", dm.Author.Username
		case dm.Author.ID == a.fake.Bot.ID:
			if l := label.FindStringSubmatch(dm.Content); l != nil {
				m.Name, m.Text = unescape(l[1]), dm.Content[len(l[0]):]
			} else if strings.HasPrefix(chat, "@") {
				m.Name = a.ownerAddr()
			}
		}
		if dm.MessageReference != nil {
			m.ReplyTo = dm.MessageReference.MessageID
		}
		for _, at := range dm.Attachments {
			m.Files = append(m.Files, rfile{Name: at.Filename, Mime: at.ContentType, Data: fetch(at.URL)})
		}
		if rs := a.fake.Reactions(dm.ID); len(rs) > 0 {
			m.Reactions = map[string][]string{}
			for emoji, users := range rs {
				for _, u := range users {
					a.mu.Lock()
					m.Reactions[emoji] = append(m.Reactions[emoji], a.ids[u])
					a.mu.Unlock()
				}
			}
		}
		now[m.ID] = m
		order = append(order, m.ID)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []rmsg
	for _, old := range a.seen[ch] {
		if _, ok := now[old.ID]; !ok {
			out = append(out, rmsg{ID: old.ID, Chat: chat, From: old.From, Name: old.Name, Deleted: true})
		}
	}
	for _, id := range order {
		out = append(out, now[id])
	}
	a.seen[ch] = out
	if out == nil {
		out = []rmsg{}
	}
	return out
}

// ownerAddr asks HFCP once for the bridge's owner.
func (a *adapter) ownerAddr() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.owner == "" {
		var self struct {
			Owner string `json:"owner"`
		}
		c := &hfcp.Client{Base: hfcp.TrimSlash(os.Getenv("HOMEWREN_URL")), Token: os.Getenv("HOMEWREN_BRIDGE_TOKEN")}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.Do(ctx, "GET", "/bridge", "", nil, &self); err != nil {
			log.Printf("GET /bridge: %v", err)
		}
		a.owner = self.Owner
	}
	return a.owner
}

// fetch reads a file from the fake Discord's CDN (in this process).
func fetch(u string) []byte {
	res, err := http.Get(u)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return b
}
