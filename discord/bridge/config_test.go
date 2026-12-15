// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

// A config from the address-range model (made-up values) still loads:
// "admins" and links' "owner" are ignored. Unknown fields still fail.
func TestLoadOldConfig(t *testing.T) {
	t.Setenv("HCP_BRIDGE_TOKEN", "hcp_bridge_made_up")
	t.Setenv("DISCORD_BOT_TOKEN", "made-up-bot-token")
	dir := t.TempDir()
	old := filepath.Join(dir, "old.json")
	os.WriteFile(old, []byte(`{"hcp_url": "http://127.0.0.1:1/v1", "state": "s.json", "admins": ["dave"],
		"links": [{"channel": "111111111111111111", "owner": "dave"}]}`), 0o600)
	c, err := LoadConfig(old)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Admins) != 0 || len(c.Links) != 1 || c.Links[0].Channel != "111111111111111111" || c.Links[0].Owner != "" {
		t.Fatalf("config %+v", c)
	}
	empty := filepath.Join(dir, "empty-links.json")
	os.WriteFile(empty, []byte(`{"hcp_url": "http://127.0.0.1:1/v1", "admins": ["dave"], "links": []}`), 0o600)
	if _, err := LoadConfig(empty); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte(`{"hcp_url": "http://127.0.0.1:1/v1", "prefix": "dc."}`), 0o600)
	if _, err := LoadConfig(bad); err == nil {
		t.Fatal("an unknown field loaded")
	}
}
