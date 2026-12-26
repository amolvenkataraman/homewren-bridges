// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"testing"
	"time"

	"homewren-bridges/phone/audio"
	"homewren-bridges/phone/bridge"
	"homewren-bridges/phone/fakesip"
	"homewren-bridges/phone/hfcp"
)

// tones counts the recording tones in what the far side heard.
func tones(h []int16) int {
	n, on := 0, false
	for i := 0; i+400 <= len(h); i += 400 {
		is := audio.Strength(h[i:i+400], 1400) > 0.7 && audio.Level(h[i:i+400]) > 0.02
		if is && !on {
			n++
		}
		on = is
	}
	return n
}

// Alice records a call with someone on an ordinary phone: they hear it
// first, and again while it goes on; a transfer ends it.
func TestRecordedCall(t *testing.T) {
	r := newRig(t, "telnyx", func(c *bridge.Config) { c.Lines[0].Voicemail.Off = true })
	r.allow(r.bob)
	c := r.call(fakesip.Phone{Tone: friendTone})
	k := r.alice.rung("")
	alice := r.alice.join(k.ID, aliceTone)
	up(t, c)
	far := outside{c}
	r.hear("connected", hearing{"Alice", alice, friendTone}, hearing{"the friend", far, aliceTone})

	far.take()
	var rec struct {
		Recording *struct{ By string }
	}
	begun := time.Now()
	r.alice.must("POST", "/calls/"+k.ID+"/recording", nil, &rec)
	took := time.Since(begun)
	time.Sleep(200 * time.Millisecond) // the network's way to the phone
	if n := tones(far.take()); n != 2 || rec.Recording == nil || rec.Recording.By != "alice" {
		t.Fatalf("recording began after %v; the friend heard %d tones; %+v", took, n, rec)
	}
	r.hear("recorded, they still talk", hearing{"Alice", alice, friendTone}, hearing{"the friend", far, aliceTone})
	far.take()
	time.Sleep(16 * time.Second)
	if n := tones(far.take()); n != 1 {
		t.Fatalf("%d tones in the next 16 seconds", n)
	}

	// The bridge stops in the middle: what was recorded until then is in the chat.
	r.stop()
	down(t, c) // a bridge that stops hangs up
	m := r.alice.got("the recording", func(m message) bool { return m.Type == "hfcp.recording" })
	if len(m.Files) != 1 {
		t.Fatalf("%+v", m)
	}
	r.start()

	// A transfer ends a recording: the next person wasn't told.
	c = r.call(fakesip.Phone{Tone: friendTone})
	k2 := r.alice.rung(k.ID)
	alice = r.alice.join(k2.ID, aliceTone)
	up(t, c)
	far = outside{c}
	r.hear("connected again", hearing{"Alice", alice, friendTone})
	r.alice.must("POST", "/calls/"+k2.ID+"/recording", nil, nil)
	r.alice.must("POST", "/calls/"+k2.ID+"/transfer", map[string]string{"to": "bob", "mode": "ask"}, nil)
	b := r.bob.rung("")
	r.alice.refused("POST", "/calls/"+k2.ID+"/recording", nil, "conflict.call")
	r.hearsHold(far)
	bob := r.bob.join(b.ID, bobTone)
	r.hear("asking", hearing{"Bob", bob, aliceTone})
	r.alice.must("POST", "/calls/"+k2.ID+"/transfer/complete", nil, nil)
	r.hear("Bob has it", hearing{"Bob", bob, friendTone}, hearing{"the friend", far, bobTone})
	// Bob may record his own part; the friend hears that too.
	far.take()
	r.bob.must("POST", "/calls/"+b.ID+"/recording", nil, nil)
	time.Sleep(200 * time.Millisecond)
	if n := tones(far.take()); n != 2 {
		t.Fatalf("Bob records: %d tones", n)
	}
	r.bob.must("DELETE", "/calls/"+b.ID+"/recording", nil, nil)
	r.bob.seen("the recording over", func(c hfcp.Call) bool { return c.ID == b.ID && c.State == "active" })
}
