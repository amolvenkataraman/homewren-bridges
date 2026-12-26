// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"homewren-bridges/phone/audio"
)

// suite is the one SRTP suite this bridge uses: the one every provider has.
const suite = "AES_CM_128_HMAC_SHA1_80"

const dtmfPT = 101 // telephone-event, in our offers

// sdp is the part of a session description a phone call needs.
type sdp struct {
	addr   netip.AddrPort // where the other side wants audio
	secure bool           // RTP/SAVP
	key    []byte         // its SDES master key and salt
	tag    string         // its crypto line's tag
	codecs []audio.Codec
	dtmf   uint8  // its telephone-event payload type, 0 for none
	dir    string // sendonly, recvonly, inactive; "" is both ways
}

var (
	errNoAudio  = errors.New("no usable audio in the call")
	errNoCodec  = errors.New("no shared audio codec (this bridge speaks PCMU and PCMA)")
	errNoCrypto = errors.New("the audio isn't encrypted with " + suite)
)

func parseSDP(b []byte) (*sdp, error) {
	d := &sdp{}
	var host string
	var pts []string
	in, port := false, 0 // in the audio section
	names := map[string]string{}
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if len(ln) < 2 || ln[1] != '=' {
			continue
		}
		v := ln[2:]
		switch ln[0] {
		case 'm':
			if in {
				in = false
				continue
			}
			f := strings.Fields(v)
			if port != 0 || len(f) < 4 || f[0] != "audio" {
				in = false
				continue
			}
			port, _ = strconv.Atoi(strings.SplitN(f[1], "/", 2)[0])
			switch f[2] {
			case "RTP/SAVP", "RTP/SAVPF":
				d.secure = true
			case "RTP/AVP", "RTP/AVPF":
			default:
				return nil, errNoAudio
			}
			in, pts = true, f[3:]
		case 'c':
			if f := strings.Fields(v); len(f) == 3 && (host == "" || in) {
				host = strings.SplitN(f[2], "/", 2)[0]
			}
		case 'a':
			switch v { // for the whole call before the audio section, or in it
			case "sendonly", "recvonly", "inactive":
				if in || port == 0 {
					d.dir = v
				}
			case "sendrecv":
				if in {
					d.dir = ""
				}
			}
			if !in {
				continue
			}
			if r, ok := strings.CutPrefix(v, "rtpmap:"); ok {
				if pt, enc, ok := strings.Cut(r, " "); ok {
					names[pt] = strings.ToUpper(enc)
				}
			}
			if r, ok := strings.CutPrefix(v, "crypto:"); ok && d.key == nil {
				f := strings.Fields(r)
				if len(f) < 3 || f[1] != suite {
					continue
				}
				inline, _, _ := strings.Cut(strings.TrimPrefix(f[2], "inline:"), "|")
				k, err := base64.StdEncoding.DecodeString(inline)
				if err == nil && len(k) == 30 {
					d.key, d.tag = k, f[0]
				}
			}
		}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || port <= 0 || port > 65535 {
		return nil, errNoAudio
	}
	d.addr = netip.AddrPortFrom(ip.Unmap(), uint16(port))
	if ip.IsUnspecified() { // the old way to say hold
		d.dir = "inactive"
	}
	for _, pt := range pts {
		n := names[pt]
		switch {
		case pt == "0":
			d.codecs = append(d.codecs, audio.PCMU)
		case pt == "8":
			d.codecs = append(d.codecs, audio.PCMA)
		case strings.HasPrefix(n, "TELEPHONE-EVENT/8000") && d.dtmf == 0:
			x, _ := strconv.Atoi(pt)
			d.dtmf = uint8(x)
		}
	}
	if len(d.codecs) == 0 {
		return nil, errNoCodec
	}
	return d, nil
}

// newKey is a fresh SDES master key and salt.
func newKey() []byte {
	k := make([]byte, 30)
	rand.Read(k)
	return k
}

// answerDir is our side of their direction (RFC 3264 §6.1).
func answerDir(theirs string) string {
	switch theirs {
	case "sendonly":
		return "recvonly"
	case "recvonly":
		return "sendonly"
	}
	return theirs
}

// writeSDP describes our side. codecs is what we offer, or the one we chose.
func writeSDP(id uint64, version int, ip netip.Addr, port int, codecs []audio.Codec, dtmf uint8, key []byte, tag, dir string) []byte {
	var b strings.Builder
	fam := "IP4"
	if ip.Is6() {
		fam = "IP6"
	}
	profile := "RTP/AVP"
	if key != nil {
		profile = "RTP/SAVP"
	}
	fmt.Fprintf(&b, "v=0\r\no=- %d %d IN %s %s\r\ns=-\r\nc=IN %s %s\r\nt=0 0\r\nm=audio %d %s", id, version, fam, ip, fam, ip, port, profile)
	for _, c := range codecs {
		fmt.Fprintf(&b, " %d", c)
	}
	if dtmf != 0 {
		fmt.Fprintf(&b, " %d", dtmf)
	}
	b.WriteString("\r\n")
	if key != nil {
		fmt.Fprintf(&b, "a=crypto:%s %s inline:%s\r\n", tag, suite, base64.StdEncoding.EncodeToString(key))
	}
	for _, c := range codecs {
		fmt.Fprintf(&b, "a=rtpmap:%d %s/8000\r\n", c, c)
	}
	if dtmf != 0 {
		fmt.Fprintf(&b, "a=rtpmap:%d telephone-event/8000\r\na=fmtp:%d 0-15\r\n", dtmf, dtmf)
	}
	if dir == "" {
		dir = "sendrecv"
	}
	b.WriteString("a=ptime:20\r\na=" + dir + "\r\n")
	return []byte(b.String())
}
