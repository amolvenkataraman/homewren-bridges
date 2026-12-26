// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"

	"homewren-bridges/phone/audio"
	"homewren-bridges/phone/hfcp"
	"homewren-bridges/phone/numbers"
	"homewren-bridges/phone/sipline"
)

// phoneCall is one connection to the far side and the HFCP calls that carry
// it: one, or two while it is being handed over. The connection to the
// phone company stays the same all through; only where its audio goes
// changes. Everything but the audio itself happens in run.
type phoneCall struct {
	l      *line
	leg    *sipline.Leg
	number string
	codec  audio.Codec

	inbox   chan hfcp.Call
	reports chan func(context.Context)

	// run's own:
	calls    []*side // live ones, oldest first
	last     hfcp.Call
	up       time.Time // when the far side was connected
	ringing  bool      // the far side rings, without a sound of its own
	vmAt     time.Time // when voicemail picks up, if nobody has
	emptyAt  time.Time // nobody has been listening since
	hangAt   time.Time // no call carries it: hang up then
	deadline time.Time
	vm       *voicemail
	hung     bool
	paid     *meter // the time it may still take
	n        int    // samples of tone played
	notice   notice

	beeping atomic.Bool // the recording tone sounds instead of the person

	route atomic.Pointer[route]
}

// side is one HFCP call.
type side struct {
	call hfcp.Call
	ep   *endpoint
}

// route says where audio goes now.
type route struct {
	person *endpoint  // talks with the far side
	a, b   *endpoint  // talk with each other, the far side on hold
	vm     *voicemail // listens to the far side
}

func theirs(c hfcp.Call) bool { return c.By == c.Remote.Addr } // the far side's call, or one passed on

// onCall takes in news of a call from the event feed.
func (b *Bridge) onCall(c hfcp.Call) {
	b.mu.Lock()
	p := b.calls[c.ID]
	if p == nil && c.From != nil { // the other half of a transfer
		if p = b.calls[c.From.Call]; p != nil {
			b.calls[c.ID] = p
		}
	}
	if p == nil {
		if len(b.recent) > 100 {
			clear(b.recent)
		}
		b.recent[c.ID] = c
	}
	b.mu.Unlock()
	if p != nil {
		p.tell(c)
		return
	}
	// Dial only for what a person's own device started, and only while it
	// is fresh: never for a replayed event.
	if c.State != "ringing" || c.From != nil || c.Remote.Addr == "" || theirs(c) || c.Remote.State != "dialing" {
		return
	}
	id, ok := strings.CutPrefix(c.Line.ID, b.self.ID+"/")
	l := b.line(id)
	if !ok || l == nil || l.sip == nil || time.Since(c.StartedAt) > 20*time.Second {
		b.report(func(ctx context.Context) {
			b.hfcp.Progress(ctx, c.ID, "failed", "The phone bridge wasn't ready. Try again.")
		})
		return
	}
	p = l.newCall(numberOf(c.Remote.Addr))
	b.mu.Lock()
	_, twice := b.dialled[c.ID]
	if !twice {
		for id, at := range b.dialled {
			if time.Since(at) > time.Hour {
				delete(b.dialled, id)
			}
		}
		b.dialled[c.ID] = time.Now()
		b.calls[c.ID] = p
	}
	b.mu.Unlock()
	if twice { // late news of a call that has been and gone
		return
	}
	b.work.Go(func() { p.dial(c) })
}

// report tells homewren something, outside a call's own queue.
func (b *Bridge) report(f func(context.Context)) {
	b.work.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		f(ctx)
	})
}

func (l *line) newCall(number string) *phoneCall {
	p := &phoneCall{l: l, number: number, inbox: make(chan hfcp.Call, 64), reports: make(chan func(context.Context), 64)}
	p.route.Store(&route{})
	return p
}

func (p *phoneCall) tell(c hfcp.Call) {
	select {
	case p.inbox <- c:
	default:
	}
}

// take counts a call against the line's limit; give gives it back. Calls
// coming in leave one place for calling out.
func (l *line) take(in bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	limit := l.MaxCalls
	if in && limit > 1 {
		limit--
	}
	if l.calls >= limit {
		return false
	}
	l.calls++
	return true
}

func (l *line) give() { l.mu.Lock(); l.calls--; l.mu.Unlock() }

// report queues something to tell homewren, in order.
func (p *phoneCall) report(f func(context.Context)) { p.reports <- f }

// reporter runs the queue, so a slow server never holds up the audio.
func (p *phoneCall) reporter() {
	for f := range p.reports {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		f(ctx)
		cancel()
	}
}

func (p *phoneCall) progress(id, state, reason string) {
	p.report(func(ctx context.Context) {
		if err := p.l.b.hfcp.Progress(ctx, id, state, reason); err != nil {
			p.l.b.log.Printf("call %s: reporting %s: %v", id, state, err)
		}
	})
}

// dial runs a call someone here placed.
func (p *phoneCall) dial(c hfcp.Call) {
	b, l := p.l.b, p.l
	refuse := func(state, why string) {
		b.report(func(ctx context.Context) { b.hfcp.Progress(ctx, c.ID, state, why) })
		b.forget(p)
	}
	n, err := numbers.Parse(p.number)
	if err == nil {
		err = l.allowed(n, false)
	}
	if err != nil {
		refuse("failed", err.Error())
		return
	}
	if l.used().Calls >= l.MaxCallsPerDay || l.room(minuteOut) == 0 {
		refuse("failed", "This line has used up its calls for today. (A limit against surprise bills, set in the phone bridge's config.)")
		return
	}
	if !l.take(false) {
		refuse("busy", fmt.Sprintf("%s is in use: it can have %d calls at once.", l.Label, l.MaxCalls))
		return
	}
	defer l.give()
	if err := l.spend(use{Calls: 1}); err != nil { // counted before it can cost anything
		b.log.Printf("line %s: %v", l.ID, err)
		refuse("failed", "The phone bridge can't write to its disk.")
		return
	}
	p.paid = &meter{l: l, kind: minuteOut}
	if !p.paid.next(time.Now()) { // the first minute, before anything can cost
		refuse("failed", "This line has used up its calls for today. (A limit against surprise bills, set in the phone bridge's config.)")
		return
	}
	leg, err := l.sip.Dial(n)
	if err != nil {
		p.paid.stop(time.Now())
		b.log.Printf("line %s: %v", l.ID, err)
		why := "The line isn't connected to the phone company right now."
		if errors.Is(err, sipline.ErrPassword) {
			why = "The phone company refused this line's user name or password. They are in the phone bridge's settings."
		}
		refuse("failed", why)
		return
	}
	p.leg, p.codec = leg, audio.PCMU
	p.deadline = time.Now().Add(b.short(ringOut))
	p.add(c)
	p.run()
}

// incoming runs a call from the phone network.
func (l *line) incoming(leg *sipline.Leg) {
	b := l.b
	b.work.Add(1)
	defer b.work.Done()
	number := leg.Number
	if number == "" {
		number = hiddenNumber
	}
	switch {
	case l.room(minuteIn) == 0:
		leg.Reject(486)
		l.full("minutes for calls coming in", "max_minutes_in_per_day")
		l.missed(number)
		return
	case !l.take(true):
		leg.Reject(486)
		l.missed(number)
		return
	}
	defer l.give()
	p := l.newCall(number)
	p.leg, p.codec = leg, leg.Codec()
	p.deadline = time.Now().Add(time.Duration(l.MaxCallMinutes) * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	b.ringing.Add(1) // missed calls wait to be logged
	over := sync.OnceFunc(func() { b.ringing.Add(-1) })
	defer over()
	var c hfcp.Call
	var conv string
	err := b.met(ctx)
	if err == nil {
		conv, err = b.portal(ctx, number, "")
	}
	if err == nil {
		if number != hiddenNumber && l.texts != nil {
			b.st.Put("contact/"+number, l.ID)
		}
		if c, err = b.hfcp.StartCall(ctx, conv, l.ID); b.portalGone(number, err) {
			if conv, err = b.portal(ctx, number, ""); err == nil {
				c, err = b.hfcp.StartCall(ctx, conv, l.ID)
			}
		}
	}
	over()
	if hfcp.IsCode(err, "conflict.call") { // the owner is talking to this very number: busy
		err = nil
	}
	if err != nil {
		b.log.Printf("line %s: an incoming call can't ring: %v", l.ID, err)
		if !away(err) && ctx.Err() == nil || l.Voicemail.Off {
			leg.Reject(480)
			return
		}
		c = hfcp.Call{} // the server is away: take a message, and deliver it when it's back
	}
	p.last = c
	if c.State == "" || c.State == "ended" { // nobody to ring: the owner is on a call, or wants to be asked about strangers first
		if !p.canRecord() {
			leg.Reject(486)
			return
		}
		b.work.Go(p.reporter)
		p.startVoicemail()
		p.loop()
		return
	}
	b.mu.Lock()
	b.calls[c.ID] = p
	if r, ok := b.recent[c.ID]; ok {
		p.tell(r)
		delete(b.recent, c.ID)
	}
	b.mu.Unlock()
	p.add(c)
	p.run()
}

// canRecord: voicemail is on, and has minutes left today.
func (p *phoneCall) canRecord() bool {
	if p.l.Voicemail.Off {
		return false
	}
	if p.l.room(minuteVoice) == 0 {
		p.l.full("minutes for voicemail", "max_voicemail_minutes_per_day")
		return false
	}
	return true
}

// forget takes a call out of the tables.
func (b *Bridge) forget(p *phoneCall) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, q := range b.calls {
		if q == p {
			delete(b.calls, id)
		}
	}
}

// add joins the media of an HFCP call.
func (p *phoneCall) add(c hfcp.Call) {
	s := &side{call: c}
	s.ep = p.join(c.ID)
	p.calls = append(p.calls, s)
	p.hangAt = time.Time{}
	// It rings the line's owner: voicemail can pick it up.
	if c.State == "ringing" && theirs(c) && (c.From == nil || c.From.Returned) && p.ownerConv(c.Conv) && !p.l.Voicemail.Off {
		p.vmAt = time.Now().Add(time.Duration(p.l.Voicemail.After))
	}
	p.reroute()
}

func (p *phoneCall) ownerConv(conv string) bool {
	var own string
	return p.l.b.st.Get("portal/"+p.number, &own) && own == conv
}

func (p *phoneCall) join(id string) *endpoint {
	return p.l.b.join(id, p.codec, func(ep *endpoint, pkt *rtp.Packet) {
		switch r := p.route.Load(); ep {
		case r.person:
			if !p.beeping.Load() {
				p.leg.Write(ep, pkt)
			}
		case r.a:
			r.b.write(ep, pkt)
		case r.b:
			r.a.write(ep, pkt)
		}
	}, func(ep *endpoint, keys string) {
		if p.route.Load().person == ep {
			p.leg.DTMF(keys)
		}
	})
}

func (p *phoneCall) side(id string) *side {
	for _, s := range p.calls {
		if s.call.ID == id {
			return s
		}
	}
	return nil
}

// asking is the call that is only lent: the two people talk first.
func (p *phoneCall) asking() (lent, first *side) {
	for _, s := range p.calls {
		if f := s.call.From; f != nil && f.Mode == "ask" && f.State == "asking" {
			if first := p.side(f.Call); first != nil {
				return s, first
			}
		}
	}
	return nil, nil
}

// reroute works out who talks with whom from the calls as they are.
func (p *phoneCall) reroute() {
	r := &route{vm: p.vm}
	if lent, first := p.asking(); lent != nil {
		if lent.call.State == "active" {
			r.a, r.b = first.ep, lent.ep
		}
	} else if p.vm == nil {
		for _, s := range p.calls {
			if s.call.State == "active" || !theirs(s.call) { // who placed the call hears it ring
				r.person = s.ep
			}
		}
	}
	p.route.Store(r)
}

func (p *phoneCall) heard(pkt *rtp.Packet) {
	r := p.route.Load()
	if r.vm != nil {
		r.vm.heard(pkt)
	} else if r.person != nil {
		r.person.write(p.leg, pkt)
	}
}

const frame = 20 * time.Millisecond

func (p *phoneCall) run() {
	p.l.b.work.Go(p.reporter)
	p.loop()
}

// loop sees the call through.
func (p *phoneCall) loop() {
	defer p.l.b.forget(p)
	defer close(p.reports)
	p.leg.OnRTP(p.heard)
	p.leg.OnKey(func(k rune) {
		if v := p.route.Load().vm; v != nil {
			v.key(k)
		}
	})
	t := time.NewTicker(frame)
	defer t.Stop()
	for {
		select {
		case e := <-p.leg.Events:
			if e.Kind == sipline.Ended {
				p.over(e)
				return
			}
			p.onLeg(e)
		case c := <-p.inbox:
			p.onNews(c)
		case <-t.C:
			p.tick()
		}
	}
}

// hangup ends the connection to the far side; over follows.
func (p *phoneCall) hangup() {
	if !p.hung {
		p.hung = true
		p.l.b.work.Go(p.leg.Hangup)
	}
}

func (p *phoneCall) onLeg(e sipline.Event) {
	if c := p.leg.Codec(); (e.Kind == sipline.Early || e.Kind == sipline.Answered) && c != p.codec {
		p.codec = c // the far side took the other codec: join again with it
		for _, s := range p.calls {
			s.ep.close()
			s.ep = p.join(s.call.ID)
		}
	}
	switch e.Kind {
	case sipline.Ringing, sipline.Early:
		p.ringing = e.Kind == sipline.Ringing
		if len(p.calls) > 0 {
			p.progress(p.calls[0].call.ID, "ringing", "")
		}
	case sipline.Answered:
		p.ringing = false
		p.up = time.Now()
		p.paid.connected(p.up)
		if !p.leg.Incoming {
			p.deadline = p.up.Add(time.Duration(p.l.MaxCallMinutes) * time.Minute)
		}
		if !p.leg.Incoming && len(p.calls) > 0 {
			p.progress(p.calls[0].call.ID, "answered", "")
		}
	}
	p.reroute()
}

// onNews takes in a change to one of our HFCP calls.
func (p *phoneCall) onNews(c hfcp.Call) {
	s := p.side(c.ID)
	if s == nil {
		if c.State != "ended" && c.From != nil {
			p.add(c) // the next person's phone rings
		}
		return
	}
	was := s.call.State
	s.call = c
	switch {
	case c.State == "active" && was == "ringing" && theirs(c):
		p.vmAt = time.Time{}
		if p.vm != nil { // picked up while the caller was talking to voicemail
			p.vm.drop()
			p.vm = nil
		}
		if p.leg.Incoming {
			p.leg.Answer()
		}
	case c.State == "ended":
		p.last = c
		s.ep.close()
		p.calls = slices.DeleteFunc(p.calls, func(x *side) bool { return x == s })
		if len(p.calls) == 0 {
			p.nobody(c)
		}
	}
	p.reroute()
}

// nobody: c was the last HFCP call, and is over.
func (p *phoneCall) nobody(c hfcp.Call) {
	p.vmAt = time.Time{}
	switch {
	case p.vm != nil: // the server restarted while it records: carry on
	case c.AnsweredAt == nil && c.From != nil && !c.From.Returned, c.Transfer != nil && c.Transfer.State == "sent":
		p.hangAt = time.Now().Add(5 * time.Second) // it comes back to whoever passed it on
	case c.AnsweredAt == nil && theirs(c) && p.ownerConv(c.Conv) && p.canRecord():
		p.startVoicemail()
	case p.leg.Incoming && p.up.IsZero():
		p.leg.Reject(486)
	default:
		p.hangup()
	}
}

func (p *phoneCall) startVoicemail() {
	greeting, err := p.l.currentGreeting()
	if err != nil {
		p.l.b.log.Printf("line %s: the greeting can't be read (%v): using the tones", p.l.ID, err)
		greeting = audio.Greeting()
	}
	if len(p.calls) > 0 { // still ringing at home: they may pick up while it records
		p.last = p.calls[len(p.calls)-1].call
		p.progress(p.last.ID, "voicemail", "")
	}
	p.vm = newVoicemail(p.l, p.number, p.last.ID, p.codec, greeting)
	p.vmAt = time.Time{}
	if p.leg.Incoming {
		p.leg.Answer()
	}
	p.reroute()
}

var (
	tonesMu sync.Mutex
	tones   = map[audio.Codec]map[*audio.Tone][]byte{audio.PCMU: {}, audio.PCMA: {}}
)

// toneFrame is 20 ms of a repeating tone, encoded once and kept.
func toneFrame(t *audio.Tone, c audio.Codec, n int) []byte {
	tonesMu.Lock()
	defer tonesMu.Unlock()
	all := tones[c][t]
	if all == nil {
		all = c.EncodeAll(t.Samples(0, t.On+t.Off))
		tones[c][t] = all
	}
	i := n % len(all)
	return all[i : i+audio.Frame]
}

func (p *phoneCall) packet(b []byte) *rtp.Packet {
	return &rtp.Packet{Header: rtp.Header{SequenceNumber: uint16(p.n / audio.Frame), Timestamp: uint32(p.n), PayloadType: uint8(p.codec)}, Payload: b}
}

func (p *phoneCall) tone(t *audio.Tone) *rtp.Packet { return p.packet(toneFrame(t, p.codec, p.n)) }

// abandoned is how long a connected call may have nobody in it: longer
// than a transfer that rings out and one that comes back. homewren ends such
// calls much sooner; this is for when homewren is gone.
const abandoned = 2 * time.Minute

// ringOut is how long a call out may ring. homewren ends it sooner (90 s), and
// networks give up; this is for when neither does.
const ringOut = 2 * time.Minute

// tick plays the tones and watches the clocks, every 20 ms.
func (p *phoneCall) tick() {
	now := time.Now()
	p.n += audio.Frame
	up := !p.up.IsZero()
	if up && !p.pay(now) || now.After(p.deadline) {
		p.hangup()
		return
	}
	if p.vm != nil {
		if up {
			if b := p.vm.play(); b != nil {
				p.leg.Write(p.vm, p.packet(b))
			}
			if p.vm.done(now) {
				p.hangup()
			}
		}
		return
	}
	r := p.route.Load()
	if p.ringing && r.person != nil { // the network sent no ringing to listen to: make it
		r.person.write(p, p.tone(&audio.Ringback))
	}
	listening := r.person != nil && r.person.people.Load() > 0
	if up && !listening { // on hold, or nobody there: never silence
		p.noTone()
		p.leg.Write(p, p.tone(&audio.Hold))
	} else if up {
		p.recordTone(r.person, now)
	}
	if lent, first := p.asking(); lent != nil && lent.call.State == "ringing" {
		first.ep.write(p, p.tone(&audio.Ringback))
	}
	if !up || listening || r.a != nil && r.a.people.Load() > 0 {
		p.emptyAt = time.Time{}
	} else if p.emptyAt.IsZero() {
		p.emptyAt = now
	}
	switch {
	case !p.emptyAt.IsZero() && now.Sub(p.emptyAt) > abandoned, !p.hangAt.IsZero() && now.After(p.hangAt):
		p.hangup()
	case !p.vmAt.IsZero() && now.After(p.vmAt):
		if p.vmAt = (time.Time{}); p.canRecord() {
			p.startVoicemail()
		}
	}
}

// pay keeps the call within the day's limits.
func (p *phoneCall) pay(now time.Time) bool {
	if p.leg.Incoming {
		kind := minuteIn
		if p.vm != nil {
			kind = minuteVoice
		}
		if p.paid == nil || p.paid.kind != kind {
			p.paid.stop(now)
			p.paid = &meter{l: p.l, kind: kind}
		}
	}
	if p.hung || p.paid.ok(now) {
		return true
	}
	switch p.paid.kind {
	case minuteOut:
		p.l.full("minutes for calls", "max_minutes_per_day")
	case minuteIn:
		p.l.full("minutes for calls coming in", "max_minutes_in_per_day")
	default:
		p.l.full("minutes for voicemail", "max_voicemail_minutes_per_day")
	}
	return false
}

// over: the connection to the phone company has ended.
func (p *phoneCall) over(e sipline.Event) {
	b, l := p.l.b, p.l
	if p.vm != nil {
		if err := p.vm.finish(); err != nil {
			b.log.Printf("line %s: saving a voicemail: %v", l.ID, err)
		}
	}
	id := p.last.ID
	for _, s := range p.calls {
		s.ep.close()
		id = s.call.ID
		if p.up.IsZero() && !p.leg.Incoming { // refused, or it rang long enough
			state, why := e.Why()
			p.progress(id, state, why)
			continue
		}
		p.report(func(ctx context.Context) {
			if err := b.hfcp.EndCall(ctx, s.call.ID); err != nil {
				b.log.Printf("call %s: ending it: %v", s.call.ID, err)
			}
		})
	}
	if p.vm != nil {
		p.report(func(context.Context) { b.kickVoicemail() })
	}
	now := time.Now()
	if p.up.IsZero() {
		p.paid.connected(now) // it never cost anything
	}
	p.paid.stop(now)
	if p.up.IsZero() {
		return
	}
	secs := now.Sub(p.up).Seconds()
	rate := l.Cost.In
	if !p.leg.Incoming {
		rate = l.Cost.Out
	}
	if rate > 0 && id != "" {
		amount := math.Round(rate*math.Ceil(secs/60)*1e4) / 1e4
		p.report(func(ctx context.Context) {
			if err := b.hfcp.Cost(ctx, id, amount, l.Cost.Currency); err != nil {
				b.log.Printf("call %s: its cost: %v", id, err)
			}
		})
	}
}
