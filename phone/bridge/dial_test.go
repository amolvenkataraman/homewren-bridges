// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"homewren-bridges/phone/hfcp"
	"homewren-bridges/phone/texts"
)

// The news that a call is to be dialled can come twice, or after its end:
// it is placed once.
func TestDialledOnce(t *testing.T) {
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()
	b, err := New(Config{HFCPURL: s.URL + "/v1", HFCPToken: "t", StateDir: t.TempDir(), Lines: []LineConfig{{ID: "us", Number: "+14155550100", Provider: "sip",
		SIP: SIPConfig{Server: "127.0.0.2", User: "u", Password: "p"}, MaxCallsPerDay: 9}}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer b.st.Close()
	b.self.ID = "b_1"
	var c hfcp.Call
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
	b, err := New(Config{HFCPURL: "http://127.0.0.1:1/v1", HFCPToken: "t", StateDir: t.TempDir(), Lines: []LineConfig{{ID: "us", Number: "+14155550100", Provider: "sip",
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

// The clock was a month ahead for a while. What was spent then counts today,
// and not until that day comes.
func TestClockWasAhead(t *testing.T) {
	b, err := New(Config{HFCPURL: "http://127.0.0.1:1/v1", HFCPToken: "t", StateDir: t.TempDir(), Lines: []LineConfig{{ID: "us", Number: "+14155550100", Provider: "sip",
		SIP: SIPConfig{Server: "127.0.0.2", User: "u", Password: "p"}}}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer b.st.Close()
	l := b.lines[0]
	l.spend(use{Seconds: 60})
	l.b.st.Put(l.useKey(time.Now().UTC().AddDate(0, 0, 30).Format("2006-01-02")), use{Seconds: 60 * l.MaxMinutesPerDay})
	for range 2 {
		if l.room(minuteOut) != 0 {
			t.Error("a new budget")
		}
	}
	if k := b.st.Keys("use/"); len(k) != 1 || k[0] != l.useKey(today()) {
		t.Errorf("tomorrow starts with %v", k)
	}
	if n := l.used().Seconds; n != 60*l.MaxMinutesPerDay+60 {
		t.Error(n)
	}
}

// A flood of texts that the server refuses, whatever for, is one note.
func TestRefusedTextsOneNote(t *testing.T) {
	var mu sync.Mutex
	code, notes := "too_large", map[string]int{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/messages") {
			if r.Header.Get("HFCP-Act-As") != "" {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":{"code":"` + code + `","message":"no"}}`))
				return
			}
			var m hfcp.SendInput
			json.NewDecoder(r.Body).Decode(&m)
			notes[m.Txn]++
		}
		w.Write([]byte(`{"id":"c_1"}`))
	}))
	defer s.Close()
	b, err := New(Config{HFCPURL: s.URL + "/v1", HFCPToken: "t", StateDir: t.TempDir(), Lines: []LineConfig{{ID: "us", Number: "+14155550100", Provider: "telnyx",
		SIP: SIPConfig{Off: true}, Texts: TextConfig{Key: "k"}}}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer b.st.Close()
	for _, code = range []string{"too_large", "bad_request"} {
		for i := range 5 {
			if err := b.lines[0].receiveOne(t.Context(), texts.In{ID: fmt.Sprint(code, i), From: "+14155550123", To: "+14155550100", Text: "x", At: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(notes) != 2 {
		t.Errorf("%d notes: %v", len(notes), notes)
	}
	if n := len(b.st.Keys("refused/")); n != 10 {
		t.Errorf("%d are listed", n)
	}
}
