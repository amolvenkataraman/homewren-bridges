// SPDX-License-Identifier: AGPL-3.0-or-later

package hfcp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A server error is tried again (writes are idempotent); a client error is not.
func TestRetryServerErrors(t *testing.T) {
	RetryWait = time.Millisecond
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
	if e, ok := err.(*Error); !ok || e.Status != 500 || calls.Load() != int32(Retries+1) || !Transient(err) {
		t.Fatalf("gives up after %d tries: %v, %d calls", Retries+1, err, calls.Load())
	}
	calls.Store(0)
	if err := c.Do(context.Background(), "PUT", "/bad", "", nil, nil); !IsCode(err, "bad_request") || calls.Load() != 1 || Transient(err) {
		t.Fatalf("400 not tried again: %v, %d calls", err, calls.Load())
	}
}

// An ordinary request that hangs is cut off after RequestTimeout; the event
// long-poll may take its own timeout (plus a margin), even when that is
// longer.
func TestRequestTimeouts(t *testing.T) {
	defer func(r, m time.Duration, n int) { RequestTimeout, PollMargin, Retries = r, m, n }(RequestTimeout, PollMargin, Retries)
	RequestTimeout, PollMargin, Retries = 200*time.Millisecond, 500*time.Millisecond, 0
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
	if err := c.Do(context.Background(), "GET", "/bridge", "", nil, nil); !Transient(err) {
		t.Fatalf("a hanging request: %v", err)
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
// bounds headers and whole requests. homewren's has no overall timeout (the
// long-poll).
func TestDefaultClient(t *testing.T) {
	c := NewHTTPClient()
	tr := c.Transport.(*http.Transport)
	if c.Timeout != 0 || tr.ResponseHeaderTimeout != 0 || tr.TLSHandshakeTimeout == 0 || tr.DialContext == nil {
		t.Fatalf("homewren client %+v", c)
	}
	if (&Client{}).http() == http.DefaultClient {
		t.Fatal("http.DefaultClient used")
	}
}

// A refused connection is tried again with backoff; homewren coming back
// within the retry window means success. Past the window the caller gets a
// NetError, which is Transient.
func TestRetryNetworkErrors(t *testing.T) {
	defer func(w, c time.Duration) { RetryWait, RetryCap = w, c }(RetryWait, RetryCap)
	RetryWait, RetryCap = 20*time.Millisecond, 100*time.Millisecond
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listens: connections are refused
	c := &Client{Base: "http://" + addr, Token: "t"}
	err = c.Do(context.Background(), "GET", "/bridge", "", nil, nil)
	var ne *NetError
	if !errors.As(err, &ne) || !Transient(err) {
		t.Fatalf("refused: %v", err)
	}
	if err := c.Ping(context.Background()); !Transient(err) {
		t.Fatalf("ping while down: %v", err)
	}
	// homewren comes back while the client is still trying.
	go func() {
		time.Sleep(150 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Error(err)
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"ok":true}`)) })}
		go srv.Serve(l)
		t.Cleanup(func() { srv.Close() })
	}()
	var out struct{ OK bool }
	if err := c.Do(context.Background(), "GET", "/bridge", "", nil, &out); err != nil || !out.OK {
		t.Fatalf("after homewren came back: %v", err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}
	// Cancelling isn't transient.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Do(ctx, "GET", "/bridge", "", nil, nil); Transient(err) {
		t.Fatalf("cancelled: %v", err)
	}
}
