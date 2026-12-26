// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import "context"

// Link links a Discord channel to a portal owned by the bridge's owner, as
// the "link" command does. It is the one hook the conformance adapter
// (cmd/homewren-discord-conformance) needs to make portals on demand; the
// bridge itself never calls it.
func (b *Bridge) Link(ctx context.Context, channel string) error {
	select {
	case <-b.ready: // the Discord session is up
	case <-ctx.Done():
		return ctx.Err()
	}
	_, err := b.link(ctx, channel, "")
	return err
}
