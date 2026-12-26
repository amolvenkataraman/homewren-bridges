// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"homewren-bridges/discord/hfcp"
)

const help = `Discord bridge commands:
channels: list the Discord channels the bot can see
link <channel id>: bridge a channel into a new conversation you own
unlink <channel id>: stop bridging a channel (the conversation stays)
You can also start a chat with discord/<channel id> or discord/<user id> in New chat.`

// command answers the owner when they write to the bridge's own user in
// their direct conversation with it. Nobody else can reach that user.
func (b *Bridge) command(ctx context.Context, conv string, m *hfcp.Message) error {
	if !b.owner(m.From.Addr) || m.Origin != nil || m.Deleted {
		return nil
	}
	c, err := b.conv(ctx, conv)
	if err != nil {
		return err
	}
	if c.Type != "direct" || !c.Has(b.self.User) {
		return nil
	}
	args := strings.Fields(m.Text())
	if len(args) == 0 {
		return nil
	}
	var reply string
	switch strings.ToLower(args[0]) {
	case "channels":
		reply = b.listChannels()
	case "link", "unlink":
		if len(args) != 2 {
			reply = "Usage: " + args[0] + " <channel id>"
			break
		}
		ch := strings.Trim(args[1], "<#>")
		if strings.ToLower(args[0]) == "unlink" {
			if b.st.Portal(ch) == nil {
				reply = "That channel isn't linked."
			} else if err := b.unlink(ch); err != nil {
				reply = "Couldn't unlink: " + err.Error()
			} else {
				reply = "Unlinked. The conversation stays, but nothing crosses any more."
			}
			break
		}
		if p := b.st.Portal(ch); p != nil {
			reply = fmt.Sprintf("#%s is already linked.", p.Name)
			break
		}
		p, err := b.link(ctx, ch, "")
		switch {
		case err != nil:
			reply = "Couldn't link: " + err.Error()
		default:
			reply = fmt.Sprintf("Linked #%s. It's in your conversations now.", p.Name)
		}
	default:
		reply = help
	}
	in := hfcp.SendInput{Txn: "reply:" + m.ID, Type: "msg.text", Body: &hfcp.Body{Text: reply}, ReplyTo: &m.ID}
	return b.hfcp.Do(ctx, "POST", "/conversations/"+url.PathEscape(conv)+"/messages", "", in, nil)
}

func (b *Bridge) listChannels() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.channels) == 0 {
		return "The bot can't see any text channels. Invite it to a Discord server first."
	}
	var lines []string
	for _, c := range b.channels {
		mark := ""
		if b.st.Portal(c.ID) != nil {
			mark = " (linked)"
		}
		lines = append(lines, fmt.Sprintf("#%s: %s%s", c.Name, c.ID, mark))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}
