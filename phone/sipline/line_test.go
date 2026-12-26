// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"context"
	"io"
	"log"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"

	"homewren-bridges/phone/audio"
	"homewren-bridges/phone/fakesip"
)

const (
	ours   = "+14155550100"
	friend = "+14155550123"
)

func wait(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

type rig struct {
	t    *testing.T
	p    *fakesip.Provider
	l    *Line
	in   chan *Leg
	stop context.CancelFunc
	done chan struct{}
}

func start(t *testing.T, transport string, nat *fakesip.NAT, edit func(*Config, *fakesip.Provider)) *rig {
	t.Helper()
	p, err := fakesip.New(transport, nat)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	cfg := Config{Name: "test", Number: ours, Server: p.Addr(), User: p.User, Password: p.Password, Transport: transport,
		RootCAs: p.Roots, Keepalive: 200 * time.Millisecond}
	if edit != nil {
		edit(&cfg, p)
	}
	l, err := New(cfg, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, p: p, l: l, in: make(chan *Leg, 4), done: make(chan struct{})}
	l.OnCall = func(g *Leg) { r.in <- g }
	ctx, stop := context.WithCancel(context.Background())
	r.stop = stop
	go func() { l.Run(ctx); close(r.done) }()
	t.Cleanup(func() { stop(); <-r.done })
	return r
}

func (r *rig) registered() *rig {
	r.t.Helper()
	wait(r.t, "registration", 10*time.Second, r.p.Registered)
	wait(r.t, "line ready", 5*time.Second, func() bool { ok, _ := r.l.Status(); return ok })
	return r
}

// voice makes a leg talk with a tone and records what it hears.
type voice struct {
	mu sync.Mutex
	in []int16
}

func talk(g *Leg, tone float64) *voice {
	v := &voice{}
	g.OnRTP(func(p *rtp.Packet) {
		v.mu.Lock()
		v.in = append(v.in, g.Codec().DecodeAll(p.Payload)...)
		v.mu.Unlock()
	})
	go func() {
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for n := 0; ; n++ {
			select {
			case <-g.gone:
				return
			case <-t.C:
			}
			c := g.Codec()
			g.Write(v, &rtp.Packet{Header: rtp.Header{SequenceNumber: uint16(n), Timestamp: uint32(n * 160), PayloadType: uint8(c)},
				Payload: c.EncodeAll(audio.Tone{Freqs: []float64{tone}, On: 1 << 30, Level: 0.3}.Samples(n*160, 160))})
		}
	}()
	return v
}

func (v *voice) take() []int16 { v.mu.Lock(); defer v.mu.Unlock(); x := v.in; v.in = nil; return x }

func next(t *testing.T, g *Leg, k Kind) Event {
	t.Helper()
	for {
		select {
		case e := <-g.Events:
			if e.Kind == k {
				return e
			}
			if e.Kind == Ended {
				t.Fatalf("ended early: %+v", e)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no event %d", k)
		}
	}
}

// both checks each side hears the other's tone for a second.
func both(t *testing.T, v *voice, c *fakesip.Call, ourTone, theirTone, least float64) {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	v.take()
	c.Heard()
	time.Sleep(1200 * time.Millisecond)
	a, b := v.take(), c.Heard()
	x, y := audio.Share(a, theirTone), audio.Share(b, ourTone)
	t.Logf("heard %.0f%% of their tone in %d ms, they heard %.0f%% of ours in %d ms", 100*x, len(a)/8, 100*y, len(b)/8)
	if x < least || y < least || len(a) < 6400 || len(b) < 6400 {
		t.Fatal("audio is missing")
	}
}

func TestCallsBehindNAT(t *testing.T) {
	for _, tc := range []struct {
		name, transport string
	}{{"tls", "tls"}, {"udp", "udp"}} {
		t.Run(tc.name, func(t *testing.T) {
			nat := fakesip.NewNAT("127.0.0.1", "127.0.0.3")
			r := start(t, tc.transport, nat, nil).registered()
			r.p.SetPhone(friend, fakesip.Phone{Tone: 700, Ring: 100 * time.Millisecond})
			g, err := r.l.Dial(friend)
			if err != nil {
				t.Fatal(err)
			}
			next(t, g, Ringing)
			next(t, g, Answered)
			v := talk(g, 500)
			both(t, v, r.p.Last(), 500, 700, 0.9)
			g.DTMF("12#")
			wait(t, "keys", 5*time.Second, func() bool { c := r.p.Last(); return keys(c) == "12#" })
			nat.Rebind() // the router restarts mid-call
			if tc.transport == "udp" {
				both(t, v, r.p.Last(), 500, 700, 0.8)
			}
			g.Hangup()
			next(t, g, Ended)
			wait(t, "far side over", 5*time.Second, func() bool { return !r.p.Last().Up() })

			// And being called, by which time the line has registered again.
			var c *fakesip.Call
			wait(t, "an incoming call", 90*time.Second, func() bool {
				c, err = r.p.Call(friend, ours, fakesip.Phone{Tone: 700})
				if err != nil {
					return false
				}
				select {
				case g = <-r.in:
					return true
				case <-time.After(2 * time.Second):
					c.Hangup()
					return false
				}
			})
			if g.Number != friend {
				t.Fatalf("caller %q", g.Number)
			}
			g.Answer()
			next(t, g, Answered)
			v = talk(g, 500)
			both(t, v, c, 500, 700, 0.9)
			if err := c.Refresh(true); err != nil { // the provider moves the audio
				t.Fatal(err)
			}
			both(t, v, c, 500, 700, 0.9)
			c.Hangup()
			if e := next(t, g, Ended); !e.Far {
				t.Fatalf("%+v", e)
			}
		})
	}
}

func keys(c *fakesip.Call) string { return c.KeysPressed() }

func TestBadNetwork(t *testing.T) {
	nat := fakesip.NewNAT("127.0.0.1", "127.0.0.3")
	r := start(t, "udp", nat, nil).registered()
	nat.Weather(0.05, 60*time.Millisecond)
	r.p.SetPhone(friend, fakesip.Phone{Tone: 700})
	g, err := r.l.Dial(friend)
	if err != nil {
		t.Fatal(err)
	}
	next(t, g, Answered)
	v := talk(g, 500)
	time.Sleep(200 * time.Millisecond)
	both(t, v, r.p.Last(), 500, 700, 0.5)
	g.Hangup()
	wait(t, "hangup in the rain", 10*time.Second, func() bool { return !r.p.Last().Up() })
}

func TestOutcomes(t *testing.T) {
	r := start(t, "tls", nil, nil).registered()
	for code, want := range map[int]string{486: "busy", 480: "no_answer", 603: "refused", 503: "failed"} {
		r.p.SetPhone(friend, fakesip.Phone{Code: code})
		g, _ := r.l.Dial(friend)
		if st, _ := next(t, g, Ended).Why(); st != want {
			t.Errorf("%d: %s, want %s", code, st, want)
		}
	}
	if g, _ := r.l.Dial("+14155550199"); g != nil {
		if st, why := next(t, g, Ended).Why(); st != "failed" || why == "" {
			t.Errorf("unknown number: %s %q", st, why)
		}
	}
	// We give up while it rings.
	r.p.SetPhone(friend, fakesip.Phone{Ring: time.Minute})
	g, _ := r.l.Dial(friend)
	next(t, g, Ringing)
	g.Hangup()
	wait(t, "cancel", 5*time.Second, func() bool { return r.p.Last().WasCancelled() })
	// An announcement before the answer.
	r.p.SetPhone(friend, fakesip.Phone{Early: true, Tone: 900, Ring: time.Second, Code: 404})
	g, _ = r.l.Dial(friend)
	v := &voice{}
	next(t, g, Early)
	g.OnRTP(func(p *rtp.Packet) {
		v.mu.Lock()
		v.in = append(v.in, audio.PCMU.DecodeAll(p.Payload)...)
		v.mu.Unlock()
	})
	next(t, g, Ended)
	if audio.Share(v.take(), 900) < 0.8 {
		t.Error("the announcement wasn't heard")
	}
	// Refusing, and the caller giving up.
	c, err := r.p.Call(friend, ours, fakesip.Phone{})
	if err != nil {
		t.Fatal(err)
	}
	(<-r.in).Reject(486)
	<-c.Done
	if c.Code != 486 {
		t.Errorf("busy: %d", c.Code)
	}
	c, _ = r.p.Call(friend, ours, fakesip.Phone{})
	g = <-r.in
	<-c.Ringing
	c.Hangup()
	if e := next(t, g, Ended); !e.Far {
		t.Errorf("%+v", e)
	}
	r.l.mu.Lock()
	left := len(r.l.legs)
	r.l.mu.Unlock()
	if left != 0 {
		t.Errorf("%d calls leaked", left)
	}
}

func TestEncryptionRequired(t *testing.T) {
	r := start(t, "tls", nil, nil).registered()
	r.p.SetPhone(friend, fakesip.Phone{NoSRTP: true})
	g, _ := r.l.Dial(friend)
	if st, why := next(t, g, Ended).Why(); st != "failed" || why == "" {
		t.Errorf("%s %q", st, why)
	}
	c, _ := r.p.Call(friend, ours, fakesip.Phone{NoSRTP: true})
	<-c.Done
	if c.Code != 488 {
		t.Errorf("an unencrypted call got %d", c.Code)
	}
	// Allowed by the config, loudly, both ways.
	r = start(t, "udp", nil, func(c *Config, _ *fakesip.Provider) { c.Plaintext = true }).registered()
	r.p.SetPhone(friend, fakesip.Phone{NoSRTP: true, Tone: 700, Codec: audio.PCMA})
	g, _ = r.l.Dial(friend)
	next(t, g, Answered)
	if g.Codec() != audio.PCMA {
		t.Errorf("codec %s", g.Codec())
	}
	both(t, talk(g, 500), r.p.Last(), 500, 700, 0.9)
	g.Hangup()
}

func TestRegistration(t *testing.T) {
	r := start(t, "tls", nil, func(_ *Config, p *fakesip.Provider) { p.MinExpires = 900 }).registered() // 423, then longer
	r.p.Down(true)
	wait(t, "noticing the outage", 10*time.Second, func() bool { ok, _ := r.l.Status(); return !ok })
	if _, err := r.l.Dial(friend); err == nil {
		t.Error("dialled on a dead line")
	}
	r.p.Down(false)
	r.registered()
	r.stop()
	<-r.done
	if r.p.Registered() {
		t.Error("still registered after stopping")
	}
	bad := start(t, "tls", nil, func(c *Config, _ *fakesip.Provider) { c.Password = "wrong" })
	wait(t, "a clear reason", 10*time.Second, func() bool {
		ok, why := bad.l.Status()
		return !ok && why == "the provider refused the user name or password"
	})
}

func TestStrangersGetNoAnswer(t *testing.T) {
	r := start(t, "udp", nil, nil).registered()
	to := netip.MustParseAddrPort("127.0.0.1:" + port(r.l))
	if got, err := fakesip.Stranger(to, ours); err != nil || got {
		t.Fatalf("a scanner got an answer: %v %v", got, err)
	}
	select {
	case <-r.in:
		t.Fatal("a scanner rang the line")
	default:
	}
}

func port(l *Line) string { _, p, _ := net.SplitHostPort(l.udp.LocalAddr().String()); return p }
