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

func has(parts ...string) func(message) bool {
	return func(m message) bool {
		for _, p := range parts {
			if !strings.Contains(m.Text(), p) {
				return false
			}
		}
		return true
	}
}

// strangersAsk makes people Alice doesn't know wait in her requests.
func (r *rig) strangers(what string) {
	r.t.Helper()
	r.alice.must("PATCH", "/me/contact-rules", map[string]any{"networks": map[string]any{"tel": map[string]any{"strangers": what}}}, nil)
}

type request struct {
	Conv    struct{ ID string }
	Count   int
	Preview []struct{ Text string }
}

func (r *rig) request() request {
	r.t.Helper()
	var rs []request
	waitFor(r.t, "a request", func() bool { r.alice.must("GET", "/requests", nil, &rs); return len(rs) == 1 && rs[0].Count > 0 })
	return rs[0]
}

// A text the server won't ever take mustn't hold up the ones behind it, and
// mustn't vanish either.
func TestOneRefusedText(t *testing.T) {
	r := newRig(t, "twilio", nil)
	r.strangers("requests")
	r.txt.Receive(faketext.Message{From: stranger, To: line, Text: "buy this"})
	r.alice.must("POST", "/requests/"+r.request().Conv.ID+"/decline", nil, nil)
	r.txt.Receive(faketext.Message{From: stranger, To: line, Text: "buy this now"})
	time.Sleep(time.Second)
	r.strangers("allow")
	r.txt.Receive(faketext.Message{From: friend, To: line, Text: "Dinner?"})
	r.alice.got("the friend's text", says("Dinner?"))
	r.alice.got("a note about the other", has("+1 604 555 0142", "wasn't brought over", "declined"))
	r.txt.Receive(faketext.Message{From: stranger, To: line, Text: "last chance to buy this"})
	r.txt.Receive(faketext.Message{From: friend, To: line, Text: "Or lunch?"})
	r.alice.got("the next one", says("Or lunch?"))
	if n := r.alice.count(has("wasn't brought over")); n != 1 {
		t.Errorf("%d notes in a day", n)
	}
	c, err := r.sip.Call(stranger, line, fakesip.Phone{}) // no phone rings, and no voicemail answers
	if err != nil {
		t.Fatal(err)
	}
	down(t, c)
	if r.alice.count(has("buy this")) != 0 {
		t.Error("the note repeats what the text said, or it came")
	}
}

// A picture over the server's limit: the words come, with a note.
func TestPictureServerRefuses(t *testing.T) {
	t.Setenv("HOMEWREN_UPLOAD_MAX", "1000")
	r := newRig(t, "twilio", textsOnly)
	r.txt.Receive(faketext.Message{From: friend, To: line, Text: "Look!", Media: []faketext.Media{{Mime: "image/png", Data: append(append([]byte{}, png...), make([]byte, 5000)...)}}})
	r.txt.Receive(faketext.Message{From: friend, To: line, Text: "Dinner?"})
	r.alice.got("the next text", says("Dinner?"))
	r.alice.got("the words", has("Look!", "too big"))
}

// Telnyx lists a text before it hands it out: asked again until it does.
func TestTelnyxNotReadyYet(t *testing.T) {
	r := newRig(t, "telnyx", textsOnly)
	r.txt.Set(func(s *faketext.Server) { s.NoLog = true })
	r.txt.Receive(faketext.Message{From: friend, To: line, Text: "slow", At: time.Now().Add(-14*time.Minute - 58*time.Second), Ready: time.Now().Add(4 * time.Second)})
	r.alice.got("it", says("slow"))
}

// One of Telnyx's two logs is away for long: what only it has still comes.
func TestTelnyxOneLogAway(t *testing.T) {
	r := newRig(t, "telnyx", textsOnly)
	r.txt.Set(func(s *faketext.Server) { s.NoList = true })
	time.Sleep(2 * time.Second) // it asks meanwhile, and the other log answers
	r.txt.Set(func(s *faketext.Server) { s.NoLog = true })
	r.txt.Receive(faketext.Message{From: friend, To: line, Text: "only in one", At: time.Now().Add(-14*time.Minute - 59*time.Second)})
	time.Sleep(3 * time.Second)
	r.txt.Set(func(s *faketext.Server) { s.NoList = false })
	r.alice.got("it", says("only in one"))
}

// A picture whose first try got no answer: the same address again, so
// Telnyx sees the same request.
func TestPictureTriedAgain(t *testing.T) {
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	r := newRig(t, "telnyx", func(c *bridge.Config) {
		textsOnly(c)
		c.Webhook = bridge.Webhook{Listen: addr, PublicURL: "http://" + addr}
		c.WebhookSecret = "a-secret-in-the-address"
		c.Lines[0].Texts.WebhookKey = strings.Repeat("A", 43) + "="
	})
	conv := r.open(r.alice, friend)
	r.txt.Set(func(s *faketext.Server) { s.Drop = 2 })
	var m struct{ ID string }
	r.alice.must("POST", "/conversations/"+conv+"/messages", map[string]any{"txn": "p1", "type": "msg.file", "files": []any{map[string]any{"id": r.alice.upload(png, "image/png"), "name": "a.png"}}}, &m)
	waitFor(t, "an outcome", func() bool { return r.alice.statusOf(m.ID) != "" })
	if st := r.alice.statusOf(m.ID); st != "sent" || len(r.txt.Sent()) != 1 {
		t.Errorf("%q, %d sent", st, len(r.txt.Sent()))
	}
}

// Codes from short senders, and texts out of an e-mail gateway, arrive.
func TestOddSenders(t *testing.T) {
	for _, provider := range []string{"telnyx", "twilio", "voipms"} {
		t.Run(provider, func(t *testing.T) {
			r := newRig(t, provider, textsOnly)
			for from, text := range map[string]string{"7726": "Your code is 1234", "bob@example.com": "from e-mail", "MYBANK": "Code 99", "22395": "Code 5"} {
				r.txt.Receive(faketext.Message{From: from, To: line, Text: text})
				m := r.alice.got("the text from "+from, says(text))
				if from == "bob@example.com" {
					id := r.alice.say(m.Conv, "hi")
					waitFor(t, "a refusal", func() bool { return strings.HasPrefix(r.alice.statusOf(id), "failed") })
				}
			}
			if n := len(r.txt.Sent()); n != 0 {
				t.Errorf("%d answers went out", n)
			}
		})
	}
}
