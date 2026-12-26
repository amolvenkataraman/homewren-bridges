// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"

	"homewren-bridges/phone/fakesip"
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

// A provider that said it would refresh and doesn't: the call goes on for
// as long as there is audio, and ends when that stops too.
func TestTheyStopRefreshing(t *testing.T) {
	r := start(t, "tls", nil, func(c *Config, p *fakesip.Provider) { p.Session, c.Fast = 3, true }).registered()
	c, err := r.p.Call(friend, ours, fakesip.Phone{Tone: 400})
	if err != nil {
		t.Fatal(err)
	}
	g := <-r.in
	g.Answer()
	next(t, g, Answered)
	v := talk(g, 700)
	if time.Sleep(7 * time.Second); !c.Up() {
		t.Fatal("a call people were talking on was cut off")
	}
	both(t, v, c, 700, 400, .9)
	if c.Timer != "3;refresher=uac" {
		t.Errorf("agreed to %q", c.Timer)
	}
	c.Mute(true)
	next(t, g, Ended)
	wait(t, "a hangup", 5*time.Second, func() bool { return !c.Up() })
}

// Providers that do session timers in their own way. Nobody is cut off.
func TestOddSessionTimers(t *testing.T) {
	for name, set := range map[string]func(*fakesip.Provider){
		"names nobody":           func(p *fakesip.Provider) { p.Refresher = "-" }, // and ends the call if we don't refresh
		"promises and does not":  func(p *fakesip.Provider) { p.Refresher, p.Lenient = "uas", true },
		"promises, and enforces": func(p *fakesip.Provider) { p.Refresher = "uas" },
		"refuses with 403":       func(p *fakesip.Provider) { p.RefuseRefresh, p.Lenient = 403, true },
		"refuses with 481":       func(p *fakesip.Provider) { p.RefuseRefresh, p.Lenient = 481, true },
		"promises, refuses ours": func(p *fakesip.Provider) { p.Refresher, p.RefuseRefresh, p.Lenient = "uas", 500, true },
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t, "tls", nil, func(c *Config, p *fakesip.Provider) {
				p.Session, c.Session, c.Fast = 3, 3, true
				set(p)
				p.SetPhone(friend, fakesip.Phone{Tone: 400})
			}).registered()
			g, c := r.call(t)
			v := talk(g, 700)
			if time.Sleep(7 * time.Second); !c.Up() {
				t.Fatal("a call people were talking on was cut off")
			}
			both(t, v, c, 700, 400, .9)
			g.Hangup()
		})
	}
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

// fullDisk is a journal that can't be written to at first.
type fullDisk struct {
	memory
	free atomic.Bool
}

func (j *fullDisk) Save(d Dialog) error {
	if !j.free.Load() {
		return errors.New("no space left on device")
	}
	return j.memory.Save(d)
}

// A call that couldn't be written down is once there is room.
func TestJournalFull(t *testing.T) {
	j := &fullDisk{}
	r := start(t, "tls", nil, func(c *Config, p *fakesip.Provider) {
		c.Journal = j
		p.SetPhone(friend, fakesip.Phone{Tone: 400})
	}).registered()
	r.call(t)
	j.free.Store(true)
	wait(t, "the call in the journal", 5*time.Second, func() bool { return len(j.All()) == 1 })
}

// A router that restarts forgets the connection without a word. Hanging up
// then must not wait for the next registration: the call costs money.
func TestHangupOnDeadConnection(t *testing.T) {
	r := start(t, "tls", nil, func(c *Config, p *fakesip.Provider) {
		p.SetPhone(friend, fakesip.Phone{Tone: 400})
	})
	r.registered()
	g, c := r.call(t)
	time.Sleep(500 * time.Millisecond) // until our ACK is there
	r.p.Forget()
	g.Hangup()
	wait(t, "the end", 20*time.Second, func() bool { return !c.Up() && r.l.Ending() == 0 })
}
