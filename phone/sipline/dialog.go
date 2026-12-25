// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/emiago/sipgo/sip"
)

// Dialog is what it takes to end a call at the provider, even after a
// restart. It is written down before a call can cost anything, and
// forgotten once the provider has confirmed that the call is over.
type Dialog struct {
	ID       string    `json:"id"` // Call-ID
	Number   string    `json:"number"`
	Local    string    `json:"local"`
	LocalTag string    `json:"local_tag"`
	Remote   string    `json:"remote"`
	FarTag   string    `json:"far_tag"`
	Target   string    `json:"target"`
	Routes   []string  `json:"routes,omitempty"`
	Seq      uint32    `json:"seq"`
	Peer     string    `json:"peer"` // the provider's server that has the call
	Up       time.Time `json:"up"`
	Over     time.Time `json:"over,omitzero"` // when we hung up
	Told     bool      `json:"told,omitempty"`
}

// Journal keeps dialogs across restarts.
type Journal interface {
	Save(Dialog) error
	Drop(id string)
	All() []Dialog
}

// memory is a Journal for tests and nothing else.
type memory struct{ m sync.Map }

func (j *memory) Save(d Dialog) error { j.m.Store(d.ID, d); return nil }
func (j *memory) Drop(id string)      { j.m.Delete(id) }
func (j *memory) All() (out []Dialog) {
	j.m.Range(func(_, v any) bool { out = append(out, v.(Dialog)); return true })
	return out
}

func (l *Line) dialogRequest(m sip.RequestMethod, d *Dialog, seq uint32) (*sip.Request, error) {
	var local, remote, target sip.Uri
	if err := errors.Join(sip.ParseUri(d.Local, &local), sip.ParseUri(d.Remote, &remote), sip.ParseUri(d.Target, &target)); err != nil {
		return nil, err
	}
	from := &sip.FromHeader{Address: local, Params: sip.NewParams()}
	from.Params.Add("tag", d.LocalTag)
	to := &sip.ToHeader{Address: remote, Params: sip.NewParams()}
	if d.FarTag != "" {
		to.Params.Add("tag", d.FarTag)
	}
	r := l.request(m, target, from, to, d.ID, seq)
	for _, v := range d.Routes {
		r.AppendHeader(sip.NewHeader("Route", v))
	}
	return r, nil
}

// How long to go on telling the provider that a call is over, and when to
// say that it hasn't worked yet.
const (
	closeFor  = 24 * time.Hour
	closeTell = 2 * time.Minute
)

// end sees to it that the provider hears that a call is over: it says so
// until it gets a final answer, over outages and restarts.
func (l *Line) end(d Dialog) {
	if d.Over.IsZero() {
		d.Over = time.Now().UTC()
	}
	if err := l.cfg.Journal.Save(d); err != nil {
		l.log.Printf("line %s: writing down a hangup: %v", l.cfg.Name, err)
	}
	l.mu.Lock()
	l.open++
	l.mu.Unlock()
	l.closers.Go(func() {
		defer func() { l.mu.Lock(); l.open--; l.mu.Unlock() }()
		for wait := l.quick(time.Second); ; wait = min(2*wait, l.quick(30*time.Second)) {
			for i, peer := range l.peersOf(&d) {
				if i > 0 && l.ctx.Err() != nil {
					break
				}
				done, err := l.bye(&d, peer)
				if done {
					l.cfg.Journal.Drop(d.ID)
					return
				}
				if err != nil && !d.Told {
					l.log.Printf("line %s: the provider doesn't know yet that a call is over (tried again): %v", l.cfg.Name, err)
				}
			}
			if time.Since(d.Over) > closeFor {
				l.log.Printf("line %s: giving up telling the provider that a call is over", l.cfg.Name)
				l.cfg.Journal.Drop(d.ID)
				return
			}
			if time.Since(d.Over) > l.quick(closeTell) && !d.Told {
				d.Told = true
				l.cfg.Journal.Save(d)
				if l.OnStuck != nil {
					go l.OnStuck(d)
				}
			}
			l.mu.Lock()
			ready := l.ready
			l.mu.Unlock()
			select {
			case <-l.ctx.Done():
				return // it is in the journal: the next start goes on
			case <-ready: // connected again
			case <-time.After(wait):
			}
		}
	})
}

// quick shortens waits in tests.
func (l *Line) quick(d time.Duration) time.Duration {
	if l.cfg.Fast {
		return d / 10
	}
	return d
}

// peersOf is whom to tell: the server that has the call, and the one we
// are connected to now, if that is another.
func (l *Line) peersOf(d *Dialog) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.peer.IsValid() {
		return nil
	}
	now := l.peer.String()
	old, err := netip.ParseAddrPort(d.Peer)
	known := false
	for _, p := range l.peers {
		known = known || err == nil && p == old.Addr()
	}
	if d.Peer == now || !known { // never talk to an address the provider has given up
		return []string{now}
	}
	return []string{now, d.Peer}
}

// bye says once that a call is over. done: the provider has settled it.
func (l *Line) bye(d *Dialog, peer string) (done bool, err error) {
	ctx, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	var auth *sip.Response
	for {
		d.Seq++
		r, err := l.dialogRequest(sip.BYE, d, d.Seq)
		if err != nil {
			return false, err
		}
		r.SetDestination(peer)
		if auth != nil {
			if err := l.authorize(r, auth); err != nil {
				return false, err
			}
		}
		res, err := l.do(ctx, r)
		if err != nil {
			if ctx.Err() != nil {
				l.deaf()
			}
			return false, err
		}
		c := res.StatusCode
		switch {
		case (c == 401 || c == 407) && auth == nil:
			auth = res
			continue
		case c >= 200 && c < 300:
			return true, nil
		case c == 481 || c == 404 || c == 410 || c == 604: // it has no such call; another server may
			if d.Peer == peer || len(l.peersOf(d)) < 2 {
				return true, nil
			}
		}
		return false, &byeError{c}
	}
}

type byeError struct{ code int }

func (e *byeError) Error() string { return fmt.Sprintf("it answered %d", e.code) }

// Ending is how many calls are over here that the provider hasn't
// confirmed the end of.
func (l *Line) Ending() int { l.mu.Lock(); defer l.mu.Unlock(); return l.open }

// leftovers ends the calls a crash or a stop left at the provider.
func (l *Line) leftovers() {
	for _, d := range l.cfg.Journal.All() {
		d.Seq += 1000 // higher than any the last run used
		l.end(d)
	}
}
