// SPDX-License-Identifier: AGPL-3.0-or-later

// Package bridge gives one HFCP person real phone numbers (spec §10, §10.11):
// calls over SIP and texts through the provider's web API, as net "tel".
// Everything works by connecting out: nothing has to be reachable from the
// internet.
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"homewren-bridges/phone/hfcp"
	"homewren-bridges/phone/numbers"
	"homewren-bridges/phone/sipline"
	"homewren-bridges/phone/state"
	"homewren-bridges/phone/texts"
)

// Net is the bridge's network name: addresses are tel/+14155550123.
const Net = "tel"

// Bridge is one running bridge.
type Bridge struct {
	ready   chan struct{} // closes when homewren knows the bridge
	ringing atomic.Int32  // calls about to ring
	missMu  sync.Mutex
	misses  chan struct{}         // a missed call is to be logged
	refused atomic.Pointer[error] // why it doesn't want it
	cfg     Config
	hfcp    *hfcp.Client
	wsHTTP  *http.Client
	st      *state.Store
	log     *log.Logger
	self    hfcp.Bridge
	lines   []*line
	spool   string

	mu      sync.Mutex
	calls   map[string]*phoneCall // by HFCP call id
	recent  map[string]hfcp.Call  // the latest news of calls we don't know (yet)
	files   map[string]published
	dialled map[string]time.Time // calls placed, so none is placed twice

	work  sync.WaitGroup // calls, and what they still have to report
	kick  chan struct{}  // voicemail is waiting
	notes chan struct{}  // so is a note to the owner
}

// line is one phone number at work.
type line struct {
	LineConfig
	b      *Bridge
	sip    *sipline.Line
	texts  texts.Provider
	poll   chan struct{} // ask for texts now
	out    chan struct{} // a text is waiting to be sent
	recv   sync.Mutex    // one batch of received texts at a time
	budget sync.Mutex    // the use/ entries

	mu    sync.Mutex
	calls int
	bad   string // why texts don't work
}

// New prepares a bridge; Run starts it.
func New(cfg Config, logger *log.Logger) (*Bridge, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = log.Default()
	}
	b := &Bridge{ready: make(chan struct{}), misses: make(chan struct{}, 1), cfg: cfg, log: logger, hfcp: &hfcp.Client{Base: hfcp.TrimSlash(cfg.HFCPURL), Token: cfg.HFCPToken, HTTP: cfg.HTTP}, wsHTTP: cfg.HTTP,
		spool: filepath.Join(cfg.StateDir, "voicemail"), calls: map[string]*phoneCall{}, recent: map[string]hfcp.Call{}, files: map[string]published{}, kick: make(chan struct{}, 1), notes: make(chan struct{}, 1), dialled: map[string]time.Time{}}
	if b.wsHTTP == nil {
		b.wsHTTP = hfcp.NewHTTPClient()
	}
	for _, lc := range cfg.Lines {
		l := &line{LineConfig: lc, b: b, poll: make(chan struct{}, 1), out: make(chan struct{}, 1)}
		if !lc.SIP.Off {
			if err := l.setUpCalls(); err != nil {
				return nil, err
			}
		}
		if !lc.Texts.Off {
			var err error
			if l.texts, err = b.cfg.provider(&lc); err != nil {
				return nil, err
			}
		}
		b.lines = append(b.lines, l)
	}
	if err := os.MkdirAll(b.spool, 0o700); err != nil {
		return nil, err
	}
	var err error
	b.st, err = state.Open(filepath.Join(cfg.StateDir, "state.jsonl"))
	if err != nil {
		return nil, err
	}
	b.tellDamage(b.st.Damage())
	return b, nil
}

// tellDamage says what the state file has lost. A call among it can't be
// ended by the bridge any more: the owner has to look.
func (b *Bridge) tellDamage(lost []string) {
	if len(lost) == 0 {
		return
	}
	text := "The phone bridge's memory file was damaged, by a crash or a full disk. Everything readable was kept, and a copy of the file as it was is beside it."
	call := false
	for _, k := range lost {
		kind, _, _ := strings.Cut(k, "/")
		if kind == "" {
			kind = "unknown"
		}
		b.log.Printf("the state file was damaged: an entry is lost (%s)", kind)
		call = call || kind == "dialog" || kind == "unknown"
	}
	if call {
		text += " It may have forgotten a call that is still up at the phone company and costs money there: look at the active calls in your account."
	}
	b.note(fmt.Sprintf("damaged:%d", time.Now().Unix()), text)
}

func (l *line) setUpCalls() error {
	log := l.b.log
	sc, err := l.LineConfig.sip()
	if err != nil {
		return err
	}
	if l.b.cfg.Fast {
		sc.Keepalive, sc.Fast = 500*time.Millisecond, true
	}
	sc.Journal = ends{l}
	if sc.Plaintext {
		log.Printf("WARNING: line %s allows UNENCRYPTED calls: anyone between this server and the phone company can listen. Remove sip.allow_unencrypted once the provider's encryption is on.", l.ID)
	}
	if sc.Transport == "udp" || sc.Transport == "tcp" {
		log.Printf("WARNING: line %s signals over %s: who you call, and the keys of encrypted calls, can be read on the way. Use tls.", l.ID, sc.Transport)
	}
	if l.sip, err = sipline.New(sc, log); err != nil {
		return err
	}
	l.sip.OnCall = l.incoming
	l.sip.OnStuck = func(d sipline.Dialog) {
		who := "a hidden number"
		if d.Number != "" {
			who = numbers.Format(d.Number)
		}
		l.b.note("stuck:"+d.ID, fmt.Sprintf("A call on %s with %s is over here, but the phone company can't be reached to be told so. It may go on costing money there. The bridge keeps trying for a day; to be sure, look at the active calls in your account at %s.", l.Label, who, l.Provider))
	}
	if _, err := l.greeting(); err != nil {
		return fmt.Errorf("line %s: voicemail greeting: %w", l.ID, err)
	}
	if !l.Voicemail.Off && l.Voicemail.Greeting == "" {
		log.Printf("line %s: voicemail plays the bundled tones, which don't say that a message is being recorded. Set voicemail.greeting to a recording that does.", l.ID)
	}
	return nil
}

// Run bridges until ctx ends or the server refuses the bridge. A Bridge
// runs once. The lines don't wait for homewren: the phone company must hear of
// the calls a crash left behind whether or not homewren answers, and someone
// who calls meanwhile can leave a message.
func (b *Bridge) Run(ctx context.Context) error {
	defer b.st.Close()
	b.savePartial()
	ctx, cancel := context.WithCancel(ctx)
	defer b.work.Wait()
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	errs := make(chan error, 1)
	spawn := func(f func(context.Context) error) {
		wg.Go(func() {
			if err := f(ctx); err != nil && ctx.Err() == nil {
				select {
				case errs <- err:
				default:
				}
			}
		})
	}
	for _, l := range b.lines {
		if l.sip != nil {
			spawn(l.sip.Run)
		}
	}
	spawn(func(ctx context.Context) error {
		if err := b.meet(ctx); err != nil {
			return err
		}
		for _, l := range b.lines {
			if l.texts != nil {
				spawn(l.pollLoop)
				spawn(l.sendLoop)
			}
		}
		spawn(b.voicemailLoop)
		spawn(b.noteLoop)
		spawn(b.missedLoop)
		spawn(b.webhooks)
		spawn(b.follow)
		return nil
	})
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// meet says hello to homewren until it works. When homewren refuses the bridge it
// gives up, but not before the phone company knows of every call that is
// over.
func (b *Bridge) meet(ctx context.Context) error {
	for wait := b.short(time.Second); ; wait = min(2*wait, time.Minute) {
		err := b.hello(ctx)
		if err == nil {
			close(b.ready)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if away(err) {
			b.log.Printf("waiting for homewren: %v", err)
		} else {
			b.refused.Store(&err)
			n := len(b.st.Keys("dialog/"))
			if n == 0 {
				return err
			}
			b.log.Printf("homewren refuses the bridge: %v. It stays up until the phone company knows that %d calls are over", err, n)
		}
		if sleepCtx(ctx, wait) != nil {
			return ctx.Err()
		}
	}
}

// away: homewren can't be used for now, and may be again.
func away(err error) bool {
	var bad *hfcp.BadAnswer
	return hfcp.Transient(err) || errors.As(err, &bad)
}

// met waits until homewren knows the bridge.
func (b *Bridge) met(ctx context.Context) error {
	select {
	case <-b.ready:
		return nil
	default:
	}
	if err := b.refused.Load(); err != nil {
		return *err
	}
	select {
	case <-b.ready:
		return nil
	case <-ctx.Done():
		return errors.New("homewren can't be reached")
	}
}

// short makes waits quick in tests.
func (b *Bridge) short(d time.Duration) time.Duration {
	if b.cfg.Fast {
		return d / 10
	}
	return d
}

func (b *Bridge) features() []string {
	f := []string{}
	calls, txt := false, false
	for _, l := range b.lines {
		calls, txt = calls || l.sip != nil, txt || l.texts != nil
	}
	if calls {
		f = append(f, "calls")
	}
	if txt || calls { // voicemail is a file
		f = append(f, "files")
	}
	return f
}

// hello checks the bridge's registration, declares its lines, ends calls a
// crash left behind and, the first time, starts the event cursor at now.
func (b *Bridge) hello(ctx context.Context) error {
	var self hfcp.Bridge
	if err := b.hfcp.Do(ctx, "GET", "/bridge", "", nil, &self); err != nil {
		return fmt.Errorf("hfcp: %w", err)
	}
	if self.Net != Net {
		return fmt.Errorf("this HFCP bridge is registered for %q, not %q", self.Net, Net)
	}
	if self.Owner == "" {
		return errors.New("this HFCP bridge has no owner yet: an admin must name one")
	}
	lines := []map[string]string{}
	for _, l := range b.lines {
		if l.sip != nil {
			lines = append(lines, map[string]string{"id": l.ID, "label": l.Label})
		}
	}
	if err := b.hfcp.Do(ctx, "PATCH", "/bridge", "", map[string]any{"features": b.features(), "relays_household": false, "lines": lines}, &self); err != nil {
		return fmt.Errorf("hfcp: declaring the lines: %w", err)
	}
	b.self = self // read only after ready closes
	old, err := b.hfcp.LiveCalls(ctx)
	switch {
	case hfcp.IsCode(err, "forbidden"):
		b.log.Printf("homewren: calls aren't allowed for this bridge yet: an admin turns them on under Admin › Bridges")
	case hfcp.Transient(err):
		return fmt.Errorf("hfcp: %w", err)
	case err != nil: // homewren ends calls without anyone in them itself
		b.log.Printf("homewren: the calls a crash left there can't be listed: %v", err)
	}
	for _, c := range old {
		if err := b.hfcp.EndCall(ctx, c.ID); err != nil {
			b.log.Printf("call %s: ending it: %v", c.ID, err)
		}
	}
	var cur int64
	if b.st.Get("cursor", &cur) {
		return nil
	}
	var s struct {
		Seq int64 `json:"seq"`
	}
	if err := b.hfcp.Do(ctx, "GET", "/sync?limit=1", "", nil, &s); err != nil {
		return fmt.Errorf("hfcp: %w", err)
	}
	return b.st.Put("cursor", s.Seq)
}

// follow reads the HFCP event feed. Nothing in it waits for a provider:
// calls run on their own, and texts are written down before the cursor
// moves on and sent by the line's sendLoop.
func (b *Bridge) follow(ctx context.Context) error {
	var after int64
	b.st.Get("cursor", &after)
	for {
		next, evs, err := b.hfcp.Events(ctx, after, 30)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var he *hfcp.Error
			if errors.As(err, &he) && he.Status == 401 {
				return fmt.Errorf("the server refused the bridge token: %w", err)
			}
			b.log.Printf("hfcp events: %v", err)
			if sleepCtx(ctx, b.short(3*time.Second)) != nil {
				return ctx.Err()
			}
			continue
		}
		for _, ev := range evs {
			for wait := b.short(time.Second); ; wait = min(2*wait, 30*time.Second) {
				err := b.onEvent(ctx, ev)
				if err == nil {
					break
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				b.log.Printf("hfcp %s %d: %v", ev.Type, ev.Seq, err)
				if !hfcp.Transient(err) {
					break
				}
				if sleepCtx(ctx, wait) != nil {
					return ctx.Err()
				}
			}
		}
		if next > after {
			after = next
			if err := b.st.Put("cursor", after); err != nil {
				return err
			}
		}
	}
}

func (b *Bridge) onEvent(ctx context.Context, ev hfcp.Event) error {
	switch ev.Type {
	case "call.started", "call.updated", "call.ended":
		var c hfcp.Call
		if err := json.Unmarshal(ev.Data, &c); err != nil {
			return err
		}
		b.onCall(c)
	case "bridge.open":
		var o hfcp.Open
		if err := json.Unmarshal(ev.Data, &o); err != nil {
			return err
		}
		b.work.Go(func() { b.onOpen(ctx, o) })
	case "msg.new":
		var m hfcp.Message
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return err
		}
		if m.Deleted || strings.HasPrefix(m.Type, "hfcp.") || m.Origin != nil || !b.owner(m.From.Addr) {
			return nil
		}
		var number string
		if b.st.Get("conv/"+m.Conv, &number) {
			return b.queueText(number, &m)
		}
		return b.command(ctx, &m)
	}
	return nil
}

func (b *Bridge) owner(a string) bool { return a != "" && strings.EqualFold(a, b.self.Owner) }

func (b *Bridge) line(id string) *line {
	for _, l := range b.lines {
		if l.ID == id {
			return l
		}
	}
	return nil
}

// hiddenNumber stands for callers who hide theirs.
const hiddenNumber = "hidden"

func addrOf(number string) string { return Net + "/" + number }

func numberOf(addr string) string { return strings.TrimPrefix(addr, Net+"/") }

// person makes sure a number is a bridged user. Their profile holds only
// the number: it is shared by everyone in the household (§10.11).
func (b *Bridge) person(ctx context.Context, number string) error {
	name := numbers.Format(number)
	if number == hiddenNumber {
		name = "Hidden number"
	}
	return b.personAs(ctx, number, name)
}

func (b *Bridge) personAs(ctx context.Context, number, name string) error {
	key := "user/" + number
	if b.st.Get(key, new(bool)) {
		return nil
	}
	if err := b.hfcp.Do(ctx, "PUT", "/bridge/users/"+url.PathEscape(addrOf(number)), "", map[string]any{"display_name": name, "remote": name, "remote_id": number}, nil); err != nil {
		return err
	}
	return b.st.Put(key, true)
}

// portal finds or makes the owner's chat with a number. open is the
// request it answers, if any.
func (b *Bridge) portal(ctx context.Context, number, open string) (string, error) {
	var conv string
	if b.st.Get("portal/"+number, &conv) {
		return conv, nil
	}
	if err := b.person(ctx, number); err != nil {
		return "", err
	}
	in := map[string]any{"type": "direct", "members": []string{addrOf(number)}, "remote_id": number}
	if open != "" {
		in["open"] = open
	}
	var c hfcp.Conversation
	err := b.hfcp.Do(ctx, "POST", "/bridge/conversations", "", in, &c)
	if hfcp.IsCode(err, "reach.denied") && open == "" {
		in["invited_by"] = addrOf(number) // the owner wants to be asked about strangers
		err = b.hfcp.Do(ctx, "POST", "/bridge/conversations", "", in, &c)
	}
	if err != nil {
		return "", err
	}
	if c.Request == "declined" {
		return "", &hfcp.Error{Status: 403, Code: "reach.denied", Message: "the owner declined this person"}
	}
	if err := b.st.Put("conv/"+c.ID, number); err != nil {
		return "", err
	}
	return c.ID, b.st.Put("portal/"+number, c.ID)
}

// portalGone forgets a chat the server no longer lets us use, so that
// portal asks about it again: it was declined, left or removed.
func (b *Bridge) portalGone(number string, err error) bool {
	if !hfcp.IsCode(err, "not_found") && !hfcp.IsCode(err, "bridge.act_as") {
		return false
	}
	b.st.Delete("portal/" + number)
	b.st.Delete("user/" + number)
	return true
}

// onOpen answers someone who typed tel/<number> in New chat.
func (b *Bridge) onOpen(ctx context.Context, o hfcp.Open) {
	if time.Now().After(o.ExpiresAt) {
		return
	}
	conv, addr, oe := "", "", (*hfcp.OpenError)(nil)
	n, err := numbers.ParseSender(o.Target)
	switch {
	case errors.Is(err, numbers.ErrEmergency):
		oe = &hfcp.OpenError{Code: "bridge.not_allowed", Message: err.Error()}
	case err != nil:
		oe = &hfcp.OpenError{Code: "bad_request", Message: err.Error()}
	case o.Shared && numbers.Short(n):
		oe = &hfcp.OpenError{Code: "bridge.not_allowed", Message: "Short numbers only take texts, and you can only call from this line."}
	case o.Shared:
		if err = b.person(ctx, n); err == nil {
			addr = addrOf(n)
			if !b.st.Get("portal/"+n, new(string)) { // not the owner's contact: whom others call isn't kept
				b.st.Delete("user/" + n)
			}
		}
	default:
		conv, err = b.portal(ctx, n, o.ID)
	}
	if err != nil && oe == nil {
		b.log.Printf("opening a chat: %v", err)
		oe = &hfcp.OpenError{Code: "bridge.unreachable", Message: "The phone bridge couldn't open that chat. Try again."}
	}
	if err := b.hfcp.AnswerOpen(ctx, o.ID, conv, addr, oe); err != nil {
		b.log.Printf("answering %s: %v", o.ID, err)
	}
}

const help = `Phone bridge commands:
status: are the lines working?
refused: texts that weren't brought over
use <line> for <number>: answer someone's texts from this line
greeting <line>: with a WAV file attached (16-bit, mono, 8000 Hz), the voicemail greeting. Say in it that a message is being recorded. Without a file: back to the one before`

// command answers the owner in their chat with the bridge.
func (b *Bridge) command(ctx context.Context, m *hfcp.Message) error {
	var c hfcp.Conversation
	if err := b.hfcp.Do(ctx, "GET", "/conversations/"+url.PathEscape(m.Conv), "", nil, &c); err != nil {
		return err
	}
	if c.Type != "direct" || !c.Has(b.self.User) {
		return nil
	}
	b.st.Put("home", m.Conv)
	a := strings.Fields(strings.ToLower(m.Text()))
	reply := help
	switch {
	case len(a) == 1 && a[0] == "status":
		reply = b.status()
	case len(a) == 1 && a[0] == "refused":
		reply = b.refusedList()
	case len(a) >= 4 && a[0] == "use" && a[2] == "for":
		n, err := numbers.ParseSender(strings.Join(a[3:], ""))
		l := b.line(a[1])
		switch {
		case err != nil:
			reply = err.Error()
		case l == nil || l.texts == nil:
			reply = "There is no line " + a[1] + " that takes texts."
		default:
			if err := b.st.Put("contact/"+n, l.ID); err != nil {
				return err
			}
			reply = "Texts to " + numbers.Format(n) + " go out from " + l.Label + " now."
		}
	case len(a) == 2 && a[0] == "greeting":
		l := b.line(a[1])
		if l == nil || l.sip == nil {
			reply = "There is no line " + a[1] + " that takes calls."
			break
		}
		if len(m.Files) == 0 {
			os.Remove(l.greetingFile())
			reply = "Voicemail on " + l.Label + " plays the greeting from the config file again, or the tones."
			break
		}
		wav, _, err := b.hfcp.Download(ctx, m.Files[0].URL, 5<<20)
		if hfcp.Transient(err) {
			return err
		}
		if err == nil {
			err = l.setGreeting(wav)
		}
		if err != nil {
			reply = "That can't be the greeting: " + err.Error()
			break
		}
		reply = "That is the voicemail greeting on " + l.Label + " now."
	}
	return b.say(ctx, m.Conv, "reply:"+m.ID, reply)
}

// say writes to the owner as the bridge.
func (b *Bridge) say(ctx context.Context, conv, txn, text string) error {
	return b.hfcp.Do(ctx, "POST", "/conversations/"+url.PathEscape(conv)+"/messages", "", hfcp.SendInput{Txn: txn, Type: "msg.text", Body: &hfcp.Body{Text: text}}, nil)
}

// tell writes to the owner in their chat with the bridge, making it if
// needed.
func (b *Bridge) tell(ctx context.Context, txn, text string) error {
	var conv string
	if !b.st.Get("home", &conv) {
		var c hfcp.Conversation
		if err := b.hfcp.Do(ctx, "POST", "/conversations", "", map[string]any{"type": "direct", "members": []string{b.self.Owner}}, &c); err != nil {
			return err
		}
		conv = c.ID
		b.st.Put("home", conv)
	}
	err := b.say(ctx, conv, txn, text)
	if hfcp.IsCode(err, "conflict.txn") { // said already, in other words
		return nil
	}
	if permanent(err) { // that chat is no good any more: next time in a new one
		b.st.Delete("home")
	}
	return err
}

// note tells the owner something as soon as the server takes it, over
// restarts of either.
func (b *Bridge) note(txn, text string) {
	if b.st.Get("told/"+txn, new(time.Time)) {
		return
	}
	b.st.Put("note/"+txn, text)
	poke(b.notes)
}

func (b *Bridge) noteLoop(ctx context.Context) error {
	for {
		left := false
		for _, k := range b.st.Keys("note/") {
			var text string
			if !b.st.Get(k, &text) {
				continue
			}
			txn := strings.TrimPrefix(k, "note/")
			if err := b.tell(ctx, txn, text); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				b.log.Printf("a note to the owner (tried again): %v", err)
				left = true
				continue
			}
			b.st.Put("told/"+txn, time.Now().UTC())
			b.st.Delete(k)
		}
		for _, k := range b.st.Keys("told/") {
			var at time.Time
			if b.st.Get(k, &at) && time.Since(at) > 48*time.Hour {
				b.st.Delete(k)
			}
		}
		var again <-chan time.Time
		if left {
			again = time.After(b.short(30 * time.Second))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.notes:
		case <-again:
		}
	}
}

func (b *Bridge) status() string {
	var out []string
	for _, l := range b.lines {
		s := l.Label + ": "
		if l.sip == nil {
			s += "no calls"
		} else if ok, why := l.sip.Status(); ok {
			s += "calls work"
		} else {
			s += "calls don't work (" + why + ")"
		}
		if l.texts == nil {
			s += ", no texts"
		} else if bad := l.textsBad(); bad == "" {
			s += ", texts work"
		} else {
			s += ", texts don't work (" + bad + ")"
		}
		u := l.used()
		out = append(out, fmt.Sprintf("%s. Today: %d of %d calls out, %d of %d minutes out, %d of %d minutes in, %d of %d minutes of voicemail, %d of %d texts.", s, u.Calls, l.MaxCallsPerDay,
			(u.Seconds+59)/60, l.MaxMinutesPerDay, (u.In+59)/60, l.MaxMinutesInPerDay, (u.Voice+59)/60, l.MaxVoicemailMinutesPerDay, u.Texts, l.MaxTextsPerDay))
		if l.sip != nil && l.sip.Ending() > 0 {
			out = append(out, fmt.Sprintf("%d calls are over here, but the phone company doesn't know yet.", l.sip.Ending()))
		}
	}
	return strings.Join(out, "\n")
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
