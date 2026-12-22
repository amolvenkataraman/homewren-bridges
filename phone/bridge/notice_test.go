// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"testing"
	"time"
)

// The server hears "told" once per request, and again only after it asked
// again on a new connection.
func TestRecordingConfirmed(t *testing.T) {
	oks := make(chan string, 9)
	ok := func(s string) func() { return func() { oks <- s } }
	want := func(s string) {
		t.Helper()
		select {
		case got := <-oks:
			if got != s {
				t.Fatalf("confirmed %q, want %q", got, s)
			}
		case <-time.After(100 * time.Millisecond):
			if s != "" {
				t.Fatalf("%q wasn't confirmed", s)
			}
		}
	}
	e := &endpoint{}
	e.record(true, "r1", 15, ok("first"))
	want("") // not before the tone
	e.record(true, "r1", 15, ok("asked twice"))
	e.told("r1")
	e.told("r1")
	want("first")
	want("")
	e.lost()
	e.told("r1") // a tone while the server is away confirms nothing
	want("")
	if e.recording().id != "r1" {
		t.Fatal("the tone must go on while the server is away")
	}
	e.record(true, "r1", 15, ok("back"))
	if e.recording().told {
		t.Fatal("after a reconnect the tone plays again first")
	}
	e.told("r1")
	want("back")
	e.record(false, "r0", 0, nil)
	e.told("r2")
	want("")
	e.record(false, "r1", 0, nil)
	if e.recording().id != "" {
		t.Fatal("over is over")
	}
}
