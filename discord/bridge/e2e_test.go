// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"context"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"homewren-bridges/discord/bridge"
	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/fakediscord"
)

type msg struct {
	ID      string `json:"id"`
	N       int64  `json:"n"`
	From    struct{ Addr, Device string }
	Type    string `json:"type"`
	Body    *struct{ Text string }
	ReplyTo *string `json:"reply_to"`
	Edited  bool    `json:"edited"`
	Deleted bool    `json:"deleted"`
	Origin  *struct {
		Net        string `json:"net"`
		RemoteID   string `json:"remote_id"`
		RemoteFrom string `json:"remote_from"`
	} `json:"origin"`
	Files []struct {
		ID, Name, URL string
		Size          int64
	} `json:"files"`
	Reactions map[string][]string `json:"reactions"`
}

func (m msg) text() string {
	if m.Body == nil {
		return ""
	}
	return m.Body.Text
}

type conv struct {
	ID       string  `json:"id"`
	Type     string  `json:"type"`
	Title    *string `json:"title"`
	Tier     string  `json:"tier"`
	Features []string
	Bridges  []struct {
		ID, Net, Name string
	} `json:"bridges"`
	Security struct {
		Level   string `json:"level"`
		Parties []struct {
			Kind, Name, Host, Level, Why string
		} `json:"parties"`
	} `json:"security"`
	Members []struct {
		Addr        string `json:"addr"`
		DisplayName string `json:"display_name"`
		Kind        string `json:"kind"`
	} `json:"members"`
}

func (p *person) history(convID string) []msg {
	var h struct{ Messages []msg }
	p.must("GET", "/conversations/"+convID+"/messages?limit=200", nil, &h)
	return h.Messages
}

func (p *person) findConv(title string) *conv {
	var cs []conv
	p.must("GET", "/conversations", nil, &cs)
	for i := range cs {
		if cs[i].Title != nil && *cs[i].Title == title {
			return &cs[i]
		}
	}
	return nil
}

type rig struct {
	t      *testing.T
	s      *server
	alice  *person
	bob    *person
	fake   *fakediscord.Fake
	cfg    bridge.Config
	stop   func()
	cancel context.CancelFunc // stops the bridge without waiting (a crash)
	b      *bridge.Bridge
	bridge struct{ ID, User, Owner string }
}

type testLog struct{ t *testing.T }

func (w testLog) Write(b []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(b)))
	return len(b), nil
}

func newRig(t *testing.T) *rig {
	r := &rig{t: t, s: startHomewren(t)}
	r.alice = r.s.login("alice", "alice-password")
	r.alice.must("PATCH", "/me", map[string]string{"display_name": "Alice"}, nil)
	r.bob = r.s.register("bob")
	var reg struct {
		Bridge struct{ ID, User, Owner string }
		Token  string
	}
	r.alice.must("POST", "/admin/bridges", map[string]any{
		"owner": "alice", "net": "discord", "name": "Discord", "federated": false,
		"reaches": []string{"discord.com", "gateway.discord.gg", "cdn.discordapp.com"},
	}, &reg)
	r.bridge = reg.Bridge
	if r.bridge.User != "*discord/alice" || r.bridge.Owner != "alice" {
		t.Fatalf("bridge %+v", r.bridge)
	}

	r.fake = fakediscord.New()
	t.Cleanup(r.fake.Close)
	r.cfg = bridge.Config{
		HFCPURL:      r.s.base + "/v1",
		HFCPToken:    reg.Token,
		DiscordToken: r.fake.Token,
		DiscordAPI:   r.fake.API(),
		DiscordCDN:   []string{r.fake.CDN()},
		State:        filepath.Join(t.TempDir(), "state.json"),
		MinBackoff:   20 * time.Millisecond,
	}
	return r
}

func (r *rig) start() {
	r.t.Helper()
	b, err := bridge.New(r.cfg, log.New(testLog{r.t}, "bridge: ", 0))
	if err != nil {
		r.t.Fatal(err)
	}
	before, _ := r.fake.Counts() // wait for this bridge's own session, not a closing one
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	r.b, r.cancel = b, cancel
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				r.t.Error("bridge didn't stop")
			}
		})
	}
	r.stop = stop
	r.t.Cleanup(stop)
	waitFor(r.t, "the bridge to connect to Discord", func() bool {
		select {
		case err := <-done:
			done <- err // for stop
			r.t.Fatalf("the bridge stopped: %v", err)
		default:
		}
		n, _ := r.fake.Counts()
		return n > before && r.fake.Live()
	})
}

// The whole bridge against a real homewren and a fake Discord.
func TestBridgeEndToEnd(t *testing.T) {
	r := newRig(t)
	general := r.fake.AddChannel("general")
	random := r.fake.AddChannel("random")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.start()
	if r.fake.Intents()&discordapi.IntentMessageContent == 0 {
		t.Fatal("the bridge must ask for Message Content")
	}

	// The portal: an external conversation with a red lock naming Discord.
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	r.alice.must("GET", "/conversations/"+portal.ID, nil, portal)
	if portal.Tier != "external" || portal.Security.Level != "compromised" {
		t.Fatalf("portal tier %q lock %q", portal.Tier, portal.Security.Level)
	}
	named := false
	for _, p := range portal.Security.Parties {
		if p.Kind == "bridge" && p.Name == "Discord" && p.Level == "compromised" && strings.Contains(p.Why, "discord.com") {
			named = true
		}
	}
	if !named || len(portal.Bridges) != 1 || portal.Bridges[0].Net != "discord" {
		t.Fatalf("lock doesn't name Discord: %+v %+v", portal.Security, portal.Bridges)
	}
	if slices.Contains(portal.Features, "read") || !slices.Contains(portal.Features, "edit") {
		t.Fatalf("features not narrowed to what the bridge carries: %v", portal.Features)
	}
	// Labelled relay: the bridge declared relays_household (before linking),
	// so Alice can add Bob, and his messages go out under his own name.
	var bs []struct {
		ID              string `json:"id"`
		RelaysHousehold bool   `json:"relays_household"`
	}
	r.alice.must("GET", "/me/bridges", nil, &bs)
	if len(bs) != 1 || bs[0].ID != r.bridge.ID || !bs[0].RelaysHousehold {
		t.Fatalf("Alice's bridges: %+v", bs)
	}
	r.alice.must("POST", "/conversations/"+portal.ID+"/members", map[string]string{"addr": "bob"}, nil)

	// Discord → HFCP: Charlie (nickname "Chaz") speaks; a bridged user appears.
	charlie := r.fake.NewUser("charlie", "Charlie")
	dave := r.fake.NewUser("dave", "Dave")
	d1 := r.fake.Say(general.ID, charlie, "hello from Discord <@"+dave.ID+">", fakediscord.Nick("Chaz"), fakediscord.Mention(dave))
	var m1 msg
	waitFor(t, "Charlie's message at home", func() bool {
		h := r.alice.history(portal.ID)
		if len(h) > 0 {
			m1 = h[len(h)-1]
		}
		return m1.Origin != nil
	})
	if m1.From.Addr != "discord/"+charlie.ID || m1.text() != "hello from Discord @Dave" || m1.Origin.Net != "discord" || m1.Origin.RemoteID != d1.ID {
		t.Fatalf("relayed %+v %q", m1, m1.text())
	}
	r.alice.must("GET", "/conversations/"+portal.ID, nil, portal)
	found := false
	for _, mb := range portal.Members {
		if mb.Addr == "discord/"+charlie.ID {
			found = mb.DisplayName == "Chaz (Discord)" && mb.Kind == "bridged"
		}
	}
	if !found {
		t.Fatalf("bridged member: %+v", portal.Members)
	}

	// HFCP → Discord through the webhook, under Alice's name, pinging nobody.
	var a1 msg
	r.alice.must("POST", "/conversations/"+portal.ID+"/messages", map[string]any{"txn": "a1", "type": "msg.text", "body": map[string]string{"text": "hi Chaz @everyone"}}, &a1)
	var da1 discordapi.Message
	waitFor(t, "Alice's message on Discord", func() bool {
		for _, dm := range r.fake.Messages(general.ID) {
			if dm.Content == "hi Chaz @everyone" {
				da1 = dm
				return true
			}
		}
		return false
	})
	posts := r.fake.Posts()
	last := posts[len(posts)-1]
	if da1.WebhookID == "" || da1.Author.Username != "Alice" || last.AllowedMentions == nil || len(last.AllowedMentions.Parse) != 0 {
		t.Fatalf("webhook post %+v %+v", da1, last)
	}
	waitFor(t, "msg.status sent", func() bool {
		var ev struct {
			Events []struct {
				Type string
				Data struct{ Message, Status string }
			}
		}
		r.alice.must("GET", "/events?after=0", nil, &ev)
		for _, e := range ev.Events {
			if e.Type == "msg.status" && e.Data.Message == a1.ID && e.Data.Status == "sent" {
				return true
			}
		}
		return false
	})

	// Edits both ways.
	r.fake.Edit(d1.ID, "hello, edited on Discord")
	waitFor(t, "Discord edit at home", func() bool {
		var m msg
		r.alice.must("GET", "/messages/"+m1.ID, nil, &m)
		return m.Edited && m.text() == "hello, edited on Discord"
	})
	r.alice.must("PATCH", "/messages/"+a1.ID, map[string]any{"body": map[string]string{"text": "hi Chaz (edited at home)"}}, nil)
	waitFor(t, "HFCP edit on Discord", func() bool {
		dm, _ := r.fake.Message(da1.ID)
		return dm.Content == "hi Chaz (edited at home)"
	})

	// Replies both ways.
	d2 := r.fake.Say(general.ID, dave, "replying to Alice", fakediscord.Reply(da1.ID))
	var m2 msg
	waitFor(t, "Dave's reply at home", func() bool {
		for _, m := range r.alice.history(portal.ID) {
			if m.Origin != nil && m.Origin.RemoteID == d2.ID {
				m2 = m
				return true
			}
		}
		return false
	})
	if m2.ReplyTo == nil || *m2.ReplyTo != a1.ID {
		t.Fatalf("reply_to %v, want %s", m2.ReplyTo, a1.ID)
	}
	r.bob.must("POST", "/conversations/"+portal.ID+"/messages", map[string]any{"txn": "b1", "type": "msg.text", "reply_to": m2.ID, "body": map[string]string{"text": "Bob answers Dave"}}, nil)
	waitFor(t, "Bob's reply on Discord", func() bool {
		for _, dm := range r.fake.Messages(general.ID) {
			if strings.HasSuffix(dm.Content, "\nBob answers Dave") && strings.HasPrefix(dm.Content, "> **Dave (Discord)**: replying to Alice") && dm.Author.Username == "Bob" {
				return true
			}
		}
		return false
	})

	// Reactions both ways; the bot's own reactions don't echo back.
	r.fake.React(da1.ID, charlie, "👍", true)
	waitFor(t, "Charlie's reaction at home", func() bool {
		var m msg
		r.alice.must("GET", "/messages/"+a1.ID, nil, &m)
		return slices.Equal(m.Reactions["👍"], []string{"discord/" + charlie.ID})
	})
	r.fake.React(da1.ID, charlie, "👍", false)
	waitFor(t, "Charlie's reaction gone at home", func() bool {
		var m msg
		r.alice.must("GET", "/messages/"+a1.ID, nil, &m)
		return len(m.Reactions["👍"]) == 0
	})
	r.alice.must("PUT", "/messages/"+m1.ID+"/reactions/%E2%9D%A4%EF%B8%8F", nil, nil)
	r.bob.must("PUT", "/messages/"+m1.ID+"/reactions/%E2%9D%A4%EF%B8%8F", nil, nil)
	waitFor(t, "the bot's ❤️ on Discord", func() bool {
		return slices.Equal(r.fake.Reactions(d1.ID)["❤️"], []string{r.fake.Bot.ID})
	})
	r.alice.must("DELETE", "/messages/"+m1.ID+"/reactions/%E2%9D%A4%EF%B8%8F", nil, nil)
	time.Sleep(300 * time.Millisecond)
	if len(r.fake.Reactions(d1.ID)["❤️"]) != 1 {
		t.Fatal("the ❤️ went while Bob still reacts")
	}
	r.bob.must("DELETE", "/messages/"+m1.ID+"/reactions/%E2%9D%A4%EF%B8%8F", nil, nil)
	waitFor(t, "the bot's ❤️ gone", func() bool { return len(r.fake.Reactions(d1.ID)["❤️"]) == 0 })
	var m1now msg
	r.alice.must("GET", "/messages/"+m1.ID, nil, &m1now)
	if len(m1now.Reactions) != 0 {
		t.Fatalf("the bot's reaction echoed home: %v", m1now.Reactions)
	}

	// Files both ways.
	d3 := r.fake.Say(general.ID, charlie, "", fakediscord.Attach("notes.txt", "text/plain", []byte("notes from Discord")))
	var m3 msg
	waitFor(t, "Charlie's file at home", func() bool {
		for _, m := range r.alice.history(portal.ID) {
			if m.Origin != nil && m.Origin.RemoteID == d3.ID {
				m3 = m
				return true
			}
		}
		return false
	})
	if m3.Type != "msg.file" || len(m3.Files) != 1 || m3.Files[0].Name != "notes.txt" || string(r.alice.download(m3.Files[0].URL)) != "notes from Discord" {
		t.Fatalf("file message %+v", m3)
	}
	fid := r.alice.upload([]byte("a household file"), "text/plain")
	r.alice.must("POST", "/conversations/"+portal.ID+"/messages", map[string]any{"txn": "a2", "type": "msg.file", "files": []map[string]string{{"id": fid, "name": "home.txt"}}}, nil)
	waitFor(t, "Alice's file on Discord", func() bool {
		for _, p := range r.fake.Posts() {
			if len(p.Files) == 1 && p.Files[0].Name == "home.txt" && string(p.Files[0].Data) == "a household file" {
				return true
			}
		}
		return false
	})

	// Deletes both ways.
	r.fake.Delete(d1.ID)
	waitFor(t, "Discord delete at home", func() bool {
		var m msg
		r.alice.must("GET", "/messages/"+m1.ID, nil, &m)
		return m.Deleted && m.Body == nil
	})
	r.alice.must("DELETE", "/messages/"+a1.ID, nil, nil)
	waitFor(t, "HFCP delete on Discord", func() bool { _, ok := r.fake.Message(da1.ID); return !ok })

	// A dropped Gateway connection resumes, and what was said meanwhile arrives once.
	r.fake.Kick()
	d4 := r.fake.Say(general.ID, dave, "said while the bridge was away")
	waitFor(t, "the message said during the drop", func() bool {
		n := 0
		for _, m := range r.alice.history(portal.ID) {
			if m.Origin != nil && m.Origin.RemoteID == d4.ID {
				n++
			}
		}
		return n == 1
	})
	if id, res := r.fake.Counts(); id != 1 || res < 1 {
		t.Fatalf("identifies %d resumes %d", id, res)
	}

	// Discord rate limits: a 429 on the webhook is waited out.
	r.fake.RateLimit("POST /webhooks/", 1)
	r.alice.must("POST", "/conversations/"+portal.ID+"/messages", map[string]any{"txn": "a3", "type": "msg.text", "body": map[string]string{"text": "after a rate limit"}}, nil)
	waitFor(t, "the rate-limited message", func() bool {
		for _, dm := range r.fake.Messages(general.ID) {
			if dm.Content == "after a rate limit" {
				return true
			}
		}
		return false
	})

	// No echoes: each side has exactly what was said, once.
	home := map[string]int{}
	for _, m := range r.alice.history(portal.ID) {
		if !m.Deleted {
			k := m.text()
			for _, f := range m.Files {
				k += "|" + f.Name
			}
			home[k]++
		}
	}
	for text, n := range home {
		if n != 1 {
			t.Fatalf("%q is at home %d times", text, n)
		}
	}
	away := map[string]int{}
	for _, dm := range r.fake.Messages(general.ID) {
		k := dm.Content + "|" + dm.Author.ID
		for _, a := range dm.Attachments {
			k += "|" + a.Filename
		}
		away[k]++
	}
	for k, n := range away {
		if n != 1 {
			t.Fatalf("%q is on Discord %d times", k, n)
		}
	}
	// Linking by chat command: Alice asks the bridge's own user. It exists
	// only for her: Bob can't start a chat with it.
	var dm conv
	r.alice.must("POST", "/conversations", map[string]any{"type": "direct", "members": []string{r.bridge.User}}, &dm)
	if code, err := r.bob.call("POST", "/conversations", map[string]any{"type": "direct", "members": []string{r.bridge.User}}, nil); err == nil || code != 404 {
		t.Fatalf("Bob reached Alice's bridge: %d %v", code, err)
	}
	r.alice.must("POST", "/conversations/"+dm.ID+"/messages", map[string]any{"txn": "c1", "type": "msg.text", "body": map[string]string{"text": "channels"}}, nil)
	waitFor(t, "the channel list", func() bool {
		h := r.alice.history(dm.ID)
		return len(h) == 2 && strings.Contains(h[1].text(), "#general: "+general.ID+" (linked)") && strings.Contains(h[1].text(), "#random: "+random.ID)
	})
	r.alice.must("POST", "/conversations/"+dm.ID+"/messages", map[string]any{"txn": "c2", "type": "msg.text", "body": map[string]string{"text": "link " + random.ID}}, nil)
	var rp *conv
	waitFor(t, "the #random portal", func() bool { rp = r.alice.findConv("#random"); return rp != nil })
	r.fake.Say(random.ID, dave, "hello #random")
	waitFor(t, "a message in #random", func() bool {
		h := r.alice.history(rp.ID)
		return len(h) == 1 && h[0].text() == "hello #random"
	})

	// A restart keeps the mapping: no new portal, and edits still find their message.
	// What was said while the bridge was down arrives once, in order, from a
	// catch-up: the new session replays nothing.
	r.stop()
	down1 := r.fake.Say(general.ID, dave, "said while the bridge was down")
	down2 := r.fake.Say(general.ID, dave, "and again")
	r.start()
	waitFor(t, "the messages from while it was down", func() bool {
		var got []string
		for _, m := range r.alice.history(portal.ID) {
			if m.Origin != nil && (m.Origin.RemoteID == down1.ID || m.Origin.RemoteID == down2.ID) {
				got = append(got, m.text())
			}
		}
		return strings.Join(got, "|") == "said while the bridge was down|and again"
	})
	r.fake.Edit(d4.ID, "edited after a restart")
	waitFor(t, "an edit after the restart", func() bool {
		for _, m := range r.alice.history(portal.ID) {
			if m.Origin != nil && m.Origin.RemoteID == d4.ID {
				return m.text() == "edited after a restart"
			}
		}
		return false
	})
	var cs []conv
	r.alice.must("GET", "/conversations", nil, &cs)
	n := 0
	for _, c := range cs {
		if c.Title != nil && *c.Title == "#general" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d #general portals after a restart", n)
	}
}

// Without Manage Webhooks the bot posts HFCP messages itself, prefixed with
// the sender's name, and edits and deletes still cross.
func TestBridgeWithoutWebhooks(t *testing.T) {
	r := newRig(t)
	r.fake.NoWebhooks = true
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.start()
	var portal *conv
	waitFor(t, "the portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	var a1 msg
	r.alice.must("POST", "/conversations/"+portal.ID+"/messages", map[string]any{"txn": "a1", "type": "msg.text", "body": map[string]string{"text": "hello"}}, &a1)
	var id string
	waitFor(t, "the bot's post", func() bool {
		for _, dm := range r.fake.Messages(general.ID) {
			if dm.Content == "**Alice**: hello" && dm.Author.ID == r.fake.Bot.ID {
				id = dm.ID
				return true
			}
		}
		return false
	})
	r.alice.must("PATCH", "/messages/"+a1.ID, map[string]any{"body": map[string]string{"text": "hello again"}}, nil)
	waitFor(t, "the bot's edit", func() bool { m, _ := r.fake.Message(id); return m.Content == "**Alice**: hello again" })
	r.alice.must("DELETE", "/messages/"+a1.ID, nil, nil)
	waitFor(t, "the bot's delete", func() bool { _, ok := r.fake.Message(id); return !ok })
	if h := r.alice.history(portal.ID); len(h) != 1 || !h[0].Deleted {
		t.Fatalf("the bot's own posts echoed home: %+v", h)
	}
}

// open types net/<target> in New chat (spec §10.5): the Conversation, or
// the HTTP status and error text.
func (p *person) open(target string) (*conv, int, string) {
	var c conv
	code, err := p.call("POST", "/conversations", map[string]any{"target": target}, &c)
	if err != nil {
		return nil, code, err.Error()
	}
	return &c, code, ""
}

func (p *person) statusOf(msgID string) (status, reason string) {
	var ev struct {
		Events []struct {
			Type string
			Data struct{ Message, Status, Reason string }
		}
	}
	p.must("GET", "/events?after=0", nil, &ev)
	for _, e := range ev.Events {
		if e.Type == "msg.status" && e.Data.Message == msgID {
			status, reason = e.Data.Status, e.Data.Reason
		}
	}
	return
}

// Open-chat: discord/<channel id> links a channel, discord/<user id> opens
// a DM through the bot; DMs from strangers follow Alice's contact rules.
func TestOpenChat(t *testing.T) {
	r := newRig(t)
	general := r.fake.AddChannel("general")
	charlie := r.fake.NewUser("charlie", "Charlie")
	dave := r.fake.NewUser("dave", "Dave")
	stranger := r.fake.NewStranger("eve", "Eve")
	r.start()

	// A channel: a group portal, as the link command makes.
	g, code, e := r.alice.open("discord/" + general.ID)
	if g == nil || g.Type != "group" || g.Title == nil || *g.Title != "#general" {
		t.Fatalf("open channel: %d %s %+v", code, e, g)
	}
	if again, _, _ := r.alice.open("discord/<#" + general.ID + ">"); again == nil || again.ID != g.ID {
		t.Fatalf("opening it again: %+v", again)
	}
	r.fake.Say(general.ID, charlie, "hi from #general")
	waitFor(t, "a message in the opened channel", func() bool {
		h := r.alice.history(g.ID)
		return len(h) == 1 && h[0].text() == "hi from #general"
	})

	// A person: a direct portal on the bot's DM channel with them.
	d, code, e := r.alice.open("discord/" + charlie.ID)
	if d == nil || d.Type != "direct" {
		t.Fatalf("open DM: %d %s %+v", code, e, d)
	}
	r.alice.must("GET", "/conversations/"+d.ID, nil, d)
	var member bool
	for _, m := range d.Members {
		member = member || (m.Addr == "discord/"+charlie.ID && m.Kind == "bridged")
	}
	if !member || d.Tier != "external" {
		t.Fatalf("DM portal %+v", d)
	}
	dmc, ok := r.fake.DMChannel(charlie.ID)
	if !ok {
		t.Fatal("no DM channel on Discord")
	}
	var a1 msg
	r.alice.must("POST", "/conversations/"+d.ID+"/messages", map[string]any{"txn": "d1", "type": "msg.text", "body": map[string]string{"text": "hi Charlie"}}, &a1)
	waitFor(t, "Alice's DM on Discord, from the bot, plain", func() bool {
		ms := r.fake.Messages(dmc.ID)
		return len(ms) == 1 && ms[0].Author.ID == r.fake.Bot.ID && ms[0].Content == "hi Charlie"
	})
	waitFor(t, "msg.status sent", func() bool { s, _ := r.alice.statusOf(a1.ID); return s == "sent" })
	c1 := r.fake.SayDM(charlie, "hello Alice")
	waitFor(t, "Charlie's DM at home", func() bool {
		for _, m := range r.alice.history(d.ID) {
			if m.Origin != nil && m.Origin.RemoteID == c1.ID {
				return m.From.Addr == "discord/"+charlie.ID && m.text() == "hello Alice"
			}
		}
		return false
	})
	r.alice.must("PATCH", "/messages/"+a1.ID, map[string]any{"body": map[string]string{"text": "hi again"}}, nil)
	waitFor(t, "the DM edit", func() bool {
		ms := r.fake.Messages(dmc.ID)
		return len(ms) > 0 && ms[0].Content == "hi again"
	})
	r.fake.React(c1.ID, charlie, "👍", true) // a reaction in a DM carries no member
	waitFor(t, "a DM reaction at home", func() bool {
		for _, m := range r.alice.history(d.ID) {
			if m.Origin != nil && m.Origin.RemoteID == c1.ID {
				return len(m.Reactions["👍"]) == 1
			}
		}
		return false
	})

	// Dave closed his DMs: the portal opens, but the post fails with a reason.
	dd, code, e := r.alice.open("discord/" + dave.ID)
	if dd == nil {
		t.Fatalf("open Dave: %d %s", code, e)
	}
	r.fake.CloseDMs(dave.ID, true)
	var a2 msg
	r.alice.must("POST", "/conversations/"+dd.ID+"/messages", map[string]any{"txn": "d2", "type": "msg.text", "body": map[string]string{"text": "hi Dave"}}, &a2)
	waitFor(t, "msg.status failed", func() bool {
		s, why := r.alice.statusOf(a2.ID)
		return s == "failed" && strings.Contains(why, "direct messages")
	})

	// What can't be opened.
	for _, c := range []struct {
		target string
		status int
		code   string
	}{
		{"discord/" + stranger.ID, 403, "bridge.not_allowed"}, // shares no server with the bot
		{"discord/99999999999999999", 404, "bridge.not_found"},
		{"discord/general", 400, "bad_request"},
	} {
		got, status, e := r.alice.open(c.target)
		if got != nil || status != c.status || !strings.Contains(e, c.code) {
			t.Errorf("open %s: %d %s %+v", c.target, status, e, got)
		}
	}

	// A DM from someone with no portal: their invitation. Bridge networks
	// default to strangers: allow, so it's an ordinary portal.
	frank := r.fake.NewUser("frank", "Frank")
	r.fake.SayDM(frank, "hi, it's Frank")
	var fc *conv
	waitFor(t, "Frank's DM portal", func() bool {
		var cs []conv
		r.alice.must("GET", "/conversations", nil, &cs)
		for i, c := range cs {
			for _, m := range c.Members {
				if m.Addr == "discord/"+frank.ID {
					fc = &cs[i]
				}
			}
		}
		return fc != nil
	})
	waitFor(t, "Frank's DM at home", func() bool {
		h := r.alice.history(fc.ID)
		return len(h) == 1 && h[0].text() == "hi, it's Frank"
	})

	// With strangers: requests, a new DM waits as a request until Alice accepts.
	r.alice.must("PATCH", "/me/contact-rules", map[string]any{"networks": map[string]any{"discord": map[string]any{"strangers": "requests"}}}, nil)
	grace := r.fake.NewUser("grace", "Grace")
	r.fake.SayDM(grace, "hello from Grace")
	var req []struct {
		Conv struct{ ID string }
		From struct{ Addr string }
	}
	waitFor(t, "Grace's request", func() bool {
		r.alice.must("GET", "/requests", nil, &req)
		return len(req) == 1 && req[0].From.Addr == "discord/"+grace.ID
	})
	r.alice.must("POST", "/requests/"+req[0].Conv.ID+"/accept", map[string]any{}, nil)
	waitFor(t, "Grace's message after accepting", func() bool {
		h := r.alice.history(req[0].Conv.ID)
		return len(h) >= 1 && h[0].text() == "hello from Grace"
	})
	r.alice.must("POST", "/conversations/"+req[0].Conv.ID+"/messages", map[string]any{"txn": "g1", "type": "msg.text", "body": map[string]string{"text": "welcome"}}, nil)
	gdm, _ := r.fake.DMChannel(grace.ID)
	waitFor(t, "Alice's answer to Grace on Discord", func() bool {
		for _, m := range r.fake.Messages(gdm.ID) {
			if m.Content == "welcome" {
				return true
			}
		}
		return false
	})

	// Still with strangers: requests, Alice's own open isn't held: she asked.
	heidi := r.fake.NewUser("heidi", "Heidi")
	hc, code, e := r.alice.open("discord/" + heidi.ID)
	if hc == nil || hc.Type != "direct" {
		t.Fatalf("Alice opening Heidi under strangers: requests: %d %s", code, e)
	}
	r.alice.must("POST", "/conversations/"+hc.ID+"/messages", map[string]any{"txn": "h1", "type": "msg.text", "body": map[string]string{"text": "hi Heidi"}}, nil)
	hdm, _ := r.fake.DMChannel(heidi.ID)
	waitFor(t, "Alice's message to Heidi on Discord", func() bool {
		ms := r.fake.Messages(hdm.ID)
		return len(ms) == 1 && ms[0].Content == "hi Heidi"
	})
	r.alice.must("GET", "/requests", nil, &req)
	if len(req) != 0 {
		t.Fatalf("requests left: %+v", req)
	}
}
