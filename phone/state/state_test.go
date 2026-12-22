// SPDX-License-Identifier: AGPL-3.0-or-later

package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreSurvivesACrash(t *testing.T) {
	p := filepath.Join(t.TempDir(), "phone.state")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p); err == nil {
		t.Fatal("two bridges on one state file")
	}
	_ = s.Put("a", 1)
	_ = s.Put("b", "x")
	_ = s.Put("a", 2)
	_ = s.Delete("b")
	s.Close()
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"k":"c","v":`) // power went out mid-write
	f.Close()
	if s, err = Open(p); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if !s.Get("a", &n) || n != 2 || s.Get("b", &n) || len(s.Keys("")) != 1 {
		t.Fatalf("after reopening: a=%d keys=%v", n, s.Keys(""))
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
}

// torn is a disk that takes only part of a write.
type torn struct {
	file
	left       int // bytes it still takes
	stuck      bool
	syncs, bad int // which Sync fails
}

func (t *torn) Write(b []byte) (int, error) {
	if len(b) <= t.left {
		t.left -= len(b)
		return t.file.Write(b)
	}
	n, _ := t.file.Write(b[:t.left])
	t.left = 0
	return n, errors.New("no space left on device")
}

func (t *torn) Truncate(n int64) error {
	if t.stuck {
		return errors.New("i/o error")
	}
	return t.file.Truncate(n)
}

func (t *torn) Sync() error {
	if t.syncs++; t.syncs == t.bad {
		return errors.New("i/o error")
	}
	return t.file.Sync()
}

func reopen(t *testing.T, s *Store) *Store {
	t.Helper()
	s.Close()
	s, err := Open(s.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// A write that failed half way leaves nothing behind, and what is written
// after it is there after a restart.
func TestPartialWrite(t *testing.T) {
	for name, disk := range map[string]*torn{"full": {left: 7}, "full, and stuck": {left: 7, stuck: true}, "sync": {left: 1000, bad: 1}} {
		t.Run(name, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "phone.state"))
			if err != nil {
				t.Fatal(err)
			}
			s.Put("dialog/us/1", "a call")
			disk.file = s.f
			s.f = disk
			if s.Put("x", 1) == nil {
				t.Fatal("saved nothing and said nothing")
			}
			if s.Get("x", new(int)) {
				t.Error("it is there all the same")
			}
			disk.left = 1000
			if err := s.Put("dialog/us/2", "another"); err != nil {
				t.Fatal(err)
			}
			s = reopen(t, s)
			if k := s.Keys(""); len(k) != 2 || len(s.Damage()) != 0 {
				t.Errorf("%v %v", k, s.Damage())
			}
		})
	}
}

// A file with a torn line in it, as the version before left them: all else
// is read, and what is missing is said.
func TestTornLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "phone.state")
	os.WriteFile(p, []byte(`{"k":"a","v":1}
{"k":"dialog/us/1","v":{"id":"1"}}
{"k":"dialog/us/2","v":{"id":{"k":"dialog/us/3","v":{"id":"3"}}
{"k":"b","v":2}{"k":"c","v":3}
gibberish
{"k":"d","v":4}
{"k":"e","v":`), 0o600)
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.Keys(""), " "); got != "a b c d dialog/us/1 dialog/us/3" {
		t.Error(got)
	}
	if got := s.Damage(); len(got) != 2 || got[0] != "dialog/us/2" || got[1] != "" {
		t.Errorf("%q", got)
	}
	kept, _ := filepath.Glob(p + ".damaged-*")
	if len(kept) != 1 {
		t.Fatal("no copy was kept")
	}
	if st, _ := os.Stat(kept[0]); st.Mode().Perm() != 0o600 {
		t.Error(st.Mode())
	}
	if s = reopen(t, s); len(s.Damage()) != 0 || len(s.Keys("")) != 6 {
		t.Error("not mended")
	}
	s.Close()
	os.WriteFile(p, []byte("something\nelse\n"), 0o600)
	if _, err := Open(p); err == nil {
		t.Error("opened a file that isn't one")
	}
}

// Rewriting the file on a full disk doesn't replace it with half of one.
func TestCompactOnFullDisk(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "phone.state"))
	if err != nil {
		t.Fatal(err)
	}
	s.Put("a", 1)
	create = func(p string) (file, error) { f, err := createFile(p); return &torn{file: f, left: 3}, err }
	defer func() { create = createFile }()
	s.lines = 1 << 20
	if err := s.Put("b", 2); err != nil { // it is saved: only the tidying failed
		t.Error(err)
	}
	create = createFile
	if s = reopen(t, s); len(s.Keys("")) != 2 {
		t.Error(s.Keys(""))
	}
}
