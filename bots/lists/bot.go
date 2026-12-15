// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// What the bot does with each event. Everything is answered so that a
// replay after a crash is harmless: answers to commands and buttons use the
// interaction's id as their txn (the server's default), and answers to
// mentions use the mentioning message's id.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// commands are declared at start-up (spec §11.5); apps offer them on "/".
var commands = []map[string]any{
	{"name": "add", "description": "Put something on the shopping list", "options": []map[string]any{
		{"name": "item", "description": "What to buy", "type": "text", "required": true},
		{"name": "qty", "description": "How many", "type": "integer"},
	}},
	{"name": "list", "description": "Show the shopping list, with a button for each thing"},
	{"name": "done", "description": "Take something off the list", "options": []map[string]any{
		{"name": "item", "description": "What you bought", "type": "text", "required": true},
	}},
	{"name": "clear", "description": "Empty the list"},
}

const help = "I keep this conversation's shopping list. Use /add milk, /list, /done milk or /clear, or write \"@%s add milk\"."

type bot struct {
	c    *client
	st   *store
	self string // the bot's own address
	log  *log.Logger
}

func (b *bot) run(ctx context.Context) error {
	var me struct {
		Addr string `json:"addr"`
	}
	if err := b.c.do(ctx, "GET", "/me", nil, &me); err != nil {
		return fmt.Errorf("signing in: %w", err)
	}
	b.self = me.Addr
	if err := b.c.do(ctx, "PUT", "/bots/"+url.PathEscape(b.self)+"/commands", commands, nil); err != nil {
		return fmt.Errorf("declaring commands: %w", err)
	}
	if b.st.cursor() == 0 {
		// A new bot starts from now, not from the past.
		var s struct {
			Seq int64 `json:"seq"`
		}
		if err := b.c.do(ctx, "GET", "/sync?limit=1", nil, &s); err != nil {
			return err
		}
		if err := b.st.setCursor(s.Seq); err != nil {
			return err
		}
	}
	b.log.Printf("running as %s", b.self)
	for {
		after := b.st.cursor()
		var feed struct {
			Next   int64   `json:"next"`
			Events []event `json:"events"`
		}
		if err := b.c.do(ctx, "GET", fmt.Sprintf("/events?after=%d&timeout=30", after), nil, &feed); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var e *apiError
			if errors.As(err, &e) && e.Status == 401 {
				return fmt.Errorf("the server refused the bot's token (disabled, deleted or replaced): %w", err)
			}
			b.log.Printf("events: %v", err)
			select {
			case <-time.After(3 * time.Second):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		for _, ev := range feed.Events {
			if err := b.handle(ctx, ev); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				b.log.Printf("%s %d: %v", ev.Type, ev.Seq, err)
			}
		}
		if feed.Next > after {
			if err := b.st.setCursor(feed.Next); err != nil {
				return err
			}
		}
	}
}

func (b *bot) handle(ctx context.Context, ev event) error {
	switch ev.Type {
	case "interaction.new":
		var in interaction
		if err := json.Unmarshal(ev.Data, &in); err != nil {
			return err
		}
		if in.Expired {
			return nil // too old to answer
		}
		return b.interaction(ctx, in)
	case "msg.new":
		var m message
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return err
		}
		if m.Deleted || m.Body == nil || localpart(m.From.Addr) == localpart(b.self) {
			return nil
		}
		return b.mention(ctx, m)
	case "member.added":
		var a struct {
			Addr string `json:"addr"`
		}
		json.Unmarshal(ev.Data, &a)
		if localpart(a.Addr) == localpart(b.self) {
			return b.send(ctx, ev.Conv, fmt.Sprintf("hello:%d", ev.Seq), "", fmt.Sprintf(help, b.self), nil)
		}
	}
	return nil
}

// interaction answers a command or a button.
func (b *bot) interaction(ctx context.Context, in interaction) error {
	if in.Kind == "action" {
		id, ok := strings.CutPrefix(in.Action, "got-")
		n, err := strconv.Atoi(id)
		if !ok || err != nil {
			return nil
		}
		l, err := b.st.update(in.Conv, func(l *list) { l.remove(n, "") })
		if err != nil {
			return err
		}
		text, acts := render(l)
		return b.respond(ctx, in.ID, map[string]any{"type": "update", "message": map[string]any{"body": map[string]string{"text": text}, "actions": acts}})
	}
	var text string
	var acts []action
	switch in.Command {
	case "add":
		var what string
		var qty int
		json.Unmarshal(in.Options["item"], &what)
		json.Unmarshal(in.Options["qty"], &qty)
		text = b.add(in.Conv, what, qty, in.By)
	case "list":
		l, err := b.st.update(in.Conv, func(*list) {})
		if err != nil {
			return err
		}
		text, acts = render(l)
	case "done":
		var what string
		json.Unmarshal(in.Options["item"], &what)
		text = b.done(in.Conv, what)
	case "clear":
		text = b.clear(in.Conv)
	default:
		return nil
	}
	msg := map[string]any{"type": "msg.text", "body": map[string]string{"text": text}}
	if len(acts) > 0 {
		msg["actions"] = acts
	}
	return b.respond(ctx, in.ID, map[string]any{"type": "message", "message": msg})
}

// mention answers "@lists add milk" and friends, replying to the message.
func (b *bot) mention(ctx context.Context, m message) error {
	mentioned := false
	for _, s := range m.Body.Spans {
		if s.T == "mention" && localpart(s.Addr) == localpart(b.self) {
			mentioned = true
		}
	}
	var words []string
	for _, w := range strings.Fields(m.Body.Text) {
		if !strings.HasPrefix(w, "@") {
			words = append(words, w)
		}
	}
	verb, rest := "", ""
	if len(words) > 0 {
		verb, rest = strings.ToLower(strings.TrimPrefix(words[0], "/")), strings.Join(words[1:], " ")
	}
	var text string
	var acts []action
	switch verb {
	case "add":
		what, qty := splitQty(rest)
		text = b.add(m.Conv, what, qty, m.From.Addr)
	case "list":
		l, err := b.st.update(m.Conv, func(*list) {})
		if err != nil {
			return err
		}
		text, acts = render(l)
	case "done", "got", "bought":
		text = b.done(m.Conv, rest)
	case "clear":
		text = b.clear(m.Conv)
	default:
		if !mentioned {
			return nil // a reply to the bot that isn't for it
		}
		text = fmt.Sprintf(help, b.self)
	}
	return b.send(ctx, m.Conv, "re:"+m.ID, m.ID, text, acts)
}

func (b *bot) add(conv, what string, qty int, by string) string {
	what = strings.TrimSpace(what)
	if what == "" {
		return "Add what? For example: /add milk"
	}
	if len([]rune(what)) > 100 {
		return "That's a long name for one thing; keep it under 100 characters."
	}
	var it item
	l, err := b.st.update(conv, func(l *list) { it = l.add(what, qty, by) })
	if err != nil {
		b.log.Print(err)
		return "Sorry, I couldn't save the list."
	}
	return fmt.Sprintf("Added %s. %s on the list.", it, count(len(l.Items)))
}

func (b *bot) done(conv, what string) string {
	var it item
	var ok bool
	if _, err := b.st.update(conv, func(l *list) { it, ok = l.remove(0, strings.TrimSpace(what)) }); err != nil {
		b.log.Print(err)
		return "Sorry, I couldn't save the list."
	}
	if !ok {
		return fmt.Sprintf("%q isn't on the list.", what)
	}
	return "Took " + it.Text + " off the list."
}

func (b *bot) clear(conv string) string {
	var n int
	if _, err := b.st.update(conv, func(l *list) { n = len(l.Items); l.Items = nil }); err != nil {
		b.log.Print(err)
		return "Sorry, I couldn't save the list."
	}
	return fmt.Sprintf("Cleared the list (%s).", count(n))
}

// render is the list as text (which must make sense without buttons, for
// apps that don't show them) plus a "Got …" button for each of the first ten.
func render(l list) (string, []action) {
	if len(l.Items) == 0 {
		return "The shopping list is empty.", []action{}
	}
	var sb strings.Builder
	sb.WriteString("Shopping list:")
	acts := []action{}
	for _, it := range l.Items {
		fmt.Fprintf(&sb, "\n- %s (%s)", it, it.By)
		if len(acts) < 10 {
			label := "Got " + it.Text
			if r := []rune(label); len(r) > 80 {
				label = string(r[:79]) + "…"
			}
			acts = append(acts, action{ID: "got-" + strconv.Itoa(it.ID), Label: label})
		}
	}
	if len(l.Items) > 10 {
		sb.WriteString("\n(Buttons for the first ten; /done takes off any.)")
	}
	return sb.String(), acts
}

func (b *bot) respond(ctx context.Context, id string, body map[string]any) error {
	err := b.c.do(ctx, "POST", "/interactions/"+url.PathEscape(id)+"/respond", body, nil)
	if isCode(err, "not_found") {
		return nil // answered too late (15 minutes), or the bot was removed
	}
	return err
}

func (b *bot) send(ctx context.Context, conv, txn, replyTo, text string, acts []action) error {
	in := map[string]any{"txn": txn, "type": "msg.text", "body": map[string]string{"text": text}}
	if replyTo != "" {
		in["reply_to"] = replyTo
	}
	if len(acts) > 0 {
		in["actions"] = acts
	}
	err := b.c.do(ctx, "POST", "/conversations/"+url.PathEscape(conv)+"/messages", in, nil)
	if isCode(err, "not_found") || isCode(err, "forbidden") {
		return nil // no longer in that conversation
	}
	return err
}

// splitQty reads "2 eggs", "eggs 2" or "eggs x2".
func splitQty(s string) (string, int) {
	w := strings.Fields(s)
	if len(w) < 2 {
		return s, 0
	}
	if n, err := strconv.Atoi(w[0]); err == nil && n > 0 {
		return strings.Join(w[1:], " "), n
	}
	last := strings.TrimLeft(strings.ToLower(w[len(w)-1]), "x×")
	if n, err := strconv.Atoi(last); err == nil && n > 0 {
		return strings.Join(w[:len(w)-1], " "), n
	}
	return s, 0
}

func count(n int) string {
	if n == 1 {
		return "1 thing"
	}
	return itoa(n) + " things"
}

func itoa(n int) string { return strconv.Itoa(n) }
