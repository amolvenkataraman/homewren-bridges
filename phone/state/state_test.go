// SPDX-License-Identifier: AGPL-3.0-or-later

package state

import (
	"os"
	"path/filepath"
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
