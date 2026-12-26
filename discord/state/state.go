// SPDX-License-Identifier: AGPL-3.0-or-later

// Package state is the bridge's mapping table: which Discord channel is which
// HFCP conversation, which message is which, and which Discord user is which
// bridged user. It lives in a JSON snapshot, written atomically, plus a
// journal of the changes since (one JSON line each, synced), so the bridge
// needs no database and a change costs the same however big the table is.
package state

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Portal links one Discord channel to one HFCP conversation of the bridge's
// owner: a server text channel (a group portal) or the bot's DM channel
// with one Discord user (a direct portal).
type Portal struct {
	Channel      string `json:"channel"`
	Guild        string `json:"guild,omitempty"`
	Name         string `json:"name"`
	Conv         string `json:"conv"`
	WebhookID    string `json:"webhook_id,omitempty"`    // empty: post as the bot
	WebhookToken string `json:"webhook_token,omitempty"` // a secret: the file is 0600
	DM           bool   `json:"dm,omitempty"`            // a DM channel: the bot posts, names in front
	User         string `json:"user,omitempty"`          // DM: the Discord user at the other end
	Declined     bool   `json:"declined,omitempty"`      // DM: the owner declined it as a request
	// Linked is a Discord id from when bridging started: a catch-up never
	// goes back before it. CaughtUp is the newest message a catch-up left
	// out (its limits): later ones start after it, so it's reported once.
	Linked   string `json:"linked,omitempty"`
	CaughtUp string `json:"caught_up,omitempty"`
}

// Message links one Discord message to one HFCP message.
type Message struct {
	Discord string `json:"discord"`
	Channel string `json:"channel"`
	HFCP    string `json:"hcp"` // the name existing state files use
	Conv    string `json:"conv"`
	// Author is the bridged user who sent it from Discord; empty when an
	// HFCP person sent it and the bridge posted it to Discord.
	Author  string   `json:"author,omitempty"`
	Webhook bool     `json:"webhook,omitempty"` // posted through the portal's webhook
	Reacted []string `json:"reacted,omitempty"` // emoji the bot added for HFCP people
}

// Pending is an HFCP message being posted to Discord: recorded before the
// post, gone once its mapping is recorded or the post fails for good. One
// left after a crash (or a post with no answer) may have gone out, so the
// bridge looks for it on Discord before posting again.
type Pending struct {
	HFCP    string `json:"hcp"` // the name existing state files use
	Channel string `json:"channel"`
	After   string `json:"after"` // a Discord id from shortly before the post: look after it
}

// User links one Discord user to their bridged HFCP user.
type User struct {
	Discord string `json:"discord"`
	Addr    string `json:"addr"`
	Name    string `json:"name"`
	Avatar  string `json:"avatar,omitempty"` // Discord avatar hash last uploaded
}

// version 2: one owner; addresses discord/<id>. Version 1 (the
// address-range model) had portal owners and dc.<id> addresses.
const version = 2

// oldPrefix is the address range bridged users had in version 1.
const oldPrefix = "dc."

type file struct {
	Version  int                 `json:"version"`
	Cursor   int64               `json:"cursor"`
	Portals  map[string]*Portal  `json:"portals"`
	Messages map[string]*Message `json:"messages"`
	Users    map[string]*User    `json:"users"`
	Pending  map[string]*Pending `json:"pending,omitempty"` // by HFCP message id
}

// Store is the mapping table, safe for concurrent use.
type Store struct {
	path   string
	mu     sync.Mutex
	f      file
	byHFCP map[string]string // HFCP message id → Discord message id
	byCnv  map[string]string // HFCP conversation id → Discord channel id

	journal  *os.File // path + ".journal": changes since the snapshot
	jsize    int64    // its length
	snapSize int64    // the snapshot's length when last written
	lock     *os.File // path + ".lock", flocked while the store is open
	closed   bool
	// behind: a write failed, so the journal may end in part of a line and
	// lacks a change memory has. The next change writes a whole snapshot
	// instead of adding to it.
	behind bool
}

// ErrLocked means another process (or another Store in this one) has the
// state open: two bridges on one state file would post everything twice
// and corrupt the journal.
var ErrLocked = errors.New("in use by another homewren-discord")

// change is one journal line: exactly one field is set.
type change struct {
	Cursor        *int64   `json:"cursor,omitempty"`
	Portal        *Portal  `json:"portal,omitempty"`
	RemovePortal  string   `json:"remove_portal,omitempty"`
	Message       *Message `json:"message,omitempty"`
	DeleteMessage string   `json:"delete_message,omitempty"`
	User          *User    `json:"user,omitempty"`
	Pending       *Pending `json:"pending,omitempty"`
	DonePending   string   `json:"done_pending,omitempty"`
}

// minCompact is the journal size below which it is never folded into the
// snapshot; above it, it is folded once it outgrows the snapshot, so each
// change costs O(1) amortised.
var minCompact int64 = 1 << 20

// Open loads the snapshot and replays the journal, or starts empty if
// there is neither.
//
// It takes an exclusive lock (flock) on path + ".lock" first, held until
// Close, so a second bridge on the same state fails with ErrLocked.
func Open(path string) (*Store, error) {
	lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lf.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("state %s: %w (it holds %s.lock); stop the other one first", path, ErrLocked, path)
		}
		return nil, fmt.Errorf("state %s: locking: %w", path, err)
	}
	s, err := open(path)
	if err != nil {
		lf.Close()
		return nil, err
	}
	s.lock = lf
	return s, nil
}

func open(path string) (*Store, error) {
	s := &Store{path: path, f: file{Version: version, Portals: map[string]*Portal{}, Messages: map[string]*Message{}, Users: map[string]*User{}, Pending: map[string]*Pending{}}}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(b, &s.f); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if s.f.Portals == nil {
			s.f.Portals = map[string]*Portal{}
		}
		if s.f.Messages == nil {
			s.f.Messages = map[string]*Message{}
		}
		if s.f.Users == nil {
			s.f.Users = map[string]*User{}
		}
		if s.f.Pending == nil {
			s.f.Pending = map[string]*Pending{}
		}
		s.snapSize = int64(len(b))
		if s.f.Version < version {
			s.migrate()
			if err := s.save(); err != nil {
				return nil, fmt.Errorf("%s: saving the new format: %w", path, err)
			}
		}
	}
	s.index()
	if err := s.replay(); err != nil {
		return nil, err
	}
	return s, nil
}

// replay applies the journal's changes (a torn last line, from a crash
// mid-write, is dropped) and opens it for appending. An unreadable line in
// the middle is skipped: the ones after it still count. The damaged journal
// is then kept beside the state, and a clean snapshot written.
func (s *Store) replay() error {
	jpath := s.path + ".journal"
	b, err := os.ReadFile(jpath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Only whole lines count: a crash can leave a partial last one.
	good, bad := 0, 0
	for {
		i := bytes.IndexByte(b[good:], '\n')
		if i < 0 {
			break
		}
		var c change
		if json.Unmarshal(b[good:good+i], &c) != nil {
			bad++
		} else {
			s.apply(c)
		}
		good += i + 1
	}
	if bad > 0 {
		aside := jpath + ".damaged-" + time.Now().Format("20060102-150405")
		if err := os.WriteFile(aside, b, 0o600); err != nil {
			return fmt.Errorf("%s has %d unreadable lines, and a copy couldn't be kept: %w", jpath, bad, err)
		}
		log.Printf("state: %s had %d unreadable lines, probably from a full disk; everything else was kept, and the old file is %s", jpath, bad, aside)
	}
	j, err := os.OpenFile(jpath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := j.Truncate(int64(good)); err != nil {
		j.Close()
		return err
	}
	if _, err := j.Seek(int64(good), 0); err != nil {
		j.Close()
		return err
	}
	s.journal, s.jsize = j, int64(good)
	if bad > 0 {
		return s.compact()
	}
	return nil
}

// Close closes the journal and releases the lock. Changes after it fail.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var err error
	if s.journal != nil {
		err = s.journal.Close()
		s.journal = nil
	}
	if s.lock != nil {
		s.lock.Close() // releases the flock
		s.lock = nil
	}
	return err
}

// errClosed: a change after Close.
var errClosed = errors.New("state: closed")

// apply makes one change in memory. Call with mu held (or while opening).
func (s *Store) apply(c change) {
	switch {
	case c.Cursor != nil:
		s.f.Cursor = *c.Cursor
	case c.Portal != nil:
		p := *c.Portal
		if old := s.f.Portals[p.Channel]; old != nil {
			delete(s.byCnv, old.Conv)
		}
		s.f.Portals[p.Channel] = &p
		s.byCnv[p.Conv] = p.Channel
	case c.RemovePortal != "":
		p := s.f.Portals[c.RemovePortal]
		if p == nil {
			return
		}
		delete(s.f.Portals, c.RemovePortal)
		delete(s.byCnv, p.Conv)
		for id, m := range s.f.Messages {
			if m.Channel == c.RemovePortal {
				delete(s.f.Messages, id)
				delete(s.byHFCP, m.HFCP)
			}
		}
		for id, p := range s.f.Pending {
			if p.Channel == c.RemovePortal {
				delete(s.f.Pending, id)
			}
		}
	case c.Message != nil:
		m := *c.Message
		s.f.Messages[m.Discord] = &m
		s.byHFCP[m.HFCP] = m.Discord
		delete(s.f.Pending, m.HFCP)
	case c.Pending != nil:
		p := *c.Pending
		s.f.Pending[p.HFCP] = &p
	case c.DonePending != "":
		delete(s.f.Pending, c.DonePending)
	case c.DeleteMessage != "":
		if m := s.f.Messages[c.DeleteMessage]; m != nil {
			delete(s.f.Messages, c.DeleteMessage)
			delete(s.byHFCP, m.HFCP)
		}
	case c.User != nil:
		u := *c.User
		s.f.Users[u.Discord] = &u
	}
}

// commit applies a change and makes it durable: one synced journal line,
// and now and then a new snapshot. Call with mu held.
func (s *Store) commit(c change) error {
	if s.closed {
		return errClosed
	}
	s.apply(c)
	if s.journal == nil {
		return s.save()
	}
	if s.behind {
		return s.compact()
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err := s.journal.Write(b); err != nil {
		s.behind = true
		return err
	}
	if err := s.journal.Sync(); err != nil {
		s.behind = true
		return err
	}
	s.jsize += int64(len(b))
	if s.jsize > minCompact && s.jsize > s.snapSize {
		return s.compact()
	}
	return nil
}

// compact writes a new snapshot and empties the journal. A crash between
// the two only replays changes the snapshot already holds, which is
// harmless: every change sets or removes a value.
func (s *Store) compact() error {
	if err := s.save(); err != nil {
		return err
	}
	s.behind = true // until the journal is empty and at its start
	if err := s.journal.Truncate(0); err != nil {
		return err
	}
	if _, err := s.journal.Seek(0, 0); err != nil {
		return err
	}
	s.jsize, s.behind = 0, false
	return nil
}

// migrate moves a version 1 file to version 2 (spec §10.9): bridged users'
// dc.<id> addresses become discord/<id>, as the server renamed them;
// portals' owners go (unmarshalling already dropped them); webhooks,
// conversations, messages and the cursor stay.
func (s *Store) migrate() {
	re := func(a string) string {
		if strings.HasPrefix(strings.ToLower(a), oldPrefix) {
			return "discord/" + strings.ToLower(a[len(oldPrefix):])
		}
		return a
	}
	for _, u := range s.f.Users {
		u.Addr = re(u.Addr)
	}
	for _, m := range s.f.Messages {
		m.Author = re(m.Author)
	}
	s.f.Version = version
}

func (s *Store) index() {
	s.byHFCP, s.byCnv = map[string]string{}, map[string]string{}
	for id, m := range s.f.Messages {
		s.byHFCP[m.HFCP] = id
	}
	for ch, p := range s.f.Portals {
		s.byCnv[p.Conv] = ch
	}
}

// save writes the snapshot atomically (temporary file, then rename). Call
// with mu held.
func (s *Store) save() error {
	b, err := json.Marshal(&s.f)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	s.snapSize = int64(len(b))
	return os.Rename(tmp.Name(), s.path)
}

// Cursor is the last HFCP event seq handled.
func (s *Store) Cursor() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f.Cursor
}

func (s *Store) SetCursor(seq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq == s.f.Cursor {
		return nil
	}
	return s.commit(change{Cursor: &seq})
}

func (s *Store) Portal(channel string) *Portal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.f.Portals[channel]; p != nil {
		c := *p
		return &c
	}
	return nil
}

func (s *Store) PortalByConv(conv string) *Portal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.byCnv[conv]; ok {
		c := *s.f.Portals[ch]
		return &c
	}
	return nil
}

func (s *Store) Portals() []Portal {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Portal
	for _, p := range s.f.Portals {
		out = append(out, *p)
	}
	return out
}

func (s *Store) PutPortal(p Portal) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commit(change{Portal: &p})
}

// RemovePortal unlinks a channel; its message mappings go too.
func (s *Store) RemovePortal(channel string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f.Portals[channel] == nil {
		return nil
	}
	return s.commit(change{RemovePortal: channel})
}

// Message by Discord id.
func (s *Store) Message(discord string) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.f.Messages[discord]; m != nil {
		c := *m
		c.Reacted = append([]string(nil), m.Reacted...)
		return &c
	}
	return nil
}

// MessageByHFCP by HFCP message id.
func (s *Store) MessageByHFCP(hfcp string) *Message {
	s.mu.Lock()
	id, ok := s.byHFCP[hfcp]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	return s.Message(id)
}

func (s *Store) PutMessage(m Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m.Reacted = append([]string(nil), m.Reacted...)
	return s.commit(change{Message: &m})
}

func (s *Store) DeleteMessage(discord string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f.Messages[discord] == nil {
		return nil
	}
	return s.commit(change{DeleteMessage: discord})
}

// The mapping table is pruned (Prune) to the messages of the last MaxAge,
// and at most MaxPerChannel per channel, newest first: edits, deletes,
// reactions and replies to older messages are rare, and past them each
// message would cost about 250 bytes of memory and snapshot for ever. Each
// channel's newest message from Discord is always kept: the catch-up after
// a restart starts there.
var (
	MaxAge        = 30 * 24 * time.Hour
	MaxPerChannel = 10000
)

// discordEpoch is 2015-01-01 in Unix milliseconds: a snowflake is the
// milliseconds since then, shifted left 22 bits.
const discordEpoch = 1420070400000

// idTime is when a Discord id was made (false if it isn't a snowflake).
func idTime(id string) (time.Time, bool) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(n>>22) + discordEpoch), true
}

// cmpIDs orders snowflakes as numbers.
func cmpIDs(a, b string) int {
	if len(a) != len(b) {
		return cmp.Compare(len(a), len(b))
	}
	return strings.Compare(a, b)
}

// Prune drops message mappings older than MaxAge (by their Discord ids)
// and those beyond the newest MaxPerChannel of a channel, keeping each
// channel's newest message from Discord, and pending posts older than
// MaxAge. If it dropped any, it writes a new snapshot and empties the
// journal. It returns how many it dropped.
func (s *Store) Prune(now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errClosed
	}
	cutoff := now.Add(-MaxAge)
	byChannel := map[string][]string{}
	for id, m := range s.f.Messages {
		byChannel[m.Channel] = append(byChannel[m.Channel], id)
	}
	dropped := 0
	for _, ids := range byChannel {
		slices.SortFunc(ids, func(a, b string) int { return cmpIDs(b, a) }) // newest first
		inbound := ""
		for _, id := range ids {
			if s.f.Messages[id].Author != "" {
				inbound = id
				break
			}
		}
		for i, id := range ids {
			if id == inbound {
				continue
			}
			t, ok := idTime(id)
			if i < MaxPerChannel && (!ok || !t.Before(cutoff)) {
				continue
			}
			delete(s.byHFCP, s.f.Messages[id].HFCP)
			delete(s.f.Messages, id)
			dropped++
		}
	}
	for id, p := range s.f.Pending {
		if t, ok := idTime(p.After); ok && t.Before(cutoff) {
			delete(s.f.Pending, id)
			dropped++
		}
	}
	if dropped == 0 {
		return 0, nil
	}
	if s.journal == nil {
		return dropped, s.save()
	}
	return dropped, s.compact()
}

// Pending by HFCP message id, or nil.
func (s *Store) Pending(hfcp string) *Pending {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.f.Pending[hfcp]; p != nil {
		c := *p
		return &c
	}
	return nil
}

// PutPending records a post about to be made (synced before it is).
func (s *Store) PutPending(p Pending) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commit(change{Pending: &p})
}

// DonePending forgets a post that failed for good. (Recording its mapping
// with PutMessage forgets it too.)
func (s *Store) DonePending(hfcp string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f.Pending[hfcp] == nil {
		return nil
	}
	return s.commit(change{DonePending: hfcp})
}

// LastInbound returns, per channel, the newest Discord message relayed from
// Discord (not the bridge's own posts): where a catch-up after a restart
// starts. Snowflakes grow with time, so the longest, then greatest, wins.
func (s *Store) LastInbound() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for id, m := range s.f.Messages {
		if m.Author == "" {
			continue
		}
		if cur := out[m.Channel]; len(id) > len(cur) || (len(id) == len(cur) && id > cur) {
			out[m.Channel] = id
		}
	}
	return out
}

func (s *Store) User(discord string) *User {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u := s.f.Users[discord]; u != nil {
		c := *u
		return &c
	}
	return nil
}

func (s *Store) PutUser(u User) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commit(change{User: &u})
}
