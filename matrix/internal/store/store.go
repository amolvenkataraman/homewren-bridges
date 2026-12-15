// SPDX-License-Identifier: AGPL-3.0-or-later

// Package store keeps the gateway's own state: the owner's Matrix account,
// which Matrix room each portal is, which Matrix events each HCP message and
// reaction became, and the two feed positions (hcpd's seq and each account's
// /sync token).
//
// hcpd already remembers remote IDs for bridged users, portals and messages
// that came from Matrix (spec §10). The gateway still needs this store for
// the other direction (an HCP message and the Matrix event it was sent as),
// for reactions, and for its accounts.
//
// This prototype keeps everything in memory and, when given a path, writes a
// JSON snapshot after every change (write to a temporary file, then rename).
// That is plenty for a household. The planned production store is a schema in
// hcpd's Postgres, shared with mautrix-go's crypto store (see README).
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"hcp-bridges/matrix/internal/mxid"
)

// Account is the owner's Matrix account, run by the gateway as an ordinary
// client device. Accounts are keyed by the owner's HCP address, as when the
// gateway ran one account per household member: the store and the sealed
// token (bound to "token:<addr>") stay valid across that change.
type Account struct {
	Addr       string `json:"addr"` // the owner's HCP username
	UserID     string `json:"user_id"`
	DeviceID   string `json:"device_id"`
	Homeserver string `json:"homeserver"` // client API base URL
	Token      string `json:"token"`      // access token, sealed with secret.Box
	NextBatch  string `json:"next_batch,omitempty"`
	Problem    string `json:"problem,omitempty"` // why it is paused, for example a revoked token
	Created    int64  `json:"created"`
}

// Portal is an HCP conversation that mirrors a Matrix room.
type Portal struct {
	RoomID    string   `json:"room_id"`
	ConvID    string   `json:"conv_id"`
	Owner     string   `json:"owner"`
	Direct    bool     `json:"direct,omitempty"`
	Encrypted bool     `json:"encrypted,omitempty"`
	Title     string   `json:"title,omitempty"`
	Servers   []string `json:"servers,omitempty"`
	// ReportedEncrypted is the encryption last reported to hcpd with
	// Servers (nil: never reported).
	ReportedEncrypted *bool           `json:"reported_encrypted,omitempty"`
	Members           map[string]bool `json:"members,omitempty"` // HCP addresses
	Created           int64           `json:"created"`           // Unix ms; older Matrix messages aren't copied in
	// Request is "pending" while the owner hasn't accepted the invitation
	// in HCP (spec §10.4, invited_by) and "declined" once they refused it.
	// The owner's account joins the room only after accepting.
	Request string `json:"request,omitempty"`
}

// Invite is a Matrix invitation to a household member's account, as its
// stripped state described it.
type Invite struct {
	Addr      string `json:"addr"`    // the invited HCP person
	Inviter   string `json:"inviter"` // Matrix user ID
	Direct    bool   `json:"direct,omitempty"`
	Name      string `json:"name,omitempty"`
	Encrypted bool   `json:"encrypted,omitempty"`
	TS        int64  `json:"ts"`
}

// Link ties an HCP message to the Matrix event(s) that carry it.
type Link struct {
	EventID string   `json:"event_id"`
	RoomID  string   `json:"room_id"`
	ConvID  string   `json:"conv_id"`
	MsgID   string   `json:"msg_id"`
	N       int64    `json:"n,omitempty"`
	Sender  string   `json:"sender"`          // Matrix user ID
	Label   string   `json:"label,omitempty"` // the household member's name, for a message relayed labelled (§10.6)
	Extra   []string `json:"extra,omitempty"` // more events of the same message (further files)
	Edits   []string `json:"edits,omitempty"` // m.replace events
	FromHCP bool     `json:"from_hcp,omitempty"`
}

// Reaction ties an HCP reaction to its m.reaction event.
type Reaction struct {
	EventID string `json:"event_id"`
	RoomID  string `json:"room_id"`
	MsgID   string `json:"msg_id"`
	Key     string `json:"key"`
	Addr    string `json:"addr"`
	Sender  string `json:"sender"`
}

// Ghost is a remote Matrix user provisioned in HCP as a bridged user.
type Ghost struct {
	UserID string `json:"user_id"`
	// Addr is the bridged user's HCP address, "matrix/<id>" (§10.3). The
	// JSON key is still "username": stores from the address-range model
	// held "mx.…" usernames there, which Open migrates.
	Addr        string `json:"username"`
	DisplayName string `json:"display_name"`
}

// Data is everything the store holds. Callers change it only inside Update.
type Data struct {
	Cursor       int64                `json:"cursor"`        // hcpd event feed position
	Started      bool                 `json:"started"`       // Cursor has been set from GET /sync
	BridgeDevice string               `json:"bridge_device"` // our device id on hcpd, learnt from sends
	Accounts     map[string]*Account  `json:"accounts"`      // by HCP address: only the owner's is used
	Portals      map[string]*Portal   `json:"portals"`       // by room ID
	Links        map[string]*Link     `json:"links"`         // by main event ID
	Reactions    map[string]*Reaction `json:"reactions"`     // by event ID
	Ghosts       map[string]*Ghost    `json:"ghosts"`        // by Matrix user ID
	Pending      map[string][]*Invite `json:"invites"`       // room ID → invitations left from the consent model, handled on start
	Handled      map[string]int64     `json:"handled"`       // Matrix event IDs already handled → when
	Echoes       map[string]int64     `json:"echoes"`        // changes we made in hcpd, to skip when they come back

	convRoom map[string]string // conv ID → room ID
	msgLink  map[string]string // message ID → main event ID
	altLink  map[string]string // edit or extra event ID → main event ID
	reactKey map[string]string // msg|key|addr → reaction event ID
	userAcct map[string]string // Matrix user ID → HCP address
}

func (d *Data) init() {
	if d.Accounts == nil {
		d.Accounts = map[string]*Account{}
	}
	if d.Portals == nil {
		d.Portals = map[string]*Portal{}
	}
	if d.Links == nil {
		d.Links = map[string]*Link{}
	}
	if d.Reactions == nil {
		d.Reactions = map[string]*Reaction{}
	}
	if d.Ghosts == nil {
		d.Ghosts = map[string]*Ghost{}
	}
	if d.Pending == nil {
		d.Pending = map[string][]*Invite{}
	}
	if d.Handled == nil {
		d.Handled = map[string]int64{}
	}
	if d.Echoes == nil {
		d.Echoes = map[string]int64{}
	}
	d.migrate()
	d.reindex()
}

// migrate moves a store from the address-range model (bridged users named
// "mx.<escaped localpart>__<server>") to bridged addresses
// "matrix/<localpart>:<server>" (spec §3.2, §10.9): each ghost's address and
// every portal membership and reaction that names it. It only renames, so
// it is safe to run on every load. A ghost whose address hcpd chose
// differently (a "~2" suffix after a clash) already starts with "matrix/" and
// is kept. The grants of the consent model are dropped by not reading them.
func (d *Data) migrate() {
	rename := map[string]string{}
	for uid, gh := range d.Ghosts {
		if mxid.IsAddr(gh.Addr) {
			continue
		}
		addr, err := mxid.Addr(uid)
		if err != nil {
			continue
		}
		if gh.Addr != "" {
			rename[gh.Addr] = addr
		}
		gh.Addr = addr
	}
	if len(rename) == 0 {
		return
	}
	for _, p := range d.Portals {
		for old, addr := range rename {
			if p.Members[old] {
				delete(p.Members, old)
				p.Members[addr] = true
			}
		}
	}
	for _, r := range d.Reactions {
		if addr, ok := rename[r.Addr]; ok {
			r.Addr = addr
		}
	}
}

// GhostByAddr finds a bridged user by HCP address.
func (d *Data) GhostByAddr(addr string) *Ghost {
	for _, gh := range d.Ghosts {
		if gh.Addr == addr {
			return gh
		}
	}
	return nil
}

func (d *Data) reindex() {
	d.convRoom = map[string]string{}
	d.msgLink = map[string]string{}
	d.altLink = map[string]string{}
	d.reactKey = map[string]string{}
	d.userAcct = map[string]string{}
	for room, p := range d.Portals {
		d.convRoom[p.ConvID] = room
	}
	for ev, l := range d.Links {
		d.msgLink[l.MsgID] = ev
		for _, e := range l.Edits {
			d.altLink[e] = ev
		}
		for _, e := range l.Extra {
			d.altLink[e] = ev
		}
	}
	for ev, r := range d.Reactions {
		d.reactKey[reactionKey(r.MsgID, r.Key, r.Addr)] = ev
	}
	for addr, a := range d.Accounts {
		d.userAcct[a.UserID] = addr
	}
}

func reactionKey(msg, key, addr string) string { return msg + "|" + key + "|" + addr }

// PutPortal adds or replaces a portal.
func (d *Data) PutPortal(p *Portal) {
	if p.Members == nil {
		p.Members = map[string]bool{}
	}
	d.Portals[p.RoomID] = p
	d.convRoom[p.ConvID] = p.RoomID
}

// PortalByConv finds the portal of a conversation.
func (d *Data) PortalByConv(conv string) *Portal {
	if room, ok := d.convRoom[conv]; ok {
		return d.Portals[room]
	}
	return nil
}

// PutLink records a message ↔ event link.
func (d *Data) PutLink(l *Link) {
	d.Links[l.EventID] = l
	d.msgLink[l.MsgID] = l.EventID
	for _, e := range l.Extra {
		d.altLink[e] = l.EventID
	}
}

// AddEdit records an m.replace event for a link.
func (d *Data) AddEdit(l *Link, eventID string) {
	l.Edits = append(l.Edits, eventID)
	d.altLink[eventID] = l.EventID
}

// LinkByEvent finds a link by its main event ID only.
func (d *Data) LinkByEvent(ev string) *Link { return d.Links[ev] }

// IsSecondary reports whether ev is an edit or extra event of a message.
func (d *Data) IsSecondary(ev string) bool { _, ok := d.altLink[ev]; return ok }

// LinkByMsg finds a link by HCP message ID.
func (d *Data) LinkByMsg(msg string) *Link {
	if ev, ok := d.msgLink[msg]; ok {
		return d.Links[ev]
	}
	return nil
}

// LatestLinkUpTo returns the link in conv with the highest n ≤ n.
func (d *Data) LatestLinkUpTo(conv string, n int64) *Link {
	var best *Link
	for _, l := range d.Links {
		if l.ConvID == conv && l.N > 0 && l.N <= n && (best == nil || l.N > best.N) {
			best = l
		}
	}
	return best
}

// PutReaction records a reaction.
func (d *Data) PutReaction(r *Reaction) {
	d.Reactions[r.EventID] = r
	d.reactKey[reactionKey(r.MsgID, r.Key, r.Addr)] = r.EventID
}

// ReactionFor finds the reaction event of (message, key, addr).
func (d *Data) ReactionFor(msg, key, addr string) *Reaction {
	if ev, ok := d.reactKey[reactionKey(msg, key, addr)]; ok {
		return d.Reactions[ev]
	}
	return nil
}

// DeleteReaction forgets a reaction.
func (d *Data) DeleteReaction(ev string) {
	if r, ok := d.Reactions[ev]; ok {
		delete(d.reactKey, reactionKey(r.MsgID, r.Key, r.Addr))
		delete(d.Reactions, ev)
	}
}

// PutAccount adds or replaces an account.
func (d *Data) PutAccount(a *Account) {
	if old, ok := d.Accounts[a.Addr]; ok {
		delete(d.userAcct, old.UserID)
	}
	d.Accounts[a.Addr] = a
	d.userAcct[a.UserID] = a.Addr
}

// DeleteAccount forgets an account (after the owner logs out).
func (d *Data) DeleteAccount(addr string) {
	if old, ok := d.Accounts[addr]; ok {
		delete(d.userAcct, old.UserID)
		delete(d.Accounts, addr)
	}
}

// AccountByUser finds the HCP address whose account is userID.
func (d *Data) AccountByUser(userID string) (string, bool) {
	addr, ok := d.userAcct[userID]
	return addr, ok
}

// MarkHandled remembers a Matrix event as handled.
func (d *Data) MarkHandled(ev string) { d.Handled[ev] = time.Now().Unix() }

// WasHandled reports whether a Matrix event was handled already.
func (d *Data) WasHandled(ev string) bool { _, ok := d.Handled[ev]; return ok }

// ExpectEcho records a change the gateway made in hcpd on Matrix's behalf.
func (d *Data) ExpectEcho(key string) { d.Echoes[key] = time.Now().Unix() }

// TakeEcho reports (and forgets) whether key was an expected echo.
func (d *Data) TakeEcho(key string) bool {
	_, ok := d.Echoes[key]
	delete(d.Echoes, key)
	return ok
}

// prune drops old bookkeeping so the snapshot stays small.
func (d *Data) prune() {
	now := time.Now().Unix()
	for k, t := range d.Echoes {
		if now-t > 24*3600 {
			delete(d.Echoes, k)
		}
	}
	if len(d.Handled) > 20000 {
		type kv struct {
			k string
			t int64
		}
		all := make([]kv, 0, len(d.Handled))
		for k, t := range d.Handled {
			all = append(all, kv{k, t})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].t < all[j].t })
		for _, e := range all[:len(all)-10000] {
			delete(d.Handled, e.k)
		}
	}
}

// Store guards Data and persists it.
type Store struct {
	mu   sync.Mutex
	path string
	lock *os.File
	d    Data
}

// Memory returns a store that is never written to disk (tests).
func Memory() *Store {
	s := &Store{}
	s.d.init()
	return s
}

// ErrLocked means another process (a running gateway) holds the store.
var ErrLocked = errors.New("store: in use by another hcp-matrix process")

// Open loads (or creates) the store at path and takes an exclusive lock on
// it, so the CLI and a running gateway can't both change it.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lf.Close()
		return nil, ErrLocked
	}
	s := &Store{path: path, lock: lf}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		lf.Close()
		return nil, err
	default:
		if err := json.Unmarshal(raw, &s.d); err != nil {
			lf.Close()
			return nil, fmt.Errorf("store: %s: %w", path, err)
		}
	}
	s.d.init()
	return s, nil
}

// Close releases the lock.
func (s *Store) Close() error {
	if s.lock != nil {
		return s.lock.Close()
	}
	return nil
}

// View runs fn with the data, read only.
func (s *Store) View(fn func(d *Data)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.d)
}

// Note runs fn without saving: the change is written with the next Update.
// Use it only for bookkeeping that is safe to lose in a crash.
func (s *Store) Note(fn func(d *Data)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.d)
}

// Update runs fn and saves the result if fn returns nil.
func (s *Store) Update(fn func(d *Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := fn(&s.d); err != nil {
		return err
	}
	return s.save()
}

func (s *Store) save() error {
	if s.path == "" {
		return nil
	}
	s.d.prune()
	raw, err := json.Marshal(&s.d)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
