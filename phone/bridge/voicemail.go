// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"

	"homewren-bridges/phone/audio"
	"homewren-bridges/phone/hfcp"
)

// voicemail answers a call nobody took: greeting, beep, recording. The
// recording goes to disk as it is made (0600), and is posted from there, so
// neither a crash nor an absent server loses it. Only this ever records.
type voicemail struct {
	l     *line
	codec audio.Codec
	intro []byte // greeting and beep, encoded
	at    int    // how much of it has played
	max   time.Duration
	quiet time.Duration

	mu      sync.Mutex
	note    note
	f       *os.File
	begun   time.Time // when recording started
	loud    time.Time // when something was last said
	first   uint32    // RTP timestamp of the recording's start
	samples int
	stop    bool // "#"
	closed  bool
}

// note goes with a recording on disk.
type note struct {
	ID     string    `json:"id"`
	Number string    `json:"number"`
	Line   string    `json:"line"`
	Call   string    `json:"call,omitempty"` // the missed call; none when the server was away
	At     time.Time `json:"at"`
}

func randomID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func newVoicemail(l *line, number, call string, codec audio.Codec, greeting []int16) *voicemail {
	v := &voicemail{l: l, codec: codec, max: time.Duration(l.Voicemail.Max), quiet: time.Duration(l.Voicemail.Silence)}
	all := make([]int16, audio.Rate/2) // the line takes a moment to open
	all = append(append(all, greeting...), audio.Beep.Samples(0, audio.Beep.On+audio.Beep.Off)...)
	v.intro = codec.EncodeAll(all)
	v.note = note{ID: call, Number: number, Line: l.ID, Call: call, At: time.Now().UTC()}
	if call == "" {
		v.note.ID = "x_" + randomID()
	}
	return v
}

func (l *line) greetingFile() string {
	return filepath.Join(l.b.cfg.StateDir, "greeting-"+l.ID+".wav")
}

// currentGreeting is what the owner sent, else the config's, else tones.
func (l *line) currentGreeting() ([]int16, error) {
	if b, err := os.ReadFile(l.greetingFile()); err == nil {
		return audio.ReadWAV(b)
	}
	return l.greeting()
}

func (l *line) setGreeting(wav []byte) error {
	s, err := audio.ReadWAV(wav)
	if err != nil {
		return err
	}
	if len(s) > 60*audio.Rate || len(s) < audio.Rate/2 {
		return errors.New("a greeting is between half a second and a minute long")
	}
	return writeSynced(l.greetingFile(), wav)
}

// play is the next 20 ms of greeting, or nil once it records.
func (v *voicemail) play() []byte {
	if v.at >= len(v.intro) {
		return nil
	}
	b := make([]byte, audio.Frame)
	for i := range b {
		b[i] = v.codec.Encode(0)
	}
	v.at += copy(b, v.intro[v.at:])
	if v.at >= len(v.intro) {
		v.mu.Lock()
		v.begun, v.loud = time.Now(), time.Now()
		v.mu.Unlock()
	}
	return b
}

func (v *voicemail) path(ext string) string { return filepath.Join(v.l.b.spool, v.note.ID+ext) }

const said = 0.004 // louder than this is someone talking, not the line's noise

// heard records a packet.
func (v *voicemail) heard(p *rtp.Packet) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.begun.IsZero() || v.closed || v.stop {
		return
	}
	if v.f == nil {
		if err := v.open(); err != nil {
			v.closed = true
			v.l.b.log.Printf("line %s: a voicemail can't be written: %v", v.l.ID, err)
			return
		}
		v.first = p.Timestamp
	}
	at := int(int32(p.Timestamp - v.first))
	if at < 0 || at > v.samples+30*audio.Rate { // another stream: carry on where we are
		v.first, at = p.Timestamp-uint32(v.samples), v.samples
	}
	s := v.codec.DecodeAll(p.Payload)
	b := make([]byte, 2*len(s))
	for i, x := range s {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(x))
	}
	if _, err := v.f.WriteAt(b, int64(2*at)); err != nil { // a lost packet leaves a silent gap
		v.l.b.log.Printf("line %s: recording a voicemail: %v", v.l.ID, err)
	}
	v.samples = max(v.samples, at+len(s))
	if audio.Level(s) > said {
		v.loud = time.Now()
	}
}

func (v *voicemail) open() error {
	n, _ := json.Marshal(v.note)
	err := writeSynced(v.path(".json"), n)
	if err == nil {
		v.f, err = os.OpenFile(v.path(".part"), os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o600)
	}
	return err
}

func (v *voicemail) key(k rune) {
	v.mu.Lock()
	v.stop = v.stop || k == '#' && !v.begun.IsZero()
	v.mu.Unlock()
}

// done: time to hang up.
func (v *voicemail) done(now time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return !v.begun.IsZero() && (v.stop || v.closed || now.Sub(v.begun) > v.max || now.Sub(v.loud) > v.quiet)
}

// drop throws the recording away: someone picked up.
func (v *voicemail) drop() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	if v.f != nil {
		v.f.Close()
	}
	v.l.b.discard(v.note.ID)
}

func (b *Bridge) discard(id string) {
	for _, ext := range []string{".part", ".wav", ".json"} {
		os.Remove(filepath.Join(b.spool, id+ext))
	}
}

// finish turns the recording into a WAV file ready to post.
func (v *voicemail) finish() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed || v.f == nil {
		return nil
	}
	v.closed = true
	v.f.Close()
	return v.l.b.seal(v.note.ID)
}

const shortest = audio.Rate * 3 / 2 // under 1.5 s nobody said anything

// seal makes <id>.wav from <id>.part, or drops it when there is nothing in it.
func (b *Bridge) seal(id string) error {
	path := filepath.Join(b.spool, id)
	raw, err := os.ReadFile(path + ".part")
	if err != nil {
		return err
	}
	s := make([]int16, len(raw)/2)
	for i := range s {
		s[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	last := 0
	for i := 0; i < len(s); i += audio.Frame {
		if audio.Level(s[i:min(len(s), i+audio.Frame)]) > said {
			last = i + audio.Frame
		}
	}
	if last < shortest {
		b.discard(id)
		return nil
	}
	s = s[:min(len(s), last+audio.Rate/2)] // the silence that ended it isn't part of the message
	if err := writeSynced(path+".wav", audio.WAV(s)); err != nil {
		return err
	}
	return os.Remove(path + ".part")
}

// savePartial finishes recordings a crash cut short.
func (b *Bridge) savePartial() {
	parts, _ := filepath.Glob(filepath.Join(b.spool, "*.part"))
	for _, p := range parts {
		if err := b.seal(strings.TrimSuffix(filepath.Base(p), ".part")); err != nil {
			b.log.Printf("saving a voicemail cut short: %v", err)
		}
	}
}

func (b *Bridge) kickVoicemail() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

const voicemailTries = 72 * time.Hour

// voicemailLoop posts finished recordings, trying until the server has them.
// One the server refuses is tried once an hour for voicemailTries, then put
// aside: nothing is deleted.
func (b *Bridge) voicemailLoop(ctx context.Context) error {
	refused := map[string]time.Time{} // when it was last tried
	for {
		wavs, _ := filepath.Glob(filepath.Join(b.spool, "*.wav"))
		left := false
		for _, w := range wavs {
			if at, ok := refused[w]; ok && time.Since(at) < b.short(time.Hour) {
				left = true
				continue
			}
			if err := b.postVoicemail(ctx, strings.TrimSuffix(filepath.Base(w), ".wav")); err != nil && ctx.Err() == nil {
				b.log.Printf("posting a voicemail (kept, tried again): %v", err)
				left = true
				if permanent(err) {
					refused[w] = time.Now()
					aside := strings.TrimSuffix(w, ".wav") + ".refused"
					if fi, serr := os.Stat(w); serr == nil && time.Since(fi.ModTime()) > voicemailTries && os.Rename(w, aside) == nil {
						delete(refused, w)
						b.log.Printf("a voicemail the server keeps refusing is put aside: %s", aside)
						continue
					}
					b.note("vm:"+filepath.Base(w), "A voicemail can't be brought over: the server refused it ("+err.Error()+"). It is kept on the bridge's computer as "+w+" and tried again for three days. After that its name ends in .refused; it is an ordinary WAV file.")
				}
			}
		}
		var again <-chan time.Time
		if left {
			again = time.After(b.short(20 * time.Second))
		}
		select {
		case <-b.kick:
		case <-again:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (b *Bridge) postVoicemail(ctx context.Context, id string) error {
	path := filepath.Join(b.spool, id)
	wav, err := os.ReadFile(path + ".wav")
	if err != nil {
		return err
	}
	var n note
	j, err := os.ReadFile(path + ".json")
	if err == nil {
		err = json.Unmarshal(j, &n)
	}
	if err != nil {
		return err
	}
	conv, err := b.portal(ctx, n.Number, "")
	if err != nil {
		return err
	}
	f, err := b.hfcp.Upload(ctx, wav, "audio/wav")
	if err != nil {
		return err
	}
	in := hfcp.SendInput{Txn: "vm:" + id, Type: "msg.file", Files: []hfcp.FileRef{{ID: f.ID, Name: "Voicemail " + n.At.Format("2006-01-02 15.04") + ".wav", Mime: "audio/wav"}},
		Origin: &hfcp.Origin{Net: Net, RemoteID: "vm:" + id, RemoteFrom: n.Number, Line: n.Line}, Sent: &n.At}
	if n.Call != "" {
		in.Voicemail = &hfcp.Voicemail{Call: n.Call, Seconds: int(math.Ceil(float64(len(wav)-44) / 2 / audio.Rate))}
	}
	send := func() error {
		return b.hfcp.Do(ctx, "POST", "/conversations/"+url.PathEscape(conv)+"/messages", addrOf(n.Number), in, nil)
	}
	err = send()
	if b.portalGone(n.Number, err) {
		if conv, err = b.portal(ctx, n.Number, ""); err != nil {
			return err
		}
		err = send()
	}
	if in.Voicemail != nil && (hfcp.IsCode(err, "bad_request") || hfcp.IsCode(err, "not_found")) {
		b.log.Printf("posting a voicemail without its call: %v", err)
		in.Voicemail = nil
		err = send()
	}
	if hfcp.IsCode(err, "conflict.txn") { // it is there already
		err = nil
	}
	if err == nil {
		b.discard(id)
	}
	return err
}

// writeSynced writes a private file that is whole and on disk, or not there.
func writeSynced(path string, b []byte) error {
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
