// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"time"

	"homewren-bridges/phone/audio"
)

// Someone in an HFCP call can have the server record it (spec §6.9, §10.11).
// The person on the phone has no screen to see that on, so the bridge plays
// them a tone. The server records nothing until the bridge has said that the
// tone was played.

// recording is what an endpoint knows about its call being recorded.
type recording struct {
	id    string        // "" when it isn't
	every time.Duration // how often the tone is repeated
	told  bool          // confirmed on this connection
	ok    func()        // tells the server
}

// record takes in call.recording. A repeat of the same request changes
// nothing; after a reconnect ok is new and the tone is played again.
func (e *endpoint) record(on bool, id string, every int, ok func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case !on:
		if e.rec.id == id {
			e.rec = recording{}
		}
	case e.rec.id != id || e.rec.ok == nil:
		if every <= 0 {
			every = 15
		}
		e.rec = recording{id: id, every: time.Duration(every) * time.Second, ok: ok}
	}
}

// lost: the connection to the server is gone; nothing can be confirmed until
// it asks again.
func (e *endpoint) lost() { e.mu.Lock(); e.rec.ok, e.rec.told = nil, false; e.mu.Unlock() }

func (e *endpoint) recording() recording { e.mu.Lock(); defer e.mu.Unlock(); return e.rec }

// told: the far side has heard the tone for this request.
func (e *endpoint) told(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rec.id == id && e.rec.ok != nil && !e.rec.told {
		e.rec.told = true
		go e.rec.ok()
	}
}

// notice is the tone being played to the far side.
type notice struct {
	ep   *endpoint
	id   string
	at   time.Time // when the last one ended
	left int       // samples still to play
	n    int
}

// recordTone plays the tone while the call with ep is recorded: once asked,
// and again every so often. True while it sounds, in place of the person's
// voice. It is only called while the far side is connected and talks with ep:
// on hold they'd hear nothing of it, so nothing is confirmed then either.
func (p *phoneCall) recordTone(ep *endpoint, now time.Time) bool {
	r, n := ep.recording(), &p.notice
	if r.id == "" || n.ep != ep || n.id != r.id {
		*n = notice{ep: ep, id: r.id}
	}
	if r.id == "" {
		p.beeping.Store(false)
		return false
	}
	if n.left == 0 {
		if r.told && now.Sub(n.at) < r.every || !r.told && r.ok == nil {
			return false
		}
		n.left, n.n = audio.Recording.On+audio.Recording.Off, 0
		if !r.told {
			n.left *= 2 // twice when it starts
		}
		p.beeping.Store(true)
	}
	p.leg.Write(n, p.packet(toneFrame(&audio.Recording, p.codec, n.n)))
	n.n += audio.Frame
	if n.left -= audio.Frame; n.left <= 0 {
		n.left, n.at = 0, now
		p.beeping.Store(false)
		ep.told(r.id)
	}
	return true
}

// noTone: the far side isn't talking with anyone here, so a tone that was
// cut off starts over.
func (p *phoneCall) noTone() {
	p.beeping.Store(false)
	p.notice = notice{}
}
