// SPDX-License-Identifier: AGPL-3.0-or-later

// Package fakediscord is a small in-memory Discord for tests: the Gateway
// over WebSocket (hello, heartbeats, identify, resume with replay, invalid
// sessions) and the REST routes the bridge uses (messages, reactions,
// webhooks, multipart attachments, users, guild members, DM channels, a
// CDN, enforced nonces), with rate-limit headers, and 429s, server errors
// and resets on demand. Ids are real-looking snowflakes: they grow with
// time and tell their age.
//
// Users made with NewUser are members of the one guild; NewStranger makes
// one who shares no guild with the bot, so the bot can't DM them (50007),
// as on Discord. CloseDMs makes a member refuse the bot's DMs.
package fakediscord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"homewren-bridges/discord/discordapi"
)

// Fake is one fake Discord with one guild.
type Fake struct {
	Server      *httptest.Server
	Token       string
	Bot         discordapi.User
	Guild       discordapi.Guild
	HeartbeatMS int
	// NoMessageContent makes identify fail like a bot whose privileged
	// Message Content intent is switched off.
	NoMessageContent bool
	// NoPresence does the same for the privileged Presence Intent.
	NoPresence bool
	NoWebhooks bool
	// OnCreate, if set, is called with each message the bot or a webhook
	// posts, as it is stored (load tests time deliveries with it).
	OnCreate func(discordapi.Message)
	// NonceWindow is how long an enforced nonce is remembered (Discord:
	// "the past few minutes"; default five).
	NonceWindow time.Duration

	mu         sync.Mutex
	next       int64
	msgs       map[string]*discordapi.Message
	order      []string
	reactions  map[string]map[string][]string // message → emoji → user ids
	webhooks   map[string]*discordapi.Webhook
	files      map[string][]byte // CDN path → bytes
	conn       *websocket.Conn
	live       bool // identified or resumed: dispatches flow
	session    string
	seq        int64
	log        []frame // every dispatch of the session, for resume
	identifies int
	resumes    int
	limits     map[string]int // route prefix → 429s still to give
	fails      []failRule
	failed     int
	posts      []Post
	intents    int
	users      map[string]discordapi.User
	members    map[string]bool                      // user id → in the guild
	closed     map[string]bool                      // user id → refuses the bot's DMs
	dms        map[string]discordapi.Channel        // user id → the bot's DM channel with them
	nonces     map[string]nonceUse                  // author id + "/" + nonce → the message it made
	noResume   bool                                 // refuse resumes: a new session replays nothing
	presences  map[string]discordapi.PresenceUpdate // user id → what they show
	lose       bool                                 // drop dispatches: neither sent nor kept for a resume
}

type nonceUse struct {
	msg string
	at  time.Time
}

// failRule makes requests fail: n more of those whose "METHOD /path"
// starts with prefix answer status, or get the connection closed with no
// answer when status is 0.
type failRule struct {
	prefix string
	n      int
	status int
}

type frame struct {
	seq int64
	t   string
	d   any
}

// Post is one message posted through a webhook, as received.
type Post struct {
	Webhook         string
	Username        string
	Content         string
	AllowedMentions *discordapi.AllowedMentions
	Files           []discordapi.File
}

// New starts a fake Discord; Close it when done.
func New() *Fake {
	f := &Fake{
		Token:       "fake-bot-token",
		Bot:         discordapi.User{ID: "900000000000000001", Username: "HFCP", Bot: true},
		HeartbeatMS: 45000,
		msgs:        map[string]*discordapi.Message{},
		reactions:   map[string]map[string][]string{},
		webhooks:    map[string]*discordapi.Webhook{},
		files:       map[string][]byte{},
		limits:      map[string]int{},
		users:       map[string]discordapi.User{},
		members:     map[string]bool{},
		closed:      map[string]bool{},
		dms:         map[string]discordapi.Channel{},
		nonces:      map[string]nonceUse{},
	}
	f.Guild = discordapi.Guild{ID: f.id(), Name: "Household"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /gateway", f.gateway)
	mux.HandleFunc("GET /cdn/", f.limit(f.cdn))
	api := "/api/v10"
	mux.HandleFunc("GET "+api+"/gateway/bot", f.auth(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]any{"url": f.GatewayURL()})
	}))
	mux.HandleFunc("GET "+api+"/channels/{c}", f.auth(f.getChannel))
	mux.HandleFunc("GET "+api+"/users/{u}", f.auth(f.getUser))
	mux.HandleFunc("GET "+api+"/guilds/{g}/members/{u}", f.auth(f.getMember))
	mux.HandleFunc("POST "+api+"/users/@me/channels", f.auth(f.createDM))
	mux.HandleFunc("POST "+api+"/channels/{c}/messages", f.auth(f.botPost))
	mux.HandleFunc("GET "+api+"/channels/{c}/messages", f.auth(f.listMessages))
	mux.HandleFunc("PATCH "+api+"/channels/{c}/messages/{m}", f.auth(f.botEdit))
	mux.HandleFunc("DELETE "+api+"/channels/{c}/messages/{m}", f.auth(f.botDelete))
	mux.HandleFunc("PUT "+api+"/channels/{c}/messages/{m}/reactions/{e}/@me", f.auth(f.botReact(true)))
	mux.HandleFunc("DELETE "+api+"/channels/{c}/messages/{m}/reactions/{e}/@me", f.auth(f.botReact(false)))
	mux.HandleFunc("GET "+api+"/channels/{c}/webhooks", f.auth(f.listWebhooks))
	mux.HandleFunc("POST "+api+"/channels/{c}/webhooks", f.auth(f.createWebhook))
	mux.HandleFunc("POST "+api+"/webhooks/{id}/{token}", f.limit(f.execWebhook))
	mux.HandleFunc("PATCH "+api+"/webhooks/{id}/{token}/messages/{m}", f.limit(f.editWebhookMsg))
	mux.HandleFunc("DELETE "+api+"/webhooks/{id}/{token}/messages/{m}", f.limit(f.deleteWebhookMsg))
	f.Server = httptest.NewServer(mux)
	return f
}

func (f *Fake) Close() {
	f.mu.Lock()
	if f.conn != nil {
		f.conn.CloseNow()
	}
	f.mu.Unlock()
	f.Server.Close()
}

// API is the REST base for the bridge's config.
func (f *Fake) API() string { return f.Server.URL + "/api/v10" }

// GatewayURL is where bots connect.
func (f *Fake) GatewayURL() string {
	return "ws" + strings.TrimPrefix(f.Server.URL, "http") + "/gateway"
}

// CDN is the file origin.
func (f *Fake) CDN() string { return f.Server.URL + "/cdn" }

// id makes a snowflake: the time since Discord's epoch, so ids grow with
// time and tell their age as Discord's do.
func (f *Fake) id() string {
	sf := (time.Now().UnixMilli() - discordapi.Epoch) << 22
	if sf <= f.next {
		sf = f.next + 1
	}
	f.next = sf
	return strconv.FormatInt(sf, 10)
}

// AddChannel makes a text channel in the guild.
func (f *Fake) AddChannel(name string) discordapi.Channel {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := discordapi.Channel{ID: f.id(), Type: 0, GuildID: f.Guild.ID, Name: name}
	f.Guild.Channels = append(f.Guild.Channels, c)
	return c
}

// NewUser makes a Discord user in the guild, with an avatar on the CDN.
func (f *Fake) NewUser(username, globalName string) discordapi.User {
	u := f.NewStranger(username, globalName)
	f.mu.Lock()
	f.members[u.ID] = true
	f.mu.Unlock()
	return u
}

// NewStranger makes a Discord user who shares no guild with the bot.
func (f *Fake) NewStranger(username, globalName string) discordapi.User {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := discordapi.User{ID: f.id(), Username: username, GlobalName: globalName, Avatar: "a" + f.id()}
	f.users[u.ID] = u
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{200, 10, 10, 255})
	png.Encode(&buf, img)
	f.files["/cdn/avatars/"+u.ID+"/"+u.Avatar+".png"] = buf.Bytes()
	return u
}

// CloseDMs makes a user refuse DMs from the bot (or allow them again).
func (f *Fake) CloseDMs(user string, closed bool) {
	f.mu.Lock()
	f.closed[user] = closed
	f.mu.Unlock()
}

// DMChannel is the bot's DM channel with a user, if one is open.
func (f *Fake) DMChannel(user string) (discordapi.Channel, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.dms[user]
	return c, ok
}

// dm finds or opens the DM channel with a user; call with mu held.
func (f *Fake) dm(u discordapi.User) discordapi.Channel {
	if c, ok := f.dms[u.ID]; ok {
		return c
	}
	c := discordapi.Channel{ID: f.id(), Type: discordapi.ChannelDM, Recipients: []discordapi.User{u}}
	f.dms[u.ID] = c
	return c
}

// SayDM sends the bot a direct message as a user, opening the DM channel
// if needed. The Gateway carries it only to a bot that asked for the
// Direct Messages intent.
func (f *Fake) SayDM(u discordapi.User, text string, opts ...SayOpt) discordapi.Message {
	f.mu.Lock()
	ch := f.dm(u)
	m := &discordapi.Message{ID: f.id(), ChannelID: ch.ID, Author: u, Content: text, Timestamp: time.Now().UTC().Truncate(time.Millisecond), Attachments: []discordapi.Attachment{}}
	for _, o := range opts {
		o(m, f)
	}
	m.Member = nil // DMs carry no guild member
	f.store(m)
	c := *m
	f.mu.Unlock()
	f.dispatch("MESSAGE_CREATE", c)
	return c
}

// SetPresence changes what a guild member shows: status is online, idle,
// dnd or offline, on one kind of client (desktop, mobile or web). A bot
// without the Presence Intent isn't told.
func (f *Fake) SetPresence(u discordapi.User, status, client string) {
	p := discordapi.PresenceUpdate{GuildID: f.Guild.ID, Status: status}
	p.User.ID = u.ID
	switch client {
	case "desktop":
		p.ClientStatus.Desktop = status
	case "mobile":
		p.ClientStatus.Mobile = status
	case "web":
		p.ClientStatus.Web = status
	}
	f.mu.Lock()
	if f.presences == nil {
		f.presences = map[string]discordapi.PresenceUpdate{}
	}
	f.presences[u.ID] = p
	on := f.intents&discordapi.IntentGuildPresences != 0
	f.mu.Unlock()
	if on {
		f.dispatch("PRESENCE_UPDATE", p)
	}
}

// SayOpt changes a message a user sends.
type SayOpt func(*discordapi.Message, *Fake)

// Reply makes the message a reply.
func Reply(to string) SayOpt {
	return func(m *discordapi.Message, _ *Fake) {
		m.Type = discordapi.MessageReply
		m.MessageReference = &discordapi.MessageReference{MessageID: to, ChannelID: m.ChannelID}
	}
}

// Attach adds a file.
func Attach(name, ctype string, data []byte) SayOpt {
	return func(m *discordapi.Message, f *Fake) {
		id := f.id()
		path := "/cdn/attachments/" + m.ChannelID + "/" + id + "/" + name
		f.files[path] = data
		m.Attachments = append(m.Attachments, discordapi.Attachment{ID: id, Filename: name, Size: int64(len(data)), URL: f.Server.URL + path, ContentType: ctype})
	}
}

// Nick gives the author a server nickname.
func Nick(n string) SayOpt {
	return func(m *discordapi.Message, _ *Fake) { m.Member = &discordapi.Member{Nick: n} }
}

// Mention adds a mentioned user (put <@id> in the text).
func Mention(u discordapi.User) SayOpt {
	return func(m *discordapi.Message, _ *Fake) { m.Mentions = append(m.Mentions, u) }
}

// Say posts a message as a Discord user.
func (f *Fake) Say(channel string, u discordapi.User, text string, opts ...SayOpt) discordapi.Message {
	f.mu.Lock()
	m := &discordapi.Message{ID: f.id(), ChannelID: channel, GuildID: f.Guild.ID, Author: u, Content: text, Timestamp: time.Now().UTC().Truncate(time.Millisecond), Attachments: []discordapi.Attachment{}}
	for _, o := range opts {
		o(m, f)
	}
	f.store(m)
	c := *m
	f.mu.Unlock()
	f.dispatch("MESSAGE_CREATE", c)
	return c
}

// Edit changes a user's message.
func (f *Fake) Edit(id, text string) {
	f.mu.Lock()
	m := f.msgs[id]
	now := time.Now().UTC()
	m.Content, m.EditedTimestamp = text, &now
	c := *m
	f.mu.Unlock()
	f.dispatch("MESSAGE_UPDATE", c)
}

// Delete removes a message, as its author or a moderator.
func (f *Fake) Delete(id string) {
	f.mu.Lock()
	m := f.msgs[id]
	delete(f.msgs, id)
	f.mu.Unlock()
	f.dispatch("MESSAGE_DELETE", discordapi.MessageDelete{ID: id, ChannelID: m.ChannelID, GuildID: m.GuildID})
}

// React adds or removes a user's reaction.
func (f *Fake) React(id string, u discordapi.User, emoji string, add bool) {
	f.mu.Lock()
	m := f.msgs[id]
	f.setReaction(id, u.ID, emoji, add)
	f.mu.Unlock()
	r := discordapi.Reaction{UserID: u.ID, ChannelID: m.ChannelID, MessageID: id, GuildID: m.GuildID, Emoji: discordapi.Emoji{Name: emoji}}
	t := "MESSAGE_REACTION_REMOVE"
	if add {
		t = "MESSAGE_REACTION_ADD"
		if m.GuildID != "" { // DM reactions carry no member
			r.Member = &discordapi.Member{User: &u}
		}
	}
	f.dispatch(t, r)
}

func (f *Fake) setReaction(id, user, emoji string, add bool) {
	if f.reactions[id] == nil {
		f.reactions[id] = map[string][]string{}
	}
	us := f.reactions[id][emoji]
	out := []string{}
	for _, x := range us {
		if x != user {
			out = append(out, x)
		}
	}
	if add {
		out = append(out, user)
	}
	if len(out) == 0 {
		delete(f.reactions[id], emoji)
	} else {
		f.reactions[id][emoji] = out
	}
}

// Message returns a message by id.
func (f *Fake) Message(id string) (discordapi.Message, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.msgs[id]
	if !ok {
		return discordapi.Message{}, false
	}
	return *m, true
}

// Messages lists a channel's messages, oldest first.
func (f *Fake) Messages(channel string) []discordapi.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []discordapi.Message
	for _, id := range f.order {
		if m, ok := f.msgs[id]; ok && m.ChannelID == channel {
			out = append(out, *m)
		}
	}
	slices.SortFunc(out, func(a, b discordapi.Message) int { return discordapi.CompareIDs(a.ID, b.ID) })
	return out
}

// SayAt posts a message as a Discord user as if made at t: its id and
// timestamp are from then (for catch-up limits). Its MESSAGE_CREATE goes
// out now, like any.
func (f *Fake) SayAt(channel string, u discordapi.User, text string, t time.Time) discordapi.Message {
	f.mu.Lock()
	sf := (t.UnixMilli()-discordapi.Epoch)<<22 | int64(len(f.order)%4096)
	m := &discordapi.Message{ID: strconv.FormatInt(sf, 10), ChannelID: channel, GuildID: f.Guild.ID, Author: u, Content: text, Timestamp: t.UTC().Truncate(time.Millisecond), Attachments: []discordapi.Attachment{}}
	if c, _ := f.channel(channel); c.Type == discordapi.ChannelDM {
		m.GuildID = ""
	}
	f.store(m)
	c := *m
	f.mu.Unlock()
	f.dispatch("MESSAGE_CREATE", c)
	return c
}

// RefuseResume makes Discord refuse to resume sessions (invalid session),
// so a reconnecting bot starts a new one, which replays nothing.
func (f *Fake) RefuseResume(refuse bool) {
	f.mu.Lock()
	f.noResume = refuse
	f.mu.Unlock()
}

// Lose drops dispatches while on: the connection stays up, but events are
// neither sent nor kept for a resume, as when a bot's queue overflowed and
// Discord didn't replay. Messages are still stored (REST lists them).
func (f *Fake) Lose(lose bool) {
	f.mu.Lock()
	f.lose = lose
	f.mu.Unlock()
}

// listMessages serves the channel message list like Discord: with after,
// the oldest limit messages after that id; with before (or neither), the
// newest limit messages before it (or of all). Newest first, without
// guild_id or member (REST message objects carry neither).
func (f *Fake) listMessages(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	_, ok := f.channel(r.PathValue("c"))
	f.mu.Unlock()
	if !ok {
		fail(w, 404, 10003, "Unknown Channel")
		return
	}
	after, before := r.URL.Query().Get("after"), r.URL.Query().Get("before")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	all := f.Messages(r.PathValue("c"))
	out := []discordapi.Message{}
	if after != "" {
		for _, m := range all {
			if discordapi.CompareIDs(m.ID, after) > 0 {
				out = append(out, m)
				if len(out) == limit {
					break
				}
			}
		}
		slices.Reverse(out)
	} else {
		for i := len(all) - 1; i >= 0 && len(out) < limit; i-- {
			if before == "" || discordapi.CompareIDs(all[i].ID, before) < 0 {
				out = append(out, all[i])
			}
		}
	}
	for i := range out {
		out[i].GuildID, out[i].Member = "", nil
	}
	reply(w, 200, out)
}

// Reactions on a message: emoji → user ids.
func (f *Fake) Reactions(id string) map[string][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string][]string{}
	for k, v := range f.reactions[id] {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// Posts lists what came in through webhooks.
func (f *Fake) Posts() []Post {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Post(nil), f.posts...)
}

// Counts reports identifies and resumes.
func (f *Fake) Counts() (identifies, resumes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.identifies, f.resumes
}

// Intents the bot identified with.
func (f *Fake) Intents() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.intents
}

// RateLimit makes the next n requests whose "METHOD /path" starts with
// prefix (after /api/v10) answer 429.
func (f *Fake) RateLimit(prefix string, n int) {
	f.mu.Lock()
	f.limits[prefix] = n
	f.mu.Unlock()
}

// Fail makes the next n REST or CDN requests whose "METHOD /path" (after
// /api/v10, for REST) starts with prefix fail: with this HTTP status, or, with
// status 0, by closing the connection without an answer (a reset). An
// empty prefix takes Discord's whole REST API down (the Gateway stays).
// Fail(prefix, 0, 0) ends it.
func (f *Fake) Fail(prefix string, n, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails = slices.DeleteFunc(f.fails, func(r failRule) bool { return r.prefix == prefix })
	if n > 0 {
		f.fails = append(f.fails, failRule{prefix, n, status})
	}
}

// Failed reports how many requests Fail has failed so far.
func (f *Fake) Failed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed
}

// Kick drops the bot's connection the way a network blip would (resumable).
func (f *Fake) Kick() {
	f.mu.Lock()
	c := f.conn
	f.conn, f.live = nil, false
	f.mu.Unlock()
	if c != nil {
		c.Close(4000, "kicked")
	}
}

// Live reports whether a bot is connected and receiving dispatches.
func (f *Fake) Live() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live
}

func (f *Fake) store(m *discordapi.Message) {
	f.msgs[m.ID] = m
	f.order = append(f.order, m.ID)
}

// dispatch logs an event in the session and sends it if the bot is live.
// DM events go only to a bot with the Direct Messages intents.
func (f *Fake) dispatch(t string, d any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.isDMEvent(d) {
		need := discordapi.IntentDirectMessages
		if strings.HasPrefix(t, "MESSAGE_REACTION") {
			need = discordapi.IntentDirectMessageReact
		}
		if f.intents&need == 0 {
			return
		}
	}
	if f.lose && t != "READY" && t != "GUILD_CREATE" && t != "RESUMED" {
		return
	}
	f.seq++
	f.log = append(f.log, frame{f.seq, t, d})
	if f.live && f.conn != nil {
		f.write(f.conn, map[string]any{"op": 0, "t": t, "s": f.seq, "d": d})
	}
}

// isDMEvent: a message event in a DM channel; call with mu held.
func (f *Fake) isDMEvent(d any) bool {
	var ch string
	switch v := d.(type) {
	case discordapi.Message:
		ch = v.ChannelID
	case discordapi.MessageDelete:
		ch = v.ChannelID
	case discordapi.Reaction:
		ch = v.ChannelID
	default:
		return false
	}
	for _, c := range f.dms {
		if c.ID == ch {
			return true
		}
	}
	return false
}

// write sends a frame; call with mu held.
func (f *Fake) write(c *websocket.Conn, v any) {
	b, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Write(ctx, websocket.MessageText, b)
}

func (f *Fake) gateway(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("v") != "10" || r.URL.Query().Get("encoding") != "json" {
		http.Error(w, "v=10&encoding=json", 400)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	f.mu.Lock()
	if f.conn != nil {
		f.conn.CloseNow()
	}
	f.conn, f.live = c, false
	f.write(c, map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": f.HeartbeatMS}})
	f.mu.Unlock()
	ctx := r.Context()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			f.mu.Lock()
			if f.conn == c {
				f.conn, f.live = nil, false
			}
			f.mu.Unlock()
			return
		}
		var p struct {
			Op int             `json:"op"`
			D  json.RawMessage `json:"d"`
		}
		json.Unmarshal(b, &p)
		f.mu.Lock()
		if f.conn != c {
			f.mu.Unlock()
			return
		}
		switch p.Op {
		case 1:
			f.write(c, map[string]any{"op": 11})
		case 2:
			var id struct {
				Token   string `json:"token"`
				Intents int    `json:"intents"`
			}
			json.Unmarshal(p.D, &id)
			f.identifies++
			f.intents = id.Intents
			if id.Token != f.Token {
				f.mu.Unlock()
				c.Close(4004, "Authentication failed.")
				return
			}
			if (f.NoMessageContent && id.Intents&discordapi.IntentMessageContent != 0) ||
				(f.NoPresence && id.Intents&discordapi.IntentGuildPresences != 0) {
				f.mu.Unlock()
				c.Close(4014, "Disallowed intent(s).")
				return
			}
			f.session, f.seq, f.log, f.live = "s"+f.id(), 0, nil, true
			ready := discordapi.Ready{V: 10, User: f.Bot, SessionID: f.session, ResumeGatewayURL: f.GatewayURL(), Guilds: []discordapi.Guild{{ID: f.Guild.ID}}}
			g := f.Guild
			if f.intents&discordapi.IntentGuildPresences != 0 {
				for _, p := range f.presences {
					if p.Status != "offline" {
						g.Presences = append(g.Presences, p)
					}
				}
			}
			f.mu.Unlock()
			f.dispatch("READY", ready)
			f.dispatch("GUILD_CREATE", g)
			continue
		case 6:
			var rs struct {
				Token     string `json:"token"`
				SessionID string `json:"session_id"`
				Seq       int64  `json:"seq"`
			}
			json.Unmarshal(p.D, &rs)
			f.resumes++
			if rs.Token != f.Token || rs.SessionID != f.session || f.noResume {
				f.write(c, map[string]any{"op": 9, "d": false})
				break
			}
			for _, fr := range f.log {
				if fr.seq > rs.Seq {
					f.write(c, map[string]any{"op": 0, "t": fr.t, "s": fr.seq, "d": fr.d})
				}
			}
			f.live = true
			f.mu.Unlock()
			f.dispatch("RESUMED", map[string]any{})
			continue
		}
		f.mu.Unlock()
	}
}

func (f *Fake) cdn(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	b, ok := f.files[r.URL.Path]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Write(b)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-RateLimit-Limit", "5")
	w.Header().Set("X-RateLimit-Remaining", "4")
	w.Header().Set("X-RateLimit-Reset-After", "0.05")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

func fail(w http.ResponseWriter, status, code int, msg string) {
	reply(w, status, map[string]any{"code": code, "message": msg})
}

// limit answers 429 when a test asked for one.
func (f *Fake) limit(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v10")
		f.mu.Lock()
		for i, rule := range f.fails {
			if rule.n > 0 && strings.HasPrefix(key, rule.prefix) {
				f.fails[i].n--
				f.failed++
				f.mu.Unlock()
				if rule.status == 0 {
					if hj, ok := w.(http.Hijacker); ok {
						if c, _, err := hj.Hijack(); err == nil {
							c.Close()
							return
						}
					}
					panic(http.ErrAbortHandler)
				}
				fail(w, rule.status, 0, http.StatusText(rule.status))
				return
			}
		}
		for p, n := range f.limits {
			if n > 0 && strings.HasPrefix(key, p) {
				f.limits[p] = n - 1
				f.mu.Unlock()
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset-After", "0.3")
				w.Header().Set("Retry-After", "1")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(429)
				w.Write([]byte(`{"message":"You are being rate limited.","retry_after":0.3,"global":false}`))
				return
			}
		}
		f.mu.Unlock()
		h(w, r)
	}
}

func (f *Fake) auth(h http.HandlerFunc) http.HandlerFunc {
	return f.limit(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bot "+f.Token {
			fail(w, 401, 0, "401: Unauthorized")
			return
		}
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "DiscordBot (") {
			fail(w, 400, 0, "bad user agent")
			return
		}
		h(w, r)
	})
}

// channel finds a guild channel or a DM channel; call with mu held.
func (f *Fake) channel(id string) (discordapi.Channel, bool) {
	for _, c := range f.Guild.Channels {
		if c.ID == id {
			return c, true
		}
	}
	for _, c := range f.dms {
		if c.ID == id {
			return c, true
		}
	}
	return discordapi.Channel{}, false
}

func (f *Fake) getUser(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	u, ok := f.users[r.PathValue("u")]
	if r.PathValue("u") == f.Bot.ID {
		u, ok = f.Bot, true
	}
	f.mu.Unlock()
	if !ok {
		fail(w, 404, discordapi.CodeUnknownUser, "Unknown User")
		return
	}
	reply(w, 200, u)
}

func (f *Fake) getMember(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	u, ok := f.users[r.PathValue("u")]
	in := ok && f.members[u.ID] && r.PathValue("g") == f.Guild.ID
	f.mu.Unlock()
	if r.PathValue("g") != f.Guild.ID {
		fail(w, 404, 10004, "Unknown Guild")
		return
	}
	if !in {
		fail(w, 404, discordapi.CodeUnknownMember, "Unknown Member")
		return
	}
	reply(w, 200, discordapi.Member{User: &u})
}

// createDM opens the bot's DM channel with a user. Like Discord, it refuses
// (50007) a user who shares no guild with the bot.
func (f *Fake) createDM(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RecipientID string `json:"recipient_id"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	u, ok := f.users[in.RecipientID]
	if !ok {
		f.mu.Unlock()
		fail(w, 400, 50033, "Invalid Recipient(s)")
		return
	}
	if !f.members[u.ID] {
		f.mu.Unlock()
		fail(w, 403, discordapi.CodeCannotDM, "Cannot send messages to this user")
		return
	}
	c := f.dm(u)
	f.mu.Unlock()
	reply(w, 200, c)
}

func (f *Fake) getChannel(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	c, ok := f.channel(r.PathValue("c"))
	f.mu.Unlock()
	if !ok {
		fail(w, 404, 10003, "Unknown Channel")
		return
	}
	reply(w, 200, c)
}

// readSend decodes JSON or multipart (payload_json + files[n]).
func readSend(r *http.Request) (discordapi.Send, error) {
	var s discordapi.Send
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			return s, err
		}
		if err := json.Unmarshal([]byte(r.FormValue("payload_json")), &s); err != nil {
			return s, err
		}
		for i := 0; ; i++ {
			fhs := r.MultipartForm.File[fmt.Sprintf("files[%d]", i)]
			if len(fhs) == 0 {
				break
			}
			fh := fhs[0]
			rd, _ := fh.Open()
			b, _ := io.ReadAll(rd)
			rd.Close()
			s.Files = append(s.Files, discordapi.File{Name: fh.Filename, Type: fh.Header.Get("Content-Type"), Data: b})
		}
		return s, nil
	}
	err := json.NewDecoder(r.Body).Decode(&s)
	return s, err
}

func (f *Fake) newMessage(channel string, author discordapi.User, s discordapi.Send) *discordapi.Message {
	guild := f.Guild.ID
	if c, _ := f.channel(channel); c.Type == discordapi.ChannelDM {
		guild = ""
	}
	m := &discordapi.Message{ID: f.id(), ChannelID: channel, GuildID: guild, Author: author, Content: s.Content, Timestamp: time.Now().UTC(), Attachments: []discordapi.Attachment{}}
	for _, file := range s.Files {
		id := f.id()
		path := "/cdn/attachments/" + channel + "/" + id + "/" + file.Name
		f.files[path] = file.Data
		m.Attachments = append(m.Attachments, discordapi.Attachment{ID: id, Filename: file.Name, Size: int64(len(file.Data)), URL: f.Server.URL + path, ContentType: file.Type})
	}
	if s.Reference != nil {
		m.Type, m.MessageReference = discordapi.MessageReply, s.Reference
	}
	f.store(m)
	return m
}

func (f *Fake) botPost(w http.ResponseWriter, r *http.Request) {
	s, err := readSend(r)
	if err != nil || (s.Content == "" && len(s.Files) == 0) {
		fail(w, 400, 50006, "Cannot send an empty message")
		return
	}
	if len([]rune(s.Content)) > 2000 {
		fail(w, 400, 50035, "content too long")
		return
	}
	f.mu.Lock()
	ch, ok := f.channel(r.PathValue("c"))
	if !ok {
		f.mu.Unlock()
		fail(w, 404, 10003, "Unknown Channel")
		return
	}
	if ch.Type == discordapi.ChannelDM && (f.closed[ch.Recipients[0].ID] || !f.members[ch.Recipients[0].ID]) {
		f.mu.Unlock()
		fail(w, 403, discordapi.CodeCannotDM, "Cannot send messages to this user")
		return
	}
	// An enforced nonce the bot used in the window returns that message.
	key := f.Bot.ID + "/" + s.Nonce
	window := f.NonceWindow
	if window <= 0 {
		window = 5 * time.Minute
	}
	if s.Nonce != "" && s.EnforceNonce {
		if u, ok := f.nonces[key]; ok && time.Since(u.at) < window {
			if prev, ok := f.msgs[u.msg]; ok {
				c := *prev
				f.mu.Unlock()
				reply(w, 200, c)
				return
			}
		}
	}
	m := f.newMessage(r.PathValue("c"), f.Bot, s)
	if s.Nonce != "" && s.EnforceNonce {
		f.nonces[key] = nonceUse{m.ID, time.Now()}
	}
	c := *m
	f.mu.Unlock()
	if f.OnCreate != nil {
		f.OnCreate(c)
	}
	f.dispatch("MESSAGE_CREATE", c)
	reply(w, 200, c)
}

func (f *Fake) editAs(w http.ResponseWriter, id, author, content string) {
	f.mu.Lock()
	m, ok := f.msgs[id]
	if !ok || m.Author.ID != author {
		f.mu.Unlock()
		fail(w, 404, 10008, "Unknown Message")
		return
	}
	now := time.Now().UTC()
	m.Content, m.EditedTimestamp = content, &now
	c := *m
	f.mu.Unlock()
	f.dispatch("MESSAGE_UPDATE", c)
	reply(w, 200, c)
}

func (f *Fake) botEdit(w http.ResponseWriter, r *http.Request) {
	var s discordapi.Send
	json.NewDecoder(r.Body).Decode(&s)
	f.editAs(w, r.PathValue("m"), f.Bot.ID, s.Content)
}

// botDelete removes any message (the bot is taken to have Manage Messages).
func (f *Fake) botDelete(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	_, ok := f.msgs[r.PathValue("m")]
	f.mu.Unlock()
	if !ok {
		fail(w, 404, 10008, "Unknown Message")
		return
	}
	f.Delete(r.PathValue("m"))
	w.WriteHeader(204)
}

func (f *Fake) botReact(add bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, emoji := r.PathValue("m"), r.PathValue("e")
		f.mu.Lock()
		m, ok := f.msgs[id]
		if !ok {
			f.mu.Unlock()
			fail(w, 404, 10008, "Unknown Message")
			return
		}
		f.setReaction(id, f.Bot.ID, emoji, add)
		ev := discordapi.Reaction{UserID: f.Bot.ID, ChannelID: m.ChannelID, MessageID: id, GuildID: m.GuildID, Emoji: discordapi.Emoji{Name: emoji}}
		f.mu.Unlock()
		if add {
			if ev.GuildID != "" {
				ev.Member = &discordapi.Member{User: &f.Bot}
			}
			f.dispatch("MESSAGE_REACTION_ADD", ev)
		} else {
			f.dispatch("MESSAGE_REACTION_REMOVE", ev)
		}
		w.WriteHeader(204)
	}
}

func (f *Fake) listWebhooks(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []discordapi.Webhook{}
	for _, h := range f.webhooks {
		if h.ChannelID == r.PathValue("c") {
			out = append(out, *h)
		}
	}
	reply(w, 200, out)
}

func (f *Fake) createWebhook(w http.ResponseWriter, r *http.Request) {
	if f.NoWebhooks {
		fail(w, 403, 50013, "Missing Permissions")
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	defer f.mu.Unlock()
	bot := f.Bot
	h := &discordapi.Webhook{ID: f.id(), Type: 1, ChannelID: r.PathValue("c"), Name: in.Name, Token: "wh-" + f.id(), User: &bot}
	f.webhooks[h.ID] = h
	reply(w, 200, h)
}

func (f *Fake) hook(r *http.Request) *discordapi.Webhook {
	h := f.webhooks[r.PathValue("id")]
	if h == nil || h.Token != r.PathValue("token") {
		return nil
	}
	return h
}

func (f *Fake) execWebhook(w http.ResponseWriter, r *http.Request) {
	s, err := readSend(r)
	if err != nil || (s.Content == "" && len(s.Files) == 0) {
		fail(w, 400, 50006, "Cannot send an empty message")
		return
	}
	lower := strings.ToLower(s.Username)
	if strings.Contains(lower, "discord") || strings.Contains(lower, "clyde") || len([]rune(s.Username)) > 80 {
		fail(w, 400, 50035, "Invalid Form Body: username")
		return
	}
	f.mu.Lock()
	h := f.hook(r)
	if h == nil {
		f.mu.Unlock()
		fail(w, 404, 10015, "Unknown Webhook")
		return
	}
	f.posts = append(f.posts, Post{Webhook: h.ID, Username: s.Username, Content: s.Content, AllowedMentions: s.AllowedMentions, Files: s.Files})
	name := s.Username
	if name == "" {
		name = h.Name
	}
	m := f.newMessage(h.ChannelID, discordapi.User{ID: h.ID, Username: name, Bot: true}, s)
	m.WebhookID = h.ID
	c := *m
	f.mu.Unlock()
	if f.OnCreate != nil {
		f.OnCreate(c)
	}
	f.dispatch("MESSAGE_CREATE", c)
	if r.URL.Query().Get("wait") != "true" {
		w.WriteHeader(204)
		return
	}
	reply(w, 200, c)
}

func (f *Fake) editWebhookMsg(w http.ResponseWriter, r *http.Request) {
	var s discordapi.Send
	json.NewDecoder(r.Body).Decode(&s)
	f.mu.Lock()
	h := f.hook(r)
	f.mu.Unlock()
	if h == nil {
		fail(w, 404, 10015, "Unknown Webhook")
		return
	}
	f.editAs(w, r.PathValue("m"), h.ID, s.Content)
}

func (f *Fake) deleteWebhookMsg(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	h := f.hook(r)
	m, ok := f.msgs[r.PathValue("m")]
	f.mu.Unlock()
	if h == nil || !ok || m.WebhookID != h.ID {
		fail(w, 404, 10008, "Unknown Message")
		return
	}
	f.Delete(m.ID)
	w.WriteHeader(204)
}
