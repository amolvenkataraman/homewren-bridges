// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"strings"
	"testing"
	"time"

	"homewren-bridges/phone/audio"
	"homewren-bridges/phone/fakesip"
	"homewren-bridges/phone/hfcp"
)

// Twilio's Elastic trunk: calls out without registering.
func TestTrunkCallsOut(t *testing.T) {
	r := newRig(t, "twilio-trunk", nil)
	r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone})
	k := r.place(r.alice, r.open(r.alice, friend))
	a := r.alice.media(k.ID, aliceTone)
	r.alice.seen("an answer", state("active"))
	r.hear("a call out", hearing{"Alice", a, friendTone}, hearing{"the friend", outside{r.sip.Last()}, aliceTone})
	if n := r.sip.Count("REGISTER"); n != 0 {
		t.Errorf("registered %d times", n)
	}
}

// The owner's chat with the bridge: status, and a greeting of their own,
// which callers then hear.
func TestCommands(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	var home struct{ ID string }
	r.alice.must("POST", "/conversations", map[string]any{"type": "direct", "members": []string{"*tel/alice"}}, &home)
	r.alice.say(home.ID, "status")
	r.alice.got("the status", func(m message) bool { return m.Conv == home.ID && strings.Contains(m.Text(), "calls work") })
	wav := audio.WAV(audio.Tone{Freqs: []float64{600}, On: 1 << 30, Level: 0.3}.Samples(0, 2*audio.Rate))
	r.alice.must("POST", "/conversations/"+home.ID+"/messages", map[string]any{"txn": "g", "type": "msg.file", "body": map[string]string{"text": "greeting us"},
		"files": []any{map[string]any{"id": r.alice.upload(wav, "audio/wav"), "name": "greeting.wav"}}}, nil)
	r.alice.got("the answer", func(m message) bool { return strings.Contains(m.Text(), "is the voicemail greeting") })
	c := r.call(fakesip.Phone{})
	r.alice.rung("")
	up(t, c)
	time.Sleep(2200 * time.Millisecond)
	if h := c.Heard(); audio.Share(h, 600) < 0.6 {
		t.Errorf("the greeting is %.0f%% of what the caller hears", 100*audio.Share(h, 600))
	}
	c.Hangup()
}

// Someone with the bridge's token, and not the phone company's password,
// can't dial, and can't get into the family's own calls.
func TestLeakedToken(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	phone := r.open(r.alice, friend)
	var family struct{ ID string }
	r.alice.must("POST", "/conversations", map[string]any{"type": "direct", "members": []string{"bob"}}, &family)
	k := r.place(r.alice, family.ID)
	r.bob.must("POST", "/calls/"+k.ID+"/join", nil, nil)
	r.stop()

	thief := &person{s: r.s, addr: "thief", token: r.cfg.HFCPToken}
	for _, x := range [][2]string{
		{"GET", "/conversations/" + family.ID}, {"POST", "/calls/" + k.ID + "/join"}, {"GET", "/calls/" + k.ID}, {"POST", "/calls/" + k.ID + "/end"},
		{"POST", "/bridge/conversations/" + family.ID + "/call"}, {"POST", "/bridge/calls/" + k.ID + "/end"},
		{"PUT", "/admin/bridges/" + r.id + "/lines/us/people/charlie"},
	} {
		if code, err := thief.call(x[0], x[1], map[string]any{"line": "us"}, nil); err == nil || code < 400 || code >= 500 {
			t.Errorf("%s %s with the token: %d %v", x[0], x[1], code, err)
		}
	}
	r.alice.seen("the family call still up", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "active" })
	r.alice.must("POST", "/calls/"+k.ID+"/end", nil, nil)

	// With only the token nothing reaches the phone company.
	n := r.sip.Count("INVITE")
	r.alice.call("POST", "/conversations/"+phone+"/call", map[string]string{"kind": "audio"}, nil)
	time.Sleep(time.Second)
	if r.sip.Count("INVITE") != n {
		t.Error("a call went out")
	}
}
