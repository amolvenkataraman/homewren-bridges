// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"

	"hcp-bridges/phone/fakesip"
)

func (r *rig) call(t *testing.T) (*Leg, *fakesip.Call) {
	t.Helper()
	g, err := r.l.Dial(friend)
	if err != nil {
		t.Fatal(err)
	}
	next(t, g, Answered)
	return g, r.p.Last()
}

// A hangup in an outage reaches the provider once it can be reached.
func TestHangupInOutage(t *testing.T) {
	for _, transport := range []string{"tls", "udp"} {
		t.Run(transport, func(t *testing.T) {
			stuck := make(chan Dialog, 1)
			r := start(t, transport, nil, func(c *Config, p *fakesip.Provider) {
				c.Fast = true
				p.SetPhone(friend, fakesip.Phone{Tone: 400})
			})
			r.l.OnStuck = func(d Dialog) { stuck <- d }
			r.registered()
			g, c := r.call(t)
			time.Sleep(500 * time.Millisecond) // until our ACK is there
			r.p.Down(true)
			g.Hangup()
			select {
			case d := <-stuck:
				if d.Number != friend {
					t.Errorf("%+v", d)
				}
			case <-time.After(40 * time.Second):
				t.Fatal("nobody was told")
			}
			if !c.Up() || r.l.Ending() != 1 {
				t.Fatal("too early")
			}
			r.p.Down(false)
			wait(t, "the end", 30*time.Second, func() bool { return !c.Up() && r.l.Ending() == 0 && len(r.l.cfg.Journal.All()) == 0 })
		})
	}
}

// Our end dies without a word: a provider with session timers ends the
// call, and until then we keep it alive.
func TestSessionTimer(t *testing.T) {
	for name, noUpdate := range map[string]bool{"UPDATE": false, "INVITE": true} {
		t.Run(name, func(t *testing.T) {
			r := start(t, "tls", nil, func(c *Config, p *fakesip.Provider) {
				p.Session, p.MinSE, p.NoUpdate = 4, 4, noUpdate
				c.Session, c.Fast = 2, true // it wants more: 422
				p.SetPhone(friend, fakesip.Phone{Tone: 400})
			}).registered()
			g, c := r.call(t)
			v := talk(g, 700)
			time.Sleep(6 * time.Second)
			if !c.Up() {
				t.Fatal("the call wasn't kept alive")
			}
			both(t, v, c, 700, 400, .9)
			r.p.Down(true)
			wait(t, "the provider's own end of it", 6*time.Second, func() bool { return !c.Up() })
			next(t, g, Ended)
		})
	}
}

// A provider that said it would refresh and doesn't is gone.
func TestTheyStopRefreshing(t *testing.T) {
	r := start(t, "tls", nil, func(c *Config, p *fakesip.Provider) { p.Session, c.Fast = 3, true }).registered()
	c, err := r.p.Call(friend, ours, fakesip.Phone{})
	if err != nil {
		t.Fatal(err)
	}
	g := <-r.in
	g.Answer()
	next(t, g, Answered)
	next(t, g, Ended)
	if c.Timer != "3;refresher=uac" {
		t.Errorf("agreed to %q", c.Timer)
	}
	wait(t, "a hangup", 5*time.Second, func() bool { return !c.Up() })
}

func TestHoldDirections(t *testing.T) {
	r := start(t, "tls", nil, func(_ *Config, p *fakesip.Provider) { p.SetPhone(friend, fakesip.Phone{Tone: 400}) }).registered()
	_, c := r.call(t)
	for theirs, want := range map[string]string{"sendonly": "recvonly", "recvonly": "sendonly", "inactive": "inactive", "sendrecv": "sendrecv"} {
		if got, err := c.Hold(theirs); err != nil || got != want {
			t.Errorf("%s: %q, %v", theirs, got, err)
		}
	}
}

// A recorded packet sent again isn't played again.
func TestReplay(t *testing.T) {
	m := &media{allowed: nil, onRTP: func(*rtp.Packet) {}}
	key := newKey()
	from := netip.MustParseAddrPort("127.0.0.2:4000")
	if err := m.start(&sdp{addr: from, secure: true, key: key}, newKey()); err != nil {
		t.Fatal(err)
	}
	enc, _ := srtp.CreateContext(key[:16], key[16:], srtp.ProtectionProfileAes128CmHmacSha1_80)
	b, _ := (&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: 9}, Payload: make([]byte, 160)}).Marshal()
	b, _ = enc.EncryptRTP(nil, b, nil)
	if m.accept(b, from) == nil {
		t.Fatal("refused")
	}
	if m.accept(b, from) != nil {
		t.Error("the same packet twice")
	}
}

// A crash says nothing to anyone. The next start ends the call it left.
func TestCrashLeavesNoCall(t *testing.T) {
	r := start(t, "tls", nil, func(_ *Config, p *fakesip.Provider) { p.SetPhone(friend, fakesip.Phone{Tone: 400}) }).registered()
	_, c := r.call(t)
	time.Sleep(300 * time.Millisecond)
	left := &memory{} // what is on disk at this moment
	for _, d := range r.l.cfg.Journal.All() {
		left.Save(d)
	}
	cfg := r.l.cfg
	cfg.Journal = left
	l, err := New(cfg, r.l.log)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	defer func() { stop(); <-done }()
	wait(t, "the end of the call", 10*time.Second, func() bool { return !c.Up() && len(left.All()) == 0 })
}
