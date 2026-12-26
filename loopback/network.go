// SPDX-License-Identifier: AGPL-3.0-or-later

package loopback

// The imaginary network ("Loop"). It lives inside the bridge's process and
// is saved to a JSON file, so it survives restarts like a real network
// would. It has the usual things: accounts, group chats, direct chats,
// messages with one optional reply and files, edits, deletes and reactions.
//
// The bridge belongs to one person at home, its owner (spec §10). Loop
// is seen from that person's side: a chat is "linked" when the owner's
// account is in it, and only linked chats reach the bridge. A direct chat
// is always between the owner and one Loop user, and its id is "@<user>".
//
// Two kinds of methods, and the difference is the whole point:
//   - What *people on the network* do (Post, Edit, …) is appended to Log,
//     the network's event stream. The bridge reads it after a cursor, the
//     way it reads HFCP's feed, so nothing is missed across a restart.
//   - What *the bridge* does (BridgePost, …) is not logged: a real network
//     wouldn't echo the bridge's own actions back as news, and if it did the
//     bridge would have to drop them, as it drops its own echoes from HFCP.
//
// BridgePost takes a nonce (the HFCP message id) and returns the existing
// message for a nonce it has seen, like Discord's enforce_nonce. That makes
// relaying idempotent without the bridge keeping a table: after a crash it
// can relay the same HFCP event again and nothing is duplicated.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"sync"
	"time"
)

// User is an account on the network. Account, when set, is the HFCP address
// of the bridge's owner: this is the owner's own account on Loop, so the
// bridge shows its messages as the owner's, not as a stranger's.
type User struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Account string `json:"account,omitempty"`
}

// Chat is a group chat, or a direct chat when Direct names the other
// person. Linked says the owner's account is in it: the bridge mirrors
// exactly the linked chats, each as a portal.
type Chat struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Members []string `json:"members"` // user ids
	Direct  string   `json:"direct,omitempty"`
	Linked  bool     `json:"linked"`
}

// DirectID is the id of the owner's direct chat with a Loop user.
func DirectID(user string) string { return "@" + user }

// File is an attachment, kept inline: Loop is small.
type File struct {
	Name string `json:"name"`
	Mime string `json:"mime"`
	Data []byte `json:"data"`
}

// Message is a message on Loop. Messages the bridge posts for people at
// home have ViaBridge set and Name saying who wrote them (the label).
type Message struct {
	ID        string              `json:"id"`
	Chat      string              `json:"chat"`
	From      string              `json:"from"`
	Name      string              `json:"name,omitempty"`
	Text      string              `json:"text"`
	ReplyTo   string              `json:"reply_to,omitempty"`
	Files     []File              `json:"files,omitempty"`
	Sent      time.Time           `json:"sent"`
	Edited    bool                `json:"edited"`
	Deleted   bool                `json:"deleted"`
	Reactions map[string][]string `json:"reactions,omitempty"`
	ViaBridge bool                `json:"via_bridge,omitempty"`
	History   bool                `json:"history,omitempty"` // said before the bridge joined the chat
}

// Event is something people did on Loop, for the bridge.
type Event struct {
	Seq     int    `json:"seq"`
	Kind    string `json:"kind"` // chat, join, leave, message, edit, delete, react, unreact
	Chat    string `json:"chat"`
	Message string `json:"message,omitempty"`
	User    string `json:"user,omitempty"`
	Key     string `json:"key,omitempty"`
}

var idRE = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// ErrRejected is what Loop answers when it won't take a message (FailNext).
var ErrRejected = errors.New("loop rejected the message")

// Network is the whole of Loop.
type Network struct {
	mu   sync.Mutex
	path string
	wake chan struct{}
	s    struct {
		Users    map[string]*User    `json:"users"`
		Chats    map[string]*Chat    `json:"chats"`
		Messages map[string]*Message `json:"messages"`
		Order    []string            `json:"order"` // message ids, oldest first
		Nonces   map[string]string   `json:"nonces"`
		Log      []Event             `json:"log"`
		Next     int                 `json:"next"`
		FailNext int                 `json:"fail_next"`
	}
}

// OpenNetwork loads Loop from path, or starts an empty one.
func OpenNetwork(path string) (*Network, error) {
	n := &Network{path: path, wake: make(chan struct{})}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(b, &n.s); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if n.s.Users == nil {
		n.s.Users, n.s.Chats, n.s.Messages, n.s.Nonces = map[string]*User{}, map[string]*Chat{}, map[string]*Message{}, map[string]string{}
	}
	return n, nil
}

// save writes Loop atomically; callers hold mu.
func (n *Network) save() error {
	b, err := json.Marshal(&n.s)
	if err != nil {
		return err
	}
	if err := os.WriteFile(n.path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(n.path+".tmp", n.path)
}

// logEvent records what people did, saves, and wakes the bridge.
func (n *Network) logEvent(e Event) error {
	e.Seq = len(n.s.Log) + 1
	n.s.Log = append(n.s.Log, e)
	if err := n.save(); err != nil {
		return err
	}
	close(n.wake)
	n.wake = make(chan struct{})
	return nil
}

// Events returns what happened after seq, waiting until something does.
func (n *Network) Events(ctx context.Context, after int) ([]Event, error) {
	for {
		n.mu.Lock()
		if after < len(n.s.Log) {
			evs := slices.Clone(n.s.Log[after:])
			n.mu.Unlock()
			return evs, nil
		}
		wake := n.wake
		n.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// --- what people on Loop do ---

func (n *Network) AddUser(u User) error {
	if !idRE.MatchString(u.ID) || u.Name == "" {
		return fmt.Errorf("a user needs an id of [a-z0-9-] and a name")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.s.Users[u.ID] = &u
	return n.save()
}

// CreateChat makes a group chat that already has some history. With link,
// the owner's account is then added to it: that is when the bridge hears
// of it. Without, it waits for the owner to open it from home (Open).
func (n *Network) CreateChat(c Chat, history []Message, link bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !idRE.MatchString(c.ID) || n.s.Chats[c.ID] != nil {
		return fmt.Errorf("a new chat needs a fresh id of [a-z0-9-]")
	}
	for _, m := range c.Members {
		if n.s.Users[m] == nil {
			return fmt.Errorf("no user %q", m)
		}
	}
	c.Direct, c.Linked = "", link
	n.s.Chats[c.ID] = &c
	for _, m := range history {
		m.Chat, m.History = c.ID, true
		if err := n.add(&m); err != nil {
			return err
		}
	}
	if !link {
		return n.save()
	}
	return n.logEvent(Event{Kind: "chat", Chat: c.ID})
}

func (n *Network) Join(chat, user string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.s.Chats[chat]
	if c == nil || n.s.Users[user] == nil {
		return fmt.Errorf("no such chat or user")
	}
	if !slices.Contains(c.Members, user) {
		c.Members = append(c.Members, user)
	}
	return n.logEvent(Event{Kind: "join", Chat: chat, User: user})
}

func (n *Network) Leave(chat, user string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.s.Chats[chat]
	if c == nil {
		return fmt.Errorf("no such chat")
	}
	c.Members = slices.DeleteFunc(c.Members, func(m string) bool { return m == user })
	return n.logEvent(Event{Kind: "leave", Chat: chat, User: user})
}

// add stores a new message; callers hold mu.
func (n *Network) add(m *Message) error {
	c := n.s.Chats[m.Chat]
	if c == nil {
		return fmt.Errorf("no chat %q", m.Chat)
	}
	if m.ID == "" {
		n.s.Next++
		m.ID = fmt.Sprintf("m%d", n.s.Next)
	}
	if !idRE.MatchString(m.ID) || n.s.Messages[m.ID] != nil {
		return fmt.Errorf("message id %q is taken or not [a-z0-9-]", m.ID)
	}
	if m.ReplyTo != "" && n.s.Messages[m.ReplyTo] == nil {
		return fmt.Errorf("no message %q to reply to", m.ReplyTo)
	}
	if m.Sent.IsZero() {
		m.Sent = time.Now().UTC().Truncate(time.Millisecond)
	}
	n.s.Messages[m.ID] = m
	n.s.Order = append(n.s.Order, m.ID)
	return nil
}

// Post is someone on Loop writing in a chat. Writing to "@<self>" is
// writing to the owner directly: the first such message starts the
// direct chat, and the bridge hears of it like any new chat.
func (n *Network) Post(m Message) (Message, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if m.Chat == DirectID(m.From) && n.s.Chats[m.Chat] == nil && n.s.Users[m.From] != nil {
		n.s.Chats[m.Chat] = &Chat{ID: m.Chat, Members: []string{m.From}, Direct: m.From, Linked: true}
		if err := n.logEvent(Event{Kind: "chat", Chat: m.Chat}); err != nil {
			return m, err
		}
	}
	if c := n.s.Chats[m.Chat]; c == nil || !slices.Contains(c.Members, m.From) {
		return m, fmt.Errorf("%q is not in chat %q", m.From, m.Chat)
	}
	m.ViaBridge, m.History, m.Name = false, false, ""
	if err := n.add(&m); err != nil {
		return m, err
	}
	return m, n.logEvent(Event{Kind: "message", Chat: m.Chat, Message: m.ID, User: m.From})
}

func (n *Network) Edit(id, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.s.Messages[id]
	if m == nil || m.Deleted || m.ViaBridge {
		return fmt.Errorf("no message %q of someone on Loop", id)
	}
	m.Text, m.Edited = text, true
	return n.logEvent(Event{Kind: "edit", Chat: m.Chat, Message: id, User: m.From})
}

func (n *Network) Delete(id string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.s.Messages[id]
	if m == nil || m.ViaBridge {
		return fmt.Errorf("no message %q of someone on Loop", id)
	}
	m.Deleted, m.Text, m.Files = true, "", nil
	return n.logEvent(Event{Kind: "delete", Chat: m.Chat, Message: id, User: m.From})
}

func (n *Network) React(id, user, key string, add bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.s.Messages[id]
	if m == nil || n.s.Users[user] == nil {
		return fmt.Errorf("no such message or user")
	}
	if !setReaction(m, key, user, add) {
		return nil
	}
	kind := "react"
	if !add {
		kind = "unreact"
	}
	return n.logEvent(Event{Kind: kind, Chat: m.Chat, Message: id, User: user, Key: key})
}

func setReaction(m *Message, key, who string, add bool) bool {
	if m.Reactions == nil {
		m.Reactions = map[string][]string{}
	}
	has := slices.Contains(m.Reactions[key], who)
	switch {
	case add && !has:
		m.Reactions[key] = append(m.Reactions[key], who)
	case !add && has:
		m.Reactions[key] = slices.DeleteFunc(m.Reactions[key], func(u string) bool { return u == who })
		if len(m.Reactions[key]) == 0 {
			delete(m.Reactions, key)
		}
	default:
		return false
	}
	return true
}

// FailNext makes Loop reject the bridge's next n posts (for testing failures).
func (n *Network) FailNext(count int) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.s.FailNext = count
	return n.save()
}

// --- what the bridge does (not logged) ---

// Open is the owner opening a chat from home (spec §10.5): a Loop user's
// id opens (or finds) the direct chat with them, and a group chat's id
// adds the owner's account to it. ok is false when target names neither.
func (n *Network) Open(target string) (Chat, bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.s.Chats[target]
	if n.s.Users[target] != nil { // a person: the direct chat with them
		id := DirectID(target)
		if n.s.Chats[id] == nil {
			n.s.Chats[id] = &Chat{ID: id, Members: []string{target}, Direct: target}
		}
		c = n.s.Chats[id]
	}
	if c == nil {
		return Chat{}, false, nil
	}
	c.Linked = true
	return copyChat(c), true, n.save()
}

// BridgePost posts for someone at home: as their own Loop account when
// they have one (from != ""), otherwise as the bridge under their name.
func (n *Network) BridgePost(m Message, nonce string) (Message, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id, ok := n.s.Nonces[nonce]; ok {
		return *n.s.Messages[id], nil // relayed before: the same message
	}
	if n.s.FailNext > 0 {
		n.s.FailNext--
		return m, errors.Join(ErrRejected, n.save())
	}
	m.ID, m.ViaBridge, m.History = "", true, false
	if err := n.add(&m); err != nil {
		return m, err
	}
	n.s.Nonces[nonce] = m.ID
	return m, n.save()
}

// ByNonce finds what the bridge posted for an HFCP message.
func (n *Network) ByNonce(nonce string) (Message, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	id, ok := n.s.Nonces[nonce]
	if !ok {
		return Message{}, false
	}
	return *n.s.Messages[id], true
}

func (n *Network) BridgeEdit(id, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if m := n.s.Messages[id]; m != nil && !m.Deleted {
		m.Text, m.Edited = text, true
	}
	return n.save()
}

// BridgeDelete deletes a message; Loop lets the bridge delete anyone's
// (it is a moderator in the chats it bridges).
func (n *Network) BridgeDelete(id string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if m := n.s.Messages[id]; m != nil {
		m.Deleted, m.Text, m.Files = true, "", nil
	}
	return n.save()
}

func (n *Network) BridgeReact(id, who, key string, add bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if m := n.s.Messages[id]; m != nil {
		setReaction(m, key, who, add)
	}
	return n.save()
}

// --- reading ---

func (n *Network) User(id string) (User, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	u := n.s.Users[id]
	if u == nil {
		return User{}, false
	}
	return *u, true
}

// UserByAccount finds the Loop account of someone at home (the owner).
func (n *Network) UserByAccount(addr string) (User, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, u := range n.s.Users {
		if u.Account == addr {
			return *u, true
		}
	}
	return User{}, false
}

func (n *Network) Chat(id string) (Chat, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.s.Chats[id]
	if c == nil {
		return Chat{}, false
	}
	return copyChat(c), true
}

func copyChat(c *Chat) Chat {
	cc := *c
	cc.Members = slices.Clone(c.Members)
	return cc
}

// Chats lists the linked chats' ids.
func (n *Network) Chats() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	ids := make([]string, 0, len(n.s.Chats))
	for id, c := range n.s.Chats {
		if c.Linked {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func (n *Network) Message(id string) (Message, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.s.Messages[id]
	if m == nil {
		return Message{}, false
	}
	return *m, true
}

// Messages lists a chat's messages, oldest first.
func (n *Network) Messages(chat string) []Message {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []Message
	for _, id := range n.s.Order {
		if m := n.s.Messages[id]; m.Chat == chat {
			out = append(out, *m)
		}
	}
	return out
}
