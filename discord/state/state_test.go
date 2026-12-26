// SPDX-License-Identifier: AGPL-3.0-or-later

package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A version 1 file (the address-range model, made-up values) loads: dc.<id>
// addresses become discord/<id>, portal owners go, webhooks, conversations,
// messages and the cursor stay, and the new format is saved. Loading again
// changes nothing.
func TestMigrateVersion1(t *testing.T) {
	old := `{
 "version": 1,
 "cursor": 4242,
 "portals": {
  "111111111111111111": {"channel": "111111111111111111", "guild": "222222222222222222", "name": "general",
   "conv": "c_0001", "owner": "dave", "webhook_id": "333333333333333333", "webhook_token": "made-up-webhook-token"}
 },
 "messages": {
  "444444444444444444": {"discord": "444444444444444444", "channel": "111111111111111111", "hcp": "m_0001", "conv": "c_0001", "author": "dc.555555555555555555"},
  "666666666666666666": {"discord": "666666666666666666", "channel": "111111111111111111", "hcp": "m_0002", "conv": "c_0001", "webhook": true, "reacted": ["👍"]}
 },
 "users": {
  "555555555555555555": {"discord": "555555555555555555", "addr": "dc.555555555555555555", "name": "Charlie (Discord)", "avatar": "abc"}
 }
}`
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if s.Cursor() != 4242 {
			t.Errorf("cursor %d", s.Cursor())
		}
		p := s.Portal("111111111111111111")
		if p == nil || p.Conv != "c_0001" || p.WebhookID != "333333333333333333" || p.WebhookToken != "made-up-webhook-token" || p.Name != "general" || p.DM {
			t.Errorf("portal %+v", p)
		}
		if bc := s.PortalByConv("c_0001"); bc == nil || bc.Channel != "111111111111111111" {
			t.Errorf("portal by conv %+v", bc)
		}
		if u := s.User("555555555555555555"); u == nil || u.Addr != "discord/555555555555555555" || u.Name != "Charlie (Discord)" || u.Avatar != "abc" {
			t.Errorf("user %+v", u)
		}
		defer s.Close()
		if m := s.Message("444444444444444444"); m == nil || m.Author != "discord/555555555555555555" || m.HFCP != "m_0001" {
			t.Errorf("message %+v", m)
		}
		if m := s.MessageByHFCP("m_0002"); m == nil || !m.Webhook || m.Author != "" || len(m.Reacted) != 1 {
			t.Errorf("household message %+v", m)
		}
		b, _ := os.ReadFile(path)
		var f struct {
			Version int `json:"version"`
		}
		json.Unmarshal(b, &f)
		if f.Version != 2 || strings.Contains(string(b), `"owner"`) || strings.Contains(string(b), "dc.") {
			t.Errorf("saved file:\n%s", b)
		}
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", st.Mode())
		}
	}
	check()
	before, _ := os.ReadFile(path)
	check() // idempotent
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Error("loading the new format again rewrote it")
	}
}

// Changes go to the journal and survive a reopen; a torn last line (a crash
// mid-write) is dropped; a big journal is folded into the snapshot.
func TestJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.PutPortal(Portal{Channel: "1", Conv: "c_1", Name: "general"}))
	must(s.PutPortal(Portal{Channel: "2", Conv: "c_2", Name: "games"}))
	must(s.PutUser(User{Discord: "9", Addr: "discord/9", Name: "Judy (Discord)"}))
	must(s.PutMessage(Message{Discord: "10", Channel: "1", HFCP: "m_10", Conv: "c_1", Author: "discord/9"}))
	must(s.PutMessage(Message{Discord: "11", Channel: "1", HFCP: "m_11", Conv: "c_1", Reacted: []string{"👍"}}))
	must(s.PutMessage(Message{Discord: "20", Channel: "2", HFCP: "m_20", Conv: "c_2"}))
	must(s.DeleteMessage("10"))
	must(s.RemovePortal("2"))
	must(s.SetCursor(77))
	s.Close()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("small changes wrote a snapshot: %v", err)
	}
	// A crash in the middle of the next line.
	j, _ := os.OpenFile(path+".journal", os.O_APPEND|os.O_WRONLY, 0)
	j.WriteString(`{"cursor":99`)
	j.Close()

	check := func(s *Store) {
		t.Helper()
		if s.Cursor() != 77 {
			t.Errorf("cursor %d", s.Cursor())
		}
		if p := s.PortalByConv("c_1"); p == nil || p.Name != "general" {
			t.Errorf("portal %+v", p)
		}
		if s.Portal("2") != nil || s.PortalByConv("c_2") != nil || s.Message("20") != nil {
			t.Error("the removed portal or its messages came back")
		}
		if s.Message("10") != nil || s.MessageByHFCP("m_10") != nil {
			t.Error("the deleted message came back")
		}
		if m := s.MessageByHFCP("m_11"); m == nil || len(m.Reacted) != 1 {
			t.Errorf("message %+v", m)
		}
		if u := s.User("9"); u == nil || u.Name != "Judy (Discord)" {
			t.Errorf("user %+v", u)
		}
	}
	s, err = Open(path)
	must(err)
	check(s)
	must(s.SetCursor(78)) // appends after the torn line was cut off
	s.Close()
	s, err = Open(path)
	must(err)
	if s.Cursor() != 78 {
		t.Fatalf("cursor after the torn line: %d", s.Cursor())
	}
	must(s.SetCursor(77))

	// Past minCompact the journal is folded into the snapshot.
	defer func(n int64) { minCompact = n }(minCompact)
	minCompact = 8 << 10
	for i := 0; i < 12; i++ {
		must(s.PutUser(User{Discord: "100", Addr: "discord/100", Name: strings.Repeat("x", 1000) + string(rune('a'+i))}))
	}
	must(s.PutUser(User{Discord: "100", Addr: "discord/100", Name: "Kevin (Discord)"}))
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("no snapshot after %d bytes of journal: %v", 13000, err)
	}
	if st, err := os.Stat(path + ".journal"); err != nil || st.Size() >= minCompact {
		t.Fatalf("journal not compacted: %v %v", st.Size(), err)
	}
	s.Close()
	s, err = Open(path)
	must(err)
	check(s)
	if u := s.User("100"); u == nil || u.Name != "Kevin (Discord)" {
		t.Errorf("user after compaction %+v", u)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("snapshot mode %v", st.Mode())
	}
	if st, _ := os.Stat(path + ".journal"); st.Mode().Perm() != 0o600 {
		t.Errorf("journal mode %v", st.Mode())
	}
}

// One bridge per state file: a second Open fails clearly until the first
// is closed.
func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), path) {
		t.Fatalf("second open: %v", err)
	}
	s.Close()
	if err := s.SetCursor(5); err == nil {
		t.Fatal("a change after Close")
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("after close: %v", err)
	}
	s2.Close()
}

// A pending post survives a reopen (it's what a crash leaves) and goes
// when its mapping is recorded, when it's done, or with its portal.
func TestPending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.PutPortal(Portal{Channel: "1", Conv: "c_1"})
	s.PutPending(Pending{HFCP: "m_1", Channel: "1", After: "100"})
	s.PutPending(Pending{HFCP: "m_2", Channel: "1", After: "100"})
	s.PutPending(Pending{HFCP: "m_3", Channel: "1", After: "100"})
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if p := s.Pending("m_1"); p == nil || p.Channel != "1" || p.After != "100" {
		t.Fatalf("after a reopen: %+v", p)
	}
	s.PutMessage(Message{Discord: "200", Channel: "1", HFCP: "m_1", Conv: "c_1"})
	s.DonePending("m_2")
	if s.Pending("m_1") != nil || s.Pending("m_2") != nil || s.Pending("m_3") == nil {
		t.Fatal("mapping or done didn't clear it")
	}
	s.RemovePortal("1")
	if s.Pending("m_3") != nil {
		t.Fatal("unlinking kept it")
	}
	s.Close()
}

// sf is a snowflake from a time.
func sf(t time.Time) string {
	return strconv.FormatUint(uint64(t.UnixMilli()-discordEpoch)<<22, 10)
}

// Pruning drops mappings older than MaxAge and beyond MaxPerChannel per
// channel (newest kept), but never a channel's newest message from
// Discord; the result survives a reopen.
func TestPrune(t *testing.T) {
	defer func(n int) { MaxPerChannel = n }(MaxPerChannel)
	MaxPerChannel = 3
	now := time.Now()
	day := 24 * time.Hour
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	put := func(ch string, age time.Duration, inbound bool) string {
		id := sf(now.Add(-age))
		m := Message{Discord: id, Channel: ch, HFCP: "m_" + id, Conv: "c_" + ch}
		if inbound {
			m.Author = "discord/9"
		}
		if err := s.PutMessage(m); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// Channel 1: busy and recent; the newest from Discord is the oldest.
	in1 := put("1", 5*day, true)
	var recent []string
	for i := 0; i < 5; i++ {
		recent = append(recent, put("1", time.Duration(i)*time.Hour, false))
	}
	// Channel 2: idle for 40 days.
	old2 := put("2", 41*day, false)
	in2 := put("2", 40*day, true)
	// A pending post from long ago.
	s.PutPending(Pending{HFCP: "m_lost", Channel: "1", After: sf(now.Add(-35 * day))})
	s.PutPending(Pending{HFCP: "m_now", Channel: "1", After: sf(now)})

	n, err := s.Prune(now)
	if err != nil {
		t.Fatal(err)
	}
	check := func(s *Store) {
		t.Helper()
		keep := map[string]bool{in1: true, recent[0]: true, recent[1]: true, recent[2]: true, in2: true}
		for _, id := range append([]string{in1, old2, in2}, recent...) {
			if got := s.Message(id) != nil; got != keep[id] {
				t.Errorf("message %s kept %v, want %v", id, got, keep[id])
			}
			if got := s.MessageByHFCP("m_"+id) != nil; got != keep[id] {
				t.Errorf("by HFCP %s kept %v, want %v", id, got, keep[id])
			}
		}
		if s.Pending("m_lost") != nil || s.Pending("m_now") == nil {
			t.Error("pending posts")
		}
		if li := s.LastInbound(); li["1"] != in1 || li["2"] != in2 {
			t.Errorf("catch-up bases %v", li)
		}
	}
	if n != 4 {
		t.Errorf("dropped %d, want 4", n)
	}
	check(s)
	if st, err := os.Stat(path + ".journal"); err != nil || st.Size() != 0 {
		t.Errorf("journal not emptied: %v", err)
	}
	if n, _ := s.Prune(now); n != 0 {
		t.Errorf("pruned again: %d", n)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check(s)
}

// Files written before the protocol was renamed keep their message links,
// pending posts and cursor, from the journal and from a snapshot, and so do
// the changes made after.
func TestFilesFromBeforeTheRename(t *testing.T) {
	journal := `{"portal":{"channel":"1","name":"general","conv":"c_1","webhook_id":"5","webhook_token":"made-up"}}
{"message":{"discord":"10","channel":"1","hcp":"m_10","conv":"c_1","author":"discord/9"}}
{"message":{"discord":"11","channel":"1","hcp":"m_11","conv":"c_1","webhook":true}}
{"pending":{"hcp":"m_12","channel":"1","after":"11"}}
{"cursor":77}
`
	snapshot := `{"version":2,"cursor":77,"portals":{"1":{"channel":"1","name":"general","conv":"c_1"}},
		"messages":{"10":{"discord":"10","channel":"1","hcp":"m_10","conv":"c_1","author":"discord/9"},"11":{"discord":"11","channel":"1","hcp":"m_11","conv":"c_1","webhook":true}},
		"users":{},"pending":{"m_12":{"hcp":"m_12","channel":"1","after":"11"}}}`
	for name, text := range map[string]string{".journal": journal, "": snapshot} {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(path+name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		for try := range 2 { // as it was, and after this version wrote to it
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if m := s.Message("10"); m == nil || m.HFCP != "m_10" {
				t.Errorf("%q, try %d: message from Discord %+v", name, try, m)
			}
			if m := s.MessageByHFCP("m_11"); m == nil || m.Discord != "11" {
				t.Errorf("%q, try %d: message from home %+v", name, try, m)
			}
			if p := s.Pending("m_12"); p == nil || p.HFCP != "m_12" {
				t.Errorf("%q, try %d: pending %+v", name, try, p)
			}
			if s.Cursor() != 77 {
				t.Errorf("%q, try %d: cursor %d", name, try, s.Cursor())
			}
			if err := s.PutMessage(Message{Discord: "20", Channel: "1", HFCP: "m_20", Conv: "c_1"}); err != nil {
				t.Fatal(err)
			}
			if err := s.compact(); err != nil {
				t.Fatal(err)
			}
			s.Close()
		}
	}
}
