// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hcp-bridges/phone/hcp"
)

// The news that a call is to be dialled can come twice, or after its end:
// it is placed once.
func TestDialledOnce(t *testing.T) {
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()
	b, err := New(Config{HCPURL: s.URL + "/v1", HCPToken: "t", StateDir: t.TempDir(), Lines: []LineConfig{{ID: "us", Number: "+14155550100", Provider: "sip",
		SIP: SIPConfig{Server: "127.0.0.2", User: "u", Password: "p"}, MaxCallsPerDay: 9}}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer b.st.Close()
	b.self.ID = "b_1"
	var c hcp.Call
	c.ID, c.State, c.By, c.StartedAt = "k_1", "ringing", "alice", time.Now()
	c.Line.ID, c.Remote.Addr, c.Remote.State = "b_1/us", "tel/+14155550123", "dialing"
	for range 3 {
		b.onCall(c)
		b.work.Wait() // it fails: the line isn't connected
	}
	if n := b.lines[0].used().Calls; n != 1 {
		t.Errorf("dialled %d times", n)
	}
	c.ID, c.Remote.Addr = "k_2", "" // an old event, without its number
	b.onCall(c)
	b.work.Wait()
	if n := b.lines[0].used().Calls; n != 1 {
		t.Error("dialled nothing")
	}
}

// The clock is set back a day: yesterday's budget isn't there again.
func TestClockSetBack(t *testing.T) {
	b, err := New(Config{HCPURL: "http://127.0.0.1:1/v1", HCPToken: "t", StateDir: t.TempDir(), Lines: []LineConfig{{ID: "us", Number: "+14155550100", Provider: "sip",
		SIP: SIPConfig{Server: "127.0.0.2", User: "u", Password: "p"}}}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer b.st.Close()
	l := b.lines[0]
	l.b.st.Put(l.useKey(time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02")), use{Seconds: 60 * l.MaxMinutesPerDay})
	if l.room(minuteOut) != 0 {
		t.Error("a new budget")
	}
}

// The first missed call is logged at once, the ones after it together.
func TestMissedDue(t *testing.T) {
	now := time.Now()
	for i, x := range []struct {
		m   missedCalls
		due bool
	}{
		{missedCalls{New: 1}, true},
		{missedCalls{New: 5, Logged: now.Add(-missedEvery / 2)}, false},
		{missedCalls{New: 5, Logged: now.Add(-missedEvery)}, true},
		{missedCalls{Logged: now.Add(-2 * missedEvery)}, false},
	} {
		if x.m.due(now, missedEvery) != x.due {
			t.Error(i)
		}
	}
}
