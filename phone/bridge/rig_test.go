// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"homewren-bridges/phone/audio"
	"homewren-bridges/phone/bridge"
	"homewren-bridges/phone/fakesip"
	"homewren-bridges/phone/faketext"
	"homewren-bridges/phone/hfcp"
)

// Alice owns the line; the friend is outside, on an ordinary phone.
const (
	line     = "+14155550100"
	friend   = "+14155550123"
	stranger = "+16045550142"

	friendTone, aliceTone, bobTone = 700, 500, 900
)

// rig is a real homewren, a pretend phone company behind a pretend home
// router, and the bridge between them.
type rig struct {
	t                   *testing.T
	s                   *server
	alice, bob, charlie *person
	sip                 *fakesip.Provider
	txt                 *faketext.Server
	id                  string // the bridge's
	cfg                 bridge.Config
	stop                func()
	logs                *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func newRig(t *testing.T, provider string, edit func(*bridge.Config)) *rig {
	t.Helper()
	s := startHomewren(t)
	r := &rig{t: t, s: s, alice: s.login("alice", "alice-password"), logs: &syncBuffer{}}
	r.bob, r.charlie = r.member("bob"), r.member("charlie")
	for _, p := range []*person{r.alice, r.bob, r.charlie} {
		p.follow()
	}
	nat := fakesip.NewNAT("127.0.0.1", "127.0.0.3")
	var err error
	if r.sip, err = fakesip.New("tls", nat); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.sip.Close)
	kind := strings.TrimSuffix(provider, "-trunk")
	r.txt = faketext.New(kind)
	t.Cleanup(r.txt.Close)
	var reg struct {
		Bridge struct{ ID string }
		Token  string
	}
	r.alice.must("POST", "/admin/bridges", map[string]any{"owner": "alice", "net": "tel", "name": "Phone", "federated": false, "reaches": []string{"sip.example.com"}, "allow_calls": true}, &reg)
	r.id = reg.Bridge.ID
	account := faketext.Account
	if kind == "voipms" {
		account = faketext.VMSUser
	}
	r.cfg = bridge.Config{HFCPURL: s.base + "/v1", HFCPToken: reg.Token, StateDir: filepath.Join(t.TempDir(), "state"), Fast: true,
		Lines: []bridge.LineConfig{{ID: "us", Number: line, Provider: provider,
			SIP:       bridge.SIPConfig{Server: r.sip.Addr(), User: r.sip.User, Password: r.sip.Password, RootCAs: r.sip.Roots},
			Texts:     bridge.TextConfig{Account: account, Key: faketext.Key, API: r.txt.URL, Poll: bridge.Duration(300 * time.Millisecond)},
			Voicemail: bridge.VMConfig{After: bridge.Duration(1500 * time.Millisecond), Silence: bridge.Duration(2 * time.Second)}}}}
	if edit != nil {
		edit(&r.cfg)
	}
	r.start()
	t.Cleanup(func() {
		r.stop()
		if t.Failed() {
			t.Logf("bridge log:\n%s", tail(r.logs.String(), 5000))
		}
	})
	return r
}

func (r *rig) member(name string) *person {
	r.alice.must("POST", "/admin/users", map[string]string{"username": name, "password": name + "-password", "display_name": strings.ToUpper(name[:1]) + name[1:]}, nil)
	return r.s.login(name, name+"-password")
}

// start runs the bridge and waits until it works; stop ends it, as a
// restart would.
func (r *rig) start() {
	r.t.Helper()
	failed := r.run()
	r.t.Cleanup(func() {
		select {
		case err := <-failed:
			r.t.Errorf("the bridge stopped: %v", err)
		default:
		}
	})
	if !r.cfg.Lines[0].SIP.Off && r.sip != nil && r.cfg.Lines[0].Provider != "twilio-trunk" {
		waitFor(r.t, "registration", r.sip.Registered)
	}
	r.connected()
}

func (r *rig) connected() {
	r.t.Helper()
	waitFor(r.t, "the bridge to be connected", func() bool {
		var bs []struct{ Connected bool }
		r.alice.must("GET", "/me/bridges", nil, &bs)
		return len(bs) == 1 && bs[0].Connected
	})
}

// run only starts it. The channel has the error if it gives up by itself.
func (r *rig) run() <-chan error {
	r.t.Helper()
	cfg := r.cfg
	cfg.Lines = slices.Clone(cfg.Lines)
	b, err := bridge.New(cfg, log.New(r.logs, "", log.Lmicroseconds))
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done, failed := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(done)
		if err := b.Run(ctx); err != nil && ctx.Err() == nil {
			failed <- err
		}
	}()
	r.stop = sync.OnceFunc(func() { cancel(); <-done })
	return failed
}

func (r *rig) allow(p *person) {
	r.t.Helper()
	r.alice.must("PUT", "/admin/bridges/"+r.id+"/lines/us/people/"+p.addr, map[string]any{}, nil)
}

func open(p *person, number string) (string, error) {
	var c struct{ ID string }
	_, err := p.call("POST", "/conversations", map[string]string{"target": "tel/" + number}, &c)
	return c.ID, err
}

func (r *rig) open(p *person, number string) string {
	r.t.Helper()
	id, err := open(p, number)
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

// placed starts a call from someone's app.
func (r *rig) place(p *person, conv string) hfcp.Call {
	r.t.Helper()
	var out struct{ Call hfcp.Call }
	p.must("POST", "/conversations/"+conv+"/call", map[string]string{"kind": "audio"}, &out)
	return out.Call
}

// --- someone's event feed ---

type feed struct {
	mu     sync.Mutex
	calls  map[string]hfcp.Call
	order  []string
	msgs   []message
	status map[string]string // message id: status and reason
}

type message struct {
	hfcp.Message
	Voicemail *hfcp.Voicemail `json:"voicemail"`
}

func (p *person) follow() {
	f := &feed{calls: map[string]hfcp.Call{}, status: map[string]string{}}
	p.feed = f
	var s struct{ Seq int64 }
	p.must("GET", "/sync?limit=1", nil, &s)
	ctx, cancel := context.WithCancel(context.Background())
	p.s.t.Cleanup(cancel)
	go func() {
		for after := s.Seq; ctx.Err() == nil; {
			var r struct {
				Next   int64
				Events []hfcp.Event
			}
			if _, err := p.call("GET", fmt.Sprintf("/events?after=%d&timeout=5", after), nil, &r); err != nil {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			after = max(after, r.Next)
			f.mu.Lock()
			for _, e := range r.Events {
				switch {
				case strings.HasPrefix(e.Type, "call."):
					var c hfcp.Call
					json.Unmarshal(e.Data, &c)
					if _, ok := f.calls[c.ID]; !ok {
						f.order = append(f.order, c.ID)
					}
					f.calls[c.ID] = c
				case e.Type == "msg.new":
					var m message
					json.Unmarshal(e.Data, &m)
					f.msgs = append(f.msgs, m)
				case e.Type == "msg.status":
					var x struct{ Message, ID, Status, Reason string }
					json.Unmarshal(e.Data, &x)
					f.status[x.Message+x.ID] = strings.TrimSpace(x.Status + " " + x.Reason)
				}
			}
			f.mu.Unlock()
		}
	}()
}

// seen waits for the newest call to look right.
func (p *person) seen(what string, ok func(hfcp.Call) bool) hfcp.Call {
	p.s.t.Helper()
	var c hfcp.Call
	deadline := time.Now().Add(20 * time.Second)
	for {
		p.feed.mu.Lock()
		if n := len(p.feed.order); n > 0 {
			c = p.feed.calls[p.feed.order[n-1]]
		}
		p.feed.mu.Unlock()
		if ok(c) {
			return c
		}
		if time.Now().After(deadline) {
			p.s.t.Fatalf("%s didn't see %s; the last call is %+v", p.addr, what, c)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (p *person) rung(old string) hfcp.Call {
	p.s.t.Helper()
	return p.seen("a new call", func(c hfcp.Call) bool { return c.ID != old && c.ID != "" && c.State == "ringing" })
}

func (p *person) callNow(id string) hfcp.Call {
	p.feed.mu.Lock()
	defer p.feed.mu.Unlock()
	return p.feed.calls[id]
}

func (p *person) got(what string, ok func(message) bool) message {
	p.s.t.Helper()
	var m message
	waitFor(p.s.t, p.addr+" to get "+what, func() bool {
		p.feed.mu.Lock()
		defer p.feed.mu.Unlock()
		for _, x := range p.feed.msgs {
			if ok(x) {
				m = x
				return true
			}
		}
		return false
	})
	return m
}

func (p *person) count(ok func(message) bool) int {
	p.feed.mu.Lock()
	defer p.feed.mu.Unlock()
	n := 0
	for _, x := range p.feed.msgs {
		if ok(x) {
			n++
		}
	}
	return n
}

func (p *person) statusOf(id string) string {
	p.feed.mu.Lock()
	defer p.feed.mu.Unlock()
	return p.feed.status[id]
}

// say sends a text and returns its id.
func (p *person) say(conv, text string) string {
	p.s.t.Helper()
	var m struct{ ID string }
	p.must("POST", "/conversations/"+conv+"/messages", map[string]any{"txn": fmt.Sprint(time.Now().UnixNano()), "type": "msg.text", "body": map[string]string{"text": text}}, &m)
	return m.ID
}

// --- someone's phone app, in a call ---

type app struct {
	p    *person
	call string
	pc   *webrtc.PeerConnection
	ws   *websocket.Conn
	tr   *webrtc.TrackLocalStaticRTP
	ctx  context.Context
	stop context.CancelFunc

	sid   string
	mu    sync.Mutex
	heard []int16
	tone  float64
}

// join connects someone's app to a call's media; their voice is a tone.
func (p *person) join(call string, tone float64) *app {
	p.s.t.Helper()
	p.must("POST", "/calls/"+call+"/join", nil, nil)
	return p.media(call, tone)
}

func (p *person) media(call string, tone float64) *app {
	t := p.s.t
	t.Helper()
	a := &app{p: p, call: call, tone: tone}
	a.ctx, a.stop = context.WithCancel(context.Background())
	var err error
	if a.pc, err = webrtc.NewPeerConnection(webrtc.Configuration{}); err != nil {
		t.Fatal(err)
	}
	a.tr, _ = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: 8000}, "mic", "me")
	a.pc.AddTrack(a.tr)
	a.pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			pkt, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			a.mu.Lock()
			if pkt.PayloadType == 0 {
				a.heard = append(a.heard, audio.PCMU.DecodeAll(pkt.Payload)...)
			}
			a.mu.Unlock()
		}
	})
	if a.ws, _, err = websocket.Dial(a.ctx, "ws"+strings.TrimPrefix(p.s.base, "http")+"/v1/ws", nil); err != nil {
		t.Fatal(err)
	}
	a.ws.SetReadLimit(1 << 20)
	t.Cleanup(a.crash)
	a.send(map[string]any{"op": "auth", "token": p.token})
	a.sid = fmt.Sprintf("app-%s-%d", p.addr, time.Now().UnixNano())
	a.send(map[string]any{"op": "call.join", "call": call, "sid": a.sid, "notices": []string{"recording"}})
	go func() {
		for {
			_, b, err := a.ws.Read(a.ctx)
			if err != nil {
				return
			}
			var f struct{ Op, SDP, ID, State string }
			json.Unmarshal(b, &f)
			if f.Op == "call.recording" && f.State == "on" {
				a.send(map[string]any{"op": "call.recording_ok", "call": call, "sid": a.sid, "id": f.ID})
				continue
			}
			if f.Op != "call.offer" || a.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: f.SDP}) != nil {
				continue
			}
			ans, err := a.pc.CreateAnswer(nil)
			if err != nil {
				continue
			}
			g := webrtc.GatheringCompletePromise(a.pc)
			a.pc.SetLocalDescription(ans)
			<-g
			a.send(map[string]any{"op": "call.answer", "call": call, "sid": a.sid, "sdp": a.pc.LocalDescription().SDP})
		}
	}()
	go func() {
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for n := 0; ; n++ {
			select {
			case <-a.ctx.Done():
				return
			case <-t.C:
			}
			a.tr.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: uint16(n), Timestamp: uint32(n * 160)},
				Payload: audio.PCMU.EncodeAll(audio.Tone{Freqs: []float64{a.tone}, On: 1 << 30, Level: 0.3}.Samples(n*160, 160))})
		}
	}()
	return a
}

func (a *app) send(v any) {
	b, _ := json.Marshal(v)
	a.ws.Write(a.ctx, websocket.MessageText, b)
}

// crash is the app dying without a goodbye.
func (a *app) crash() { a.stop(); a.ws.CloseNow(); a.pc.Close() }

func (a *app) hangup() {
	a.p.call("POST", "/calls/"+a.call+"/leave", nil, nil)
	a.crash()
}

func (a *app) take() []int16 { a.mu.Lock(); defer a.mu.Unlock(); h := a.heard; a.heard = nil; return h }

type listener interface{ take() []int16 }

type outside struct{ *fakesip.Call }

func (o outside) take() []int16 { return o.Heard() }

// hears checks what someone hears over 1.2 s, after a moment to settle.
type hearing struct {
	who  string
	l    listener
	tone float64
}

func (r *rig) hear(why string, hs ...hearing) {
	r.t.Helper()
	var last string
	for try := 0; try < 6; try++ { // connecting takes a moment
		time.Sleep(200 * time.Millisecond)
		for _, h := range hs {
			h.l.take()
		}
		time.Sleep(1200 * time.Millisecond)
		ok := true
		last = ""
		for _, h := range hs {
			got := h.l.take()
			share := audio.Share(got, h.tone)
			last += fmt.Sprintf(" %s hears %.0f Hz %.0f%% of %d ms;", h.who, h.tone, 100*share, len(got)/8)
			ok = ok && share >= 0.85 && len(got) > 6400
		}
		if ok {
			r.t.Logf("%s:%s", why, last)
			return
		}
	}
	r.t.Fatalf("%s:%s", why, last)
}

// hearsHold: the hold tone plays a third of a second in every four.
func (r *rig) hearsHold(l listener) {
	r.t.Helper()
	l.take()
	waitFor(r.t, "the hold tone", func() bool {
		time.Sleep(400 * time.Millisecond)
		h := l.take()
		for i := 0; i+800 <= len(h); i += 800 {
			if audio.Strength(h[i:i+800], 440) > 0.7 && audio.Level(h[i:i+800]) > 0.01 {
				return true
			}
		}
		return false
	})
}

func (r *rig) call(ph fakesip.Phone) *fakesip.Call {
	r.t.Helper()
	c, err := r.sip.Call(friend, line, ph)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

func (p *person) refused(method, path string, in any, code string) {
	p.s.t.Helper()
	_, err := p.call(method, path, in, nil)
	if err == nil || !strings.Contains(err.Error(), code) {
		p.s.t.Fatalf("%s %s by %s: %v, want %s", method, path, p.addr, err, code)
	}
}
