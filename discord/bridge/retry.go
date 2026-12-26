// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/hfcp"
)

// transient reports a failure worth trying again later: homewren or Discord
// didn't answer, or answered with a server error or a rate limit, after
// the clients' own retries.
func transient(err error) bool {
	var g *gaveUp
	if err == nil || errors.As(err, &g) || errors.Is(err, context.Canceled) {
		return false
	}
	return hfcp.Transient(err) || discordapi.Transient(err)
}

// gaveUp is a transient failure persist stopped trying: both services
// answered, so the trouble is this one event, not an outage.
type gaveUp struct {
	err   error
	tries int
}

func (g *gaveUp) Error() string {
	return fmt.Sprintf("%v (gave up after %d tries while homewren and Discord answered)", g.err, g.tries)
}
func (g *gaveUp) Unwrap() error { return g.err }

// poisonTries is how often an event may fail transiently while homewren and
// Discord both answer before persist gives up on it.
const poisonTries = 5

func (b *Bridge) minBackoff() time.Duration {
	if b.cfg.MinBackoff > 0 {
		return b.cfg.MinBackoff
	}
	return time.Second
}

// persist runs f until it succeeds, fails for good, or ctx ends. A
// transient failure is tried again with backoff (doubling, at most a
// minute apart) for as long as homewren or Discord is down, however long that
// is: events wait in order rather than being dropped. If both answer and f
// still fails transiently poisonTries times, persist returns a *gaveUp, so
// one bad event can't hold up the rest for ever.
func (b *Bridge) persist(ctx context.Context, what string, f func() error) error {
	min := b.minBackoff()
	backoff, max := min, 60*min
	poisoned := 0
	for {
		err := f()
		if err == nil || ctx.Err() != nil || !transient(err) {
			return err
		}
		if b.healthy(ctx) {
			if poisoned++; poisoned >= poisonTries {
				return &gaveUp{err, poisoned}
			}
		}
		b.waits.Add(1)
		b.log.Printf("%s: %v; trying again in %v", what, err, backoff)
		if sleepCtx(ctx, backoff) != nil {
			return ctx.Err()
		}
		if backoff *= 2; backoff > max {
			backoff = max
		}
	}
}

// healthy reports whether homewren and Discord both answer.
func (b *Bridge) healthy(ctx context.Context) bool {
	return b.hfcp.Ping(ctx) == nil && b.dc.Ping(ctx) == nil
}
