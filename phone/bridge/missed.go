// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"fmt"
	"time"

	"homewren-bridges/phone/hfcp"
)

// Calls that can't be taken (the line is busy, the day's minutes are used
// up) are written down at once and logged in the chats one after the other,
// by themselves: robocalls come in floods, and what is logged about them
// must never hold up a call that can ring.

// missedCalls is what one number's calls still have to have logged.
type missedCalls struct {
	New    int       `json:"new"` // since the last one logged
	First  time.Time `json:"first"`
	Logged time.Time `json:"logged,omitzero"`
}

const (
	missedEvery = 10 * time.Minute // calls from one number within this become one entry
	missedMost  = 300              // numbers waiting at once
)

func (l *line) missedKey(number string) string { return "missed/" + l.ID + "/" + number }

// missed takes note of a call that can't be taken.
func (l *line) missed(number string) {
	b, k := l.b, l.missedKey(number)
	b.missMu.Lock()
	defer b.missMu.Unlock()
	var m missedCalls
	if !b.st.Get(k, &m) && len(b.st.Keys("missed/"+l.ID+"/")) >= missedMost {
		b.log.Printf("line %s: too many missed calls to log them all", l.ID)
		b.note("missed:"+l.ID+":"+today(), fmt.Sprintf("So many different numbers called %s at once that not every missed call is listed. Your phone company has them all.", l.Label))
		return
	}
	if m.New++; m.New == 1 {
		m.First = time.Now().UTC()
	}
	if err := b.st.Put(k, m); err != nil {
		b.log.Printf("line %s: a missed call: %v", l.ID, err)
	}
	poke(b.misses)
}

// due: the first call is logged at once, and what follows it as one more
// entry when the time is up.
func (m missedCalls) due(now time.Time, every time.Duration) bool {
	return m.New > 0 && m.rested(now, every)
}

// rested: nothing was logged for a while, or the clock was ahead when it was.
func (m missedCalls) rested(now time.Time, every time.Duration) bool {
	return now.Sub(m.Logged) >= every || m.Logged.After(now)
}

func (b *Bridge) missedLoop(ctx context.Context) error {
	every := b.short(missedEvery)
	for {
		left := false
		for _, l := range b.lines {
			prefix := l.missedKey("")
			for _, k := range b.st.Keys(prefix) {
				for b.ringing.Load() > 0 { // first things first
					if sleepCtx(ctx, 50*time.Millisecond) != nil {
						return ctx.Err()
					}
				}
				var m missedCalls
				b.st.Get(k, &m)
				now := time.Now().UTC()
				if !m.due(now, every) {
					if m.New == 0 && m.rested(now, every) {
						b.missMu.Lock()
						if b.st.Get(k, &m); m.New == 0 {
							b.st.Delete(k)
						}
						b.missMu.Unlock()
					} else {
						left = true
					}
					continue
				}
				number := k[len(prefix):]
				err := l.logMissed(ctx, number)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				left = true
				if err != nil && !hfcp.IsCode(err, "conflict.call") { // in a call with this number now: they'll know
					b.log.Printf("line %s: a missed call isn't logged: %v", l.ID, err)
					if !permanent(err) {
						break // the rest would fare no better; soon again
					}
				}
				b.missMu.Lock()
				seen := m.New
				b.st.Get(k, &m)
				m.New, m.Logged = m.New-seen, now
				b.st.Put(k, m)
				b.missMu.Unlock()
			}
		}
		var again <-chan time.Time
		if left {
			again = time.After(b.short(30 * time.Second))
		}
		select {
		case <-b.misses:
		case <-again:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (l *line) logMissed(ctx context.Context, number string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for again := false; ; again = true {
		conv, err := l.b.portal(ctx, number, "")
		if err == nil {
			err = l.b.hfcp.MissedCall(ctx, conv, l.ID)
		}
		if again || !l.b.portalGone(number, err) {
			return err
		}
	}
}
