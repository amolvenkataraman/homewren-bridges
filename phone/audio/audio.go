// SPDX-License-Identifier: AGPL-3.0-or-later

// Package audio makes and stores telephone audio: G.711 at 8 kHz, in 20 ms
// frames of 160 samples. Live calls are never decoded; only the tones the
// bridge plays, greetings and voicemail go through here.
package audio

import (
	"encoding/binary"
	"errors"
	"math"
)

// Rate is the sample rate, Frame the samples in 20 ms.
const (
	Rate  = 8000
	Frame = 160
)

// Codec is a G.711 variant, by its static RTP payload type.
type Codec uint8

const (
	PCMU Codec = 0
	PCMA Codec = 8
)

func (c Codec) String() string {
	if c == PCMA {
		return "PCMA"
	}
	return "PCMU"
}

// Encode turns one sample into a G.711 byte.
func (c Codec) Encode(s int16) byte {
	if c == PCMA {
		return encodeA(s)
	}
	return encodeU(s)
}

// Decode turns a G.711 byte into a sample.
func (c Codec) Decode(b byte) int16 {
	if c == PCMA {
		return decodeA(b)
	}
	return decodeU(b)
}

// EncodeAll encodes samples.
func (c Codec) EncodeAll(p []int16) []byte {
	out := make([]byte, len(p))
	for i, s := range p {
		out[i] = c.Encode(s)
	}
	return out
}

// DecodeAll decodes bytes.
func (c Codec) DecodeAll(b []byte) []int16 {
	out := make([]int16, len(b))
	for i, x := range b {
		out[i] = c.Decode(x)
	}
	return out
}

func encodeU(s int16) byte {
	x, sign := int(s), byte(0)
	if x < 0 {
		x, sign = -x, 0x80
	}
	x = min(x, 32635) + 132
	exp := 7
	for mask := 0x4000; exp > 0 && x&mask == 0; mask >>= 1 {
		exp--
	}
	return ^(sign | byte(exp<<4) | byte(x>>(exp+3))&0x0f)
}

func decodeU(b byte) int16 {
	b = ^b
	x := (int(b&0x0f)<<3+132)<<(b>>4&7) - 132
	if b&0x80 != 0 {
		return int16(-x)
	}
	return int16(x)
}

func encodeA(s int16) byte {
	x, sign := int(s)>>3, byte(0x80)
	if x < 0 {
		x, sign = -x-1, 0
	}
	exp := 0
	for v := x >> 5; v > 0; v >>= 1 {
		exp++
	}
	exp = min(exp, 7)
	m := x >> 1
	if exp > 1 {
		m = x >> exp
	}
	return (sign | byte(exp<<4) | byte(m)&0x0f) ^ 0x55
}

func decodeA(b byte) int16 {
	b ^= 0x55
	x, exp := int(b&0x0f)<<4+8, b>>4&7
	if exp > 0 {
		x = (x + 0x100) << (exp - 1)
	}
	if b&0x80 == 0 {
		return int16(-x)
	}
	return int16(x)
}

// Tone is a repeating pattern: frequencies played for On samples, then Off
// samples of silence.
type Tone struct {
	Freqs   []float64
	On, Off int
	Level   float64 // of full scale, for all frequencies together
}

var (
	// Hold is what someone waiting hears: a soft double beep every four seconds.
	Hold = Tone{Freqs: []float64{440}, On: Rate * 3 / 10, Off: Rate * 37 / 10, Level: 0.06}
	// Ringback is what a caller hears while the other side rings (North America).
	Ringback = Tone{Freqs: []float64{440, 480}, On: 2 * Rate, Off: 4 * Rate, Level: 0.12}
	// Beep starts a voicemail recording.
	Beep = Tone{Freqs: []float64{1000}, On: Rate * 4 / 10, Off: Rate / 10, Level: 0.2}
	// Recording tells the far side that the call is being recorded (1400 Hz
	// is what recorders have long used for it).
	Recording = Tone{Freqs: []float64{1400}, On: Rate * 3 / 10, Off: Rate / 10, Level: 0.2}
)

// Samples makes n samples of a tone starting at sample at.
func (t Tone) Samples(at, n int) []int16 {
	out := make([]int16, n)
	for i := range out {
		p := (at + i) % (t.On + t.Off)
		if p >= t.On {
			continue
		}
		v := 0.0
		for _, f := range t.Freqs {
			v += math.Sin(2 * math.Pi * f * float64(p) / Rate)
		}
		fade := min(1, float64(min(p, t.On-p))/80) // 10 ms, so it doesn't click
		out[i] = int16(v / float64(len(t.Freqs)) * t.Level * fade * 32767)
	}
	return out
}

// Level is the loudness of samples, 0 to 1 (root mean square).
func Level(p []int16) float64 {
	if len(p) == 0 {
		return 0
	}
	sum := 0.0
	for _, s := range p {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum/float64(len(p))) / 32768
}

// WAV wraps samples in a 16-bit mono WAV file, which every browser and
// Android play.
func WAV(p []int16) []byte {
	b := make([]byte, 44, 44+2*len(p))
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+2*len(p)))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1)
	binary.LittleEndian.PutUint16(b[22:], 1)
	binary.LittleEndian.PutUint32(b[24:], Rate)
	binary.LittleEndian.PutUint32(b[28:], 2*Rate)
	binary.LittleEndian.PutUint16(b[32:], 2)
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(2*len(p)))
	for _, s := range p {
		b = binary.LittleEndian.AppendUint16(b, uint16(s))
	}
	return b
}

// ErrWAV is a greeting in the wrong format.
var ErrWAV = errors.New("a greeting is a WAV file: 16-bit PCM, mono, 8000 Hz (ffmpeg -i in.m4a -ac 1 -ar 8000 -c:a pcm_s16le greeting.wav)")

// ReadWAV reads a greeting: 16-bit mono PCM at 8 kHz.
func ReadWAV(b []byte) ([]int16, error) {
	if len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, ErrWAV
	}
	fmtOK := false
	for b = b[12:]; len(b) >= 8; {
		id, n := string(b[:4]), int(binary.LittleEndian.Uint32(b[4:]))
		b = b[8:]
		if n > len(b) {
			n = len(b)
		}
		switch id {
		case "fmt ":
			if n < 16 || binary.LittleEndian.Uint16(b[2:]) != 1 || binary.LittleEndian.Uint32(b[4:]) != Rate || binary.LittleEndian.Uint16(b[14:]) != 16 {
				return nil, ErrWAV
			}
			f := binary.LittleEndian.Uint16(b)
			fmtOK = f == 1 || f == 0xfffe
		case "data":
			if !fmtOK {
				return nil, ErrWAV
			}
			out := make([]int16, n/2)
			for i := range out {
				out[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
			}
			return out, nil
		}
		b = b[min(len(b), n+n%2):]
	}
	return nil, ErrWAV
}

// Greeting is the bundled greeting: three rising notes, then the beep. It
// has no words, so set a spoken one that says a message is being recorded.
func Greeting() []int16 {
	var out []int16
	for _, f := range []float64{523.25, 659.25, 783.99} {
		out = append(out, Tone{Freqs: []float64{f}, On: Rate * 35 / 100, Off: Rate / 20, Level: 0.15}.Samples(0, Rate*4/10)...)
	}
	return append(out, make([]int16, Rate*3/10)...)
}
