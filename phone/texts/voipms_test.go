// SPDX-License-Identifier: AGPL-3.0-or-later

package texts

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 2026-11-01 01:30 happens twice in New York. The second one, an hour and
// more after the last poll by the first reading, must still be listed.
func TestVoIPmsClockChange(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("method") == "getSMS" {
			w.Write([]byte(`{"status":"success","sms":[{"id":"1","date":"2026-11-01 01:30:00","type":"1","contact":"4155550123","message":"hi"}]}`))
			return
		}
		w.Write([]byte(`{"status":"no_mms"}`))
	}))
	defer s.Close()
	v := NewVoIPms(s.URL, "alice@example.com", "k", "+14155550100", nil)
	if v.zone == time.UTC {
		t.Fatal("no time zones")
	}
	since := time.Date(2026, 11, 1, 6, 15, 0, 0, time.UTC) // 01:15 EST
	got := 0
	for _, src := range v.Sources() {
		b, err := v.Poll(t.Context(), src, since, func(string) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		got += len(b.In)
	}
	if got != 1 {
		t.Fatalf("%d texts, want 1", got)
	}
}
