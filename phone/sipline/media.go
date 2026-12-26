// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"

	"homewren-bridges/phone/audio"
)

// media is one call's audio with the provider: a UDP socket, SRTP, and
// symmetric RTP, so it works behind a home router with nothing forwarded.
// We send first (which opens the router), and send to wherever the
// provider's audio really comes from, if that is an address of the
// provider's.
type media struct {
	begun   time.Time
	hold    bool // they said they won't listen, or won't talk
	conn    *net.UDPConn
	allowed func(netip.Addr) bool

	mu      sync.Mutex
	out     *audio.Stream
	enc     *srtp.Context
	dec     *srtp.Context
	secure  bool
	theirs  []byte // the key dec was made with
	remote  netip.AddrPort
	said    netip.AddrPort // where its last description said to send
	heardAt time.Time      // last good packet from remote
	latched bool
	dtmfPT  uint8
	keys    sync.Mutex // one dial-pad key at a time
	keying  bool

	onRTP  func(*rtp.Packet)
	closed chan struct{}
	once   sync.Once

	received, refused int // packets, for tests and the log
}

func newMedia(lo, hi int, allowed func(netip.Addr) bool, onRTP func(*rtp.Packet)) (*media, error) {
	var conn *net.UDPConn
	err := errors.New("no free RTP port")
	if lo == 0 {
		conn, err = net.ListenUDP("udp4", &net.UDPAddr{})
	} else {
		for p := lo; p <= hi && conn == nil; p += 2 {
			conn, err = net.ListenUDP("udp4", &net.UDPAddr{Port: p})
		}
	}
	if err != nil {
		return nil, err
	}
	m := &media{begun: time.Now(), conn: conn, allowed: allowed, onRTP: onRTP, out: audio.NewStream(), closed: make(chan struct{})}
	go m.read()
	return m, nil
}

func (m *media) port() int { return m.conn.LocalAddr().(*net.UDPAddr).Port }

// start sets where to send and the keys. Calling it again (a re-INVITE)
// changes only what changed.
func (m *media) start(d *sdp, ours []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dtmfPT = d.dtmf
	if d.secure {
		if m.enc == nil {
			c, err := srtp.CreateContext(ours[:16], ours[16:], srtp.ProtectionProfileAes128CmHmacSha1_80)
			if err != nil {
				return err
			}
			m.enc = c
		}
		if string(m.theirs) != string(d.key) {
			// A packet is played once: a copy sent again later is dropped.
			c, err := srtp.CreateContext(d.key[:16], d.key[16:], srtp.ProtectionProfileAes128CmHmacSha1_80, srtp.SRTPReplayProtection(1024))
			if err != nil {
				return err
			}
			m.dec, m.theirs = c, d.key
		}
	}
	m.secure = d.secure
	// A new address in a re-INVITE: go there at once. Behind a router its
	// audio can't reach us until we have sent there.
	m.hold = d.dir == "sendonly" || d.dir == "inactive"
	if d.addr.Addr().IsUnspecified() {
		return nil // on hold: nowhere to send
	}
	if !m.latched || d.addr != m.said {
		m.remote, m.latched = d.addr, false
	}
	m.said = d.addr
	return nil
}

func (m *media) read() {
	buf := make([]byte, 2048)
	for {
		n, from, err := m.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			select {
			case <-m.closed:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue // an ICMP error for a packet we sent: the far side isn't up yet
		}
		if pkt := m.accept(buf[:n], netip.AddrPortFrom(from.Addr().Unmap(), from.Port())); pkt != nil {
			m.onRTP(pkt)
		}
	}
}

// accept checks a packet and, when it proves to be the provider's, sends
// our audio to where it came from.
func (m *media) accept(b []byte, from netip.AddrPort) *rtp.Packet {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(b) < 12 || b[0]>>6 != 2 || !m.remote.IsValid() || (from.Addr() != m.remote.Addr() && !m.allowed(from.Addr())) {
		m.refused++
		return nil
	}
	if m.secure {
		p, err := m.dec.DecryptRTP(nil, b, nil)
		if err != nil {
			m.refused++
			return nil
		}
		b = p
	} else if m.latched && from != m.remote && time.Since(m.heardAt) < time.Second {
		m.refused++ // unproven, and the real one is still talking
		return nil
	}
	pkt := &rtp.Packet{}
	if pkt.Unmarshal(append([]byte(nil), b...)) != nil {
		m.refused++
		return nil
	}
	m.remote, m.latched, m.heardAt = from, true, time.Now()
	m.received++
	return pkt
}

func (m *media) send(h *rtp.Header, payload []byte) {
	if !m.remote.IsValid() || m.secure && m.enc == nil {
		return
	}
	h.Version = 2
	b, err := (&rtp.Packet{Header: *h, Payload: payload}).Marshal()
	if err == nil && m.secure {
		b, err = m.enc.EncryptRTP(nil, b, nil)
	}
	if err == nil {
		m.conn.WriteToUDPAddrPort(b, m.remote)
	}
}

// write sends a packet of audio from src.
func (m *media) write(src any, pkt *rtp.Packet) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.keying {
		return // a key is sounding: it replaces the voice
	}
	h := rtp.Header{SequenceNumber: pkt.SequenceNumber, Timestamp: pkt.Timestamp, SSRC: pkt.SSRC, Marker: pkt.Marker, PayloadType: pkt.PayloadType}
	m.out.Next(src, &h, time.Now())
	m.send(&h, pkt.Payload)
}

// dtmf sends dial-pad keys (RFC 4733): 120 ms each, 80 ms apart.
func (m *media) dtmf(digits string) {
	m.keys.Lock()
	defer m.keys.Unlock()
	for _, d := range digits {
		ev := strings.IndexRune("0123456789*#ABCD", d)
		if ev < 0 {
			continue
		}
		m.mu.Lock()
		pt := m.dtmfPT
		m.keying = pt != 0
		m.mu.Unlock()
		if pt == 0 {
			return
		}
		var ts uint32
		for i := range 8 {
			p := []byte{byte(ev), 10, 0, 0}
			if i >= 5 {
				p[1] |= 0x80 // the end, three times
			}
			binary.BigEndian.PutUint16(p[2:], uint16(min(i+1, 6)*audio.Frame))
			m.mu.Lock()
			h := rtp.Header{PayloadType: pt, Marker: i == 0}
			ts = m.out.Insert(&h, ts, time.Now())
			m.send(&h, p)
			m.mu.Unlock()
			if i < 5 {
				time.Sleep(20 * time.Millisecond)
			}
		}
		m.mu.Lock()
		m.keying = false
		m.mu.Unlock()
		select {
		case <-m.closed:
			return
		case <-time.After(80 * time.Millisecond):
		}
	}
}

func (m *media) close() {
	m.once.Do(func() { close(m.closed); m.conn.Close() })
}

// quiet is how long ago the provider last sent audio.
func (m *media) quiet() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.heardAt.IsZero() {
		return time.Since(m.begun)
	}
	return time.Since(m.heardAt)
}

// held: the provider has put us on hold.
func (m *media) held() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.hold }
