// SPDX-License-Identifier: AGPL-3.0-or-later

package audio

import (
	"math"
	"testing"
)

func TestG711(t *testing.T) {
	// Known values (ITU-T G.711): silence and full scale.
	if PCMU.Encode(0) != 0xff || PCMA.Encode(0) != 0xd5 || PCMU.Encode(32767) != 0x80 || PCMA.Encode(32767) != 0xaa {
		t.Fatalf("%x %x %x %x", PCMU.Encode(0), PCMA.Encode(0), PCMU.Encode(32767), PCMA.Encode(32767))
	}
	for _, c := range []Codec{PCMU, PCMA} {
		for b := 0; b < 256; b++ { // decoding and encoding again gives the same byte
			if got := c.Encode(c.Decode(byte(b))); got != byte(b) && c.Decode(got) != c.Decode(byte(b)) {
				t.Fatalf("%s %#x -> %d -> %#x", c, b, c.Decode(byte(b)), got)
			}
		}
		var sig, noise float64
		for i := range 8000 {
			s := int16(12000 * math.Sin(float64(i)/7))
			d := float64(c.Decode(c.Encode(s))) - float64(s)
			sig += float64(s) * float64(s)
			noise += d * d
		}
		if db := 10 * math.Log10(sig/noise); db < 35 {
			t.Fatalf("%s: %.1f dB", c, db)
		}
	}
}

func TestWAV(t *testing.T) {
	in := Beep.Samples(0, 4000)
	out, err := ReadWAV(WAV(in))
	if err != nil || len(out) != len(in) || out[100] != in[100] {
		t.Fatal(err, len(out))
	}
	if _, err := ReadWAV([]byte("ID3 not a wav")); err != ErrWAV {
		t.Fatal(err)
	}
}
