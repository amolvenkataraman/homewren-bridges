// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"homewren-bridges/phone/audio"
)

// A voicemail the server refuses for good isn't tried without end, and its
// sound is never thrown away.
func TestVoicemailServerRefuses(t *testing.T) {
	var asked atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.WriteHeader(403)
		w.Write([]byte(`{"error":{"code":"reach.denied","message":"declined"}}`))
	}))
	defer s.Close()
	b, err := New(Config{HFCPURL: s.URL + "/v1", HFCPToken: "t", StateDir: t.TempDir(), Fast: true, Lines: []LineConfig{{ID: "us", Number: "+14155550100", Provider: "telnyx",
		SIP: SIPConfig{Off: true}, Texts: TextConfig{Key: "k"}}}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer b.st.Close()
	os.MkdirAll(b.spool, 0o700)
	put := func(id string, age time.Duration) string {
		w := filepath.Join(b.spool, id)
		j, _ := json.Marshal(note{Number: "+16045550142", Line: "us", At: time.Now().Add(-age)})
		os.WriteFile(w+".json", j, 0o600)
		os.WriteFile(w+".wav", audio.WAV(make([]int16, audio.Rate)), 0o600)
		os.Chtimes(w+".wav", time.Now().Add(-age), time.Now().Add(-age))
		return w
	}
	fresh, old := put("fresh", 0), put("old", 80*time.Hour)
	ctx, stop := context.WithTimeout(t.Context(), 7*time.Second) // three rounds of the loop
	defer stop()
	b.voicemailLoop(ctx)
	there := func(p string) bool { _, err := os.Stat(p); return err == nil }
	if !there(fresh+".wav") || there(fresh+".refused") {
		t.Error("a new one was put aside at once")
	}
	if !there(old+".refused") || there(old+".wav") || !there(old+".json") {
		t.Error("one refused for days is still being tried, or is gone")
	}
	if n := asked.Load(); n < 1 || n > 4 {
		t.Errorf("asked the server %d times", n)
	}
	var text string
	if !b.st.Get("note/vm:fresh.wav", &text) || !strings.Contains(text, "three days") {
		t.Errorf("the owner isn't told: %q", text)
	}
}
