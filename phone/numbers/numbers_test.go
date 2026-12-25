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
	for _, in := range []string{"", "bob", "555-0123", "115 555 0123", "+1415555012", "+0123456789", "12345", "415 555 0123 x9", "411 555 0123", "+19115550123"} {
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
		"+19005550123": Premium, "+14159760123": Premium, "+18765550123": International,
		"+15005550123": Premium, "+15335550123": Premium, "+16005550123": Premium, "+17005550123": Premium, "+15105550123": Ordinary,
		"+870773100000": Premium, "+88165550123": Premium, "+88213000000": Premium, "+883510000000": Premium, "+449098790000": Premium,
		"+61190055501": Premium, "+390655501234": International, "+442079460123": International} {
		if got := Classify(n); got != want {
			t.Errorf("%s: %v", n, got)
		}
	}
}

func TestSender(t *testing.T) {
	for in, want := range map[string][2]string{
		"+14155550123": {"+14155550123", ""}, "12345": {"12345", ""}, "7726": {"7726", "7726"}, "911": {"911", "911"},
		"MYBANK": {"from-mybank", "MYBANK"}, "bob@example.com": {"from-bob-example.com", "bob@example.com"}, "": {"from-unknown", "Unknown sender"},
		"My Bank\n": {"from-my-bank", "My Bank"},
	} {
		id, name := Sender(in)
		if id != want[0] || name != want[1] || Answerable(id) != (name == "") {
			t.Errorf("Sender(%q) = %q, %q", in, id, name)
		}
	}
}

// A number pasted from a link, a contact list or a web page.
func TestPasted(t *testing.T) {
	for _, s := range []string{"tel:+1-416-555-0101", "TEL:4165550101", "\u202a+1 416 555 0101\u202c", "416\u2011555\u20110101", "\u00a0416\u00a0555\u00a00101", "416/555-0101", "\u2068(416) 555-0101\u2069"} {
		if n, err := Parse(s); n != "+14165550101" {
			t.Errorf("Parse(%q) = %q, %v", s, n, err)
		}
	}
	for _, s := range []string{"tel:911", "\u202a911\u202c", "9\u20111\u20111"} {
		if !IsEmergency(s) {
			t.Errorf("%q is an emergency number", s)
		}
	}
}
