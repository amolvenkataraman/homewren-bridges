// SPDX-License-Identifier: AGPL-3.0-or-later

package texts

import (
	"net/http"
	"net/url"
	"testing"
)

// The example in Twilio's docs.
func TestTwilioSignature(t *testing.T) {
	tw := NewTwilio("", "AC1", "u", "p", "12345", "", "", "+14155550100", nil)
	got := tw.signature("https://example.com/myapp.php?foo=1&bar=2", url.Values{"CallSid": {"CA1234567890ABCDE"}, "Caller": {"+14158675310"},
		"Digits": {"1234"}, "From": {"+14158675310"}, "To": {"+18005551212"}})
	if got != "L/OH5YylLD5NRKLltdqwSvS0BnU=" {
		t.Errorf("signature %s", got)
	}
}

// Keys go only to the provider's own hosts, and never over plain HTTP.
func TestKeysStayHome(t *testing.T) {
	tn, _ := NewTelnyx("", "secret", "", "+14155550100", nil)
	seen := map[string]string{}
	tn.a.http = &http.Client{Transport: rt(func(r *http.Request) (*http.Response, error) {
		seen[r.URL.Host] = r.Header.Get("Authorization")
		return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
	})}
	for _, u := range []string{"https://media.telnyx.com/a", "https://storage.example/a", "https://eviltelnyx.com/a", "http://plain.telnyx.com/b"} {
		tn.Fetch(t.Context(), Media{URL: u}, 100)
	}
	if seen["media.telnyx.com"] == "" || seen["storage.example"] != "" || seen["eviltelnyx.com"] != "" || len(seen) != 3 {
		t.Errorf("%v", seen)
	}
}

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
