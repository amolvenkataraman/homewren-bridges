// SPDX-License-Identifier: AGPL-3.0-or-later

package texts

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Telnyx refuses a second try because the first took the key: what became
// of the first is looked up, and if nobody knows, that is what is said.
func TestTelnyx422AfterATry(t *testing.T) {
	listed := false
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST":
			w.WriteHeader(422)
			w.Write([]byte(`{"errors":[{"code":"10027","detail":"key reused"}]}`))
		case strings.HasPrefix(r.URL.Path, "/messages/"):
			w.Write([]byte(`{"data":{"id":"m1","text":"hi"}}`))
		case listed:
			w.Write([]byte(`{"data":[{"uuid":"m1","direction":"outbound","cli":"+14155550100","cld":"+14155550123"}],"meta":{"total_pages":1}}`))
		default:
			w.Write([]byte(`{"data":[],"meta":{"total_pages":0}}`))
		}
	}))
	defer s.Close()
	p, err := NewTelnyx(s.URL, "k", "", "+14155550100", nil)
	if err != nil {
		t.Fatal(err)
	}
	out := Out{Key: "a", From: "+14155550100", To: "+14155550123", Text: "hi", At: time.Now(), Again: true}
	var no *Refused
	if _, err := p.Send(t.Context(), out); !errors.As(err, &no) || no.Code != MayHaveGone {
		t.Errorf("not listed: %v", err)
	}
	listed = true
	if id, err := p.Send(t.Context(), out); id != "m1" || err != nil {
		t.Errorf("listed: %q, %v", id, err)
	}
	listed = false
	old := out
	old.At = time.Now().Add(-24 * time.Hour) // the key is forgotten: sending again would be a second text
	if _, _, err := p.Find(t.Context(), old); !errors.As(err, &no) || no.Code != MayHaveGone {
		t.Errorf("a day later: %v", err)
	}
	out.Again = false
	if _, err := p.Send(t.Context(), out); !errors.As(err, &no) || no.Code == MayHaveGone {
		t.Errorf("a first try: %v", err)
	}
}

// The same words were sent again later, by hand or from another program:
// that isn't the first text, whose fate stays unknown.
func TestTelnyxLaterIdenticalText(t *testing.T) {
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	rec := func(id string, after time.Duration) string {
		return `{"uuid":"` + id + `","direction":"outbound","cli":"+14155550100","cld":"+14155550123","created_at":"` + at.Add(after).Format(time.RFC3339) + `"}`
	}
	list := ""
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST":
			w.WriteHeader(422)
			w.Write([]byte(`{"errors":[{"code":"10027","detail":"key reused"}]}`))
		case strings.HasPrefix(r.URL.Path, "/messages/"):
			w.Write([]byte(`{"data":{"text":"ok"}}`))
		default:
			w.Write([]byte(`{"data":[` + list + `],"meta":{"total_pages":1}}`))
		}
	}))
	defer s.Close()
	p, err := NewTelnyx(s.URL, "k", "", "+14155550100", nil)
	if err != nil {
		t.Fatal(err)
	}
	out := Out{Key: "a", From: "+14155550100", To: "+14155550123", Text: "ok", At: at, Last: at.Add(time.Minute), Again: true,
		Known: func(id string) bool { return id == "known" }}
	list = rec("later", 30*time.Minute) + "," + rec("second", 50*time.Second) + "," + rec("first", 2*time.Second) + "," + rec("known", time.Second)
	if id, err := p.Send(t.Context(), out); id != "first" || err != nil {
		t.Errorf("%q, %v", id, err)
	}
	list = rec("later", 30*time.Minute) + "," + rec("known", time.Second)
	var no *Refused
	if id, err := p.Send(t.Context(), out); !errors.As(err, &no) || no.Code != MayHaveGone {
		t.Errorf("%q, %v", id, err)
	}
}

// Telnyx answers 429 both when it is asked too quickly and when the day's
// spending limit is reached. Only the first passes by itself.
func TestTelnyxOutOfMoney(t *testing.T) {
	status, code := 429, "40333"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(`{"errors":[{"code":"` + code + `","title":"no","detail":"no"}]}`))
	}))
	defer s.Close()
	p, err := NewTelnyx(s.URL, "k", "", "+14165550100", nil)
	if err != nil {
		t.Fatal(err)
	}
	send := func() error {
		_, err := p.Send(t.Context(), Out{Key: "a", From: "+14165550100", To: "+14165550123", Text: "hi", At: time.Now()})
		return err
	}
	for _, x := range []struct {
		status int
		code   string
	}{{429, "40333"}, {403, "20100"}, {403, "20012"}} {
		status, code = x.status, x.code
		var no *Refused
		if err := send(); !errors.As(err, &no) || no.Why != whyMoney {
			t.Errorf("%s: %v", code, err)
		}
	}
	status, code = 429, "10011"
	var no *Refused
	if err := send(); err == nil || errors.As(err, &no) {
		t.Errorf("too many requests is tried again: %v", err)
	}
}
