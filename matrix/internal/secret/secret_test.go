// SPDX-License-Identifier: AGPL-3.0-or-later

package secret

import "testing"

func TestSealOpen(t *testing.T) {
	b, err := Parse(NewKey())
	if err != nil {
		t.Fatal(err)
	}
	s := b.Seal("token:alice", "syt_secret")
	if got, err := b.Open("token:alice", s); err != nil || got != "syt_secret" {
		t.Fatalf("open: %q %v", got, err)
	}
	if _, err := b.Open("token:bob", s); err == nil {
		t.Fatal("a sealed value moved to another label must not open")
	}
	other, _ := Parse(NewKey())
	if _, err := other.Open("token:alice", s); err == nil {
		t.Fatal("opened with the wrong key")
	}
	if string(b.Derive("x")) == string(b.Derive("y")) || len(b.Derive("x")) != 32 {
		t.Fatal("derive")
	}
}
