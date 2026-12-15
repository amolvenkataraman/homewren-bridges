// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"context"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hcp-bridges/discord/bridge"
	"hcp-bridges/discord/hcp"
)

// shortRetries makes the hcp client give up after about 0.4 s, so a test
// outage of a few seconds is well past its retry window.
func shortRetries(t *testing.T) {
	w, c := hcp.RetryWait, hcp.RetryCap
	hcp.RetryWait, hcp.RetryCap = 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { hcp.RetryWait, hcp.RetryCap = w, c })
}

// hcpd goes away for longer than the client's retry window. What happens on
// Discord meanwhile (messages, an edit, a DM from someone new) waits and
// arrives once, in order, when it comes back; nothing is dropped.
func TestHCPDOutage(t *testing.T) {
	shortRetries(t)
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.start()
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	charlie := r.fake.NewUser("charlie", "Charlie")
	before := r.fake.Say(general.ID, charlie, "before the outage")
	texts := func() []string {
		var got []string
		for _, m := range r.alice.history(portal.ID) {
			if m.Origin != nil {
				got = append(got, m.text())
			}
		}
		return got
	}
	waitFor(t, "the first message", func() bool { return len(texts()) == 1 })

	r.s.kill()
	r.fake.Say(general.ID, charlie, "during 1")
	r.fake.Say(general.ID, charlie, "during 2")
	r.fake.Edit(before.ID, "before the outage (edited)")
	dave := r.fake.NewUser("dave", "Dave")
	r.fake.SayDM(dave, "a DM during the outage")
	time.Sleep(3 * time.Second) // ~7 times the client's retry window
	r.s.launch()

	waitFor(t, "everything said during the outage", func() bool {
		return strings.Join(texts(), "|") == "before the outage (edited)|during 1|during 2"
	})
	waitFor(t, "the DM portal", func() bool {
		var cs []conv
		r.alice.must("GET", "/conversations", nil, &cs)
		for _, c := range cs {
			if slices.ContainsFunc(c.Members, func(m struct {
				Addr        string `json:"addr"`
				DisplayName string `json:"display_name"`
				Kind        string `json:"kind"`
			}) bool {
				return m.Addr == "discord/"+dave.ID
			}) {
				h := r.alice.history(c.ID)
				return len(h) == 1 && h[0].text() == "a DM during the outage"
			}
		}
		return false
	})
	// And HCP → Discord works again.
	r.alice.must("POST", "/conversations/"+portal.ID+"/messages", map[string]any{"txn": "after", "type": "msg.text", "body": map[string]string{"text": "back again"}}, nil)
	waitFor(t, "a message after the outage on Discord", func() bool {
		for _, dm := range r.fake.Messages(general.ID) {
			if dm.Content == "back again" {
				return true
			}
		}
		return false
	})
}

// The bridge starts before hcpd: it waits for it rather than exiting, and
// works once it is up. A token hcpd refuses still ends it at once.
func TestStartBeforeHCPD(t *testing.T) {
	shortRetries(t)
	r := newRig(t)
	general := r.fake.AddChannel("general")
	r.cfg.Links = []bridge.Link{{Channel: general.ID}}
	r.s.kill()
	go func() {
		time.Sleep(2 * time.Second)
		r.s.launch()
	}()
	r.start() // fails if Run returns
	var portal *conv
	waitFor(t, "the #general portal", func() bool { portal = r.alice.findConv("#general"); return portal != nil })
	r.stop()

	bad := r.cfg
	bad.HCPToken = "hcp_bridge_not_a_real_token"
	bad.State = filepath.Join(t.TempDir(), "state.json")
	b, err := bridge.New(bad, log.New(testLog{t}, "bridge: ", 0))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.Run(ctx); err == nil || ctx.Err() != nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a refused token: %v", err)
	}
}
