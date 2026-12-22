// SPDX-License-Identifier: AGPL-3.0-or-later

package audio

import (
	"math/rand/v2"
	"time"

	"github.com/pion/rtp"
)

// Stream is one outgoing RTP stream fed by several sources in turn: a
// person, a tone, another call. It renumbers packets so the listener hears
// one continuous stream, and keeps the gaps of lost packets, so the far
// end's jitter buffer sees the network as it is. Not safe for concurrent
// use.
type Stream struct {
	SSRC uint32

	started bool
	seq     uint16
	ts      uint32
	last    time.Time
	src     any
	srcSSRC uint32
	dSeq    uint16
	dTS     uint32
}

// NewStream starts a stream at random numbers, as RTP asks.
func NewStream() *Stream {
	return &Stream{SSRC: rand.Uint32(), seq: uint16(rand.Uint32() >> 17), ts: rand.Uint32() >> 1}
}

// resync starts a new run of packets: the next one follows the last sent,
// as far on in time as the clock says.
func (s *Stream) resync(now time.Time) (seq uint16, ts uint32) {
	gap := uint32(Frame)
	if s.started {
		if e := now.Sub(s.last); e > 20*time.Millisecond {
			gap = uint32(min(e, time.Hour) * Rate / time.Second)
		}
	}
	s.started = true
	return s.seq + 1, s.ts + gap
}

// Next renumbers h, a packet from src.
func (s *Stream) Next(src any, h *rtp.Header, now time.Time) {
	fresh := !s.started || s.src != src || s.srcSSRC != h.SSRC
	if !fresh {
		if d := int16(h.SequenceNumber + s.dSeq - s.seq); d < -500 || d > 500 {
			fresh = true
		}
	}
	if fresh {
		seq, ts := s.resync(now)
		s.src, s.srcSSRC, s.dSeq, s.dTS = src, h.SSRC, seq-h.SequenceNumber, ts-h.Timestamp
		h.Marker = true
	}
	h.SequenceNumber += s.dSeq
	h.Timestamp += s.dTS
	h.SSRC = s.SSRC
	if int16(h.SequenceNumber-s.seq) > 0 {
		s.seq, s.ts, s.last = h.SequenceNumber, h.Timestamp, now
	}
}

// Insert numbers a packet of our own (a dial-pad key) at timestamp ts, 0
// for the next free one, and returns the timestamp used.
func (s *Stream) Insert(h *rtp.Header, ts uint32, now time.Time) uint32 {
	seq, next := s.resync(now)
	if ts == 0 {
		ts = next
	}
	h.SequenceNumber, h.Timestamp, h.SSRC = seq, ts, s.SSRC
	s.seq, s.last, s.src = seq, now, nil
	s.ts = next
	return ts
}
