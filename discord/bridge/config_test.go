// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"homewren-bridges/discord/fakediscord"
	"homewren-bridges/discord/state"
)

// A config from the address-range model (made-up values) still loads:
// "admins" and links' "owner" are ignored. Unknown fields still fail.
func TestLoadOldConfig(t *testing.T) {
	t.Setenv("HOMEWREN_BRIDGE_TOKEN", "hfcp_bridge_made_up")
	t.Setenv("DISCORD_BOT_TOKEN", "made-up-bot-token")
	dir := t.TempDir()
	old := filepath.Join(dir, "old.json")
	os.WriteFile(old, []byte(`{"hfcp_url": "http://127.0.0.1:1/v1", "state": "s.json", "admins": ["dave"],
		"links": [{"channel": "111111111111111111", "owner": "dave"}]}`), 0o600)
	c, err := LoadConfig(old)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Admins) != 0 || len(c.Links) != 1 || c.Links[0].Channel != "111111111111111111" || c.Links[0].Owner != "" {
		t.Fatalf("config %+v", c)
	}
	empty := filepath.Join(dir, "empty-links.json")
	os.WriteFile(empty, []byte(`{"hfcp_url": "http://127.0.0.1:1/v1", "admins": ["dave"], "links": []}`), 0o600)
	if _, err := LoadConfig(empty); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte(`{"hfcp_url": "http://127.0.0.1:1/v1", "prefix": "dc."}`), 0o600)
	if _, err := LoadConfig(bad); err == nil {
		t.Fatal("an unknown field loaded")
	}
}

// A second bridge on the same state fails at once, saying why; once the
// first is closed, it can start.
func TestSingleInstance(t *testing.T) {
	cfg := Config{HFCPURL: "http://127.0.0.1:1/v1", HFCPToken: "t", DiscordToken: "d", State: filepath.Join(t.TempDir(), "state.json")}
	first, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, nil); !errors.Is(err, state.ErrLocked) || !strings.Contains(err.Error(), "in use by another homewren-discord") {
		t.Fatalf("second instance: %v", err)
	}
	first.Close()
	again, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("after the first closed: %v", err)
	}
	again.Close()
}

// Tokens come from the environment or from files it names (made-up
// values). A named file that is missing or empty, or both forms at once,
// fails loudly; nothing falls back.
func TestTokenFiles(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.json")
	os.WriteFile(cfg, []byte(`{"hfcp_url": "http://127.0.0.1:1/v1"}`), 0o600)
	hfcpFile, dcFile := filepath.Join(dir, "hfcp-token"), filepath.Join(dir, "discord-token")
	os.WriteFile(hfcpFile, []byte("hfcp_bridge_from_file\n"), 0o600)
	os.WriteFile(dcFile, []byte("discord-from-file\n"), 0o600)

	t.Setenv("HOMEWREN_BRIDGE_TOKEN", "")
	t.Setenv("DISCORD_BOT_TOKEN", "")
	t.Setenv("HOMEWREN_BRIDGE_TOKEN_FILE", hfcpFile)
	t.Setenv("DISCORD_BOT_TOKEN_FILE", dcFile)
	c, err := LoadConfig(cfg)
	if err != nil || c.HFCPToken != "hfcp_bridge_from_file" || c.DiscordToken != "discord-from-file" {
		t.Fatalf("from files: %q %q %v", c.HFCPToken, c.DiscordToken, err)
	}

	t.Setenv("DISCORD_BOT_TOKEN_FILE", filepath.Join(dir, "missing"))
	t.Setenv("DISCORD_BOT_TOKEN", "from-env") // must not be used instead
	if _, err := LoadConfig(cfg); err == nil || !strings.Contains(err.Error(), "DISCORD_BOT_TOKEN") {
		t.Fatalf("both set, file missing: %v", err)
	}
	t.Setenv("DISCORD_BOT_TOKEN", "")
	if _, err := LoadConfig(cfg); err == nil || !strings.Contains(err.Error(), "DISCORD_BOT_TOKEN_FILE") {
		t.Fatalf("missing file: %v", err)
	}
	empty := filepath.Join(dir, "empty")
	os.WriteFile(empty, []byte("\n"), 0o600)
	t.Setenv("DISCORD_BOT_TOKEN_FILE", empty)
	if _, err := LoadConfig(cfg); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty file: %v", err)
	}
	unreadable := filepath.Join(dir, "unreadable")
	os.WriteFile(unreadable, []byte("x"), 0o000)
	if f, err := os.Open(unreadable); err == nil {
		f.Close() // running as root: can't test this one
	} else {
		t.Setenv("DISCORD_BOT_TOKEN_FILE", unreadable)
		if _, err := LoadConfig(cfg); err == nil {
			t.Fatal("an unreadable file loaded")
		}
	}
	t.Setenv("DISCORD_BOT_TOKEN_FILE", dcFile)
	t.Setenv("DISCORD_BOT_TOKEN", "from-env")
	if _, err := LoadConfig(cfg); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("both set: %v", err)
	}

	// The environment alone still works, as before.
	t.Setenv("HOMEWREN_BRIDGE_TOKEN_FILE", "")
	t.Setenv("DISCORD_BOT_TOKEN_FILE", "")
	t.Setenv("HOMEWREN_BRIDGE_TOKEN", "hfcp_bridge_env")
	if c, err := LoadConfig(cfg); err != nil || c.HFCPToken != "hfcp_bridge_env" || c.DiscordToken != "from-env" {
		t.Fatalf("from the environment: %+v %v", c, err)
	}
}

// Settings under their old names are one error that gives every new name.
func TestRenamedSettings(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(cfg, []byte(`{"hcp_url": "http://127.0.0.1:1/v1"}`), 0o600)
	t.Setenv("HCP_BRIDGE_TOKEN", "made-up")
	t.Setenv("DISCORD_BOT_TOKEN", "made-up-bot-token")
	want := `renamed settings: "hcp_url" in ` + cfg + ` is now "hfcp_url", HCP_BRIDGE_TOKEN is now HOMEWREN_BRIDGE_TOKEN`
	if _, err := LoadConfig(cfg); err == nil || err.Error() != want {
		t.Fatalf("%v, want %s", err, want)
	}
	os.WriteFile(cfg, []byte(`{"hfcp_url": "http://127.0.0.1:1/v1"}`), 0o600)
	t.Setenv("HCP_BRIDGE_TOKEN", "")
	t.Setenv("HCP_BRIDGE_TOKEN_FILE", cfg)
	if _, err := LoadConfig(cfg); err == nil || err.Error() != "renamed settings: HCP_BRIDGE_TOKEN_FILE is now HOMEWREN_BRIDGE_TOKEN_FILE" {
		t.Fatalf("a token file: %v", err)
	}
}

// Linking a channel again takes the webhook it has from before the default
// name changed, and doesn't leave a second one.
func TestWebhookFromBeforeTheRename(t *testing.T) {
	fake := fakediscord.New()
	t.Cleanup(fake.Close)
	general, random := fake.AddChannel("general"), fake.AddChannel("random")
	b, err := New(Config{HFCPURL: "http://127.0.0.1:1/v1", HFCPToken: "t", DiscordToken: fake.Token, DiscordAPI: fake.API(),
		State: filepath.Join(t.TempDir(), "state.json")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := t.Context()
	old, err := b.dc.CreateWebhook(ctx, general.ID, "HCP bridge")
	if err != nil {
		t.Fatal(err)
	}
	b.botID = old.User.ID
	if wh, err := b.webhook(ctx, general.ID); err != nil || wh.ID != old.ID {
		t.Errorf("webhook %+v %v, want %s", wh, err, old.ID)
	}
	if wh, err := b.webhook(ctx, random.ID); err != nil || wh.Name != "HFCP bridge" {
		t.Errorf("a new channel's webhook %+v %v", wh, err)
	}
}
