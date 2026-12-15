// SPDX-License-Identifier: AGPL-3.0-or-later

package discordapi

import (
	"net/http"
	"testing"
)

// The REST client doesn't use http.DefaultClient: connects, TLS handshakes,
// response headers and whole requests are bounded.
func TestDefaultHTTPClient(t *testing.T) {
	c := (&REST{}).client()
	tr := c.Transport.(*http.Transport)
	if c == http.DefaultClient || c.Timeout == 0 || tr.ResponseHeaderTimeout == 0 || tr.TLSHandshakeTimeout == 0 {
		t.Fatalf("discord client %+v", c)
	}
}
