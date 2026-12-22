// SPDX-License-Identifier: AGPL-3.0-or-later

// Package numbers reads and writes phone numbers the way people in Canada
// and the US do, and says which ones a home bridge must not or should not
// dial. Everything inside the bridge is E.164: +14155550123.
package numbers

import (
	"errors"
	"regexp"
	"strings"
)

// ErrNumber is what someone typed that isn't a phone number.
var ErrNumber = errors.New("That isn't a phone number. Use ten digits for Canada and the US, or + and the country code.")

// ErrEmergency is the answer to a call or text to an emergency number.
var ErrEmergency = errors.New("Emergency numbers can't be reached from here. Use a phone: call 911 from any mobile or landline. This app can't tell them where you are, and it stops working when your internet or power is out.")

var (
	e164RE  = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	shortRE = regexp.MustCompile(`^[1-9][0-9]{4,5}$`)
	nanpRE  = regexp.MustCompile(`^[2-9][0-9]{2}[2-9][0-9]{6}$`)
)

// emergency numbers around the world, and the crisis and police lines that
// route by location, which no internet line does reliably.
var emergency = map[string]bool{"911": true, "112": true, "999": true, "000": true, "933": true, "988": true, "110": true, "118": true, "119": true, "08": true}

// Digits strips the punctuation people type, keeping a leading +.
func Digits(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "tel:")
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' && i == 0:
			b.WriteRune(r)
		case strings.ContainsRune(" -().\u00a0\u2011\u2013", r):
		default:
			return ""
		}
	}
	return b.String()
}

// IsEmergency reports whether what someone typed is an emergency number,
// with or without punctuation, a country code or a leading 1 or 9.
func IsEmergency(s string) bool {
	d := strings.TrimPrefix(Digits(s), "+")
	return emergency[d] || len(d) == 4 && (d[0] == '1' || d[0] == '9') && (d[1:] == "911" || d[1:] == "933" || d[1:] == "988")
}

// Parse reads a number as typed into E.164. Without a country code it is a
// Canadian or US number.
func Parse(s string) (string, error) {
	if IsEmergency(s) {
		return "", ErrEmergency
	}
	d := Digits(s)
	switch {
	case strings.HasPrefix(d, "+1"):
		if !nanpRE.MatchString(d[2:]) {
			return "", ErrNumber
		}
		return d, nil
	case strings.HasPrefix(d, "+"):
		if !e164RE.MatchString(d) {
			return "", ErrNumber
		}
		return d, nil
	case strings.HasPrefix(d, "011") && e164RE.MatchString("+"+d[3:]):
		return Parse("+" + d[3:])
	case len(d) == 11 && d[0] == '1' && nanpRE.MatchString(d[1:]):
		return "+" + d, nil
	case len(d) == 10 && nanpRE.MatchString(d):
		return "+1" + d, nil
	}
	return "", ErrNumber
}

// ParseSender is Parse for the other end of a text a provider hands us,
// which may be a short code such as 12345.
func ParseSender(s string) (string, error) {
	if d := Digits(s); shortRE.MatchString(d) {
		return d, nil
	}
	return Parse(s)
}

// Short reports a short code: texts only, no calls.
func Short(n string) bool { return shortRE.MatchString(n) }

// Format writes a number for people: "+1 415 555 0123".
func Format(n string) string {
	if strings.HasPrefix(n, "+1") && len(n) == 12 {
		return "+1 " + n[2:5] + " " + n[5:8] + " " + n[8:]
	}
	return n
}

// National is the ten digits of a Canadian or US number, "" for others.
func National(n string) string {
	if strings.HasPrefix(n, "+1") && len(n) == 12 {
		return n[2:]
	}
	return ""
}

// Kind sorts numbers by what they can cost.
type Kind int

const (
	Ordinary      Kind = iota // Canada, the US and toll-free
	Premium                   // 900 and 976 numbers
	International             // everywhere else, the Caribbean +1 countries included
)

// caribbean area codes look like ordinary US numbers and cost like
// international ones: the classic call-back scam. The US territories
// (787, 939, 340, 671, 670, 684) are here too: providers price them apart.
var caribbean = map[string]bool{"242": true, "246": true, "264": true, "268": true, "284": true, "340": true, "345": true,
	"441": true, "473": true, "649": true, "658": true, "664": true, "670": true, "671": true, "684": true, "721": true, "758": true,
	"767": true, "784": true, "787": true, "809": true, "829": true, "849": true, "868": true, "869": true, "876": true, "939": true}

// Classify says what kind of number an E.164 number is.
func Classify(n string) Kind {
	d := National(n)
	switch {
	case d == "":
		return International
	case d[:3] == "900" || d[3:6] == "976":
		return Premium
	case caribbean[d[:3]]:
		return International
	}
	return Ordinary
}
