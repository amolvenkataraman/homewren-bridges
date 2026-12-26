// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/ice/v4"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"homewren-bridges/phone/audio"
)

// endpoint is the bridge's end of one HFCP call: a WebSocket for signalling
// and a WebRTC connection to the server, which is the only thing it ever
// talks to (no STUN, no TURN). It speaks G.711 like the phone network, so
// audio passes through untouched.
type endpoint struct {
	b     *Bridge
	call  string
	codec audio.Codec
	ctx   context.Context
	stop  context.CancelFunc

	onRTP  func(*endpoint, *rtp.Packet) // from the person
	onKeys func(*endpoint, string)

	people atomic.Int32 // devices of people connected now

	mu    sync.Mutex
	pc    *webrtc.PeerConnection
	track *webrtc.TrackLocalStaticRTP
	out   *audio.Stream
	rec   recording
	src   uint32 // the device we listen to, when there are two
	srcAt time.Time
}

func (b *Bridge) join(call string, codec audio.Codec, onRTP func(*endpoint, *rtp.Packet), onKeys func(*endpoint, string)) *endpoint {
	e := &endpoint{b: b, call: call, codec: codec, onRTP: onRTP, onKeys: onKeys, out: audio.NewStream()}
	e.ctx, e.stop = context.WithCancel(context.Background())
	go e.run()
	return e
}

func (e *endpoint) close() { e.stop() }

type signal struct {
	Op     string `json:"op"`
	Call   string `json:"call"`
	SID    string `json:"sid"`
	SDP    string `json:"sdp"`
	Digits string `json:"digits"`
	Reason string `json:"reason"`
	ID     string `json:"id"`    // call.recording
	State  string `json:"state"` // on, off
	Every  int    `json:"tone_every"`
	People []struct {
		Addr      string `json:"addr"`
		Connected bool   `json:"connected"`
	} `json:"people"`
	Error *struct {
		Code string `json:"code"`
	} `json:"error"`
}

// run keeps the endpoint in the call until close. A lost WebSocket is
// dialled again with the same sid, and the media goes on meanwhile; a lost
// media session starts over with a new one.
func (e *endpoint) run() {
	defer e.drop()
	sid := ""
	for wait := 100 * time.Millisecond; e.ctx.Err() == nil; wait = min(2*wait, 2*time.Second) {
		if sid == "" {
			b := make([]byte, 12)
			rand.Read(b)
			sid = hex.EncodeToString(b)
			if err := e.fresh(); err != nil {
				e.b.log.Printf("call %s: %v", e.call, err)
				return
			}
		}
		again, reset := e.session(sid)
		if !again {
			return
		}
		if reset {
			sid = ""
		}
		e.people.Store(0)
		sleepCtx(e.ctx, wait)
	}
}

func (e *endpoint) drop() {
	e.people.Store(0)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pc != nil {
		e.pc.Close()
		e.pc, e.track = nil, nil
	}
}

func (e *endpoint) fresh() error {
	e.drop()
	mime := webrtc.MimeTypePCMU
	if e.codec == audio.PCMA {
		mime = webrtc.MimeTypePCMA
	}
	var se webrtc.SettingEngine
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled) // the server's address is known: nothing to ask the home network for
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{ICEServers: []webrtc.ICEServer{}})
	if err != nil {
		return err
	}
	tr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: mime, ClockRate: audio.Rate}, "mic", "phone")
	if err == nil {
		_, err = pc.AddTrack(tr)
	}
	if err != nil {
		pc.Close()
		return err
	}
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			p, _, err := t.ReadRTP()
			if err != nil {
				return
			}
			if p.PayloadType == uint8(e.codec) && len(p.Payload) > 0 && e.listenTo(uint32(t.SSRC())) {
				p.SSRC = uint32(t.SSRC())
				e.onRTP(e, p)
			}
		}
	})
	e.mu.Lock()
	e.pc, e.track = pc, tr
	e.mu.Unlock()
	return nil
}

// listenTo picks one device when someone is in the call from two.
func (e *endpoint) listenTo(ssrc uint32) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ssrc != e.src && time.Since(e.srcAt) < 300*time.Millisecond {
		return false
	}
	e.src, e.srcAt = ssrc, time.Now()
	return true
}

func (e *endpoint) session(sid string) (again, reset bool) {
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
	ws, _, err := websocket.Dial(dctx, "ws"+strings.TrimPrefix(e.b.hfcp.Base, "http")+"/ws", &websocket.DialOptions{HTTPClient: e.b.wsHTTP})
	dcancel()
	if err != nil {
		return true, false
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)
	send := func(v any) error {
		b, _ := json.Marshal(v)
		c, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		return ws.Write(c, websocket.MessageText, b)
	}
	send(map[string]string{"op": "auth", "token": e.b.cfg.HFCPToken})
	defer e.lost()
	if send(map[string]any{"op": "call.join", "call": e.call, "sid": sid, "codec": e.codec.String(), "notices": []string{"recording"}}) != nil {
		return true, false
	}
	go func() { // notice a dead connection; leave politely
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if send(map[string]string{"op": "ping"}) != nil {
					cancel()
					return
				}
			case <-e.ctx.Done():
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		_, b, err := ws.Read(ctx)
		if err != nil {
			return true, false
		}
		var s signal
		if json.Unmarshal(b, &s) != nil || s.Call != e.call && s.Op != "error" || s.SID != "" && s.SID != sid {
			continue
		}
		switch s.Op {
		case "call.offer":
			sdp, err := e.answer(s.SDP)
			if err != nil {
				e.b.log.Printf("call %s: %v", e.call, err)
				return true, true
			}
			send(map[string]string{"op": "call.answer", "call": e.call, "sid": sid, "sdp": sdp})
		case "call.roster":
			n := 0
			for _, p := range s.People {
				if p.Connected && !strings.HasPrefix(p.Addr, Net+"/") {
					n++
				}
			}
			e.people.Store(int32(n))
		case "call.dtmf":
			e.onKeys(e, s.Digits)
		case "call.recording":
			id := s.ID
			e.record(s.State == "on", id, s.Every, func() {
				send(map[string]string{"op": "call.recording_ok", "call": e.call, "sid": sid, "id": id})
			})
		case "call.closed":
			return s.Reason == "failed", true
		case "error":
			if s.Error != nil && (s.Error.Code == "not_found" || s.Error.Code == "forbidden") && s.SID == sid {
				return false, true // the call is over, or no longer ours
			}
		}
	}
}

func (e *endpoint) answer(offer string) (string, error) {
	e.mu.Lock()
	pc := e.pc
	e.mu.Unlock()
	if pc == nil {
		return "", context.Canceled
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", err
	}
	a, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	done := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(a); err != nil {
		return "", err
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	return pc.LocalDescription().SDP, nil
}

// write sends audio from src to the person.
func (e *endpoint) write(src any, p *rtp.Packet) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.track == nil || p.PayloadType != uint8(e.codec) {
		return
	}
	h := rtp.Header{Version: 2, SequenceNumber: p.SequenceNumber, Timestamp: p.Timestamp, SSRC: p.SSRC, PayloadType: p.PayloadType, Marker: p.Marker}
	e.out.Next(src, &h, time.Now())
	e.track.WriteRTP(&rtp.Packet{Header: h, Payload: p.Payload})
}
