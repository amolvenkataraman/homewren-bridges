// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"strings"
	"testing"
)

type msg struct {
	ID   string `json:"id"`
	From struct {
		Addr string `json:"addr"`
	} `json:"from"`
	Body *struct {
		Text string `json:"text"`
	} `json:"body"`
	ReplyTo     *string  `json:"reply_to"`
	Edited      bool     `json:"edited"`
	Actions     []action `json:"actions"`
	Interaction *struct {
		By      string `json:"by"`
		Command string `json:"command"`
	} `json:"interaction"`
}

func (p *person) history(conv string) []msg {
	var page struct {
		Messages []msg `json:"messages"`
	}
	p.must("GET", "/conversations/"+conv+"/messages?limit=100", nil, &page)
	return page.Messages
}

// last waits for the newest message from the bot to say something containing want.
func (p *person) last(conv, want string) msg {
	p.t.Helper()
	var got msg
	waitFor(p.t, "the bot to say "+want, func() bool {
		h := p.history(conv)
		for i := len(h) - 1; i >= 0; i-- {
			if h[i].From.Addr == "lists" && h[i].Body != nil && strings.Contains(h[i].Body.Text, want) {
				got = h[i]
				return true
			}
		}
		return false
	})
	return got
}

func TestListsBot(t *testing.T) {
	base := startHomewren(t)
	alice := login(t, base, "alice", "alice-password")
	bob := register(t, base, "bob")

	// Alice makes the bot; it reaches nothing, so the family group stays local.
	var made struct {
		Token string `json:"token"`
	}
	alice.must("POST", "/bots", map[string]any{"username": "lists", "display_name": "Lists", "about": "The family shopping list"}, &made)
	state := filepath.Join(t.TempDir(), "lists.json")
	start := func() (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runBot(ctx, base, made.Token, state, log.New(io.Discard, "", 0)) }()
		return func() {
			cancel()
			if err := <-done; err != nil && err != context.Canceled {
				t.Errorf("bot: %v", err)
			}
		}
	}
	stop := start()

	var conv struct {
		ID       string `json:"id"`
		Security struct {
			Level string `json:"level"`
		} `json:"security"`
	}
	alice.must("POST", "/conversations", map[string]any{"type": "group", "title": "Family", "members": []string{"bob"}}, &conv)
	var cmds []map[string]any
	waitFor(t, "the bot's commands", func() bool {
		var bots []struct {
			Commands []any `json:"commands"`
		}
		alice.must("GET", "/bots", nil, &bots)
		return len(bots) == 1 && len(bots[0].Commands) == 4
	})
	alice.must("POST", "/conversations/"+conv.ID+"/members", map[string]any{"addr": "lists"}, &conv)
	if conv.Security.Level != "local" {
		t.Fatalf("a bot that reaches nothing changed the lock: %s", conv.Security.Level)
	}
	bob.last(conv.ID, "shopping list")
	bob.must("GET", "/conversations/"+conv.ID+"/commands", nil, &cmds)
	if len(cmds) != 4 || cmds[0]["bot"] != "lists" {
		t.Fatalf("commands: %v", cmds)
	}

	// A command.
	bob.must("POST", "/conversations/"+conv.ID+"/commands", map[string]any{"txn": "c1", "bot": "lists", "name": "add",
		"options": map[string]any{"item": "milk", "qty": 2}}, nil)
	m := bob.last(conv.ID, "Added milk ×2")
	if m.Interaction == nil || m.Interaction.By != "bob" || m.Interaction.Command != "add" {
		t.Fatalf("answer: %+v", m)
	}

	// A mention, answered as a reply.
	text := "@lists add bread"
	var sent msg
	alice.must("POST", "/conversations/"+conv.ID+"/messages", map[string]any{"txn": "m1", "type": "msg.text",
		"body": map[string]any{"text": text, "spans": []map[string]any{{"t": "mention", "s": 0, "e": 6, "addr": "lists"}}}}, &sent)
	m = bob.last(conv.ID, "Added bread")
	if m.ReplyTo == nil || *m.ReplyTo != sent.ID {
		t.Fatalf("mention answer: %+v", m)
	}
	// A message that doesn't mention it never reaches it (reads: mentions).
	alice.must("POST", "/conversations/"+conv.ID+"/messages", map[string]any{"txn": "m2", "type": "msg.text", "body": map[string]any{"text": "add cake"}}, nil)

	// The list, with buttons; pressing one updates the same message.
	bob.must("POST", "/conversations/"+conv.ID+"/commands", map[string]any{"txn": "c2", "bot": "lists", "name": "list"}, nil)
	l := bob.last(conv.ID, "Shopping list:")
	if !strings.Contains(l.Body.Text, "milk ×2 (bob)") || !strings.Contains(l.Body.Text, "bread (alice)") || strings.Contains(l.Body.Text, "cake") || len(l.Actions) != 2 {
		t.Fatalf("list: %+v", l)
	}
	alice.must("POST", "/messages/"+l.ID+"/actions/"+l.Actions[0].ID, nil, nil)
	waitFor(t, "the list to update", func() bool {
		var now msg
		bob.must("GET", "/messages/"+l.ID, nil, &now)
		return now.Edited && !strings.Contains(now.Body.Text, "milk") && len(now.Actions) == 1
	})

	// A restart keeps the list and doesn't answer anything twice.
	stop()
	bob.must("POST", "/conversations/"+conv.ID+"/commands", map[string]any{"txn": "c3", "bot": "lists", "name": "done",
		"options": map[string]any{"item": "bread"}}, nil)
	stop = start()
	defer stop()
	bob.last(conv.ID, "Took bread off")
	bob.must("POST", "/conversations/"+conv.ID+"/commands", map[string]any{"txn": "c4", "bot": "lists", "name": "list"}, nil)
	bob.last(conv.ID, "The shopping list is empty.")
	n := 0
	for _, h := range bob.history(conv.ID) {
		if h.Body != nil && strings.Contains(h.Body.Text, "Took bread off") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("answered %d times across the restart", n)
	}
}
