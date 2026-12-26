// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"homewren-bridges/phone/bridge"
	"homewren-bridges/phone/fakesip"
	"homewren-bridges/phone/faketext"
)

func says(text string) func(message) bool {
	return func(m message) bool { return m.Text() == text }
}

var png = []byte("\x89PNG\r\n\x1a\nnot much of a picture")

// Calls and texts, in and out, with nothing reachable from outside: behind
// a router that drops everything the bridge didn't ask for, with no
// webhook, for each provider.
func TestNothingReachable(t *testing.T) {
	for _, provider := range []string{"telnyx", "twilio", "voipms"} {
		t.Run(provider, func(t *testing.T) {
			r := newRig(t, provider, nil)
			if r.cfg.Webhook.Listen != "" {
				t.Fatal("a webhook is on")
			}
			r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone})

			// Texts in.
			r.txt.Receive(faketext.Message{From: friend, To: line, Text: "Dinner at 7?"})
			m := r.alice.got("the text", says("Dinner at 7?"))
			if m.From.Addr != "tel/"+friend {
				t.Errorf("from %s", m.From.Addr)
			}
			r.txt.Receive(faketext.Message{From: friend, To: line, Text: "Look", Media: []faketext.Media{{Mime: "image/png", Data: png}}})
			pic := r.alice.got("the picture", says("Look"))
			if len(pic.Files) != 1 || string(r.alice.download(pic.Files[0].URL)) != string(png) {
				t.Errorf("the picture came as %+v", pic.Files)
			}
			// Several at once, in order, over more than one page.
			for i := range 7 {
				r.txt.Receive(faketext.Message{From: friend, To: line, Text: fmt.Sprintf("n%d", i), At: time.Now().Add(time.Duration(i) * time.Millisecond)})
			}
			r.alice.got("the last", says("n6"))
			if n := r.alice.count(func(m message) bool { return strings.HasPrefix(m.Text(), "n") }); n != 7 {
				t.Errorf("%d of 7", n)
			}

			// Texts out.
			id := r.alice.say(m.Conv, "Yes!")
			waitFor(t, "the answer", func() bool { return len(r.txt.Sent()) == 1 })
			if s := r.txt.Sent()[0]; s.To != friend || s.From != line || s.Text != "Yes!" {
				t.Errorf("sent %+v", s)
			}
			waitFor(t, "sent", func() bool { return r.alice.statusOf(id) == "sent" })

			// A picture out: only where the provider takes its bytes.
			r.alice.must("POST", "/conversations/"+m.Conv+"/messages", map[string]any{"txn": "p1", "type": "msg.file", "files": []any{map[string]any{"id": r.alice.upload(png, "image/png"), "name": "a.png"}}}, nil)
			var pid string
			waitFor(t, "news of the picture", func() bool {
				r.alice.feed.mu.Lock()
				defer r.alice.feed.mu.Unlock()
				for _, x := range r.alice.feed.msgs {
					if x.From.Addr == "alice" && len(x.Files) == 1 {
						pid = x.ID
					}
				}
				return r.alice.feed.status[pid] != ""
			})
			st, sent := r.alice.statusOf(pid), len(r.txt.Sent())
			if provider == "voipms" && (st != "sent" || sent != 2 || string(r.txt.Sent()[1].Media[0].Data) != string(png)) ||
				provider != "voipms" && (!strings.Contains(st, "isn't reachable") || sent != 1) {
				t.Errorf("a picture: %q, %d sent", st, sent)
			}

			// Calls in and out.
			c := r.call(fakesip.Phone{Tone: friendTone})
			k := r.alice.rung("")
			a := r.alice.join(k.ID, aliceTone)
			up(t, c)
			r.hear("a call in", hearing{"Alice", a, friendTone}, hearing{"the friend", outside{c}, aliceTone})
			a.hangup()
			down(t, c)
			k = r.place(r.alice, m.Conv)
			a = r.alice.media(k.ID, aliceTone)
			r.alice.seen("an answer", state("active"))
			r.hear("a call out", hearing{"Alice", a, friendTone}, hearing{"the friend", outside{r.sip.Last()}, aliceTone})
			a.hangup()
			down(t, r.sip.Last())
		})
	}
}

// textsOnly turns calls off, to be quick.
func textsOnly(c *bridge.Config) { c.Lines[0].SIP.Off = true }

// No answer to a send, an outage, a crash: the text goes once.
func TestNeverTwice(t *testing.T) {
	for _, provider := range []string{"telnyx", "twilio", "voipms"} {
		t.Run(provider, func(t *testing.T) {
			r := newRig(t, provider, textsOnly)
			conv := r.open(r.alice, friend)
			once := func(text string) {
				t.Helper()
				n := 0
				for _, m := range r.txt.Sent() {
					if m.Text == text {
						n++
					}
				}
				if n != 1 {
					t.Errorf("%q went out %d times", text, n)
				}
			}
			r.txt.Set(func(s *faketext.Server) { s.Drop = 1 })
			id := r.alice.say(conv, "no answer")
			waitFor(t, "it to be sent", func() bool { return r.alice.statusOf(id) == "sent" })
			once("no answer")

			r.txt.Set(func(s *faketext.Server) { s.Down = true })
			id = r.alice.say(conv, "during an outage")
			id2 := r.alice.say(conv, "and after it")
			time.Sleep(time.Second)
			if st := r.alice.statusOf(id); st != "" {
				t.Errorf("status %q during the outage", st)
			}
			r.stop() // the bridge restarts meanwhile
			r.txt.Set(func(s *faketext.Server) { s.Down = false })
			r.start()
			waitFor(t, "both", func() bool { return r.alice.statusOf(id) == "sent" && r.alice.statusOf(id2) == "sent" })
			once("during an outage")
			once("and after it")

			// Texts that came while the bridge was off, and while homewren was.
			r.stop()
			r.txt.Receive(faketext.Message{From: friend, To: line, Text: "while you were out"})
			r.start()
			r.alice.got("it", says("while you were out"))
			r.s.kill()
			r.txt.Receive(faketext.Message{From: friend, To: line, Text: "server down"})
			time.Sleep(time.Second)
			r.s.launch()
			r.alice.got("it", says("server down"))
			time.Sleep(time.Second)
			for _, s := range []string{"while you were out", "server down"} {
				if n := r.alice.count(says(s)); n != 1 {
					t.Errorf("%q came %d times", s, n)
				}
			}
		})
	}
}

func TestRefusedTexts(t *testing.T) {
	for provider, codes := range map[string][2]int{"telnyx": {40300, 40010}, "twilio": {21610, 30034}, "voipms": {0, 1}} {
		t.Run(provider, func(t *testing.T) {
			r := newRig(t, provider, func(c *bridge.Config) { textsOnly(c); c.Lines[0].MaxTextsPerDay = 3 })
			conv := r.open(r.alice, friend)
			why := func(text string) string {
				t.Helper()
				id := r.alice.say(conv, text)
				waitFor(t, "an outcome", func() bool { return r.alice.statusOf(id) != "" })
				return r.alice.statusOf(id)
			}
			for i, want := range []string{"STOP", "10DLC"} {
				if codes[i] == 0 {
					continue
				}
				r.txt.Set(func(s *faketext.Server) { s.Refuse[friend] = codes[i] })
				if st := why("x"); !strings.HasPrefix(st, "failed") || !strings.Contains(st, want) {
					t.Errorf("%d: %q", codes[i], st)
				}
			}
			r.txt.Set(func(s *faketext.Server) { clear(s.Refuse) })
			var last string
			for range 4 {
				last = why("y")
			}
			if !strings.Contains(last, "for today") {
				t.Errorf("over the day's limit: %q", last)
			}
			if n := len(r.txt.Sent()); n > 3 {
				t.Errorf("%d sent, the limit is 3", n)
			}
		})
	}
}

// Webhooks, for those who can expose one: signed ones count, forged and
// repeated ones don't.
func TestWebhooks(t *testing.T) {
	for _, provider := range []string{"telnyx", "twilio", "voipms"} {
		t.Run(provider, func(t *testing.T) {
			addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
			r := newRig(t, provider, func(c *bridge.Config) {
				textsOnly(c)
				c.Lines[0].Texts.Poll = bridge.Duration(time.Hour) // only the webhook
				c.Webhook = bridge.Webhook{Listen: addr, PublicURL: "http://" + addr}
				c.WebhookSecret = "a-secret-in-the-address"
				c.Lines[0].Texts.WebhookKey = faketext.Token
				if provider == "telnyx" {
					c.Lines[0].Texts.WebhookKey = strings.Repeat("A", 43) + "=" // some other key
				}
			})
			if provider == "telnyx" { // its key is the fake's own
				r.stop()
				r.cfg.Lines[0].Texts.WebhookKey = r.txt.Pub
				r.start()
			}
			hook := "http://" + addr + "/hook/a-secret-in-the-address/us"
			waitFor(t, "the listener", func() bool {
				st, _ := r.txt.Hook("http://"+addr+"/hook/wrong/us", r.txt.Receive(faketext.Message{From: stranger, To: line, Text: "wrong address"}), false)
				return st == 404
			})
			m := r.txt.Receive(faketext.Message{From: friend, To: line, Text: "hooked"})
			if provider != "voipms" { // unsigned there, and so never believed
				if st, _ := r.txt.Hook(hook, m, true); st != 403 {
					t.Errorf("a forged webhook got %d", st)
				}
				if r.alice.count(says("hooked")) != 0 {
					t.Error("a forged webhook was believed")
				}
			}
			for range 2 {
				if st, body := r.txt.Hook(hook, m, false); st != 200 || provider == "voipms" && body != "ok" {
					t.Errorf("%d %q", st, body)
				}
			}
			got := r.alice.got("it", says("hooked"))
			time.Sleep(300 * time.Millisecond)
			if n := r.alice.count(says("hooked")); n != 1 {
				t.Errorf("came %d times", n)
			}
			if provider == "voipms" {
				return
			}
			// A picture out is fetched from us; a later failure is told.
			r.alice.must("POST", "/conversations/"+got.Conv+"/messages", map[string]any{"txn": "p1", "type": "msg.file", "files": []any{map[string]any{"id": r.alice.upload(png, "image/png"), "name": "a.png"}}}, nil)
			waitFor(t, "the picture", func() bool { return len(r.txt.Sent()) == 1 })
			s := r.txt.Sent()[0]
			if len(s.Media) != 1 || string(r.alice.download(s.Media[0].URL)) != string(png) {
				t.Errorf("media %+v", s.Media)
			}
			var id string
			waitFor(t, "sent", func() bool {
				r.alice.feed.mu.Lock()
				defer r.alice.feed.mu.Unlock()
				for k, v := range r.alice.feed.status {
					if v == "sent" {
						id = k
					}
				}
				return id != ""
			})
			s.Status, s.Code = "delivery_failed", 40001
			if provider == "twilio" {
				s.Status, s.Code = "undelivered", 30006
			}
			r.txt.Hook(hook, &s, false)
			waitFor(t, "the bad news", func() bool { return strings.Contains(r.alice.statusOf(id), "landline") })
		})
	}
}

// A group text comes in with everyone named; a long absence leaves a note.
func TestGroupAndGap(t *testing.T) {
	r := newRig(t, "telnyx", textsOnly)
	r.txt.Receive(faketext.Message{From: friend, To: line, Group: []string{stranger}, Text: "Hi both"})
	m := r.alice.got("the group text", func(m message) bool { return strings.Contains(m.Text(), "Hi both") })
	if !strings.Contains(m.Text(), "+1 604 555 0142") || m.From.Addr != "tel/"+friend {
		t.Errorf("%q", m.Text())
	}
	r.stop()
	r.cfg.CatchUpMaxAge = bridge.Duration(2 * time.Second)
	r.txt.Receive(faketext.Message{From: friend, To: line, Text: "too old"})
	time.Sleep(3500 * time.Millisecond)
	r.txt.Receive(faketext.Message{From: friend, To: line, Text: "fresh"})
	r.start()
	r.alice.got("the fresh one", says("fresh"))
	r.alice.got("a note about the gap", func(m message) bool { return strings.Contains(m.Text(), "may be missing here") })
	if r.alice.count(says("too old")) != 0 {
		t.Error("the limit didn't hold")
	}
	// Telnyx's records are missing: its webhook log still has the text.
	r.txt.Set(func(s *faketext.Server) { s.NoList = true })
	r.txt.Receive(faketext.Message{From: friend, To: line, Text: "the other way"})
	r.alice.got("it", says("the other way"))
}
