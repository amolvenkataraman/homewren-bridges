// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"homewren-bridges/discord/bridge"
)

// texts lists what arrived from Discord in a conversation, in order.
func (r *rig) texts(convID string) []string {
	var got []string
	for _, m := range r.alice.history(convID) {
		if m.Origin != nil && !m.Deleted {
			got = append(got, m.text())
		}
	}
	return got
}

// notices lists what the bridge itself said in a conversation.
func (r *rig) notices(convID string) []string {
	var got []string
	for _, m := range r.alice.history(convID) {
		if m.From.Addr == r.bridge.User {
			got = append(got, m.text())
		}
	}
	return got
}

func (r *rig) bridgeChat() string {
	var cs []conv
	r.alice.must("GET", "/conversations", nil, &cs)
	for _, c := range cs {
		if c.Type == "direct" {
			for _, m := range c.Members {
				if m.Addr == r.bridge.User {
					return c.ID
				}
			}
		}
	}
	return ""
}

func when(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// Catch-up at the bridge's start is bounded by catchup_max_age and
// catchup_max_messages, newest kept, in a channel and a DM. What was left
// out is reported once (in the channel; for a DM in the owner's chat with
// the bridge), not again at the next start.
func TestCatchUpLimits(t *testing.T) {
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.cfg.CatchUpMaxAge = bridge.Duration(48 * time.Hour)
	r.cfg.CatchUpMaxMessages = 3
	r.start()
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	charlie := r.fake.NewUser("charlie", "Charlie")
	dave := r.fake.NewUser("dave", "Dave")
	dmPortal, _, errText := r.alice.open("discord/" + dave.ID)
	if dmPortal == nil {
		t.Fatal(errText)
	}
	dmChannel, _ := r.fake.DMChannel(dave.ID)
	now := time.Now()
	base := r.fake.SayAt(general.ID, charlie, "base", now.Add(-100*time.Hour))
	dmBase := r.fake.SayAt(dmChannel.ID, dave, "dm base", now.Add(-100*time.Hour))
	waitFor(t, "the base messages", func() bool {
		return strings.Join(r.texts(portal.ID), "|") == "base" && strings.Join(r.texts(dmPortal.ID), "|") == "dm base"
	})

	r.stop()
	r.fake.SayAt(general.ID, charlie, "too old 1", now.Add(-90*time.Hour))
	r.fake.SayAt(general.ID, charlie, "too old 2", now.Add(-50*time.Hour))
	r1 := r.fake.SayAt(general.ID, charlie, "over the count", now.Add(-10*time.Hour))
	r.fake.SayAt(general.ID, charlie, "r2", now.Add(-9*time.Hour))
	r.fake.SayAt(general.ID, charlie, "r3", now.Add(-8*time.Hour))
	r.fake.SayAt(general.ID, charlie, "r4", now.Add(-7*time.Hour))
	dmOld := r.fake.SayAt(dmChannel.ID, dave, "dm too old", now.Add(-60*time.Hour))
	r.fake.SayAt(dmChannel.ID, dave, "dm recent", now.Add(-time.Hour))
	r.start()

	waitFor(t, "the channel caught up", func() bool { return strings.Join(r.texts(portal.ID), "|") == "base|r2|r3|r4" })
	waitFor(t, "the DM caught up", func() bool { return strings.Join(r.texts(dmPortal.ID), "|") == "dm base|dm recent" })
	want := "Some Discord messages from " + when(base.Timestamp) + " to " + when(r1.Timestamp) + " weren't brought over (catch-up limit)."
	waitFor(t, "the channel notice", func() bool { n := r.notices(portal.ID); return len(n) == 1 && n[0] == want })
	wantDM := "In the Discord DM with Dave: Some Discord messages from " + when(dmBase.Timestamp) + " to " + when(dmOld.Timestamp) + " weren't brought over (catch-up limit)."
	var chat string
	waitFor(t, "the DM notice", func() bool {
		if chat = r.bridgeChat(); chat == "" {
			return false
		}
		n := r.notices(chat)
		return len(n) == 1 && n[0] == wantDM
	})

	// Once: another start doesn't repeat the notices or bring anything twice.
	r.stop()
	r.start()
	r.fake.Say(general.ID, charlie, "after the second start")
	waitFor(t, "a live message", func() bool { return strings.Join(r.texts(portal.ID), "|") == "base|r2|r3|r4|after the second start" })
	if n := r.notices(portal.ID); len(n) != 1 {
		t.Fatalf("channel notices %q", n)
	}
	if n := r.notices(chat); len(n) != 1 {
		t.Fatalf("DM notices %q", n)
	}
}

// A new Gateway session after a lost resume catches up channels and DMs:
// Discord replays nothing for it.
func TestCatchUpNewSession(t *testing.T) {
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.start()
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	charlie := r.fake.NewUser("charlie", "Charlie")
	dave := r.fake.NewUser("dave", "Dave")
	dmPortal, _, errText := r.alice.open("discord/" + dave.ID)
	if dmPortal == nil {
		t.Fatal(errText)
	}
	r.fake.Say(general.ID, charlie, "before")
	r.fake.SayDM(dave, "dm before")
	waitFor(t, "the first messages", func() bool {
		return len(r.texts(portal.ID)) == 1 && len(r.texts(dmPortal.ID)) == 1
	})
	ids, _ := r.fake.Counts()

	// Events are lost and the session can't be resumed.
	r.fake.Lose(true)
	r.fake.RefuseResume(true)
	r.fake.Say(general.ID, charlie, "missed")
	r.fake.SayDM(dave, "dm missed")
	r.fake.Kick()
	waitFor(t, "a new session", func() bool { n, _ := r.fake.Counts(); return n > ids && r.fake.Live() })
	waitFor(t, "the missed messages", func() bool {
		return strings.Join(r.texts(portal.ID), "|") == "before|missed" && strings.Join(r.texts(dmPortal.ID), "|") == "dm before|dm missed"
	})
	r.fake.Lose(false)
	r.fake.RefuseResume(false)
	if n := r.notices(portal.ID); len(n) != 0 {
		t.Fatalf("a notice without limits: %q", n)
	}
}

// homewren goes away while the Discord connection stays up, and the events
// said meanwhile never reach the bridge (its queue overflowed and Discord
// didn't replay). When homewren is back, a catch-up brings them, with no new
// session.
func TestCatchUpWhenHomewrenReturns(t *testing.T) {
	shortRetries(t)
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.start()
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	charlie := r.fake.NewUser("charlie", "Charlie")
	r.fake.Say(general.ID, charlie, "before")
	waitFor(t, "the first message", func() bool { return len(r.texts(portal.ID)) == 1 })
	ids, resumes := r.fake.Counts()

	r.fake.Lose(true)
	r.s.kill()
	r.fake.Say(general.ID, charlie, "lost 1")
	r.fake.Say(general.ID, charlie, "lost 2")
	time.Sleep(2 * time.Second) // past the client's retry window
	r.s.launch()
	waitFor(t, "the lost messages", func() bool { return strings.Join(r.texts(portal.ID), "|") == "before|lost 1|lost 2" })
	if i, res := r.fake.Counts(); i != ids || res != resumes || !r.fake.Live() {
		t.Fatalf("a new session: identifies %d→%d resumes %d→%d", ids, i, resumes, res)
	}
	r.fake.Lose(false)
}

// The settings load from the config file, with their defaults.
func TestCatchUpConfig(t *testing.T) {
	t.Setenv("HOMEWREN_BRIDGE_TOKEN", "hfcp_bridge_made_up")
	t.Setenv("DISCORD_BOT_TOKEN", "made-up")
	dir := t.TempDir()
	write := func(body string) string {
		p := dir + "/c.json"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	c, err := bridge.LoadConfig(write(`{"hfcp_url": "http://127.0.0.1:1/v1"}`))
	if err != nil || time.Duration(c.CatchUpMaxAge) != 72*time.Hour || c.CatchUpMaxMessages != 1000 {
		t.Fatalf("defaults: %v %d %v", time.Duration(c.CatchUpMaxAge), c.CatchUpMaxMessages, err)
	}
	c, err = bridge.LoadConfig(write(`{"hfcp_url": "http://127.0.0.1:1/v1", "catchup_max_age": "6h30m", "catchup_max_messages": 250}`))
	if err != nil || time.Duration(c.CatchUpMaxAge) != 6*time.Hour+30*time.Minute || c.CatchUpMaxMessages != 250 {
		t.Fatalf("set: %v %d %v", time.Duration(c.CatchUpMaxAge), c.CatchUpMaxMessages, err)
	}
	for _, bad := range []string{`"catchup_max_age": 72`, `"catchup_max_age": "three days"`, `"catchup_max_messages": -1`} {
		if _, err := bridge.LoadConfig(write(`{"hfcp_url": "http://127.0.0.1:1/v1", ` + bad + `}`)); err == nil {
			t.Errorf("%s loaded", bad)
		}
	}
}
