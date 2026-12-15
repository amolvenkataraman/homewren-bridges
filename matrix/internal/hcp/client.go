// SPDX-License-Identifier: AGPL-3.0-or-later

// Package hcp is a small client for hcpd's Bridges profile (spec §10): the
// ordinary client API plus HCP-Act-As, bridged users, portals, remote IDs and
// delivery status. It uses only the standard library.
package hcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Error is hcpd's error shape (spec §9).
type Error struct {
	Status     int
	Code       string
	Message    string
	RetryAfter int
}

func (e *Error) Error() string {
	return fmt.Sprintf("hcp: %d %s: %s", e.Status, e.Code, e.Message)
}

// Transient reports whether retrying later may succeed.
func (e *Error) Transient() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// IsCode reports whether err is an hcpd error with the given code.
func IsCode(err error, code string) bool {
	var he *Error
	return errors.As(err, &he) && he.Code == code
}

// Client talks to hcpd with a bridge token.
type Client struct {
	API   string // the API base from discovery, such as https://chat.home.example/v1
	Token string // hcp_bridge_…
	HTTP  *http.Client
	// MaxRetries is how often a rate-limited request is retried (default 3).
	MaxRetries int
}

// New returns a client for the API base and bridge token.
func New(api, token string) *Client {
	return &Client{API: strings.TrimRight(api, "/"), Token: token, HTTP: &http.Client{Timeout: 90 * time.Second}, MaxRetries: 3}
}

func (c *Client) do(ctx context.Context, method, path, actAs string, in any, out any) error {
	var raw []byte
	ctype := "application/json"
	switch v := in.(type) {
	case nil:
	case rawBody:
		raw, ctype = v.data, v.ctype
	default:
		var err error
		if raw, err = json.Marshal(in); err != nil {
			return err
		}
	}
	for attempt := 0; ; attempt++ {
		var body io.Reader
		if raw != nil {
			body = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.API+path, body)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		if raw != nil {
			req.Header.Set("Content-Type", ctype)
		}
		if actAs != "" {
			req.Header.Set("HCP-Act-As", actAs)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode >= 300 {
			he := &Error{Status: resp.StatusCode}
			var shape struct {
				Error struct {
					Code       string `json:"code"`
					Message    string `json:"message"`
					RetryAfter int    `json:"retry_after"`
				} `json:"error"`
			}
			if json.Unmarshal(data, &shape) == nil {
				he.Code, he.Message, he.RetryAfter = shape.Error.Code, shape.Error.Message, shape.Error.RetryAfter
			}
			if he.Code == "" {
				he.Code = http.StatusText(resp.StatusCode)
			}
			if he.RetryAfter <= 0 {
				he.RetryAfter, _ = strconv.Atoi(resp.Header.Get("Retry-After"))
			}
			if resp.StatusCode == http.StatusTooManyRequests && attempt < c.MaxRetries {
				wait := time.Duration(he.RetryAfter) * time.Second
				if wait <= 0 {
					wait = time.Second
				}
				select {
				case <-time.After(wait):
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return he
		}
		if out == nil || len(data) == 0 {
			return nil
		}
		if b, ok := out.(*[]byte); ok {
			*b = data
			return nil
		}
		return json.Unmarshal(data, out)
	}
}

type rawBody struct {
	data  []byte
	ctype string
}

func esc(s string) string { return url.PathEscape(s) }

// SyncSeq calls GET /sync with a small limit and returns the feed position to
// follow from (spec §8, "Starting point").
func (c *Client) SyncSeq(ctx context.Context) (int64, error) {
	var out struct {
		Seq int64 `json:"seq"`
	}
	err := c.do(ctx, http.MethodGet, "/sync?limit=1", "", nil, &out)
	return out.Seq, err
}

// Events long-polls GET /events (spec §8).
func (c *Client) Events(ctx context.Context, after int64, timeout int) ([]Event, int64, error) {
	var out struct {
		Next   int64   `json:"next"`
		Events []Event `json:"events"`
	}
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/events?after=%d&timeout=%d", after, timeout), "", nil, &out)
	return out.Events, out.Next, err
}

// Self returns the bridge's own object (GET /bridge, §10.2).
func (c *Client) Self(ctx context.Context) (*Bridge, error) {
	var b Bridge
	err := c.do(ctx, http.MethodGet, "/bridge", "", nil, &b)
	return &b, err
}

// Declare tells the server which features the bridge carries and whether
// it relays other household members' messages, labelled (PATCH /bridge,
// §10.1, §10.6). Its portals' features are narrowed to them.
func (c *Client) Declare(ctx context.Context, features []string, relaysHousehold bool) (*Bridge, error) {
	var b Bridge
	err := c.do(ctx, http.MethodPatch, "/bridge", "", map[string]any{"features": features, "relays_household": relaysHousehold}, &b)
	return &b, err
}

// PutBridgedUser creates or updates a bridged user, addr "<net>/<id>"
// (§10.3). The address is one path segment, its "/" percent-encoded.
func (c *Client) PutBridgedUser(ctx context.Context, addr string, req BridgedUserRequest) (*User, error) {
	var u User
	err := c.do(ctx, http.MethodPut, "/bridge/users/"+esc(addr), "", req, &u)
	return &u, err
}

// BridgedUserByRemoteID finds a bridged user of the bridge's net by its
// remote_id (§10.3).
func (c *Client) BridgedUserByRemoteID(ctx context.Context, remoteID string) (*User, error) {
	var u User
	err := c.do(ctx, http.MethodGet, "/bridge/users?remote_id="+url.QueryEscape(remoteID), "", nil, &u)
	return &u, err
}

// AnswerOpen answers a bridge.open request (§10.5): with the portal's
// conversation, or with an error code and a message shown to the person.
// An answer to an unknown or expired request is not_found.
func (c *Client) AnswerOpen(ctx context.Context, id, conv, code, message string) error {
	var body any = map[string]string{"conv": conv}
	if code != "" {
		body = map[string]any{"error": map[string]string{"code": code, "message": message}}
	}
	return c.do(ctx, http.MethodPost, "/bridge/opens/"+esc(id), "", body, nil)
}

// CreatePortal creates (or returns) the portal for a remote chat (§10.4).
func (c *Client) CreatePortal(ctx context.Context, req PortalRequest) (*Conversation, error) {
	var conv Conversation
	err := c.do(ctx, http.MethodPost, "/bridge/conversations", "", req, &conv)
	return &conv, err
}

// PortalByRemoteID looks a portal up by the remote chat's ID (§10.4).
func (c *Client) PortalByRemoteID(ctx context.Context, remoteID string) (*Conversation, error) {
	var conv Conversation
	err := c.do(ctx, http.MethodGet, "/bridge/conversations?remote_id="+url.QueryEscape(remoteID), "", nil, &conv)
	return &conv, err
}

// PutServers reports the Matrix servers taking part in a portal and
// whether its room is end-to-end encrypted (§10.4). hcpd turns a
// one-company server (matrix.org) red in a room that isn't (§10.7).
func (c *Client) PutServers(ctx context.Context, conv string, servers []string, encrypted bool) (*Conversation, error) {
	if servers == nil {
		servers = []string{}
	}
	body := struct {
		Servers   []string `json:"servers"`
		Encrypted bool     `json:"encrypted"`
	}{servers, encrypted}
	var out Conversation
	err := c.do(ctx, http.MethodPut, "/bridge/conversations/"+esc(conv)+"/servers", "", body, &out)
	return &out, err
}

// GetConversation fetches a conversation as the bridge.
func (c *Client) GetConversation(ctx context.Context, conv string) (*Conversation, error) {
	var out Conversation
	err := c.do(ctx, http.MethodGet, "/conversations/"+esc(conv), "", nil, &out)
	return &out, err
}

// Send posts a message, acting as actAs (§10.4).
func (c *Client) Send(ctx context.Context, conv, actAs string, req SendRequest) (*Message, error) {
	var m Message
	err := c.do(ctx, http.MethodPost, "/conversations/"+esc(conv)+"/messages", actAs, req, &m)
	return &m, err
}

// MessageByRemoteID finds the HCP message for a remote one (§10.4).
func (c *Client) MessageByRemoteID(ctx context.Context, conv, remoteID string) (*Message, error) {
	var m Message
	err := c.do(ctx, http.MethodGet, "/bridge/messages?conv="+url.QueryEscape(conv)+"&remote_id="+url.QueryEscape(remoteID), "", nil, &m)
	return &m, err
}

// GetMessage fetches one message.
func (c *Client) GetMessage(ctx context.Context, id string) (*Message, error) {
	var m Message
	err := c.do(ctx, http.MethodGet, "/messages/"+esc(id), "", nil, &m)
	return &m, err
}

// Edit replaces a message's body, acting as its sender.
func (c *Client) Edit(ctx context.Context, id, actAs string, body Body) (*Message, error) {
	var m Message
	err := c.do(ctx, http.MethodPatch, "/messages/"+esc(id), actAs, map[string]any{"body": body}, &m)
	return &m, err
}

// Delete deletes a message, acting as its sender (or an owner). With actAs
// "", the bridge deletes a bridged user's message in its own portal, as when
// a remote moderator removed it (§10.4).
func (c *Client) Delete(ctx context.Context, id, actAs string) error {
	return c.do(ctx, http.MethodDelete, "/messages/"+esc(id), actAs, nil, nil)
}

// React adds a reaction as actAs.
func (c *Client) React(ctx context.Context, id, key, actAs string) error {
	return c.do(ctx, http.MethodPut, "/messages/"+esc(id)+"/reactions/"+esc(key), actAs, nil, nil)
}

// Unreact removes a reaction as actAs.
func (c *Client) Unreact(ctx context.Context, id, key, actAs string) error {
	return c.do(ctx, http.MethodDelete, "/messages/"+esc(id)+"/reactions/"+esc(key), actAs, nil, nil)
}

// Read moves actAs's read marker.
func (c *Client) Read(ctx context.Context, conv, actAs string, n int64) error {
	return c.do(ctx, http.MethodPost, "/conversations/"+esc(conv)+"/read", actAs, map[string]int64{"n": n}, nil)
}

// AddMember adds addr to a conversation, acting as actAs.
func (c *Client) AddMember(ctx context.Context, conv, actAs, addr string) error {
	return c.do(ctx, http.MethodPost, "/conversations/"+esc(conv)+"/members", actAs, map[string]string{"addr": addr}, nil)
}

// RemoveMember removes addr from a conversation, acting as actAs.
func (c *Client) RemoveMember(ctx context.Context, conv, actAs, addr string) error {
	return c.do(ctx, http.MethodDelete, "/conversations/"+esc(conv)+"/members/"+esc(addr), actAs, nil, nil)
}

// SetTitle renames a conversation, acting as actAs.
func (c *Client) SetTitle(ctx context.Context, conv, actAs, title string) error {
	return c.do(ctx, http.MethodPatch, "/conversations/"+esc(conv), actAs, map[string]string{"title": title}, nil)
}

// Status reports what happened to a relayed message (§10.4). remoteID, for
// "sent", is the remote message's ID, so GET /bridge/messages?remote_id=
// finds the household's messages too.
func (c *Client) Status(ctx context.Context, msgID, status, reason, remoteID string) error {
	body := map[string]string{"status": status}
	if reason != "" {
		body["reason"] = reason
	}
	if remoteID != "" {
		body["remote_id"] = remoteID
	}
	return c.do(ctx, http.MethodPost, "/bridge/messages/"+esc(msgID)+"/status", "", body, nil)
}

// Upload stores a file (spec §6.6) and returns its reference.
func (c *Client) Upload(ctx context.Context, data []byte, contentType string) (*File, error) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	var f File
	err := c.do(ctx, http.MethodPost, "/media", "", rawBody{data, contentType}, &f)
	return &f, err
}

// Download fetches a file's bytes with the bridge token.
func (c *Client) Download(ctx context.Context, id string) ([]byte, error) {
	var b []byte
	err := c.do(ctx, http.MethodGet, "/media/"+esc(id), "", nil, &b)
	return b, err
}

// BlockedHosts fetches the server's third-party list (spec §5.4).
func (c *Client) BlockedHosts(ctx context.Context) (*BlockedList, error) {
	var out BlockedList
	err := c.do(ctx, http.MethodGet, "/blocked-hosts", "", nil, &out)
	return &out, err
}

// FormatTime renders a Unix millisecond timestamp for the "sent" field.
func FormatTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z07:00")
}
