// SPDX-License-Identifier: AGPL-3.0-or-later

package discordapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/fakediscord"
)

func next(t *testing.T, g *discordapi.Gateway, typ string) discordapi.Dispatch {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case d := <-g.Events:
			if d.Type == typ {
				return d
			}
		case <-deadline:
			t.Fatalf("no %s", typ)
		}
	}
}

// Identify with the bridge's intents, READY and GUILD_CREATE, heartbeats
// answered, then a dropped connection resumes the same session and gets
// the dispatches it missed, in order.
func TestGatewayIdentifyHeartbeatResume(t *testing.T) {
	f := fakediscord.New()
	defer f.Close()
	f.HeartbeatMS = 50 // several heartbeats during the test; a missing ACK would reconnect
	ch := f.AddChannel("general")
	rest := &discordapi.REST{Base: f.API(), Token: f.Token}
	g := discordapi.NewGateway(rest, discordapi.BridgeIntents)
	g.MinBackoff = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- g.Run(ctx) }()

	var r discordapi.Ready
	json.Unmarshal(next(t, g, "READY").Data, &r)
	if r.User.ID != f.Bot.ID || r.SessionID == "" {
		t.Fatalf("ready %+v", r)
	}
	var gc discordapi.Guild
	json.Unmarshal(next(t, g, "GUILD_CREATE").Data, &gc)
	if len(gc.Channels) != 1 || gc.Channels[0].Name != "general" {
		t.Fatalf("guild %+v", gc)
	}
	if f.Intents() != discordapi.BridgeIntents || discordapi.BridgeIntents&discordapi.IntentMessageContent == 0 {
		t.Fatalf("intents %d", f.Intents())
	}
	time.Sleep(300 * time.Millisecond) // heartbeats flow; no zombie reconnect
	if id, res := f.Counts(); id != 1 || res != 0 {
		t.Fatalf("identifies %d resumes %d after heartbeats", id, res)
	}

	sam := f.NewUser("sam", "Sam")
	f.Say(ch.ID, sam, "one")
	var m discordapi.Message
	json.Unmarshal(next(t, g, "MESSAGE_CREATE").Data, &m)
	if m.Content != "one" || m.Author.ID != sam.ID {
		t.Fatalf("message %+v", m)
	}

	f.Kick()
	f.Say(ch.ID, sam, "two") // while disconnected
	f.Say(ch.ID, sam, "three")
	json.Unmarshal(next(t, g, "MESSAGE_CREATE").Data, &m)
	if m.Content != "two" {
		t.Fatalf("first replayed %q", m.Content)
	}
	json.Unmarshal(next(t, g, "MESSAGE_CREATE").Data, &m)
	if m.Content != "three" {
		t.Fatalf("second replayed %q", m.Content)
	}
	next(t, g, "RESUMED")
	if id, res := f.Counts(); id != 1 || res != 1 {
		t.Fatalf("identifies %d resumes %d", id, res)
	}
	cancel()
	<-done
}

// A wrong token and a switched-off Message Content intent end the Gateway
// with a fatal error that says what to fix.
func TestGatewayFatal(t *testing.T) {
	f := fakediscord.New()
	defer f.Close()
	for _, tc := range []struct {
		token string
		noMC  bool
		code  int
	}{{"wrong", false, 4004}, {f.Token, true, 4014}} {
		f.NoMessageContent = tc.noMC
		g := discordapi.NewGateway(&discordapi.REST{Base: f.API(), Token: tc.token}, discordapi.BridgeIntents)
		g.URL, g.MinBackoff = f.GatewayURL(), 10*time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := g.Run(ctx)
		cancel()
		var fe *discordapi.FatalError
		if !errors.As(err, &fe) || int(fe.Code) != tc.code {
			t.Fatalf("want fatal %d, got %v", tc.code, err)
		}
	}
}

// The Presence Intent is optional: refused, the bot connects without it, and
// keeps saying what to fix if that isn't enough.
func TestGatewayOptionalPresence(t *testing.T) {
	f := fakediscord.New()
	defer f.Close()
	f.NoPresence = true
	run := func(d time.Duration) error {
		g := discordapi.NewGateway(&discordapi.REST{Base: f.API(), Token: f.Token}, discordapi.BridgeIntents)
		g.Optional = discordapi.IntentGuildPresences
		g.URL, g.MinBackoff = f.GatewayURL(), 10*time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		return g.Run(ctx)
	}
	if err := run(500 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the bot didn't stay connected: %v", err)
	}
	if id, _ := f.Counts(); id != 2 || f.Intents() != discordapi.BridgeIntents {
		t.Fatalf("%d identifies, intents %d", id, f.Intents())
	}
	f.NoMessageContent = true
	var fe *discordapi.FatalError
	if err := run(10 * time.Second); !errors.As(err, &fe) || fe.Code != 4014 {
		t.Fatalf("want fatal 4014, got %v", err)
	}
}

// REST waits out a 429 (retry_after) and succeeds; multipart uploads carry
// payload_json and files; webhook calls send no bot token.
func TestRESTRateLimitAndFiles(t *testing.T) {
	f := fakediscord.New()
	defer f.Close()
	ch := f.AddChannel("general")
	rest := &discordapi.REST{Base: f.API(), Token: f.Token}
	ctx := context.Background()
	wh, err := rest.CreateWebhook(ctx, ch.ID, "HFCP bridge")
	if err != nil {
		t.Fatal(err)
	}
	f.RateLimit("POST /webhooks/", 2)
	start := time.Now()
	m, err := rest.ExecuteWebhook(ctx, wh.ID, wh.Token, discordapi.Send{
		Content: "hello @everyone", Username: "Alice", AllowedMentions: &discordapi.AllowedMentions{Parse: []string{}},
		Files: []discordapi.File{{Name: "a.txt", Type: "text/plain", Data: []byte("file body")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 500*time.Millisecond {
		t.Fatalf("didn't wait out two 429s: %v", time.Since(start))
	}
	if m.WebhookID != wh.ID || len(m.Attachments) != 1 {
		t.Fatalf("message %+v", m)
	}
	p := f.Posts()[0]
	if p.Username != "Alice" || p.AllowedMentions == nil || len(p.AllowedMentions.Parse) != 0 || string(p.Files[0].Data) != "file body" {
		t.Fatalf("post %+v", p)
	}
	data, _, err := rest.Download(ctx, m.Attachments[0].URL, 1<<20)
	if err != nil || string(data) != "file body" {
		t.Fatalf("download %q %v", data, err)
	}
	if _, _, err := rest.Download(ctx, m.Attachments[0].URL, 3); err == nil {
		t.Fatal("size limit")
	}
	if err := rest.DeleteMessage(ctx, ch.ID, "123"); !discordapi.IsNotFound(err) {
		t.Fatalf("want 404, got %v", err)
	}
	bad := &discordapi.REST{Base: f.API(), Token: "nope"}
	if _, err := bad.Channel(ctx, ch.ID); err == nil {
		t.Fatal("bad token accepted")
	}
}

// DMs: users and guild members are looked up; the bot opens a DM channel
// only with someone it shares a server with (50007 otherwise); a closed DM
// refuses posts; DM messages reach a bot with the Direct Messages intent.
func TestDirectMessages(t *testing.T) {
	f := fakediscord.New()
	defer f.Close()
	charlie := f.NewUser("charlie", "Charlie")
	eve := f.NewStranger("eve", "Eve")
	rest := &discordapi.REST{Base: f.API(), Token: f.Token}
	ctx := context.Background()

	if u, err := rest.User(ctx, eve.ID); err != nil || u.Username != "eve" {
		t.Fatalf("user %+v %v", u, err)
	}
	if _, err := rest.User(ctx, "99999999999999999"); !discordapi.IsCode(err, discordapi.CodeUnknownUser) {
		t.Fatalf("unknown user: %v", err)
	}
	if _, err := rest.Member(ctx, f.Guild.ID, charlie.ID); err != nil {
		t.Fatalf("member: %v", err)
	}
	if _, err := rest.Member(ctx, f.Guild.ID, eve.ID); !discordapi.IsCode(err, discordapi.CodeUnknownMember) {
		t.Fatalf("stranger as member: %v", err)
	}
	if _, err := rest.CreateDM(ctx, eve.ID); !discordapi.IsCode(err, discordapi.CodeCannotDM) {
		t.Fatalf("DM with a stranger: %v", err)
	}
	dm, err := rest.CreateDM(ctx, charlie.ID)
	if err != nil || dm.Type != discordapi.ChannelDM || len(dm.Recipients) != 1 || dm.Recipients[0].ID != charlie.ID {
		t.Fatalf("DM %+v %v", dm, err)
	}
	if again, _ := rest.CreateDM(ctx, charlie.ID); again.ID != dm.ID {
		t.Fatal("a second DM channel")
	}
	if c, err := rest.Channel(ctx, dm.ID); err != nil || c.GuildText() {
		t.Fatalf("DM channel %+v %v", c, err)
	}

	g := discordapi.NewGateway(rest, discordapi.BridgeIntents)
	g.MinBackoff = 20 * time.Millisecond
	gctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go g.Run(gctx)
	next(t, g, "GUILD_CREATE")
	m, err := rest.CreateMessage(ctx, dm.ID, discordapi.Send{Content: "**Alice**: hi"})
	if err != nil || m.GuildID != "" {
		t.Fatalf("bot DM %+v %v", m, err)
	}
	sent := f.SayDM(charlie, "hello bot")
	var got discordapi.Message
	for got.ID != sent.ID {
		json.Unmarshal(next(t, g, "MESSAGE_CREATE").Data, &got)
	}
	if got.GuildID != "" || got.ChannelID != dm.ID || got.Author.ID != charlie.ID {
		t.Fatalf("DM event %+v", got)
	}
	f.CloseDMs(charlie.ID, true)
	if _, err := rest.CreateMessage(ctx, dm.ID, discordapi.Send{Content: "again"}); !discordapi.IsCode(err, discordapi.CodeCannotDM) {
		t.Fatalf("closed DMs: %v", err)
	}
}

// Create Message with enforce_nonce: a repeat of the same nonce by the same
// author within the window returns the first message and makes no other
// (Discord: "checked for uniqueness in the past few minutes"); another
// nonce, or the same after the window, makes a new one. Without
// enforce_nonce a nonce changes nothing.
func TestNonce(t *testing.T) {
	f := fakediscord.New()
	defer f.Close()
	ch := f.AddChannel("general")
	rest := &discordapi.REST{Base: f.API(), Token: f.Token, RetryWait: time.Millisecond}
	ctx := context.Background()
	post := func(text, nonce string, enforce bool) discordapi.Message {
		t.Helper()
		m, err := rest.CreateMessage(ctx, ch.ID, discordapi.Send{Content: text, Nonce: nonce, EnforceNonce: enforce})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	a := post("one", "n1", true)
	if again := post("one", "n1", true); again.ID != a.ID {
		t.Fatalf("a repeat made %s, want %s", again.ID, a.ID)
	}
	if b := post("two", "n2", true); b.ID == a.ID {
		t.Fatal("another nonce returned the first message")
	}
	if c := post("loose", "n1x", false); c.ID == post("loose", "n1x", false).ID {
		t.Fatal("a nonce without enforce_nonce deduplicated")
	}
	if n := len(f.Messages(ch.ID)); n != 4 {
		t.Fatalf("%d messages, want 4", n)
	}
	f.NonceWindow = 50 * time.Millisecond
	time.Sleep(60 * time.Millisecond)
	if late := post("one", "n1", true); late.ID == a.ID {
		t.Fatal("the nonce outlived the window")
	}

	// A bot post with an enforced nonce is tried again after a 5xx; a
	// webhook post (no nonce) isn't, since it may have gone out.
	f.Fail("POST /channels/", 1, 500)
	if m := post("after a 500", "n3", true); m.Content != "after a 500" {
		t.Fatalf("%+v", m)
	}
	wh, err := rest.CreateWebhook(ctx, ch.ID, "HFCP bridge")
	if err != nil {
		t.Fatal(err)
	}
	before := f.Failed()
	f.Fail("POST /webhooks/", 1, 500)
	if _, err := rest.ExecuteWebhook(ctx, wh.ID, wh.Token, discordapi.Send{Content: "x", Username: "Alice"}); !discordapi.Transient(err) || f.Failed() != before+1 {
		t.Fatalf("webhook after a 500: %v, %d failures", err, f.Failed()-before)
	}
	f.Fail("POST /webhooks/", 1, 0) // reset: no answer
	if _, err := rest.ExecuteWebhook(ctx, wh.ID, wh.Token, discordapi.Send{Content: "x", Username: "Alice"}); !discordapi.Transient(err) {
		t.Fatalf("webhook after a reset: %v", err)
	}
	for _, m := range f.Messages(ch.ID) {
		if m.Content == "x" {
			t.Fatal("a failed webhook post was made")
		}
	}
}
