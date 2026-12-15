// SPDX-License-Identifier: AGPL-3.0-or-later

package mxid

import "testing"

func TestAddr(t *testing.T) {
	cases := map[string]string{
		"@charlie:remote.example":  "matrix/charlie:remote.example",
		"@dave_x:example.org:8448": "matrix/dave_x:example.org:8448",
		"@Bob:Matrix.org":          "matrix/bob:matrix.org",
		"@a.b-c:sub.example.org":   "matrix/a.b-c:sub.example.org",
	}
	for in, want := range cases {
		got, err := Addr(in)
		if err != nil || got != want {
			t.Errorf("Addr(%q) = %q, %v; want %q", in, got, err, want)
		}
		if !IsAddr(got) {
			t.Errorf("IsAddr(%q) = false", got)
		}
	}
	if _, err := Addr("charlie:remote.example"); err == nil {
		t.Error("Addr without @ should fail")
	}
	if IsAddr("alice") || IsAddr("*matrix/alice") {
		t.Error("household and bridge users aren't Matrix bridged users")
	}
}

func TestSplitRejectsBadIDs(t *testing.T) {
	for _, bad := range []string{"", "charlie", "@charlie", "@:x", "!room:x"} {
		if _, _, err := Split(bad); err == nil {
			t.Errorf("Split(%q) should fail", bad)
		}
	}
}

func TestParseTarget(t *testing.T) {
	ok := []struct{ in, kind, ident string }{
		{"bob:matrix.org", TargetUser, "@bob:matrix.org"},
		{"@bob:matrix.org", TargetUser, "@bob:matrix.org"},
		{" Bob:home.example:8448 ", TargetUser, "@Bob:home.example:8448"},
		{"#club:matrix.org", TargetAlias, "#club:matrix.org"},
		{"!abc:matrix.org", TargetRoom, "!abc:matrix.org"},
	}
	for _, c := range ok {
		kind, ident, err := ParseTarget(c.in)
		if err != nil || kind != c.kind || ident != c.ident {
			t.Errorf("ParseTarget(%q) = %q %q %v; want %q %q", c.in, kind, ident, err, c.kind, c.ident)
		}
	}
	for _, bad := range []string{"", "bob", "@bob", "bob:", ":matrix.org", "bob smith:matrix.org", "#:x", "@@bob:x"} {
		if _, _, err := ParseTarget(bad); err == nil {
			t.Errorf("ParseTarget(%q) should fail", bad)
		}
	}
}
