// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"context"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"homewren-bridges/discord/bridge"
	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/fakediscord"
	"homewren-bridges/discord/hfcp"
)

// shortRetries makes the hfcp client give up after about 0.4 s, so a test
// outage of a few seconds is well past its retry window.
func shortRetries(t *testing.T) {
	w, c := hfcp.RetryWait, hfcp.RetryCap
	hfcp.RetryWait, hfcp.RetryCap = 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { hfcp.RetryWait, hfcp.RetryCap = w, c })
}

// homewren goes away for longer than the client's retry window. What happens on
// Discord meanwhile (messages, an edit, a DM from someone new) waits and
// arrives once, in order, when it comes back; nothing is dropped.
func TestHomewrenOutage(t *testing.T) {
	shortRetries(t)
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.start()
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	charlie := r.fake.NewUser("charlie", "Charlie")
	before := r.fake.Say(general.ID, charlie, "before the outage")
	texts := func() []string {
		var got []string
		for _, m := range r.alice.history(portal.ID) {
			if m.Origin != nil {
				got = append(got, m.text())
			}
		}
		return got
	}
	waitFor(t, "the first message", func() bool { return len(texts()) == 1 })

	r.s.kill()
	r.fake.Say(general.ID, charlie, "during 1")
	r.fake.Say(general.ID, charlie, "during 2")
	r.fake.Edit(before.ID, "before the outage (edited)")
	dave := r.fake.NewUser("dave", "Dave")
	r.fake.SayDM(dave, "a DM during the outage")
	time.Sleep(3 * time.Second) // ~7 times the client's retry window
	r.s.launch()

	waitFor(t, "everything said during the outage", func() bool {
		return strings.Join(texts(), "|") == "before the outage (edited)|during 1|during 2"
	})
	waitFor(t, "the DM portal", func() bool {
		var cs []conv
		r.alice.must("GET", "/conversations", nil, &cs)
		for _, c := range cs {
			if slices.ContainsFunc(c.Members, func(m struct {
				Addr        string `json:"addr"`
				DisplayName string `json:"display_name"`
				Kind        string `json:"kind"`
			}) bool {
				return m.Addr == "discord/"+dave.ID
			}) {
				h := r.alice.history(c.ID)
				return len(h) == 1 && h[0].text() == "a DM during the outage"
			}
		}
		return false
	})
	// And HFCP → Discord works again.
	r.alice.must("POST", "/conversations/"+portal.ID+"/messages", map[string]any{"txn": "after", "type": "msg.text", "body": map[string]string{"text": "back again"}}, nil)
	waitFor(t, "a message after the outage on Discord", func() bool {
		for _, dm := range r.fake.Messages(general.ID) {
			if dm.Content == "back again" {
				return true
			}
		}
		return false
	})
}

// The bridge starts before homewren: it waits for it rather than exiting, and
// works once it is up. A token homewren refuses still ends it at once.
func TestStartBeforeHomewren(t *testing.T) {
	shortRetries(t)
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.s.kill()
	go func() {
		time.Sleep(2 * time.Second)
		r.s.launch()
	}()
	r.start() // fails if Run returns
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	r.stop()

	bad := r.cfg
	bad.HFCPToken = "hfcp_bridge_not_a_real_token"
	bad.State = filepath.Join(t.TempDir(), "state.json")
	b, err := bridge.New(bad, log.New(testLog{t}, "bridge: ", 0))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.Run(ctx); err == nil || ctx.Err() != nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a refused token: %v", err)
	}
}

// HFCP → Discord when Discord fails: transient failures (5xx, no answer)
// hold the message and those after it, in order, and the cursor stays put
// across a restart; a failure for good is reported; and one message that
// keeps failing while Discord otherwise answers is given up and marked
// failed, without blocking the rest.
func TestDiscordFailures(t *testing.T) {
	shortRetries(t)
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.start()
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	say := func(txn, text string) msg {
		var m msg
		r.alice.must("POST", "/conversations/"+portal.ID+"/messages", map[string]any{"txn": txn, "type": "msg.text", "body": map[string]string{"text": text}}, &m)
		return m
	}
	onDiscord := func() []string {
		var got []string
		for _, dm := range r.fake.Messages(general.ID) {
			got = append(got, dm.Content)
		}
		return got
	}
	waitStatus := func(m msg, want string) string {
		t.Helper()
		var status, reason string
		waitFor(t, "status "+want+" of "+m.text(), func() bool { status, reason = r.alice.statusOf(m.ID); return status == want })
		return reason
	}

	// Discord's REST API is down (the Gateway stays up): resets, then 503s.
	r.fake.Fail("", 1000, 0)
	m1 := say("t1", "one")
	m2 := say("t2", "two")
	waitFor(t, "a few failed tries", func() bool { return r.fake.Failed() >= 8 })
	r.fake.Fail("", 1000, 503)
	failedBefore := r.fake.Failed()
	waitFor(t, "a few more", func() bool { return r.fake.Failed() >= failedBefore+8 })
	if s, _ := r.alice.statusOf(m1.ID); s != "" {
		t.Fatalf("status %q during an outage", s)
	}
	// A restart while Discord is down: the cursor didn't move past "one".
	r.stop()
	r.fake.Fail("", 0, 0)
	r.start()
	waitFor(t, "both messages, in order", func() bool { return strings.Join(onDiscord(), "|") == "one|two" })
	waitStatus(m1, "sent")
	waitStatus(m2, "sent")

	// A refusal for good (400) is reported at once.
	r.fake.Fail("POST /webhooks/", 1, 400)
	m3 := say("t3", "refused")
	if reason := waitStatus(m3, "failed"); !strings.Contains(reason, "Discord") {
		t.Fatalf("reason %q", reason)
	}

	// One message keeps getting 500s while Discord otherwise answers: given
	// up and marked failed; the next goes through.
	r.fake.Fail("POST /webhooks/", 1000, 500)
	m4 := say("t4", "poison")
	waitStatus(m4, "failed")
	r.fake.Fail("POST /webhooks/", 0, 0)
	m5 := say("t5", "after the poison")
	waitStatus(m5, "sent")
	if got := strings.Join(onDiscord(), "|"); got != "one|two|after the poison" {
		t.Fatalf("on Discord: %s", got)
	}
}

// A crash between posting to Discord and recording the mapping: on
// restart the event is replayed, the bridge finds its post on Discord and
// doesn't post again; the status is sent. Both for a webhook post and for
// a bot post (a DM).
func TestNoDuplicateAfterCrash(t *testing.T) {
	r := newRig(t)
	general := r.fake.AddChannel("general")
	charlie := r.fake.NewUser("charlie", "Charlie")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	var crash atomic.Value // the text whose post "crashes" the bridge
	crash.Store("")
	r.fake.OnCreate = func(m discordapi.Message) {
		if want := crash.Load().(string); want != "" && strings.HasSuffix(m.Content, want) {
			crash.Store("")
			r.cancel() // as the post is made, before the bridge hears back
		}
	}
	r.start()
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	dmPortal, _, errText := r.alice.open("discord/" + charlie.ID)
	if dmPortal == nil {
		t.Fatal(errText)
	}
	dmChannel, _ := r.fake.DMChannel(charlie.ID)

	for _, tc := range []struct {
		conv, channel, text string
	}{{portal.ID, general.ID, "said just before a crash"}, {dmPortal.ID, dmChannel.ID, "a DM just before a crash"}} {
		crash.Store(tc.text)
		var m msg
		r.alice.must("POST", "/conversations/"+tc.conv+"/messages", map[string]any{"txn": tc.text, "type": "msg.text", "body": map[string]string{"text": tc.text}}, &m)
		waitFor(t, "the crash", func() bool { return crash.Load().(string) == "" })
		r.stop()
		r.start()
		waitFor(t, "status sent after the restart", func() bool { s, _ := r.alice.statusOf(m.ID); return s == "sent" })
		n := 0
		for _, dm := range r.fake.Messages(tc.channel) {
			if strings.HasSuffix(dm.Content, tc.text) {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%q is on Discord %d times", tc.text, n)
		}
		// The mapping was recorded: an edit at home reaches that post.
		r.alice.must("PATCH", "/messages/"+m.ID, map[string]any{"body": map[string]string{"text": tc.text + " (edited)"}}, nil)
		waitFor(t, "the edit", func() bool {
			for _, dm := range r.fake.Messages(tc.channel) {
				if strings.HasSuffix(dm.Content, tc.text+" (edited)") {
					return true
				}
			}
			return false
		})
	}
}

// A file whose download from Discord's CDN fails transiently is tried
// again and arrives; one that keeps failing becomes "[file not bridged]"
// and the message still arrives.
func TestAttachmentRetries(t *testing.T) {
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.start()
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	charlie := r.fake.NewUser("charlie", "Charlie")
	last := func() msg {
		h := r.alice.history(portal.ID)
		if len(h) == 0 {
			return msg{}
		}
		return h[len(h)-1]
	}

	r.fake.Fail("GET /cdn/attachments/", 2, 503)
	r.fake.Say(general.ID, charlie, "a photo", fakediscord.Attach("a.png", "image/png", []byte("png bytes")))
	waitFor(t, "the photo", func() bool { m := last(); return m.text() == "a photo" })
	if m := last(); len(m.Files) != 1 || m.Files[0].Name != "a.png" || string(r.alice.download(m.Files[0].URL)) != "png bytes" {
		t.Fatalf("after two 503s: %+v", m)
	}

	r.fake.Fail("GET /cdn/attachments/", 100, 0)
	r.fake.Say(general.ID, charlie, "another", fakediscord.Attach("b.png", "image/png", []byte("more")))
	waitFor(t, "the message without its file", func() bool { m := last(); return strings.HasPrefix(m.text(), "another") })
	if m := last(); len(m.Files) != 0 || m.text() != "another\n[file not bridged: b.png]" {
		t.Fatalf("after resets: %+v %q", m, m.text())
	}
	r.fake.Fail("GET /cdn/attachments/", 0, 0)
}
