// SPDX-License-Identifier: AGPL-3.0-or-later

package loopback

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// Loop on its own: people's actions are logged and survive a reopen; the
// bridge's are not logged, and a nonce makes its posts idempotent.
func TestNetwork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "loop.json")
	n, err := OpenNetwork(path)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(n.AddUser(User{ID: "charlie", Name: "Charlie"}))
	must(n.AddUser(User{ID: "alice-loop", Name: "Alice", Account: "alice"}))
	if err := n.AddUser(User{ID: "Bad Id", Name: "x"}); err == nil {
		t.Fatal("bad id accepted")
	}
	must(n.CreateChat(Chat{ID: "picnic", Title: "Picnic", Members: []string{"alice-loop", "charlie"}},
		[]Message{{From: "charlie", Text: "before"}}, true))
	m, err := n.Post(Message{Chat: "picnic", From: "charlie", Text: "hello"})
	must(err)
	if _, err := n.Post(Message{Chat: "picnic", From: "dave", Text: "not a member"}); err == nil {
		t.Fatal("a stranger posted")
	}
	must(n.React(m.ID, "alice-loop", "👍", true))
	must(n.React(m.ID, "alice-loop", "👍", true)) // no change, no event

	b1, err := n.BridgePost(Message{Chat: "picnic", From: "bridge", Name: "Bob", Text: "from home"}, "m_1")
	must(err)
	b2, err := n.BridgePost(Message{Chat: "picnic", From: "bridge", Name: "Bob", Text: "from home"}, "m_1")
	must(err)
	if b1.ID != b2.ID || len(n.Messages("picnic")) != 3 {
		t.Fatalf("nonce: %s %s, %d messages", b1.ID, b2.ID, len(n.Messages("picnic")))
	}
	must(n.FailNext(1))
	if _, err := n.BridgePost(Message{Chat: "picnic", From: "bridge", Text: "x"}, "m_2"); !errors.Is(err, ErrRejected) {
		t.Fatalf("fail next: %v", err)
	}

	// Reopen: everything is still there, and the log reads the same.
	n2, err := OpenNetwork(path)
	must(err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	evs, err := n2.Events(ctx, 0)
	must(err)
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	if len(kinds) != 3 || kinds[0] != "chat" || kinds[1] != "message" || kinds[2] != "react" {
		t.Fatalf("log: %v", kinds)
	}
	if got, ok := n2.ByNonce("m_1"); !ok || got.ID != b1.ID {
		t.Fatal("nonce lost on reopen")
	}
	// Events waits for news.
	go func() {
		time.Sleep(50 * time.Millisecond)
		n2.Edit(m.ID, "hello again")
	}()
	evs, err = n2.Events(ctx, 3)
	if err != nil || len(evs) != 1 || evs[0].Kind != "edit" {
		t.Fatalf("waiting: %v %v", evs, err)
	}
}

// Opening chats from home (spec §10.5), and direct chats: a user's id opens
// the direct chat "@<id>", a chat's id links it, anything else is nobody.
// Neither is logged (the bridge did it); a person writing to the owner
// first starts the direct chat and is.
func TestOpen(t *testing.T) {
	n, err := OpenNetwork(filepath.Join(t.TempDir(), "loop.json"))
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(n.AddUser(User{ID: "charlie", Name: "Charlie"}))
	must(n.AddUser(User{ID: "dave", Name: "Dave"}))
	must(n.CreateChat(Chat{ID: "club", Title: "Club", Members: []string{"charlie"}}, nil, false))
	if len(n.Chats()) != 0 {
		t.Fatalf("an unlinked chat is listed: %v", n.Chats())
	}
	c, ok, err := n.Open("charlie")
	must(err)
	if !ok || c.ID != "@charlie" || c.Direct != "charlie" || !c.Linked {
		t.Fatalf("open a user: %+v %v", c, ok)
	}
	again, _, _ := n.Open("charlie")
	if again.ID != c.ID {
		t.Fatal("a second open made another chat")
	}
	c, ok, err = n.Open("club")
	must(err)
	if !ok || c.ID != "club" || c.Direct != "" || !c.Linked {
		t.Fatalf("open a chat: %+v %v", c, ok)
	}
	if _, ok, _ := n.Open("nobody"); ok {
		t.Fatal("opened nobody")
	}
	if _, err := n.Post(Message{Chat: "@charlie", From: "charlie", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Post(Message{Chat: "@dave", From: "dave", Text: "hello?"}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Post(Message{Chat: "@charlie", From: "dave", Text: "not his"}); err == nil {
		t.Fatal("Dave wrote in Charlie's direct chat")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	evs, err := n.Events(ctx, 0)
	must(err)
	var got []string
	for _, e := range evs {
		got = append(got, e.Kind+" "+e.Chat)
	}
	if fmt.Sprint(got) != "[message @charlie chat @dave message @dave]" {
		t.Fatalf("log: %v", got)
	}
	if fmt.Sprint(n.Chats()) != "[@charlie @dave club]" {
		t.Fatalf("linked chats: %v", n.Chats())
	}
}
