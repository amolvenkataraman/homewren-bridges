// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"fmt"
	"time"

	"homewren-bridges/phone/sipline"
)

// What a line may spend in a day (UTC). Everything is written down before
// it is spent: a crash, or calls at the same time, can't get round a limit.

// use is what a line has spent in a day.
type use struct {
	Calls   int `json:"calls"`
	Seconds int `json:"seconds"` // calling out
	In      int `json:"in"`      // calls coming in, voicemail among them
	Voice   int `json:"voice"`   // voicemail
	Texts   int `json:"texts"`
}

func (u use) plus(a use) use {
	return use{u.Calls + a.Calls, u.Seconds + a.Seconds, u.In + a.In, u.Voice + a.Voice, u.Texts + a.Texts}
}

func (u use) times(n int) use {
	return use{n * u.Calls, n * u.Seconds, n * u.In, n * u.Voice, n * u.Texts}
}

func today() string { return time.Now().UTC().Format("2006-01-02") }

func (l *line) useKey(day string) string { return "use/" + l.ID + "/" + day }

// used is what today has cost so far.
func (l *line) used() use {
	l.budget.Lock()
	defer l.budget.Unlock()
	return l.usedNow()
}

// usedNow is used with l.budget held. Days that are yet to come were written
// while the clock was ahead: they count today, once, so that setting it
// back neither gives a new budget nor takes away that of the days to come.
func (l *line) usedNow() use {
	var sum use
	day := l.useKey(today())
	l.b.st.Get(day, &sum)
	for _, k := range l.b.st.Keys("use/" + l.ID + "/") {
		var u use
		if k <= day || !l.b.st.Get(k, &u) {
			continue
		}
		sum = sum.plus(u)
		if err := l.b.st.Put(day, sum); err == nil {
			l.b.st.Delete(k)
		}
	}
	return sum
}

// spend counts something against today.
func (l *line) spend(add use) error {
	l.budget.Lock()
	defer l.budget.Unlock()
	l.usedNow()
	return l.spendOn(today(), add)
}

func (l *line) spendOn(day string, add use) error {
	var u use
	l.b.st.Get(l.useKey(day), &u)
	u = u.plus(add)
	u = use{max(u.Calls, 0), max(u.Seconds, 0), max(u.In, 0), max(u.Voice, 0), max(u.Texts, 0)}
	old := l.useKey(time.Now().UTC().AddDate(0, 0, -7).Format("2006-01-02"))
	for _, k := range l.b.st.Keys("use/" + l.ID + "/") {
		if k < old {
			l.b.st.Delete(k)
		}
	}
	return l.b.st.Put(l.useKey(day), u)
}

// room is how many seconds of a kind are left today.
func (l *line) room(kind use) int { return l.roomIn(l.used(), kind) }

func (l *line) roomIn(u, kind use) int {
	left := 1 << 30
	if kind.Seconds > 0 {
		left = min(left, 60*l.MaxMinutesPerDay-u.Seconds)
	}
	if kind.In > 0 {
		left = min(left, 60*l.MaxMinutesInPerDay-u.In)
	}
	if kind.Voice > 0 {
		left = min(left, 60*l.MaxVoicemailMinutesPerDay-u.Voice)
	}
	return max(left, 0)
}

// The kinds of minutes a call is made of.
var (
	minuteOut   = use{Seconds: 1}
	minuteIn    = use{In: 1}
	minuteVoice = use{In: 1, Voice: 1}
)

// meter pays for a call's time ahead, a minute at a time.
type meter struct {
	l     *line
	kind  use
	day   string    // of the last minute
	until time.Time // paid until then
	step  int       // the size of the last one
}

// next pays for the next minute, or what is left of the day. false: there
// is nothing left, or it can't be written down.
func (m *meter) next(now time.Time) bool {
	m.l.budget.Lock()
	defer m.l.budget.Unlock()
	n := min(60, m.l.roomIn(m.l.usedNow(), m.kind))
	if n <= 0 {
		return false
	}
	day := today()
	if err := m.l.spendOn(day, m.kind.times(n)); err != nil {
		m.l.b.log.Printf("line %s: %v", m.l.ID, err)
		return false
	}
	if m.until.Before(now) {
		m.until = now
	}
	m.day, m.step, m.until = day, n, m.until.Add(time.Duration(n)*time.Second)
	return true
}

// ok says whether the call may go on, paying as it does.
func (m *meter) ok(now time.Time) bool {
	return m == nil || now.Before(m.until.Add(-time.Second)) || m.next(now)
}

// connected: the time paid for at dialling starts now.
func (m *meter) connected(now time.Time) {
	if m != nil {
		m.until = now.Add(time.Duration(m.step) * time.Second)
	}
}

// stop gives back what the last minute didn't use.
func (m *meter) stop(now time.Time) {
	if m == nil || m.day == "" {
		return
	}
	m.l.budget.Lock()
	defer m.l.budget.Unlock()
	if back := min(int(m.until.Sub(now).Seconds()), m.step); back > 0 {
		m.l.spendOn(m.day, m.kind.times(-back))
	}
	m.day = ""
}

// used up: the owner is told, once a day for each limit.
func (l *line) full(what, setting string) {
	b := l.b
	text := fmt.Sprintf("%s has used up its %s for today, so more are refused until midnight UTC. It's a limit against surprise bills: %s in the phone bridge's config.", l.Label, what, setting)
	b.note("full:"+l.ID+":"+setting+":"+today(), text)
}

// ends keeps the calls that the provider must still be told the end of.
type ends struct{ l *line }

func (e ends) key(id string) string        { return "dialog/" + e.l.ID + "/" + id }
func (e ends) Save(d sipline.Dialog) error { return e.l.b.st.Put(e.key(d.ID), d) }
func (e ends) Drop(id string)              { e.l.b.st.Delete(e.key(id)) }
func (e ends) All() (out []sipline.Dialog) {
	for _, k := range e.l.b.st.Keys("dialog/" + e.l.ID + "/") {
		var d sipline.Dialog
		if e.l.b.st.Get(k, &d) {
			out = append(out, d)
		}
	}
	return out
}
