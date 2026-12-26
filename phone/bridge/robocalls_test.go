// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"fmt"
	"testing"
	"time"

	"homewren-bridges/phone/bridge"
	"homewren-bridges/phone/fakesip"
	"homewren-bridges/phone/hfcp"
)

// A flood of robocalls while the line is in use: each number is in the
// chats, one that calls again and again is there once, and the next real
// call rings at once.
func TestRobocalls(t *testing.T) {
	r := newRig(t, "telnyx", func(c *bridge.Config) { c.Lines[0].MaxCalls = 2 }) // one of them for calling out
	c := r.call(fakesip.Phone{Tone: friendTone})
	first := r.alice.rung("")
	up(t, c) // talks to the voicemail
	robot := func(i int) string { return fmt.Sprintf("+14155550%d", 160+i) }
	for i := range 36 {
		x, err := r.sip.Call(robot(max(0, i-16)), line, fakesip.Phone{}) // the first one 17 times
		if err != nil {
			t.Fatal(err)
		}
		down(t, x)
	}
	c.Hangup()
	r.alice.seen("the end", func(c hfcp.Call) bool { return r.alice.callNow(first.ID).State == "ended" })
	x, err := r.sip.Call(stranger, line, fakesip.Phone{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	waitFor(t, "a real call to ring", func() bool {
		r.alice.feed.mu.Lock()
		defer r.alice.feed.mu.Unlock()
		for _, c := range r.alice.feed.calls {
			if c.Remote.Addr == "tel/"+stranger && c.State == "ringing" {
				return true
			}
		}
		return false
	})
	if d := time.Since(at); d > 2*time.Second {
		t.Errorf("it rang after %v", d)
	}
	x.Hangup()
	for i := range 20 {
		from := func(m message) bool { return m.Type == "hfcp.call" && m.From.Addr == "tel/"+robot(i) }
		r.alice.got("missed call "+robot(i), from)
		if n := r.alice.count(from); n != 1 {
			t.Errorf("%s is there %d times", robot(i), n)
		}
	}
}
