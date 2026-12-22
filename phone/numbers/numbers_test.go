// SPDX-License-Identifier: AGPL-3.0-or-later

package numbers

import "testing"

func TestParse(t *testing.T) {
	for in, want := range map[string]string{
		"415-555-0123": "+14155550123", "(415) 555 0123": "+14155550123", "1 415 555 0123": "+14155550123",
		"+1 415.555.0123": "+14155550123", "tel:+14155550123": "+14155550123", "011 44 20 7946 0123": "+442079460123",
		"+442079460123": "+442079460123",
	} {
		if got, err := Parse(in); err != nil || got != want {
			t.Errorf("Parse(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "bob", "555-0123", "115 555 0123", "+1415555012", "+0123456789", "12345", "415 555 0123 x9"} {
		if got, err := Parse(in); err != ErrNumber {
			t.Errorf("Parse(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"911", "9-1-1", "+911", "1911", "9911", "112", "999", "933", "988"} {
		if _, err := Parse(in); err != ErrEmergency {
			t.Errorf("%q isn't refused as an emergency number: %v", in, err)
		}
	}
	if n, err := ParseSender("12345"); n != "12345" || err != nil {
		t.Error("short code")
	}
	if got := Format("+14155550123"); got != "+1 415 555 0123" {
		t.Error(got)
	}
}

func TestClassify(t *testing.T) {
	for n, want := range map[string]Kind{"+14155550123": Ordinary, "+16045550123": Ordinary, "+18005550123": Ordinary,
		"+19005550123": Premium, "+14159760123": Premium, "+18765550123": International, "+442079460123": International} {
		if got := Classify(n); got != want {
			t.Errorf("%s: %v", n, got)
		}
	}
}
