// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

// Settings under their old names are one error that gives every new name;
// another program's HCP_ variables are left alone.
func TestRenamedSettings(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "phone.json")
	file := func(url string) {
		os.WriteFile(cfg, []byte(`{"`+url+`": "http://127.0.0.1:1/v1", "lines": [{"id": "home", "number": "+14155550100", "provider": "sip", "sip": {"server": "sip.example", "user": "u"}}]}`), 0o600)
	}
	file("hcp_url")
	t.Setenv("HCP_CLIENT_ID", "another program's")
	t.Setenv("HCP_PHONE_HOME_SIP_PASSWORD", "made-up")
	t.Setenv("HCP_BRIDGE_TOKEN", "made-up")
	want := `renamed settings: "hcp_url" in ` + cfg + ` is now "hfcp_url", HCP_BRIDGE_TOKEN is now HOMEWREN_BRIDGE_TOKEN, HCP_PHONE_HOME_SIP_PASSWORD is now HOMEWREN_PHONE_HOME_SIP_PASSWORD`
	if _, err := LoadConfig(cfg); err == nil || err.Error() != want {
		t.Fatalf("%v, want %s", err, want)
	}
	file("hfcp_url")
	t.Setenv("HCP_PHONE_HOME_SIP_PASSWORD", "")
	t.Setenv("HCP_BRIDGE_TOKEN", "")
	t.Setenv("HOMEWREN_PHONE_HOME_SIP_PASSWORD", "made-up")
	t.Setenv("HOMEWREN_BRIDGE_TOKEN", "made-up")
	if _, err := LoadConfig(cfg); err != nil {
		t.Fatal(err)
	}
}
