// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"homewren-bridges/phone/audio"
	"homewren-bridges/phone/bridge"
	"homewren-bridges/phone/fakesip"
	"homewren-bridges/phone/hfcp"
)

func state(s string) func(hfcp.Call) bool { return func(c hfcp.Call) bool { return c.State == s } }

func up(t *testing.T, c *fakesip.Call) {
	t.Helper()
	select {
	case <-c.Answered:
	case <-c.Done:
		t.Fatalf("the call ended (%d) before it was answered", c.Code)
	case <-time.After(15 * time.Second):
		t.Fatal("nobody answered")
	}
}

func down(t *testing.T, c *fakesip.Call) {
	t.Helper()
	select {
	case <-c.Done:
	case <-time.After(15 * time.Second):
		t.Fatal("the outside call is still up")
	}
}

// Alice owns the number. Bob is allowed to call from it; Charlie isn't.
func TestSharedNumber(t *testing.T) {
	r := newRig(t, "telnyx", func(c *bridge.Config) { c.Lines[0].Voicemail.Off = true })
	r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone, Ring: 300 * time.Millisecond})

	if _, err := open(r.charlie, friend); err == nil {
		t.Fatal("Charlie opened a chat on Alice's line")
	}
	r.allow(r.bob)

	// Bob calls the friend.
	bobs := r.open(r.bob, "415-555-0123")
	k := r.place(r.bob, bobs)
	bob := r.bob.media(k.ID, bobTone)
	r.bob.seen("the call answered", state("active"))
	r.hear("Bob calls", hearing{"Bob", bob, friendTone}, hearing{"the friend", outside{r.sip.Last()}, bobTone})
	if id := r.sip.Last().CallerID; !strings.Contains(id, line) {
		t.Errorf("caller ID %q", id)
	}
	r.bob.must("GET", "/me/lines/usage", nil, new(any))
	// Alice doesn't see Bob's call or his chat.
	r.alice.feed.mu.Lock()
	if len(r.alice.feed.order) != 0 {
		t.Error("Alice sees Bob's call")
	}
	r.alice.feed.mu.Unlock()
	r.alice.refused("GET", "/conversations/"+bobs, nil, "not_found")
	bob.hangup()
	down(t, r.sip.Last())
	r.bob.seen("the end", state("ended"))
	var use []struct {
		Addr           string
		Calls, Seconds int
		Cost           float64
	}
	waitFor(t, "Alice to see what Bob used", func() bool {
		r.alice.must("GET", "/me/bridges/"+r.id+"/usage", nil, &use)
		return len(use) == 1 && use[0].Addr == "bob" && use[0].Calls == 1 && use[0].Cost > 0
	})

	// Bob can't text from it.
	r.bob.refused("POST", "/conversations/"+bobs+"/messages", map[string]any{"txn": "x", "type": "msg.text", "body": map[string]string{"text": "hi"}}, "forbidden")

	// The friend calls back: only Alice rings. She answers.
	c := r.call(fakesip.Phone{Tone: friendTone})
	k1 := r.alice.rung("")
	if k1.By != "tel/"+friend {
		t.Errorf("who is calling: %s", k1.By)
	}
	alice := r.alice.join(k1.ID, aliceTone)
	up(t, c)
	r.hear("Alice answers", hearing{"Alice", alice, friendTone}, hearing{"the friend", outside{c}, aliceTone})
	if n := r.bob.count(func(message) bool { return false }); n != 0 || r.bob.callNow(k1.ID).ID != "" {
		t.Error("Bob sees Alice's call")
	}

	// She transfers it to Bob right away. He sees who and from whom.
	r.alice.must("POST", "/calls/"+k1.ID+"/transfer", map[string]string{"to": "bob", "mode": "now"}, nil)
	k2 := r.bob.rung(k.ID)
	if k2.From == nil || k2.From.By != "alice" || k2.By != "tel/"+friend {
		t.Errorf("Bob sees %+v", k2)
	}
	alice.crash()
	r.hearsHold(outside{c})
	bob = r.bob.join(k2.ID, bobTone)
	r.hear("Bob has it", hearing{"Bob", bob, friendTone}, hearing{"the friend", outside{c}, bobTone})

	// Alice takes the call out of Bob's hands: removed, it ends at once.
	r.alice.must("DELETE", "/me/bridges/"+r.id+"/lines/us/people/bob", nil, nil)
	down(t, c)
	r.bob.seen("the end", state("ended"))
	if _, err := r.bob.call("POST", "/conversations/"+bobs+"/call", map[string]string{"kind": "audio"}, nil); err == nil {
		t.Error("Bob can still call")
	}
	if n := r.sip.Live(); n != 0 {
		t.Errorf("%d calls still up", n)
	}
}

// Asking first, taking it back, and nobody answering.
func TestTransferAsk(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	r.allow(r.bob)
	c := r.call(fakesip.Phone{Tone: friendTone})
	k1 := r.alice.rung("")
	alice := r.alice.join(k1.ID, aliceTone)
	up(t, c)
	r.hear("connected", hearing{"Alice", alice, friendTone})

	ask := func() (hfcp.Call, *app) {
		r.bob.feed.mu.Lock()
		last := ""
		if n := len(r.bob.feed.order); n > 0 {
			last = r.bob.feed.order[n-1]
		}
		r.bob.feed.mu.Unlock()
		r.alice.must("POST", "/calls/"+k1.ID+"/transfer", map[string]string{"to": "bob", "mode": "ask"}, nil)
		k := r.bob.rung(last)
		r.hearsHold(outside{c})
		bob := r.bob.join(k.ID, bobTone)
		r.hear("talking it over", hearing{"Alice", alice, bobTone}, hearing{"Bob", bob, aliceTone})
		if h := c.Heard(); audio.Share(h, aliceTone) > 0 || audio.Share(h, bobTone) > 0 {
			t.Fatal("the friend, on hold, hears them")
		}
		return k, bob
	}
	k2, _ := ask()
	r.alice.must("DELETE", "/calls/"+k1.ID+"/transfer", nil, nil)
	r.bob.seen("it taken back", func(c hfcp.Call) bool { return c.ID == k2.ID && c.State == "ended" })
	r.hear("taken back", hearing{"Alice", alice, friendTone}, hearing{"the friend", outside{c}, aliceTone})

	k3, bob := ask()
	r.alice.must("POST", "/calls/"+k1.ID+"/transfer/complete", nil, nil)
	r.hear("handed over", hearing{"Bob", bob, friendTone}, hearing{"the friend", outside{c}, bobTone})
	alice.crash()

	// Bob hands it back; Alice is there and takes it.
	r.bob.must("POST", "/calls/"+k3.ID+"/transfer", map[string]string{"to": "alice", "mode": "now"}, nil)
	k4 := r.alice.rung(k1.ID)
	bob.crash()
	alice = r.alice.join(k4.ID, aliceTone)
	r.hear("back with Alice", hearing{"Alice", alice, friendTone}, hearing{"the friend", outside{c}, aliceTone})

	// She passes it on again, Bob declines, and it comes back to her.
	r.alice.must("POST", "/calls/"+k4.ID+"/transfer", map[string]string{"to": "bob", "mode": "now"}, nil)
	k5 := r.bob.rung(k3.ID)
	alice.crash()
	r.bob.must("POST", "/calls/"+k5.ID+"/decline", nil, nil)
	k6 := r.alice.rung(k4.ID)
	if k6.From == nil || !k6.From.Returned {
		t.Errorf("not marked as returned: %+v", k6)
	}
	if !c.Up() {
		t.Fatal("the friend was dropped")
	}
	// She doesn't take it either: voicemail, on the same connection.
	c.Say(0)
	r.alice.seen("voicemail", func(c hfcp.Call) bool { return c.ID == k6.ID && c.Remote.State == "voicemail" })
	time.Sleep(2700 * time.Millisecond) // greeting and beep
	c.Say(friendTone)
	time.Sleep(2500 * time.Millisecond)
	c.Hangup()
	m := r.alice.got("the voicemail", func(m message) bool { return m.Voicemail != nil })
	if m.Voicemail.Call != k6.ID {
		t.Errorf("attached to %s", m.Voicemail.Call)
	}
}

// Both on calls at once, a third refused, and the owner busy.
func TestTwoCallsAtOnce(t *testing.T) {
	r := newRig(t, "telnyx", func(c *bridge.Config) { c.Lines[0].Voicemail.Off = true })
	r.allow(r.bob)
	r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone})
	r.sip.SetPhone(stranger, fakesip.Phone{Tone: 1100})
	ka := r.place(r.alice, r.open(r.alice, friend))
	alice := r.alice.media(ka.ID, aliceTone)
	r.alice.seen("an answer", state("active"))
	ca := r.sip.Last()
	bobs := r.open(r.bob, stranger)
	kb := r.place(r.bob, bobs)
	bob := r.bob.media(kb.ID, bobTone)
	r.bob.seen("an answer", state("active"))
	cb := r.sip.Last()
	r.hear("both at once", hearing{"Alice", alice, friendTone}, hearing{"Bob", bob, 1100}, hearing{"the friend", outside{ca}, aliceTone}, hearing{"the other", outside{cb}, bobTone})
	c := r.call(fakesip.Phone{})
	down(t, c)
	if c.Code != 486 {
		t.Errorf("a third call got %d, not busy", c.Code)
	}
	bob.hangup()
	down(t, cb)
	c = r.call(fakesip.Phone{}) // a channel is free, but Alice is on a call
	down(t, c)
	if c.Code != 486 {
		t.Errorf("calling a busy owner got %d", c.Code)
	}
	r.hear("undisturbed", hearing{"Alice", alice, friendTone})
	// Alice's app dies: the paid call must not run on.
	alice.crash()
	down(t, ca)
}

func TestOutgoingEnds(t *testing.T) {
	r := newRig(t, "voipms", func(c *bridge.Config) { c.Lines[0].MaxCallsPerDay = 6 })
	conv := r.open(r.alice, friend)
	try := func(ph fakesip.Phone) hfcp.Call {
		r.sip.SetPhone(friend, ph)
		k := r.place(r.alice, conv)
		a := r.alice.media(k.ID, aliceTone)
		defer a.crash()
		return r.alice.seen("the end", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "ended" })
	}
	if c := try(fakesip.Phone{Code: 486}); c.Remote.State != "busy" {
		t.Errorf("busy: %+v", c.Remote)
	}
	if c := try(fakesip.Phone{Code: 480}); c.Remote.State != "no_answer" {
		t.Errorf("no answer: %+v", c.Remote)
	}
	if c := try(fakesip.Phone{Code: 404}); c.Remote.State != "failed" {
		t.Errorf("wrong number: %+v", c.Remote)
	}
	// It rings on, and nobody does anything: the call ends by itself.
	if c := try(fakesip.Phone{Ring: time.Minute}); c.Remote.State != "no_answer" {
		t.Errorf("rings on: %+v", c.Remote)
	}
	// Alice hears it ring, and gives up.
	r.sip.SetPhone(friend, fakesip.Phone{Ring: time.Minute})
	k := r.place(r.alice, conv)
	a := r.alice.media(k.ID, aliceTone)
	waitFor(t, "ringing in her ear", func() bool {
		time.Sleep(500 * time.Millisecond)
		h := a.take()
		return len(h) > 1600 && audio.Strength(h[len(h)-800:], 440)+audio.Strength(h[len(h)-800:], 480) > 0.7
	})
	r.alice.must("POST", "/calls/"+k.ID+"/end", nil, nil)
	waitFor(t, "the cancel", r.sip.Last().WasCancelled)
	a.crash()
	// Dial-pad keys, and the last call of the day.
	r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone})
	k = r.place(r.alice, conv)
	a = r.alice.media(k.ID, aliceTone)
	r.alice.seen("an answer", state("active"))
	r.hear("answered", hearing{"Alice", a, friendTone})
	a.keys("12#")
	waitFor(t, "the keys", func() bool { return r.sip.Last().KeysPressed() == "12#" })
	r.sip.Last().Hangup()
	r.alice.seen("the end", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "ended" })
	a.crash()
	n := r.sip.Count("INVITE")
	if c := try(fakesip.Phone{}); c.Remote.State != "failed" || r.sip.Count("INVITE") != n {
		t.Errorf("the day's limit didn't hold: %+v", c.Remote)
	}
}

func (a *app) keys(d string) {
	a.send(map[string]any{"op": "call.dtmf", "call": a.call, "sid": a.sid, "digits": d})
}

// Numbers that must not be dialled never reach the phone company.
func TestNumbersNotDialled(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	for _, n := range []string{"911", "112", "933", "1-911", "+1911"} {
		if _, err := open(r.alice, n); err == nil {
			t.Errorf("opened a chat with %s", n)
		}
	}
	for _, n := range []string{"+19005550123", "+18765550123", "+442079460123"} {
		k := r.place(r.alice, r.open(r.alice, n))
		c := r.alice.seen("a refusal", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "ended" })
		if c.Remote.State != "failed" {
			t.Errorf("%s: %+v", n, c.Remote)
		}
	}
	if n := r.sip.Count("INVITE"); n != 0 {
		t.Errorf("%d calls went out", n)
	}
}

func isVoicemail(m message) bool { return m.Voicemail != nil }

func recording(t *testing.T, p *person, m message) []int16 {
	t.Helper()
	if m.Type != "msg.file" || len(m.Files) != 1 || !strings.HasPrefix(m.Files[0].Mime, "audio/") {
		t.Fatalf("not an audio message: %+v", m)
	}
	s, err := audio.ReadWAV(p.download(m.Files[0].URL))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const intro = 2600 * time.Millisecond // pause, greeting and beep, a little over

func TestVoicemail(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	leave := func(d time.Duration) (*fakesip.Call, hfcp.Call) {
		t.Helper()
		r.alice.feed.mu.Lock()
		old := ""
		if n := len(r.alice.feed.order); n > 0 {
			old = r.alice.feed.order[n-1]
		}
		r.alice.feed.mu.Unlock()
		c := r.call(fakesip.Phone{})
		k := r.alice.rung(old)
		up(t, c)
		time.Sleep(intro)
		if h := c.Heard(); audio.Strength(h[len(h)*1/8:len(h)*3/4], 1000) > 0.5 {
			t.Error("only a beep, no greeting")
		}
		c.Say(friendTone)
		time.Sleep(d)
		return c, k
	}
	check := func(what string, k hfcp.Call, want time.Duration) {
		t.Helper()
		m := r.alice.got(what, func(m message) bool { return isVoicemail(m) && m.Voicemail.Call == k.ID })
		s := recording(t, r.alice, m)
		got := time.Duration(len(s)) * time.Second / audio.Rate
		// Up to half a second of quiet stays at each end.
		if d := got - want; math.Abs(d.Seconds()) > 1.1 {
			t.Errorf("%s: %v long, want about %v", what, got, want)
		}
		if sh := audio.Share(s, friendTone); sh < want.Seconds()/got.Seconds()-0.2 {
			t.Errorf("%s: only %.0f%% of it is the caller", what, 100*sh)
		}
		if m.From.Addr != "tel/"+friend || r.alice.callNow(k.ID).State != "ended" || r.alice.callNow(k.ID).EndReason != "missed" {
			t.Errorf("%s: from %s, call %+v", what, m.From.Addr, r.alice.callNow(k.ID))
		}
		t.Logf("%s: %v recorded", what, got)
	}

	c, k := leave(3 * time.Second)
	c.Hangup()
	check("hung up", k, 3*time.Second)

	c, k = leave(3 * time.Second)
	c.Press('#')
	down(t, c)
	check("#", k, 3*time.Second)

	c, k = leave(3 * time.Second)
	c.Say(0) // silence ends it
	down(t, c)
	check("silence", k, 3*time.Second)

	c, k = leave(500 * time.Millisecond) // too short to be a message
	c.Hangup()
	r.alice.seen("the end", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "ended" })

	c, k = leave(2 * time.Second) // Alice picks up in the middle
	a := r.alice.join(k.ID, aliceTone)
	r.hear("picked up", hearing{"Alice", a, friendTone}, hearing{"the friend", outside{c}, aliceTone})
	a.hangup()
	down(t, c)

	// Declined: straight to voicemail.
	c = r.call(fakesip.Phone{})
	k = r.alice.rung(k.ID)
	r.alice.must("POST", "/calls/"+k.ID+"/decline", nil, nil)
	up(t, c)
	time.Sleep(intro)
	c.Say(friendTone)
	time.Sleep(2 * time.Second)
	c.Hangup()
	r.alice.got("a message after declining", func(m message) bool { return isVoicemail(m) && m.Voicemail.Call == k.ID })

	time.Sleep(time.Second)
	if n := r.alice.count(isVoicemail); n != 4 {
		t.Errorf("%d voicemails, want 4", n)
	}
	if left, _ := filepath.Glob(filepath.Join(r.cfg.StateDir, "voicemail", "*")); len(left) != 0 {
		t.Errorf("left on disk: %v", left)
	}
}

// The server goes away while someone leaves a message, and is away when
// the next one calls. Neither message is lost, or posted twice.
func TestVoicemailThroughOutage(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	c := r.call(fakesip.Phone{})
	k := r.alice.rung("")
	up(t, c)
	time.Sleep(intro)
	c.Say(friendTone)
	time.Sleep(time.Second)
	r.s.kill()
	time.Sleep(2 * time.Second)
	if !c.Up() {
		t.Fatal("the outage cut the caller off")
	}
	c.Hangup()
	time.Sleep(500 * time.Millisecond)
	c = r.call(fakesip.Phone{}) // nobody home at all
	up(t, c)
	time.Sleep(intro)
	c.Say(friendTone)
	time.Sleep(2 * time.Second)
	c.Hangup()
	time.Sleep(500 * time.Millisecond)
	r.stop() // and the bridge restarts too
	r.s.launch()
	r.start()
	audioMsg := func(m message) bool { return m.Type == "msg.file" }
	waitFor(t, "both messages", func() bool { return r.alice.count(audioMsg) >= 2 })
	r.alice.got("the first, with its call", func(m message) bool { return isVoicemail(m) && m.Voicemail.Call == k.ID })
	time.Sleep(3 * time.Second)
	if n := r.alice.count(audioMsg); n != 2 {
		t.Errorf("%d messages", n)
	}
}

func TestVoicemailOff(t *testing.T) {
	r := newRig(t, "telnyx", func(c *bridge.Config) { c.Lines[0].Voicemail.Off = true })
	c := r.call(fakesip.Phone{})
	k := r.alice.rung("")
	r.alice.must("POST", "/calls/"+k.ID+"/decline", nil, nil)
	down(t, c)
	if c.Code != 486 {
		t.Errorf("%d", c.Code)
	}
	c = r.call(fakesip.Phone{}) // the caller gives up
	k = r.alice.rung(k.ID)
	c.Hangup()
	r.alice.seen("a missed call", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "ended" && c.EndReason == "missed" })
	if r.alice.count(isVoicemail) != 0 {
		t.Error("recorded with voicemail off")
	}
}

// Loss, jitter and a lossy way home: the call stays up and is understood.
func TestCallOnBadNetwork(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone})
	r.sip.NAT.Weather(0.03, 50*time.Millisecond)
	k := r.place(r.alice, r.open(r.alice, friend))
	a := r.alice.media(k.ID, aliceTone)
	r.alice.seen("an answer", state("active"))
	c := r.sip.Last()
	r.hear("3% loss, 50 ms jitter", hearing{"Alice", a, friendTone}, hearing{"the friend", outside{c}, aliceTone})
	r.sip.NAT.Rebind()
	r.hear("the router restarted", hearing{"Alice", a, friendTone}, hearing{"the friend", outside{c}, aliceTone})
	if err := c.Refresh(true); err != nil {
		t.Fatal(err)
	}
	r.hear("the provider moved the audio", hearing{"Alice", a, friendTone}, hearing{"the friend", outside{c}, aliceTone})
	a.hangup()
	down(t, c)
}
