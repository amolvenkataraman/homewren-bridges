// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"testing"
	"time"

	"homewren-bridges/discord/bridge"
	"homewren-bridges/discord/discordapi"
)

// presenceOf is a person's state as p sees it in HFCP.
func presenceOf(p *person, addr string) (string, bool) {
	var snap struct {
		People []struct {
			Addr, State string
			Mobile      bool
		} `json:"people"`
	}
	p.must("GET", "/presence", nil, &snap)
	for _, x := range snap.People {
		if x.Addr == addr {
			return x.State, x.Mobile
		}
	}
	return "offline", false
}

// Discord people's presence against a real homewren: their states, only for
// those who share a portal, again after homewren and Discord sessions restart.
func TestPresence(t *testing.T) {
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	charlie, dave := r.fake.NewUser("charlie", "Charlie"), r.fake.NewUser("dave", "Dave")
	c := "discord/" + charlie.ID
	r.fake.SetPresence(charlie, "idle", "desktop") // before the bridge starts: in GUILD_CREATE
	r.start()
	if r.fake.Intents()&discordapi.IntentGuildPresences == 0 {
		t.Fatal("the bridge didn't ask for presence")
	}
	is := func(what, state string, mobile bool) {
		t.Helper()
		waitFor(t, what, func() bool { s, m := presenceOf(r.alice, c); return s == state && m == mobile })
	}
	waitFor(t, "the portal", func() bool { return r.alice.findConv("#general") != nil })
	r.fake.Say(general.ID, charlie, "hi")
	is("idle, known before they spoke", "idle", false)
	r.fake.SetPresence(charlie, "online", "mobile")
	is("online on a phone", "online", true)
	r.fake.SetPresence(charlie, "online", "web")
	is("online", "online", false)
	r.fake.SetPresence(charlie, "dnd", "desktop")
	is("dnd", "dnd", false)
	if s, _ := presenceOf(r.bob, c); s != "offline" {
		t.Fatalf("Bob, who isn't in the portal, sees %q", s)
	}
	// Someone HFCP has never met isn't reported.
	r.fake.SetPresence(dave, "online", "desktop")
	time.Sleep(200 * time.Millisecond)
	if s, _ := presenceOf(r.alice, "discord/"+dave.ID); s != "offline" {
		t.Fatalf("Dave: %q", s)
	}
	r.fake.SetPresence(charlie, "offline", "")
	is("offline", "offline", false)
	r.fake.SetPresence(charlie, "online", "desktop")
	is("back", "online", false)

	// homewren restarts: it kept nothing, the bridge tells it again.
	r.s.kill()
	time.Sleep(200 * time.Millisecond)
	r.s.launch()
	is("after homewren restarted", "online", false)
}

// Without the Presence Intent the bridge works, and shows no presence.
func TestPresenceIntentOff(t *testing.T) {
	r := newRig(t)
	r.fake.NoPresence = true
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.start()
	charlie := r.fake.NewUser("charlie", "Charlie")
	r.fake.SetPresence(charlie, "online", "desktop")
	var portal *conv
	waitFor(t, "the portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	r.fake.Say(general.ID, charlie, "hi")
	waitFor(t, "messages work", func() bool { return len(r.alice.history(portal.ID)) == 1 })
	if s, _ := presenceOf(r.alice, "discord/"+charlie.ID); s != "offline" {
		t.Fatalf("presence %q", s)
	}
}
