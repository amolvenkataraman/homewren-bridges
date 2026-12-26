// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"context"
	"errors"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"

	"homewren-bridges/phone/audio"
)

// Kinds of Event.
type Kind int

const (
	Ringing  Kind = iota // the far side rings
	Early                // its audio is up before it answered (an announcement, the network's own ringing)
	Answered             // it picked up, or we did
	Ended                // over; always the last event
)

// Event is something that happened to a call.
type Event struct {
	Kind   Kind
	Code   int    // Ended: the SIP status
	Reason string // Ended: the provider's words
	Far    bool   // Ended: by the other side
	cause  string // Ended: its Reason header (RFC 3326)
}

var q850RE = regexp.MustCompile(`(?i)\bQ\.850\s*;(?:.*;)?\s*cause=([0-9]+)`)

var longNumber = regexp.MustCompile(`\+?[0-9]{6,}`)

// q850 is the telephone network's cause in a Reason header, or 0.
func q850(cause string) int {
	if m := q850RE.FindStringSubmatch(cause); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// Leg is one call with the provider.
type Leg struct {
	Incoming bool
	Number   string // the other side, E.164; "" for a hidden number
	Events   chan Event

	line  *Line
	id    string // Call-ID
	med   *media
	key   []byte
	sdpID uint64
	codec atomic.Uint32

	onRTP atomic.Pointer[func(*rtp.Packet)]
	onKey atomic.Pointer[func(rune)]
	keyTS uint32

	mu        sync.Mutex
	state     int // 0 trying, 1 answered, 2 over
	version   int
	answer    []byte // our SDP answer, for a repeated INVITE
	theirs    *sdp
	seq       uint32
	localTag  string
	local     sip.Uri
	remote    sip.Header // To of requests we send
	fromTag   string     // the other side's tag
	target    sip.Uri
	routes    []string
	invite    *sip.Request // ours
	peer      string       // the provider's server this call is with
	since     time.Time    // up since
	unwritten bool         // the journal doesn't have it: the disk is full
	paid      bool         // the provider has, or may have, a call to end
	session   session
	final     chan int // incoming: what to answer
	ctx       context.Context
	cancel    context.CancelFunc

	acked chan struct{}
	gone  chan struct{}
	sent  atomic.Int64 // when audio last went out, unix ms
}

func (l *Line) newLeg(number, callID string) (*Leg, error) {
	g := &Leg{line: l, Number: number, id: callID, Events: make(chan Event, 16), key: newKey(), sdpID: rand.Uint64() >> 2,
		localTag: token(), seq: uint32(rand.IntN(10000) + 1), final: make(chan int, 1), acked: make(chan struct{}, 1), gone: make(chan struct{})}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	m, err := newMedia(l.cfg.RTPLow, l.cfg.RTPHigh, l.mediaOK, g.heard)
	if err != nil {
		return nil, err
	}
	g.med = m
	l.mu.Lock()
	l.legs[callID] = g
	l.mu.Unlock()
	return g, nil
}

// Codec is the call's codec: known from the start of an incoming call, and
// of one we placed once audio is up.
func (g *Leg) Codec() audio.Codec { return audio.Codec(g.codec.Load()) }

// OnRTP sets who gets the far side's audio.
func (g *Leg) OnRTP(f func(*rtp.Packet)) { g.onRTP.Store(&f) }

// OnKey sets who gets the far side's dial-pad keys.
func (g *Leg) OnKey(f func(rune)) { g.onKey.Store(&f) }

// Write sends audio from src to the far side.
func (g *Leg) Write(src any, p *rtp.Packet) {
	g.sent.Store(time.Now().UnixMilli())
	g.med.write(src, p)
}

// DTMF presses dial-pad keys.
func (g *Leg) DTMF(digits string) { go g.med.dtmf(digits) }

// Gone closes when the call is over.
func (g *Leg) Gone() <-chan struct{} { return g.gone }

// Received is how many packets of audio came from the far side.
func (g *Leg) Received() int { g.med.mu.Lock(); defer g.med.mu.Unlock(); return g.med.received }

func (g *Leg) heard(p *rtp.Packet) {
	if p.PayloadType == uint8(g.Codec()) {
		if f := g.onRTP.Load(); f != nil {
			(*f)(p)
		}
		return
	}
	g.med.mu.Lock()
	key := p.PayloadType != 0 && p.PayloadType == g.med.dtmfPT && len(p.Payload) >= 4 && p.Payload[0] < 16 && p.Timestamp != g.keyTS
	if key {
		g.keyTS = p.Timestamp
	}
	g.med.mu.Unlock()
	if f := g.onKey.Load(); key && f != nil {
		(*f)(rune("0123456789*#ABCD"[p.Payload[0]]))
	}
}

// up starts the audio with the other side's description.
func (g *Leg) up(d *sdp) error {
	if len(d.codecs) == 0 {
		return errNoCodec
	}
	if d.secure && d.key == nil || !d.secure && !g.line.cfg.Plaintext {
		return errNoCrypto
	}
	g.codec.Store(uint32(d.codecs[0]))
	return g.med.start(d, g.key)
}

// fill keeps something going out for as long as the call is up: it opens
// the router for the provider's audio and keeps it open, and no provider
// hangs up on us for silence.
func (g *Leg) fill() {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	silence := make([]byte, audio.Frame)
	for n := uint16(0); ; n++ {
		select {
		case <-g.gone:
			return
		case <-t.C:
		}
		if n%100 == 0 {
			g.writeAgain()
		}
		if time.Now().UnixMilli()-g.sent.Load() < 100 {
			continue
		}
		c := g.Codec()
		for i := range silence {
			silence[i] = c.Encode(0)
		}
		g.med.write(g, &rtp.Packet{Header: rtp.Header{SequenceNumber: n, Timestamp: uint32(n) * audio.Frame, PayloadType: uint8(c)}, Payload: silence})
		limit := 2 * time.Minute
		if g.med.held() {
			limit = 15 * time.Minute // on hold some say nothing at all
		}
		if g.med.quiet() > limit { // the provider is gone without a word
			g.Hangup()
			return
		}
	}
}

func (g *Leg) emit(e Event) {
	select {
	case g.Events <- e:
	default:
	}
}

// finish ends the call once. Unless the provider ended it, it is told, for
// as long as it takes.
func (g *Leg) finish(e Event) {
	g.mu.Lock()
	if g.state == 2 {
		g.mu.Unlock()
		return
	}
	g.state = 2
	tell, d := g.paid && !e.Far, g.dialog()
	g.mu.Unlock()
	if tell {
		g.line.end(d)
	}
	g.cancel()
	g.med.close()
	g.line.mu.Lock()
	delete(g.line.legs, g.id)
	g.line.mu.Unlock()
	close(g.gone)
	g.emit(e)
}

// dialog is what a BYE needs; g.mu is held.
func (g *Leg) dialog() Dialog {
	d := Dialog{ID: g.id, Number: g.Number, Local: g.local.String(), LocalTag: g.localTag, FarTag: g.fromTag, Target: g.target.String(),
		Routes: g.routes, Seq: g.seq, Peer: g.peer, Up: g.since}
	if to, ok := g.remote.(*sip.ToHeader); ok {
		d.Remote = to.Address.String()
	}
	return d
}

// owed writes the call down before it can cost anything: from here on it
// is ended at the provider, whatever happens to us. g.mu is held, so no
// hangup can overtake it.
func (g *Leg) owed() {
	g.paid, g.since = true, time.Now().UTC()
	g.write()
}

func (g *Leg) write() {
	err := g.line.cfg.Journal.Save(g.dialog())
	if err != nil && !g.unwritten {
		g.line.log.Printf("line %s: a call can't be written down (tried again while it lasts): %v", g.line.cfg.Name, err)
	}
	g.unwritten = err != nil
}

// writeAgain makes up for a write that failed.
func (g *Leg) writeAgain() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.unwritten && g.state == 1 {
		g.write()
	}
}

func (g *Leg) mine(r *sip.Request) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	t, _ := r.To().Params.Get("tag")
	return t == g.localTag
}

// --- calling out ---

// Dial calls a number. Its progress comes on Events.
func (l *Line) Dial(number string) (*Leg, error) {
	if ok, why := l.Status(); !ok {
		if why == ErrPassword.Error() {
			return nil, ErrPassword
		}
		return nil, errors.New(why)
	}
	g, err := l.newLeg(number, token())
	if err != nil {
		return nil, err
	}
	u := l.cfg.User
	if l.cfg.Trunk || u == "" {
		u = l.cfg.Number
	}
	g.local = sip.Uri{Scheme: "sip", User: u, Host: l.domain}
	to := sip.Uri{Scheme: "sip", User: number, Host: l.domain}
	g.target = to
	g.remote = &sip.ToHeader{Address: to, Params: sip.NewParams()}
	go g.dial()
	return g, nil
}

func (g *Leg) from() *sip.FromHeader {
	h := &sip.FromHeader{Address: g.local, Params: sip.NewParams()}
	h.Params.Add("tag", g.localTag)
	return h
}

func (g *Leg) dial() {
	l := g.line
	key, crypto := g.key, "1"
	if l.cfg.Plaintext {
		key = nil // the line is set to go without: SAVP would only fail
	}
	l.mu.Lock()
	ip := l.local
	l.mu.Unlock()
	body := writeSDP(g.sdpID, 1, ip, g.med.port(), ourCodecs, dtmfPT, key, crypto, "")
	secs, least := l.sessionTime()
	var auth *sip.Response
	for asked := false; ; {
		g.mu.Lock()
		if g.state != 0 {
			g.mu.Unlock()
			return
		}
		g.seq++
		r := l.request(sip.INVITE, g.target, g.from(), sip.HeaderClone(g.remote), g.id, g.seq)
		g.invite = r
		g.mu.Unlock()
		// Who is calling: providers look at one or another of these.
		r.AppendHeader(sip.NewHeader("P-Asserted-Identity", "<sip:"+l.cfg.Number+"@"+l.domain+">"))
		r.AppendHeader(sip.NewHeader("P-Preferred-Identity", "<sip:"+l.cfg.Number+"@"+l.domain+">"))
		r.AppendHeader(sip.NewHeader("Allow", allow))
		askSession(r, secs, least, "")
		r.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		r.SetBody(body)
		if auth != nil {
			if err := l.authorize(r, auth); err != nil {
				g.finish(Event{Kind: Ended, Code: 401, Reason: err.Error()})
				return
			}
		}
		res := g.tryInvite(r)
		if res == nil {
			return // over
		}
		if (res.StatusCode == 401 || res.StatusCode == 407) && !asked {
			auth, asked = res, true
			continue
		}
		if res.StatusCode == 422 { // it wants longer session timers
			if n, _ := strconv.Atoi(strings.TrimSpace(header(res, "Min-SE"))); n > secs && n <= 7200 {
				secs, least, auth, asked = n, n, nil, false
				continue
			}
		}
		e := Event{Kind: Ended, Code: res.StatusCode, Reason: strings.TrimSpace(res.Reason), Far: true}
		for _, h := range res.GetHeaders("Reason") {
			e.cause += h.Value() + "\n"
		}
		l.log.Printf("line %s: the phone company refused a call: %d %s", l.cfg.Name, e.Code, longNumber.ReplaceAllString(e.Reason, "…")) // never whom it was to
		g.finish(e)
		return
	}
}

// tryInvite sends one INVITE and sees it through: it returns a refusal, or
// nil when the call was answered or is over.
func (g *Leg) tryInvite(r *sip.Request) *sip.Response {
	l := g.line
	tx, err := l.send(context.Background(), r)
	if err != nil {
		g.finish(Event{Kind: Ended, Code: 503, Reason: "The provider can't be reached."})
		return nil
	}
	defer tx.Terminate()
	early, cancelled, heard := false, false, false
	settled := make(chan struct{})
	defer close(settled)
	over := g.ctx.Done()
	var giveUp <-chan time.Time
	for {
		select {
		case <-over:
			over = nil
			if heard {
				cancelled = true
				go g.cancelling(r, settled)
			}
			giveUp = time.After(70 * time.Second) // a 200 that crossed our CANCEL still has to be ended
		case <-giveUp:
			return nil
		case <-tx.Done():
			if heard && !cancelled { // the connection went while it rang: it may still be ringing there
				go g.cancelling(r, nil)
			}
			if !heard {
				g.line.deaf()
			}
			g.finish(Event{Kind: Ended, Code: 408, Reason: "The provider didn't answer."})
			return nil
		case res := <-tx.Responses():
			switch {
			case res.IsProvisional():
				if over == nil && !cancelled {
					cancelled = true
					go g.cancelling(r, settled)
				}
				heard = true
				if d, err := parseSDP(res.Body()); err == nil && !early {
					if err := g.up(d); err == nil {
						early = true
						go g.fill()
						g.emit(Event{Kind: Early})
					}
				} else if res.StatusCode >= 180 {
					g.emit(Event{Kind: Ringing})
				}
			case res.IsSuccess():
				g.established(res, early)
				go g.watch2xx(tx)
				select { // hold the transaction for repeats of the 200
				case <-tx.Done():
				case <-time.After(32 * time.Second):
				case <-g.gone:
				}
				return nil
			default:
				if over == nil {
					return nil
				}
				return res
			}
		}
	}
}

func (g *Leg) watch2xx(tx sip.ClientTransaction) {
	tx.OnRetransmission(func(res *sip.Response) {
		if res.IsSuccess() {
			g.ack()
		}
	})
}

// established records the dialog a 200 made, and acknowledges it.
func (g *Leg) established(res *sip.Response, early bool) {
	g.mu.Lock()
	if to := res.To(); to != nil {
		g.remote = sip.HeaderClone(to)
		g.fromTag, _ = to.Params.Get("tag")
	}
	if c := res.Contact(); c != nil {
		g.target = c.Address
	}
	g.peer = g.invite.Destination()
	g.session.update = lists(res, "Allow", "UPDATE")
	rr := res.GetHeaders("Record-Route")
	g.routes = nil
	for i := len(rr) - 1; i >= 0; i-- {
		g.routes = append(g.routes, rr[i].Value())
	}
	g.owed()
	dead := g.state == 2
	if !dead {
		g.state = 1
	}
	d0 := g.dialog()
	g.mu.Unlock()
	g.ack()
	if dead { // it answered as we gave up
		g.line.end(d0)
		return
	}
	g.setSession(header(res, "Session-Expires", "x"), "uac")
	d, err := parseSDP(res.Body())
	if err == nil {
		err = g.up(d)
	} else if early && len(res.Body()) == 0 {
		err = nil
	}
	if err != nil {
		g.line.log.Printf("line %s: the provider's answer can't be used: %v", g.line.cfg.Name, err)
		g.finish(Event{Kind: Ended, Code: 488, Reason: "The call couldn't be encrypted, so it was dropped."})
		return
	}
	if !early {
		go g.fill()
	}
	g.emit(Event{Kind: Answered})
}

// inDialog builds a request inside the call.
func (g *Leg) inDialog(m sip.RequestMethod, seq uint32) *sip.Request {
	r := g.line.request(m, g.target, g.from(), sip.HeaderClone(g.remote), g.id, seq)
	for _, v := range g.routes {
		r.AppendHeader(sip.NewHeader("Route", v))
	}
	return r
}

func (g *Leg) ack() {
	g.mu.Lock()
	r := g.inDialog(sip.ACK, g.invite.CSeq().SeqNo)
	g.mu.Unlock()
	g.line.cl.WriteRequest(r, g.line.via)
}

// cancelling takes back an INVITE that rings, until the provider confirms
// it, the call is settled, or no phone would ring any longer.
func (g *Leg) cancelling(inv *sip.Request, settled <-chan struct{}) {
	end := time.Now().Add(90 * time.Second)
	for wait := time.Second; time.Now().Before(end); wait = min(2*wait, 10*time.Second) {
		if g.sendCancel(inv) {
			return
		}
		select {
		case <-settled:
			return
		case <-g.line.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (g *Leg) sendCancel(inv *sip.Request) bool {
	r := sip.NewRequest(sip.CANCEL, inv.Recipient)
	r.AppendHeader(sip.HeaderClone(inv.Via()))
	r.AppendHeader(sip.HeaderClone(inv.From()))
	r.AppendHeader(sip.HeaderClone(inv.To()))
	r.AppendHeader(sip.HeaderClone(inv.CallID()))
	r.AppendHeader(&sip.CSeqHeader{SeqNo: inv.CSeq().SeqNo, MethodName: sip.CANCEL})
	mf := sip.MaxForwardsHeader(70)
	r.AppendHeader(&mf)
	r.SetTransport(inv.Transport())
	r.SetDestination(inv.Destination())
	r.Laddr = inv.Laddr
	r.SetBody(nil)
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	res, err := g.line.cl.Do(ctx, r, noChange)
	return err == nil && res.StatusCode < 500
}

// Hangup ends the call from our side: cancel, refuse or bye.
func (g *Leg) Hangup() {
	g.mu.Lock()
	st, in := g.state, g.Incoming
	g.mu.Unlock()
	switch {
	case st == 2:
	case st == 1:
		g.finish(Event{Kind: Ended, Code: 200})
	case in:
		g.Reject(480)
	default:
		g.finish(Event{Kind: Ended, Code: 487}) // tryInvite cancels it
	}
}

// --- being called ---

// Answer picks up.
func (g *Leg) Answer() { g.settle(200) }

// Reject refuses: 486 busy, 603 declined, 480 not available.
func (g *Leg) Reject(code int) { g.settle(code) }

func (g *Leg) settle(code int) {
	select {
	case g.final <- code:
	default:
	}
}

// accept runs an incoming call until it is answered or over. sipgo ends
// the transaction when it returns.
func (g *Leg) accept(r *sip.Request, tx sip.ServerTransaction) {
	l := g.line
	g.mu.Lock()
	g.local = r.To().Address
	g.fromTag, _ = r.From().Params.Get("tag")
	h := r.From().AsTo()
	g.remote = &h
	g.target = r.Contact().Address
	g.peer = r.Source()
	for _, rr := range r.GetHeaders("Record-Route") {
		g.routes = append(g.routes, rr.Value())
	}
	g.mu.Unlock()
	cancelled := make(chan struct{})
	var once sync.Once
	tx.OnCancel(func(*sip.Request) { once.Do(func() { close(cancelled) }) })

	var agreed []sip.Header // on every 200: the session timer
	reply := func(code int, reason string, body []byte) error {
		res := sip.NewResponseFromRequest(r, code, reason, body)
		res.To().Params.Add("tag", g.localTag)
		res.AppendHeader(l.contact())
		if body != nil {
			res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
			for _, h := range agreed {
				res.AppendHeader(h)
			}
		}
		return tx.Respond(res)
	}
	if c := pick(g.theirs.codecs); c != nil {
		g.codec.Store(uint32(c[0])) // so the household's side can start with it
	}
	reply(180, "Ringing", nil)
	go l.OnCall(g)
	var code int
	select {
	case code = <-g.final:
	case <-cancelled:
		g.finish(Event{Kind: Ended, Code: 487, Far: true})
		return
	case <-tx.Done():
		g.finish(Event{Kind: Ended, Code: 487, Far: true})
		return
	case <-time.After(5 * time.Minute):
		code = 480
	}
	if code != 200 {
		reply(code, map[int]string{486: "Busy Here", 603: "Decline", 480: "Temporarily Unavailable"}[code], nil)
		g.finish(Event{Kind: Ended, Code: code})
		return
	}
	d := g.theirs
	d.codecs = pick(d.codecs)
	if err := g.up(d); err != nil {
		reply(488, "Not Acceptable Here", nil)
		g.finish(Event{Kind: Ended, Code: 488, Reason: err.Error()})
		return
	}
	body := g.describe(d)
	g.mu.Lock()
	if g.state != 0 {
		g.mu.Unlock()
		return
	}
	g.state, g.answer = 1, body
	g.owed()
	g.mu.Unlock()
	timer := sip.NewResponseFromRequest(r, 200, "OK", nil)
	g.answerSession(r, timer)
	for _, n := range []string{"Supported", "Session-Expires", "Require"} {
		agreed = append(agreed, timer.GetHeaders(n)...)
	}
	agreed = append(agreed, sip.NewHeader("Allow", allow))
	if reply(200, "OK", body) != nil {
		g.finish(Event{Kind: Ended, Code: 487})
		return
	}
	go g.fill()
	g.emit(Event{Kind: Answered})
	for wait := sip.T1; ; wait = min(2*wait, sip.T2) { // until the ACK
		select {
		case <-g.acked:
			return
		case <-g.gone:
			return
		case <-time.After(wait):
			if wait >= sip.T2 && g.med.quiet() > 30*time.Second {
				return
			}
			reply(200, "OK", body)
		}
	}
}

// pick chooses one codec: ours first.
func pick(theirs []audio.Codec) []audio.Codec {
	for _, c := range ourCodecs {
		for _, t := range theirs {
			if c == t {
				return []audio.Codec{c}
			}
		}
	}
	return nil
}

func (g *Leg) describe(d *sdp) []byte {
	var key []byte
	if d.secure {
		key = g.key
	}
	g.line.mu.Lock()
	ip := g.line.local
	g.line.mu.Unlock()
	g.mu.Lock()
	g.version++
	v := g.version
	g.mu.Unlock()
	return writeSDP(g.sdpID, v+1, ip, g.med.port(), []audio.Codec{g.Codec()}, d.dtmf, key, d.tag, answerDir(d.dir))
}

// reinvite answers a change inside the call: a session refresh, a new
// address for the audio, or hold. The codec stays.
func (g *Leg) reinvite(r *sip.Request, tx sip.ServerTransaction) {
	l := g.line
	if !g.mine(r) || g.Codec() > 8 {
		l.respond(r, tx, 482, "Loop Detected")
		return
	}
	var body []byte
	if len(r.Body()) > 0 {
		d, err := parseSDP(r.Body())
		if err == nil {
			same := false
			for _, c := range d.codecs {
				same = same || c == g.Codec()
			}
			if !same {
				err = errNoCodec
			} else {
				d.codecs = []audio.Codec{g.Codec()}
				err = g.up(d)
			}
		}
		if err != nil {
			l.respond(r, tx, 488, "Not Acceptable Here")
			return
		}
		body = g.describe(d)
	} else if r.IsInvite() { // they want our offer again
		body = g.offer()
	}
	if c := r.Contact(); c != nil {
		g.mu.Lock()
		g.target = c.Address
		g.mu.Unlock()
	}
	res := sip.NewResponseFromRequest(r, 200, "OK", body)
	res.AppendHeader(l.contact())
	if body != nil {
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	}
	g.answerSession(r, res)
	tx.Respond(res)
	if r.IsInvite() {
		select {
		case <-g.acked:
		case <-g.gone:
		case <-time.After(5 * time.Second):
		}
	}
}

const allow = "INVITE, ACK, CANCEL, BYE, UPDATE, OPTIONS, INFO"

func noChange(*sipgo.Client, *sip.Request) error { return nil }

// telnyxCode is Telnyx's own word at the end of a refusal's reason, such as
// "Connection has no Outbound Profile assigned D38": the status alone (403
// for most of them) doesn't say what to do.
var telnyxCode = regexp.MustCompile(`\bD([0-9]{1,2})$`)

// telnyxWhy explains those an owner can do something about, or that another
// status would explain wrongly (support.telnyx.com, "Telnyx SIP Response Codes").
var telnyxWhy = map[string]string{
	"1": tooMany, "2": tooMany, "3": tooMany, "22": tooMany,
	"7": spent, "39": spent, "24": "The phone company refused the call: it costs more a minute than the most your outbound voice profile allows.",
	"13": "The phone company refused the call: calls to that country aren't turned on. Add it to your outbound voice profile there.",
	"15": noProfile, "38": noProfile,
	"16": "The phone company refused the call: this line's SIP connection is turned off there.",
	"17": noAccount, "18": noAccount, "19": noAccount,
	"35": notYours, "49": notYours, "51": notYours, "63": notYours, "64": notYours,
	"60": "The phone company only lets this account call numbers that are verified there. New accounts often start that way: raise the account's level.",
	"66": "The phone company refused the call: this number was called too often today.",
}

const (
	tooMany   = "The phone company refused the call: too many calls at once for this account."
	spent     = "The phone company refused the call: today's spending limit is reached."
	noProfile = "The phone company refused the call: this line has no working outbound voice profile there. Give its connection one."
	noAccount = "The phone company account is turned off or out of money."
	notYours  = "The phone company refused the call: it doesn't accept this line's number as the caller. Check that the number belongs to the account and is ready."
)

// Why puts a failed call into words for the caller. state is what the call
// ends as: busy, no_answer, refused or failed.
func (e Event) Why() (state, reason string) {
	if m := telnyxCode.FindStringSubmatch(e.Reason); m != nil && telnyxWhy[m[1]] != "" {
		return "failed", telnyxWhy[m[1]]
	}
	if e.Code == 603 && (strings.EqualFold(e.Reason, "Network Blocked") || strings.Contains(e.cause, "v=analytics")) {
		return "failed", "A phone company on the way blocked the call as possible spam. They never saw it."
	}
	// The network's own cause (Q.850) says more than the status it was given.
	switch q850(e.cause) {
	case 17:
		return "busy", ""
	case 18, 19:
		return "no_answer", ""
	case 21:
		if e.Code != 403 && e.Code != 603 || telnyxCode.MatchString(e.Reason) {
			break
		}
		return "refused", "They declined the call."
	case 1, 22, 28:
		return "failed", "This number isn't in service."
	}
	switch e.Code {
	case 486, 600:
		return "busy", ""
	case 480, 408, 487:
		if e.Code == 408 && !e.Far {
			return "failed", "The phone company didn't answer. Try again in a minute."
		}
		return "no_answer", ""
	case 603, 607, 608:
		return "refused", "They declined the call."
	case 404, 410, 484, 604:
		return "failed", "This number isn't in service."
	case 401, 407:
		return "failed", "The phone company refused this line's password."
	case 402:
		return "failed", "The phone company account is out of money."
	case 403:
		return "failed", "The phone company refused the call. The line may not be allowed to call this number, or the account needs attention."
	case 488, 606:
		if e.Reason != "" && strings.Contains(e.Reason, "encrypted") {
			return "failed", e.Reason
		}
		return "failed", "The phone company and this server don't agree on audio settings (encryption, or codecs)."
	case 500, 502, 503, 504:
		return "failed", "The phone company has a problem right now. Try again in a minute."
	}
	return "failed", "The call didn't go through."
}
