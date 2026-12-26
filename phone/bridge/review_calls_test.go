// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"strings"
	"testing"
	"time"

	"homewren-bridges/phone/bridge"
	"homewren-bridges/phone/fakesip"
	"homewren-bridges/phone/hfcp"
)

// Alice hangs up while the provider can't be reached, and the bridge
// restarts before it can: the paid call still ends.
func TestHangupThroughOutage(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone})
	k := r.place(r.alice, r.open(r.alice, friend))
	a := r.alice.media(k.ID, aliceTone)
	r.alice.seen("an answer", state("active"))
	r.hear("connected", hearing{"Alice", a, friendTone})
	c := r.sip.Last()
	r.sip.Down(true)
	a.hangup()
	time.Sleep(time.Second)
	r.stop()
	if !c.Up() {
		t.Fatal("the provider heard of it in an outage")
	}
	r.sip.Down(false)
	r.start()
	down(t, c)
}

// A stranger whose calls wait for Alice's say: a missed call and the
// message are with the request, and nothing rings.
func TestStrangerCalls(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	r.strangers("requests")
	c, err := r.sip.Call(stranger, line, fakesip.Phone{})
	if err != nil {
		t.Fatal(err)
	}
	up(t, c)
	time.Sleep(intro)
	c.Say(friendTone)
	time.Sleep(2 * time.Second)
	c.Hangup()
	var q request
	waitFor(t, "the call and the message", func() bool { q = r.request(); return q.Count == 2 })
	r.alice.feed.mu.Lock()
	if len(r.alice.feed.calls) != 0 {
		t.Error("it rang")
	}
	r.alice.feed.mu.Unlock()
	if q.Preview[0].Text != "Missed voice call" {
		t.Errorf("%+v", q.Preview)
	}
	// Accepted: both are in the chat.
	r.alice.must("POST", "/requests/"+q.Conv.ID+"/accept", nil, nil)
	var h struct{ Messages []message }
	r.alice.must("GET", "/conversations/"+q.Conv.ID+"/messages", nil, &h)
	if len(h.Messages) != 2 {
		t.Errorf("%+v", h)
	}
}

// With voicemail off a stranger's call is still there as a missed one.
func TestStrangerMissed(t *testing.T) {
	r := newRig(t, "telnyx", func(c *bridge.Config) { c.Lines[0].Voicemail.Off = true })
	r.strangers("requests")
	c, err := r.sip.Call(stranger, line, fakesip.Phone{})
	if err != nil {
		t.Fatal(err)
	}
	down(t, c)
	if q := r.request(); q.Count != 1 {
		t.Errorf("%+v", q)
	}
}

// status reads a line's day from the bridge's own answer to "status".
func (r *rig) status() string {
	r.t.Helper()
	var c struct{ ID string }
	var bs []struct{ User string }
	r.alice.must("GET", "/me/bridges", nil, &bs)
	r.alice.must("POST", "/conversations", map[string]any{"type": "direct", "members": []string{bs[0].User}}, &c)
	n := r.alice.count(has("Today:"))
	r.alice.say(c.ID, "status")
	waitFor(r.t, "the status", func() bool { return r.alice.count(has("Today:")) > n })
	f := r.alice.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.msgs) - 1; ; i-- {
		if has("Today:")(f.msgs[i]) {
			return f.msgs[i].Text()
		}
	}
}

// The day's minutes hold across calls at the same time and a crash, and
// aren't used up by calls that never connect.
func TestMinutesHold(t *testing.T) {
	r := newRig(t, "voipms", func(c *bridge.Config) { c.Lines[0].MaxMinutesPerDay = 1 })
	r.sip.SetPhone(friend, fakesip.Phone{Code: 486})
	k := r.place(r.alice, r.open(r.alice, friend))
	r.alice.seen("busy", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "ended" })
	waitFor(t, "no minutes for a busy number", func() bool { return strings.Contains(r.status(), "0 of 1 minutes out") })
	r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone})
	r.sip.SetPhone(stranger, fakesip.Phone{Tone: friendTone})
	k = r.place(r.alice, r.open(r.alice, friend))
	a := r.alice.media(k.ID, aliceTone)
	defer a.crash()
	r.alice.seen("an answer", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "active" })
	// Bob's, at the same time: the whole minute is already spoken for.
	r.alice.must("PUT", "/admin/bridges/"+r.id+"/lines/us/people/bob", map[string]any{}, nil)
	k2 := r.place(r.bob, r.open(r.bob, stranger))
	c := r.bob.seen("a refusal", func(c hfcp.Call) bool { return c.ID == k2.ID && c.State == "ended" })
	if c.Remote.State != "failed" {
		t.Errorf("%+v", c.Remote)
	}
	a.hangup()
	r.alice.seen("the end", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "ended" })
	waitFor(t, "the rest of the minute back", func() bool { return strings.Contains(r.status(), "1 of 1 minutes out") })
}

// Callers can use up the day's minutes, but not past the limit, nor the
// place kept for calling out; Alice hears of it, and sees who called.
func TestIncomingLimits(t *testing.T) {
	r := newRig(t, "telnyx", func(c *bridge.Config) {
		l := &c.Lines[0]
		l.MaxCalls, l.MaxVoicemailMinutesPerDay = 2, 1
	})
	c1, err := r.sip.Call(friend, line, fakesip.Phone{Tone: friendTone}) // talks to the voicemail for its whole minute
	if err != nil {
		t.Fatal(err)
	}
	up(t, c1)
	c2, err := r.sip.Call(stranger, line, fakesip.Phone{})
	if err != nil {
		t.Fatal(err)
	}
	down(t, c2)
	r.alice.got("the call that didn't get through", func(m message) bool { return m.Type == "hfcp.call" && m.From.Addr == "tel/"+stranger })
	r.sip.SetPhone(stranger, fakesip.Phone{Tone: friendTone})
	k := r.place(r.alice, r.open(r.alice, stranger)) // calling out still works
	a := r.alice.media(k.ID, aliceTone)
	r.alice.seen("an answer", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "active" })
	a.hangup()
	select {
	case <-c1.Done:
	case <-time.After(75 * time.Second):
		t.Fatal("voicemail went past its limit")
	}
	r.alice.got("a note", has("minutes for voicemail"))
}
