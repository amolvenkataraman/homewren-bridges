// SPDX-License-Identifier: AGPL-3.0-or-later

package state

import (
	"os"
	"path/filepath"
	"testing"
)

// A write that failed half way (a full disk) must not spoil the changes
// that come after it.
func TestFailedWriteDoesNotLoseLaterChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutUser(User{Discord: "1", Addr: "discord/1", Name: "Alice"}); err != nil {
		t.Fatal(err)
	}
	// The disk takes part of a line, then refuses.
	good := s.journal
	if _, err := good.WriteString(`{"user":{"disc`); err != nil {
		t.Fatal(err)
	}
	ro, err := os.Open(path + ".journal")
	if err != nil {
		t.Fatal(err)
	}
	s.journal = ro
	if err := s.PutUser(User{Discord: "2", Addr: "discord/2", Name: "Bob"}); err == nil {
		t.Fatal("a failed write was reported as saved")
	}
	ro.Close()
	// There is room again.
	s.journal = good
	for _, u := range []User{{Discord: "3", Addr: "discord/3", Name: "Charlie"}, {Discord: "4", Addr: "discord/4", Name: "Dave"}} {
		if err := s.PutUser(u); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, id := range []string{"1", "2", "3", "4"} {
		if s.User(id) == nil {
			t.Errorf("user %s is gone after a restart", id)
		}
	}
}

// A journal an older version damaged: what can be read is kept, the file is
// put aside for a person to look at, and the next start is clean.
func TestDamagedLineInTheMiddle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	lines := `{"user":{"discord":"1","addr":"discord/1","name":"Alice"}}
{"user":{"disc{"user":{"discord":"2","addr":"discord/2","name":"Bob"}}
{"user":{"discord":"3","addr":"discord/3","name":"Charlie"}}
{"user":{"discord":"4"`
	if err := os.WriteFile(path+".journal", []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	for start := range 2 {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if s.User("1") == nil || s.User("3") == nil {
			t.Errorf("start %d: readable changes were dropped", start+1)
		}
		s.Close()
	}
	kept, _ := filepath.Glob(path + ".journal.damaged-*")
	if len(kept) != 1 {
		t.Fatalf("damaged copies: %v", kept)
	}
	if b, _ := os.ReadFile(kept[0]); string(b) != lines {
		t.Error("the copy differs from the damaged file")
	}
	if fi, _ := os.Stat(kept[0]); fi.Mode().Perm() != 0o600 {
		t.Errorf("the copy's mode is %v: it can hold webhook tokens", fi.Mode().Perm())
	}
}
