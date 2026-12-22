// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
)

// Session timers (RFC 4028): both ends agree that a call nobody refreshes
// is over. With a provider that takes part, a call whose home end has lost
// its power or internet stops costing money within a few minutes, with no
// message from us.

// sessionTime is what we ask for: short, as a dead call costs money.
const (
	sessionTime = 180
	sessionMin  = 90 // the least RFC 4028 allows
)

// session is a call's timer.
type session struct {
	secs   int  // 0: none
	ours   bool // we refresh
	since  time.Time
	update bool // they take UPDATE
}

func header(m interface{ GetHeader(string) sip.Header }, names ...string) string {
	for _, n := range names {
		if h := m.GetHeader(n); h != nil {
			return h.Value()
		}
	}
	return ""
}

// sessionOf reads Session-Expires: seconds, and who refreshes ("uac",
// "uas" or "").
func sessionOf(v string) (secs int, who string) {
	n, params, _ := strings.Cut(v, ";")
	secs, _ = strconv.Atoi(strings.TrimSpace(n))
	for _, p := range strings.Split(params, ";") {
		if k, x, ok := strings.Cut(p, "="); ok && strings.EqualFold(strings.TrimSpace(k), "refresher") {
			who = strings.ToLower(strings.TrimSpace(x))
		}
	}
	return max(secs, 0), who
}

func lists(m interface{ GetHeaders(string) []sip.Header }, name, what string) bool {
	for _, h := range m.GetHeaders(name) {
		for _, x := range strings.Split(h.Value(), ",") {
			if strings.EqualFold(strings.TrimSpace(x), what) {
				return true
			}
		}
	}
	return false
}

func (l *Line) sessionTime() (want, least int) {
	if l.cfg.Session > 0 {
		return l.cfg.Session, l.cfg.Session // tests
	}
	return sessionTime, sessionMin
}

// askSession puts our wish on an INVITE or UPDATE. refresher is for one
// inside a call.
func askSession(r *sip.Request, secs, least int, refresher string) {
	r.AppendHeader(sip.NewHeader("Supported", "timer"))
	v := strconv.Itoa(secs)
	if refresher != "" {
		v += ";refresher=" + refresher
	}
	r.AppendHeader(sip.NewHeader("Session-Expires", v))
	r.AppendHeader(sip.NewHeader("Min-SE", strconv.Itoa(least)))
}

// setSession starts, moves on or stops the timer. meIs is our part in the
// request that settled it: "uac" or "uas".
func (g *Leg) setSession(v, meIs string) {
	secs, who := sessionOf(v)
	g.mu.Lock()
	defer g.mu.Unlock()
	first := g.session.since.IsZero()
	g.session.secs, g.session.ours, g.session.since = secs, who == meIs, time.Now()
	if first && secs > 0 {
		go g.keepSession()
	} else if first {
		g.session.since = time.Time{}
	}
}

// answerSession settles the timer for their INVITE or UPDATE, on our 200.
func (g *Leg) answerSession(r *sip.Request, res *sip.Response) {
	v := header(r, "Session-Expires", "x")
	secs, who := sessionOf(v)
	theyCan := lists(r, "Supported", "timer") || lists(r, "k", "timer") || lists(r, "Require", "timer")
	if secs == 0 {
		if !theyCan {
			g.setSession("", "uas")
			return
		}
		secs, _ = g.line.sessionTime()
		if least, _ := strconv.Atoi(strings.TrimSpace(header(r, "Min-SE"))); least > secs {
			secs = least
		}
	}
	if who == "" || !theyCan {
		who = "uas"
		if theyCan {
			who = "uac"
		}
	}
	v = strconv.Itoa(secs) + ";refresher=" + who
	res.AppendHeader(sip.NewHeader("Supported", "timer"))
	res.AppendHeader(sip.NewHeader("Session-Expires", v))
	if who == "uac" {
		res.AppendHeader(sip.NewHeader("Require", "timer"))
	}
	g.setSession(v, "uas")
}

// keepSession refreshes the call half way through, if that is our part,
// and hangs up shortly before the end if nobody did.
func (g *Leg) keepSession() {
	tick := g.line.quick(time.Second)
	var next time.Time
	for {
		select {
		case <-g.gone:
			return
		case <-time.After(tick):
		}
		g.mu.Lock()
		s := g.session
		g.mu.Unlock()
		if s.secs == 0 {
			continue
		}
		all := time.Duration(s.secs) * time.Second
		age := time.Since(s.since)
		if age > all-min(32*time.Second, all/3) {
			g.line.log.Printf("line %s: a call ends: the provider stopped confirming it", g.line.cfg.Name)
			g.Hangup()
			return
		}
		if !s.ours || age < all/2 || time.Now().Before(next) {
			continue
		}
		next = time.Now().Add(min(10*time.Second, all/12))
		if over := g.refresh(s, all); over {
			g.Hangup() // it doesn't know the call; saying so once more is harmless
			return
		}
	}
}

// refresh tells the provider the call is still on. over: it isn't.
func (g *Leg) refresh(s session, all time.Duration) (over bool) {
	l := g.line
	method := sip.INVITE
	if s.update {
		method = sip.UPDATE
	}
	_, least := l.sessionTime()
	secs := s.secs
	var auth *sip.Response
	for range 4 {
		var body []byte
		if method == sip.INVITE {
			body = g.offer()
		}
		g.mu.Lock()
		g.seq++
		r := g.inDialog(method, g.seq)
		g.mu.Unlock()
		askSession(r, secs, least, "uac")
		if body != nil {
			r.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
			r.SetBody(body)
		}
		if auth != nil && l.authorize(r, auth) != nil {
			return false
		}
		ctx, stop := context.WithTimeout(g.ctx, min(10*time.Second, all/4))
		res, err := l.do(ctx, r)
		stop()
		if err != nil {
			return false // tried again until the time is nearly up
		}
		c := res.StatusCode
		switch {
		case c >= 200 && c < 300:
			if method == sip.INVITE {
				g.mu.Lock()
				a := g.inDialog(sip.ACK, r.CSeq().SeqNo)
				g.mu.Unlock()
				l.cl.WriteRequest(a, l.via)
				if d, err := parseSDP(res.Body()); err == nil {
					g.up(d)
				}
			}
			v := header(res, "Session-Expires", "x")
			if v == "" { // their end has no timer of its own: ours goes on
				v = strconv.Itoa(secs) + ";refresher=uac"
			}
			g.setSession(v, "uac")
			return false
		case (c == 401 || c == 407) && auth == nil:
			auth = res
		case c == 422:
			if n, _ := strconv.Atoi(strings.TrimSpace(header(res, "Min-SE"))); n > secs {
				secs, auth = n, nil
				continue
			}
			return false
		case c == 481 || c == 408:
			return true
		case (c == 405 || c == 501) && method == sip.UPDATE:
			method, auth = sip.INVITE, nil
			g.mu.Lock()
			g.session.update = false
			g.mu.Unlock()
		default:
			return false
		}
	}
	return false
}

// offer describes our side again, unchanged.
func (g *Leg) offer() []byte {
	g.med.mu.Lock()
	d := &sdp{secure: g.med.secure, tag: "1", dtmf: g.med.dtmfPT}
	g.med.mu.Unlock()
	return g.describe(d)
}
