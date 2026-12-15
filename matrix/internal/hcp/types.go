// SPDX-License-Identifier: AGPL-3.0-or-later

package hcp

import (
	"encoding/json"
	"strings"
)

// Span is a formatting range in a message body (spec §6.5). Offsets count
// Unicode code points; E is exclusive.
type Span struct {
	T    string `json:"t"`
	S    int    `json:"s"`
	E    int    `json:"e"`
	Href string `json:"href,omitempty"`
	Addr string `json:"addr,omitempty"`
}

// Body is a message body.
type Body struct {
	Text  string `json:"text"`
	Spans []Span `json:"spans,omitempty"`
}

// From names a message's sender and the device it came from.
type From struct {
	Addr   string `json:"addr"`
	Device string `json:"device,omitempty"`
}

// TS holds a message's timestamps.
type TS struct {
	Sent string `json:"sent,omitempty"`
	Recv string `json:"recv,omitempty"`
}

// File is a file reference on a message (spec §6.6).
type File struct {
	ID   string `json:"id"`
	Mime string `json:"mime,omitempty"`
	Size int64  `json:"size,omitempty"`
	Name string `json:"name,omitempty"`
	W    int    `json:"w,omitempty"`
	H    int    `json:"h,omitempty"`
	URL  string `json:"url,omitempty"`
}

// Origin marks a bridged message (spec §6.5, §10.4).
type Origin struct {
	Net        string `json:"net"`
	RemoteID   string `json:"remote_id,omitempty"`
	RemoteFrom string `json:"remote_from,omitempty"`
	Imported   bool   `json:"imported,omitempty"`
}

// Message is spec §6.5's Message.
type Message struct {
	ID        string              `json:"id"`
	Conv      string              `json:"conv"`
	N         int64               `json:"n"`
	From      From                `json:"from"`
	TS        TS                  `json:"ts"`
	Type      string              `json:"type"`
	Body      *Body               `json:"body,omitempty"`
	Fallback  string              `json:"fallback,omitempty"`
	ReplyTo   string              `json:"reply_to,omitempty"`
	Files     []File              `json:"files,omitempty"`
	Persist   *bool               `json:"persist,omitempty"`
	Origin    *Origin             `json:"origin,omitempty"`
	Edited    bool                `json:"edited,omitempty"`
	Deleted   bool                `json:"deleted,omitempty"`
	Reactions map[string][]string `json:"reactions,omitempty"`
	Txn       string              `json:"txn,omitempty"`
}

// Member is a conversation member.
type Member struct {
	Addr        string `json:"addr"`
	DisplayName string `json:"display_name,omitempty"`
	Role        string `json:"role,omitempty"`
	Kind        string `json:"kind,omitempty"`
	ReadN       int64  `json:"read_n,omitempty"`
}

// Conversation is spec §6.2's Conversation (the fields the gateway uses).
type Conversation struct {
	ID         string       `json:"id"`
	Type       string       `json:"type"`
	Title      string       `json:"title,omitempty"`
	Federation string       `json:"federation,omitempty"`
	Members    []Member     `json:"members"`
	LastN      int64        `json:"last_n,omitempty"`
	Tier       string       `json:"tier,omitempty"`
	Features   []string     `json:"features,omitempty"`
	Bridges    []ConvBridge `json:"bridges,omitempty"`
	Security   *Security    `json:"security,omitempty"`
	// Request is "pending" while the portal's owner hasn't accepted it
	// (a portal created from a remote invitation, spec §10.4).
	Request string `json:"request,omitempty"`
}

// Reach is one host a bridge reaches, as the server classified it (§10.1).
type Reach struct {
	Host     string  `json:"host"`
	Category *string `json:"category"`
	Action   *string `json:"action"`
	Level    *string `json:"level"`
}

// ConvBridge is one entry of a conversation's bridges (§10.7).
type ConvBridge struct {
	ID        string   `json:"id"`
	Net       string   `json:"net"`
	Name      string   `json:"name"`
	Federated bool     `json:"federated"`
	Reaches   []Reach  `json:"reaches"`
	Servers   []string `json:"servers,omitempty"`
	Encrypted *bool    `json:"encrypted,omitempty"` // the portal's room, as the bridge reported it (§10.4)
}

// Party is one entry of a conversation's security.parties (§6.2, §10.7).
type Party struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Host  string `json:"host,omitempty"`
	Level string `json:"level"`
	Why   string `json:"why,omitempty"`
}

// Security is a conversation's lock (§5.4, §10.7).
type Security struct {
	Level   string  `json:"level"`
	Parties []Party `json:"parties"`
}

// Bridge is the bridge's own object, GET /bridge (spec §10.1, §10.2).
type Bridge struct {
	ID        string   `json:"id"`
	Net       string   `json:"net"`
	Name      string   `json:"name"`
	Owner     string   `json:"owner"` // the one person the bridge works for ("" only for a bridge an admin must still give an owner)
	User      string   `json:"user"`  // the bridge's own user, *<net>/<owner>
	Federated bool     `json:"federated"`
	Reaches   []Reach  `json:"reaches"`
	Features  []string `json:"features"`
	// RelaysHousehold: the bridge carries other household members'
	// messages in the owner's portals, labelled with their names (§10.6).
	RelaysHousehold bool   `json:"relays_household"`
	Disabled        bool   `json:"disabled"`
	AllowRefused    bool   `json:"allow_refused"`
	NeedsApproval   bool   `json:"needs_approval"`
	Note            string `json:"note,omitempty"`
	// Device is the device the bridge's token signs in as: messages sent
	// through the bridge carry it in from.device.
	Device string `json:"device,omitempty"`
}

// BridgedInfo is the "bridged" part of a bridged User.
type BridgedInfo struct {
	Bridge string `json:"bridge,omitempty"`
	Net    string `json:"net,omitempty"`
	Remote string `json:"remote,omitempty"`
}

// User is spec §6.1's User.
type User struct {
	ID          string       `json:"id,omitempty"`
	Addr        string       `json:"addr"`
	DisplayName string       `json:"display_name,omitempty"`
	Kind        string       `json:"kind,omitempty"`
	Bridged     *BridgedInfo `json:"bridged,omitempty"`
	RemoteID    string       `json:"remote_id,omitempty"`
}

// Event is one entry of the event feed (spec §8).
type Event struct {
	Seq  int64           `json:"seq"`
	Type string          `json:"type"`
	Conv string          `json:"conv,omitempty"`
	At   string          `json:"at,omitempty"`
	Data json.RawMessage `json:"data"`
}

// ReactionData is the data of reaction.added and reaction.removed.
type ReactionData struct {
	Message string `json:"message"`
	Key     string `json:"key"`
	Addr    string `json:"addr"`
}

// ReadData is the data of read.updated.
type ReadData struct {
	Addr string `json:"addr"`
	N    int64  `json:"n"`
}

// MemberData is the data of member.added and member.removed.
type MemberData struct {
	Addr        string `json:"addr"`
	By          string `json:"by,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

// OpenData is the data of bridge.open: the owner typed "<net>/<target>" in
// New chat, and the bridge finds or creates the portal and answers
// POST /bridge/opens/{id} (spec §10.5).
type OpenData struct {
	ID        string `json:"id"`
	Target    string `json:"target"` // the text after the slash, as typed
	Addr      string `json:"addr"`
	By        string `json:"by"`
	ExpiresAt string `json:"expires_at"`
}

// RequestData is the data of bridge.request: the owner of a portal created
// from a remote invitation accepted or declined it (spec §10.4).
type RequestData struct {
	Conv     string `json:"conv"`
	Addr     string `json:"addr"`
	Accepted bool   `json:"accepted"`
}

// SendRequest is the body of POST /conversations/{id}/messages.
type SendRequest struct {
	Txn      string  `json:"txn"`
	Type     string  `json:"type"`
	Body     *Body   `json:"body,omitempty"`
	Fallback string  `json:"fallback,omitempty"`
	ReplyTo  string  `json:"reply_to,omitempty"`
	Files    []File  `json:"files,omitempty"`
	Sent     string  `json:"sent,omitempty"`
	Origin   *Origin `json:"origin,omitempty"`
}

// PortalRequest is the body of POST /bridge/conversations (spec §10.4).
type PortalRequest struct {
	Type     string   `json:"type"`
	Title    string   `json:"title,omitempty"`
	Members  []string `json:"members"`
	RemoteID string   `json:"remote_id"`
	Owner    string   `json:"owner,omitempty"` // implicit; if sent, it must be the bridge's owner
	// InvitedBy is the bridged user whose invitation this portal answers.
	// The owner's contact rules for the network then decide: a normal
	// portal, a request the owner accepts or declines, or reach.denied.
	InvitedBy string `json:"invited_by,omitempty"`
	// Open is the bridge.open request this portal answers (§10.5): the
	// owner asked for the chat, so their rules for who may reach them
	// don't apply. Not combined with InvitedBy.
	Open string `json:"open,omitempty"`
}

// BridgedUserRequest is the body of PUT /bridge/users/{addr} (spec §10.3).
type BridgedUserRequest struct {
	DisplayName string `json:"display_name"`
	Avatar      string `json:"avatar,omitempty"`
	RemoteID    string `json:"remote_id"`
	Remote      string `json:"remote"`
}

// BlockedHost is one entry of GET /blocked-hosts (spec §5.4).
type BlockedHost struct {
	Host     string `json:"host"`
	Category string `json:"category"`
	Action   string `json:"action"`
	Level    string `json:"level,omitempty"`
}

// BlockedCategory is a category of GET /blocked-hosts: what HCP does about
// it and the lock it sets ("middleman" or "compromised").
type BlockedCategory struct {
	Action string `json:"action"`
	Level  string `json:"level"`
}

// BlockedList is GET /blocked-hosts (spec §5.4).
type BlockedList struct {
	Version    string                     `json:"version"`
	Categories map[string]BlockedCategory `json:"categories"`
	Hosts      []BlockedHost              `json:"hosts"`
}

// Bare strips the server's domain from an address ("maya@home.example" →
// "maya", "matrix/bob:matrix.org@home.example" → "matrix/bob:matrix.org").
// The domain follows the last "@" (§3.2); what follows an "@" inside a
// bridged ID (it has a ":" or "/") is not a domain.
func Bare(addr string) string {
	if i := strings.LastIndexByte(addr, '@'); i >= 0 && !strings.ContainsAny(addr[i+1:], ":/") {
		return addr[:i]
	}
	return addr
}
