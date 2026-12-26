// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"

	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/hfcp"
)

// Discord people's presence in HFCP (spec §6.12, §10.3): online, idle and
// dnd as they are, with "on their phone" when that is the only place they
// are online; offline and invisible look the same on Discord, and here.
// Activities and custom statuses are ignored.
//
// It comes only if the bot's Presence Intent is on in the developer portal,
// only for people in a server the bot is in, and goes to homewren only for
// people the bridge already knows; homewren shows it to those who share a
// portal with them. Nothing goes the other way: Discord's lock is red, so
// homewren never tells this bridge the owner's status and it never asks.
//
// homewren forgets a report after ten minutes, so the bridge repeats those that
// aren't offline while its Discord session is up.

const (
	presenceRefresh = 4 * time.Minute
	maxPresences    = 100_000 // people kept in memory (a big server's members)
)

type presenceState struct {
	State  string `json:"state"`
	Mobile bool   `json:"mobile,omitempty"`
}

var offline = presenceState{State: "offline"}

type presences struct {
	mu    sync.Mutex
	now   map[string]presenceState // Discord user id → state, unless offline
	told  map[string]presenceState // what homewren was last told, unless offline
	dirty map[string]bool          // to tell homewren
	wake  chan struct{}
}

func newPresences() presences {
	return presences{now: map[string]presenceState{}, told: map[string]presenceState{}, dirty: map[string]bool{}, wake: make(chan struct{}, 1)}
}

// stateOf translates a Discord presence.
func stateOf(p discordapi.PresenceUpdate) presenceState {
	switch p.Status {
	case "online":
		c := p.ClientStatus
		return presenceState{State: "online", Mobile: c.Mobile == "online" && c.Desktop != "online" && c.Web != "online"}
	case "idle", "dnd":
		return presenceState{State: p.Status}
	}
	return offline
}

func (b *Bridge) onPresence(ps ...discordapi.PresenceUpdate) {
	b.pres.mu.Lock()
	for _, p := range ps {
		id, st := p.User.ID, stateOf(p)
		if id == "" {
			continue
		}
		if st == offline {
			delete(b.pres.now, id)
		} else if _, ok := b.pres.now[id]; ok || len(b.pres.now) < maxPresences {
			b.pres.now[id] = st
		}
		b.pres.dirty[id] = true
	}
	b.pres.mu.Unlock()
	b.wakePresence()
}

func (b *Bridge) wakePresence() {
	select {
	case b.pres.wake <- struct{}{}:
	default:
	}
}

// newSession: Discord says anew who is online (GUILD_CREATE); whoever it
// doesn't mention is offline.
func (b *Bridge) presenceNewSession() {
	b.pres.mu.Lock()
	clear(b.pres.now)
	b.pres.mu.Unlock()
	b.presenceAgain()
}

// presenceAgain tells homewren everything again (it restarted, or a new session).
func (b *Bridge) presenceAgain() {
	b.pres.mu.Lock()
	for id := range b.pres.now {
		b.pres.dirty[id] = true
	}
	for id := range b.pres.told {
		b.pres.dirty[id] = true
	}
	clear(b.pres.told)
	b.pres.mu.Unlock()
	b.wakePresence()
}

// presenceSeen: someone came into a portal, so more people may see what
// Discord said of them earlier: homewren works that out at each report.
func (b *Bridge) presenceSeen(id string) {
	b.pres.mu.Lock()
	_, ok := b.pres.now[id]
	if ok {
		delete(b.pres.told, id)
		b.pres.dirty[id] = true
	}
	b.pres.mu.Unlock()
	if ok {
		b.wakePresence()
	}
}

// presenceLoop tells homewren what changed. It has its own goroutine, so
// neither a flood of presences nor homewren being down holds up messages.
func (b *Bridge) presenceLoop(ctx context.Context) error {
	settle := min(2*b.minBackoff(), 2*time.Second) // a new session's GUILD_CREATEs arrive together
	refresh := time.NewTicker(presenceRefresh)
	defer refresh.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-refresh.C:
			if !b.gw.Live() {
				continue // not heard from Discord: let homewren forget
			}
			b.pres.mu.Lock()
			for id := range b.pres.told {
				b.pres.dirty[id] = true
			}
			clear(b.pres.told)
			b.pres.mu.Unlock()
		case <-b.pres.wake:
		}
		if err := sleepCtx(ctx, settle); err != nil {
			return err
		}
		b.tellPresences(ctx)
	}
}

func (b *Bridge) tellPresences(ctx context.Context) {
	b.pres.mu.Lock()
	todo := b.pres.dirty
	b.pres.dirty = map[string]bool{}
	b.pres.mu.Unlock()
	for id := range todo {
		if b.isBot(id) {
			continue
		}
		u := b.st.User(id)
		if u == nil {
			continue // nobody in HFCP has met them
		}
		b.pres.mu.Lock()
		st, on := b.pres.now[id]
		told, was := b.pres.told[id]
		b.pres.mu.Unlock()
		if !on {
			st = offline
		}
		if on && was && told == st {
			continue
		}
		err := b.hfcp.Do(ctx, http.MethodPut, "/bridge/users/"+url.PathEscape(u.Addr)+"/presence", "", st, nil)
		if ctx.Err() != nil {
			return
		}
		if hfcp.Transient(err) {
			// homewren is down: the rest waits too. It is told again when it's back.
			b.pres.mu.Lock()
			for id := range todo {
				b.pres.dirty[id] = true
			}
			b.pres.mu.Unlock()
			time.AfterFunc(10*b.minBackoff(), b.wakePresence)
			return
		}
		if err != nil {
			b.log.Printf("presence of %s: %v", u.Addr, err)
			continue
		}
		b.pres.mu.Lock()
		if on {
			b.pres.told[id] = st
		} else {
			delete(b.pres.told, id)
		}
		b.pres.mu.Unlock()
	}
}

func (b *Bridge) onPresenceUpdate(data json.RawMessage) error {
	var p discordapi.PresenceUpdate
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	b.onPresence(p)
	return nil
}
