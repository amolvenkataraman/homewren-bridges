// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"strings"
	"testing"

	"github.com/emiago/sipgo/sip"
)

func TestWhy(t *testing.T) {
	for _, x := range []struct {
		code                 int
		reason, cause, state string
		says                 string
	}{
		{486, "Busy Here", "", "busy", ""},
		{486, "Busy Here", `Q.850;cause=17;text="User busy"`, "busy", ""},
		{503, "Service Unavailable", "Q.850;cause=17", "busy", ""},
		{403, "Forbidden", "Q.850;cause=21", "refused", "declined"}, // Asterisk's way to say it
		{403, "Forbidden", "", "failed", "refused the call"},
		{480, "Temporarily Unavailable", "Q.850;cause=19", "no_answer", ""},
		{404, "Not Found", "Q.850;cause=1", "failed", "isn't in service"},
		{603, "Decline", "", "refused", "declined"},
		{603, "Network Blocked", `SIP;cause=603;text="v=analytics1;url=https://example.com";location=RLN`, "failed", "spam"},
		{500, "Server Internal Error", "Q.850;cause=38", "failed", "has a problem right now"},
		// Telnyx's words, from its list of response codes.
		{403, "Connection has no Outbound Profile assigned D38", "", "failed", "outbound voice profile"},
		{403, "Dialed number +33 (pertinent countries: FR) is not included in whitelisted countries: US,CA D13", "", "failed", "country"},
		{403, "Can not make calls to non-verified numbers at this account level D60", "Q.850;cause=21", "failed", "verified"},
		{403, "Daily OB profile limit exceeded D7", "", "failed", "spending limit"},
		{404, "Not found D19", "", "failed", "out of money"},
		{403, "Invalid Caller Origination Number D35", "", "failed", "this line's number"},
		{404, "Invalid destination number D11", "", "failed", "isn't in service"},
		{486, "User Busy D4", "", "busy", ""},
	} {
		state, why := Event{Code: x.code, Reason: x.reason, cause: x.cause}.Why()
		if state != x.state || !strings.Contains(why, x.says) {
			t.Errorf("%d %s (%s) = %s, %q", x.code, x.reason, x.cause, state, why)
		}
	}
}

// A caller who hides their number isn't named, whatever the network sends along.
func TestHiddenCaller(t *testing.T) {
	for _, x := range []struct {
		from string
		hdr  [][2]string
		want string
	}{
		{"+14165550131", nil, "+14165550131"},
		{"anonymous", nil, ""},
		{"anonymous", [][2]string{{"P-Asserted-Identity", "<sip:+14165550131@sip.telnyx.test>"}, {"Privacy", "id"}}, ""},
		{"anonymous", [][2]string{{"P-Asserted-Identity", `"Jo" <sip:+14165550131@sip.telnyx.test>`}, {"Privacy", "user;id;critical"}}, ""},
		{"anonymous", [][2]string{{"Remote-Party-ID", "<sip:+14165550131@sip.telnyx.test>;party=calling;privacy=full"}}, ""},
		{"+14165550100", [][2]string{{"P-Asserted-Identity", "<sip:+14165550131@sip.telnyx.test>"}, {"Privacy", "none"}}, "+14165550131"},
	} {
		r := sip.NewRequest(sip.INVITE, sip.Uri{User: "home", Host: "x.test"})
		r.AppendHeader(&sip.FromHeader{Address: sip.Uri{User: x.from, Host: "x.test"}, Params: sip.NewParams()})
		for _, h := range x.hdr {
			r.AppendHeader(sip.NewHeader(h[0], h[1]))
		}
		if got := caller(r); got != x.want {
			t.Errorf("%s %v: %q, not %q", x.from, x.hdr, got, x.want)
		}
	}
}
