// SPDX-License-Identifier: AGPL-3.0-or-later

package hcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A server error is tried again (writes are idempotent); a client error is not.
func TestRetryServerErrors(t *testing.T) {
	retry5xx = time.Millisecond
	var calls atomic.Int32
	failFirst := int32(2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		switch {
		case r.URL.Path == "/bad":
			w.WriteHeader(400)
			w.Write([]byte(`{"error":{"code":"bad_request","message":"no"}}`))
		case n <= failFirst:
			w.WriteHeader(500)
			w.Write([]byte(`{"error":{"code":"internal","message":"internal error"}}`))
		default:
			w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, Token: "t"}
	var out struct{ OK bool }
	if err := c.Do(context.Background(), "PUT", "/x", "", map[string]string{"a": "b"}, &out); err != nil || !out.OK {
		t.Fatalf("after two 500s: %v %+v", err, out)
	}
	if calls.Load() != 3 {
		t.Fatalf("%d calls, want 3", calls.Load())
	}
	calls.Store(0)
	failFirst = 100
	err := c.Do(context.Background(), "PUT", "/x", "", nil, nil)
	if e, ok := err.(*Error); !ok || e.Status != 500 || calls.Load() != 4 {
		t.Fatalf("gives up after 4 tries: %v, %d calls", err, calls.Load())
	}
	calls.Store(0)
	if err := c.Do(context.Background(), "PUT", "/bad", "", nil, nil); !IsCode(err, "bad_request") || calls.Load() != 1 {
		t.Fatalf("400 not tried again: %v, %d calls", err, calls.Load())
	}
}

// An ordinary request that hangs is cut off after RequestTimeout; the event
// long-poll may take its own timeout (plus a margin), even when that is
// longer.
func TestRequestTimeouts(t *testing.T) {
	defer func(r, m time.Duration) { RequestTimeout, PollMargin = r, m }(RequestTimeout, PollMargin)
	RequestTimeout, PollMargin = 200*time.Millisecond, 500*time.Millisecond
	retry5xx = time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1200 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Write([]byte(`{"next":7,"events":[]}`))
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, Token: "t"}
	start := time.Now()
	if err := c.Do(context.Background(), "GET", "/bridge", "", nil, nil); err == nil {
		t.Fatal("a hanging request succeeded")
	}
	if time.Since(start) > 1100*time.Millisecond {
		t.Fatalf("a hanging request took %v", time.Since(start))
	}
	next, _, err := c.Events(context.Background(), 0, 1)
	if err != nil || next != 7 {
		t.Fatalf("long-poll longer than RequestTimeout: %v %d", err, next)
	}
}

// The default clients bound connects and TLS handshakes; Discord's also
// bounds headers and whole requests. hcpd's has no overall timeout (the
// long-poll).
func TestDefaultClient(t *testing.T) {
	c := NewHTTPClient()
	tr := c.Transport.(*http.Transport)
	if c.Timeout != 0 || tr.ResponseHeaderTimeout != 0 || tr.TLSHandshakeTimeout == 0 || tr.DialContext == nil {
		t.Fatalf("hcpd client %+v", c)
	}
	if (&Client{}).http() == http.DefaultClient {
		t.Fatal("http.DefaultClient used")
	}
}
