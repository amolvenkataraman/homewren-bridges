// SPDX-License-Identifier: AGPL-3.0-or-later

// Package numbers reads and writes phone numbers the way people in Canada
// and the US do, and says which ones a home bridge must not or should not
// dial. Everything inside the bridge is E.164: +14155550123.
package numbers

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
)

// ErrNumber is what someone typed that isn't a phone number.
var ErrNumber = errors.New("That isn't a phone number. Use ten digits for Canada and the US, or + and the country code.")

// ErrEmergency is the answer to a call or text to an emergency number.
var ErrEmergency = errors.New("Emergency numbers can't be reached from here. Use a phone: call 911 from any mobile or landline. This app can't tell them where you are, and it stops working when your internet or power is out.")

var (
	e164RE  = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	shortRE = regexp.MustCompile(`^[1-9][0-9]{4,5}$`)
	nanpRE  = regexp.MustCompile(`^[2-9][0-9]{2}[2-9][0-9]{6}$`)
	n11RE   = regexp.MustCompile(`^[2-9]11`) // service codes, never area codes
)

// emergency numbers around the world, and the crisis and police lines that
// route by location, which no internet line does reliably.
var emergency = map[string]bool{"911": true, "112": true, "999": true, "000": true, "933": true, "988": true, "110": true, "118": true, "119": true, "08": true}

// Digits strips the punctuation people type, keeping a leading +, and what
// comes along when a number is copied: tel:, longer hyphens, and the unseen
// marks around a number from a contact list.
func Digits(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s))
	if len(s) > 4 && strings.EqualFold(s[:4], "tel:") {
		s = s[4:]
	}
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' && i == 0:
			b.WriteRune(r)
		case strings.ContainsRune(" -()./\u00a0\u2010\u2011\u2012\u2013\u2014", r):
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

func nanp(d string) bool { return nanpRE.MatchString(d) && !n11RE.MatchString(d) }

// Parse reads a number as typed into E.164. Without a country code it is a
// Canadian or US number.
func Parse(s string) (string, error) {
	if IsEmergency(s) {
		return "", ErrEmergency
	}
	d := Digits(s)
	switch {
	case strings.HasPrefix(d, "+1"):
		if !nanp(d[2:]) {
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
	case len(d) == 11 && d[0] == '1' && nanp(d[1:]):
		return "+" + d, nil
	case len(d) == 10 && nanp(d):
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

var codeRE = regexp.MustCompile(`^[0-9]{3,8}$`)

// Sender names the other end of a text we received, whatever it is: a
// number, a short code, or an odd sender such as 7726, MYBANK or an e-mail
// gateway's address, which is where banks' codes come from. An odd sender
// is an id that Answerable says no to, and name is what to show for it.
func Sender(s string) (id, name string) {
	if n, err := ParseSender(s); err == nil {
		return n, ""
	}
	if d := Digits(s); codeRE.MatchString(d) {
		return d, d
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(name); len(r) > 80 {
		name = string(r[:80])
	}
	if name == "" {
		return "from-unknown", "Unknown sender"
	}
	id = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || strings.ContainsRune("@/*", r) {
			return '-'
		}
		return r
	}, strings.ToLower(name))
	return "from-" + id, name
}

// Answerable reports whether an id from Sender can be texted.
func Answerable(id string) bool { return e164RE.MatchString(id) || shortRE.MatchString(id) }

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
	Premium                   // 900 and 976, carrier-billed codes, satellites, and paid ranges we know of
	International             // everywhere else, the Caribbean +1 countries included
)

// special area codes belong to no place: personal and machine numbers
// (5XX), Canada's 600s and 622 on, carriers' own 700, the US government's 710.
// What a call to one costs is up to whoever owns it.
var special = map[string]bool{"500": true, "521": true, "522": true, "523": true, "524": true, "525": true, "526": true, "527": true,
	"528": true, "529": true, "533": true, "544": true, "566": true, "577": true, "588": true, "600": true, "622": true, "633": true,
	"644": true, "655": true, "677": true, "688": true, "700": true, "710": true, "900": true}

// paid are ranges that cost far more than their country: satellites and
// numbers of no country first, then countries' paid services. There is no
// full list anywhere; the provider's own limits are the last guard.
var paid = []string{
	"+870", "+878", "+881", "+882", "+883", "+888", "+979", "+808",
	"+3089", "+3190", "+3278", "+3290", "+3389", "+34803", "+34806", "+34807", "+34905", "+35315", "+39892", "+39899",
	"+41900", "+41901", "+41906", "+43900", "+43901", "+43930", "+43931", "+4470", "+4484", "+4487", "+449", "+4690", "+4694", "+4699", "+47820", "+47829",
	"+48300", "+48700", "+48701", "+48703", "+48708", "+48709", "+49137", "+49180", "+49900", "+61190", "+64900", "+81990", "+86168",
}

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
		for _, p := range paid {
			if strings.HasPrefix(n, p) {
				return Premium
			}
		}
		return International
	case special[d[:3]] || d[3:6] == "976":
		return Premium
	case caribbean[d[:3]]:
		return International
	}
	return Ordinary
}
