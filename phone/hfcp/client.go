// SPDX-License-Identifier: AGPL-3.0-or-later

// Package hfcp is a small client for the HFCP client API as a bridge uses it
// (spec §7, §8, §10): a bearer token, HFCP-Act-As, the event feed, uploads
// and the /bridge endpoints. It retries rate_limited answers after
// retry_after, and server errors and unanswered requests with backoff.
package hfcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client talks to one HFCP server as one bridge.
type Client struct {
	Base  string // the API base from discovery, such as https://chat.home.example/v1
	Token string // hfcp_bridge_…
	HTTP  *http.Client
}

// Error is an HFCP protocol error (spec §9).
type Error struct {
	Status     int
	Code       string
	Message    string
	RetryAfter int
}

func (e *Error) Error() string { return fmt.Sprintf("hfcp %d %s: %s", e.Status, e.Code, e.Message) }

// IsCode reports whether err is an HFCP error with this code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// Timeouts for talking to homewren. Connecting and the TLS handshake are
// bounded by the transport (NewHTTPClient); each request by its context:
// an ordinary call gets RequestTimeout, an upload or a download
// TransferTimeout, and the event long-poll only its own timeout plus
// PollMargin.
var (
	RequestTimeout  = time.Minute
	TransferTimeout = 5 * time.Minute
	PollMargin      = 20 * time.Second
)

// NewHTTPClient is an HTTP client for homewren with bounded connects and TLS
// handshakes. It has no overall or response-header timeout, which would cut
// the event long-poll short: Client bounds each request instead.
func NewHTTPClient() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           d.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   8,
		ForceAttemptHTTP2:     true,
	}}
}

var defaultHTTP = NewHTTPClient()

// A request that homewren didn't answer (a refused or reset connection, a
// timeout) or answered with a server error is tried again Retries times:
// first after RetryWait, doubling up to RetryCap, about 25 s in all. After
// that the error goes to the caller, which knows whether to wait longer
// (Transient).
var (
	RetryWait = 500 * time.Millisecond
	RetryCap  = 8 * time.Second
	Retries   = 6
)

func retryWait(attempt int) time.Duration {
	d := RetryWait << attempt
	if d > RetryCap || d <= 0 {
		d = RetryCap
	}
	return d
}

// NetError is a request homewren didn't answer: the connection was refused or
// reset, or it timed out.
type NetError struct{ Err error }

func (e *NetError) Error() string { return "hfcp unreachable: " + e.Err.Error() }
func (e *NetError) Unwrap() error { return e.Err }

// BadAnswer is a good status with something in it that can't be read:
// another version of homewren, or something else that answers in its place.
type BadAnswer struct{ Err error }

func (e *BadAnswer) Error() string { return "hfcp: unreadable answer: " + e.Err.Error() }
func (e *BadAnswer) Unwrap() error { return e.Err }

// Transient reports an error worth trying again later: homewren didn't answer,
// or answered with a server error or rate_limited.
func Transient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Status >= 500 || e.Status == 429 || e.Code == "rate_limited"
	}
	var ne *NetError
	return errors.As(err, &ne)
}

// Ping asks homewren once whether it answers (GET /bridge), without retrying.
func (c *Client) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", c.Base+"/bridge", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	res, err := c.http().Do(req)
	if err != nil {
		return &NetError{err}
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	if res.StatusCode >= 500 {
		return &Error{Status: res.StatusCode, Code: "internal", Message: res.Status}
	}
	return nil
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

// Do sends a JSON request, acting as actAs when it is set, and decodes the
// answer into out. On rate_limited it waits retry_after and tries again;
// on a server error (5xx) or no answer at all it tries again with capped
// backoff (Retries times).
func (c *Client) Do(ctx context.Context, method, path, actAs string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	return c.do(ctx, method, path, actAs, "application/json", body, out, RequestTimeout)
}

func (c *Client) do(ctx context.Context, method, path, actAs, ctype string, body []byte, out any, timeout time.Duration) error {
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		rctx, cancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(rctx, method, c.Base+path, rd)
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		if body != nil {
			req.Header.Set("Content-Type", ctype)
		}
		if actAs != "" {
			req.Header.Set("HFCP-Act-As", actAs)
		}
		res, err := c.http().Do(req)
		var b []byte
		if err == nil {
			b, err = io.ReadAll(io.LimitReader(res.Body, 64<<20))
			res.Body.Close()
		}
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// No answer (refused, reset, timed out): try again, as for a
			// server error below. Writes are idempotent, so a request that
			// did arrive is harmless to repeat.
			if attempt < Retries {
				if sleep(ctx, retryWait(attempt)) != nil {
					return ctx.Err()
				}
				continue
			}
			return &NetError{err}
		}
		if res.StatusCode >= 400 {
			var eb struct {
				Error struct {
					Code       string `json:"code"`
					Message    string `json:"message"`
					RetryAfter int    `json:"retry_after"`
				} `json:"error"`
			}
			json.Unmarshal(b, &eb)
			e := &Error{Status: res.StatusCode, Code: eb.Error.Code, Message: eb.Error.Message, RetryAfter: eb.Error.RetryAfter}
			if e.Code == "rate_limited" && attempt < 8 {
				wait := e.RetryAfter
				if wait < 1 {
					wait, _ = strconv.Atoi(res.Header.Get("Retry-After"))
				}
				if wait < 1 {
					wait = 1
				}
				select {
				case <-time.After(time.Duration(wait) * time.Second):
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			// A server error (a lost race in the database, a restart behind
			// a proxy) is tried again a few times: every write the bridge
			// makes is idempotent (a txn, or a PUT), so a repeat is harmless.
			if res.StatusCode >= 500 && attempt < Retries {
				if sleep(ctx, retryWait(attempt)) != nil {
					return ctx.Err()
				}
				continue
			}
			return e
		}
		if out == nil && len(b) > 0 && !json.Valid(b) { // not homewren: a proxy's page
			return &BadAnswer{errors.New("not JSON")}
		}
		if out != nil && len(b) > 0 {
			if err := json.Unmarshal(b, out); err != nil {
				return &BadAnswer{err}
			}
		}
		return nil
	}
}

// Upload stores bytes on the server as the bridge (POST /media).
func (c *Client) Upload(ctx context.Context, data []byte, ctype string) (File, error) {
	var f File
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	err := c.do(ctx, "POST", "/media", "", ctype, data, &f, TransferTimeout)
	return f, err
}

// Download fetches a file the server serves (a signed URL in a message, or
// /media/{id}). Only the server's own origin is fetched.
func (c *Client) Download(ctx context.Context, raw string, max int64) ([]byte, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", err
	}
	base, _ := url.Parse(c.Base)
	if u.Scheme != base.Scheme || u.Host != base.Host {
		return nil, "", fmt.Errorf("refusing to fetch %s: not the HFCP server", u.Host)
	}
	ctx, cancel := context.WithTimeout(ctx, TransferTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	res, err := c.http().Do(req)
	if err != nil {
		return nil, "", &NetError{err}
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, "", &Error{Status: res.StatusCode, Code: "download", Message: res.Status}
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, "", &NetError{err}
	}
	if int64(len(b)) > max {
		return nil, "", fmt.Errorf("file over %d bytes", max)
	}
	return b, res.Header.Get("Content-Type"), nil
}

// Events long-polls the feed after a seq (spec §8).
func (c *Client) Events(ctx context.Context, after int64, timeout int) (int64, []Event, error) {
	var r struct {
		Next   int64   `json:"next"`
		Events []Event `json:"events"`
	}
	err := c.do(ctx, "GET", fmt.Sprintf("/events?after=%d&timeout=%d", after, timeout), "", "", nil, &r,
		time.Duration(timeout)*time.Second+PollMargin)
	return r.Next, r.Events, err
}

// --- wire objects (only the fields a bridge needs) ---

type Body struct {
	Text string `json:"text"`
}

type FileRef struct {
	ID   string `json:"id"`
	Mime string `json:"mime,omitempty"`
	Size int64  `json:"size,omitempty"`
	Name string `json:"name,omitempty"`
	URL  string `json:"url,omitempty"`
}

type File struct {
	ID   string `json:"id"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
}

type Origin struct {
	Net        string `json:"net"`
	RemoteID   string `json:"remote_id,omitempty"`
	RemoteFrom string `json:"remote_from,omitempty"`
	Imported   bool   `json:"imported,omitempty"`
	Line       string `json:"line,omitempty"` // the line it came in on
}

type Message struct {
	ID        string                        `json:"id"`
	Conv      string                        `json:"conv"`
	N         int64                         `json:"n"`
	From      struct{ Addr, Device string } `json:"from"`
	Type      string                        `json:"type"`
	Body      *Body                         `json:"body,omitempty"`
	Fallback  *string                       `json:"fallback,omitempty"`
	ReplyTo   *string                       `json:"reply_to"`
	Files     []FileRef                     `json:"files,omitempty"`
	Origin    *Origin                       `json:"origin"`
	Edited    bool                          `json:"edited"`
	Deleted   bool                          `json:"deleted"`
	Reactions map[string][]string           `json:"reactions,omitempty"`
	Txn       string                        `json:"txn,omitempty"`
}

// Text is what a message says: its body, or its fallback.
func (m *Message) Text() string {
	if m.Body != nil && m.Body.Text != "" {
		return m.Body.Text
	}
	if m.Fallback != nil {
		return *m.Fallback
	}
	return ""
}

type Member struct {
	Addr        string `json:"addr"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	Kind        string `json:"kind,omitempty"`
}

type Conversation struct {
	ID      string   `json:"id"`
	Type    string   `json:"type"`
	Title   *string  `json:"title"`
	Tier    string   `json:"tier"`
	Members []Member `json:"members"`
	Request string   `json:"request,omitempty"` // "pending" or "declined" while the owner's membership is held
}

// Name of a member by address, or the address.
func (c *Conversation) Name(addr string) string {
	for _, m := range c.Members {
		if m.Addr == addr {
			return m.DisplayName
		}
	}
	return addr
}

// Has reports whether addr is a current member.
func (c *Conversation) Has(addr string) bool {
	for _, m := range c.Members {
		if m.Addr == addr {
			return true
		}
	}
	return false
}

type User struct {
	ID          string `json:"id"`
	Addr        string `json:"addr"`
	DisplayName string `json:"display_name"`
}

type Event struct {
	Seq  int64           `json:"seq"`
	Type string          `json:"type"`
	Conv *string         `json:"conv"`
	Data json.RawMessage `json:"data"`
}

// ConvID is the event's conversation, or "".
func (e Event) ConvID() string {
	if e.Conv == nil {
		return ""
	}
	return *e.Conv
}

// Bridge is GET /bridge (spec §10.1): the bridge's one owner, its own
// user (*<net>/<owner>) and what it declared.
type Bridge struct {
	ID              string   `json:"id"`
	Net             string   `json:"net"`
	Name            string   `json:"name"`
	Owner           string   `json:"owner"`
	User            string   `json:"user"`
	Features        []string `json:"features"`
	RelaysHousehold bool     `json:"relays_household"`
	Device          string   `json:"device,omitempty"` // the device its token signs in as
}

// Open is a bridge.open event (spec §10.5): the owner typed net/<target>
// in New chat.
type Open struct {
	ID        string    `json:"id"`
	Target    string    `json:"target"`
	Addr      string    `json:"addr"`
	By        string    `json:"by"`
	ExpiresAt time.Time `json:"expires_at"`
	Shared    bool      `json:"shared,omitempty"` // for someone allowed on a line: answer with the address (§10.11)
}

// Request is a bridge.request event (spec §10.4): the owner answered a
// portal held as a request.
type Request struct {
	Conv     string `json:"conv"`
	Addr     string `json:"addr"`
	Accepted bool   `json:"accepted"`
}

// OpenError is the error answer to a bridge.open.
type OpenError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *OpenError) Error() string { return e.Code + ": " + e.Message }

// AnswerOpen answers a bridge.open with a portal, an address (when it was
// shared), or an error (POST /bridge/opens/{id}). An expired request
// (not_found) is no error.
func (c *Client) AnswerOpen(ctx context.Context, id, conv, addr string, oe *OpenError) error {
	body := map[string]any{"conv": conv}
	if addr != "" {
		body = map[string]any{"addr": addr}
	}
	if oe != nil {
		body = map[string]any{"error": oe}
	}
	err := c.Do(ctx, "POST", "/bridge/opens/"+url.PathEscape(id), "", body, nil)
	if IsCode(err, "not_found") {
		return nil
	}
	return err
}

// SendInput is POST /conversations/{id}/messages.
type SendInput struct {
	Txn     string     `json:"txn"`
	Type    string     `json:"type"`
	Body    *Body      `json:"body,omitempty"`
	ReplyTo *string    `json:"reply_to,omitempty"`
	Files   []FileRef  `json:"files,omitempty"`
	Origin  *Origin    `json:"origin,omitempty"`
	Sent    *time.Time `json:"sent,omitempty"`

	Voicemail *Voicemail `json:"voicemail,omitempty"`
}

// Voicemail marks an audio message as left when a call went unanswered.
type Voicemail struct {
	Call    string `json:"call"`
	Seconds int    `json:"seconds"`
}

// Call is a call this bridge carries (spec §6.9, §10.11).
type Call struct {
	ID           string     `json:"id"`
	Conv         string     `json:"conv"`
	By           string     `json:"by"`
	State        string     `json:"state"` // ringing, active or ended
	StartedAt    time.Time  `json:"started_at"`
	AnsweredAt   *time.Time `json:"answered_at"`
	Participants []string   `json:"participants"`
	EndReason    string     `json:"end_reason"`
	Line         struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"line"`
	Remote struct {
		Addr  string `json:"addr"`
		State string `json:"state"`
	} `json:"remote"`
	Transfer *struct {
		Call  string `json:"call"`
		Mode  string `json:"mode"`
		State string `json:"state"`
	} `json:"transfer"`
	From *struct {
		By       string `json:"by"`
		Call     string `json:"call"`
		Mode     string `json:"mode"`
		State    string `json:"state"`
		Returned bool   `json:"returned"`
	} `json:"transferred_from"`
}

// LiveCall is a call in progress as GET /bridge/calls lists it: unlike in
// Call, its line is only an id.
type LiveCall struct {
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Line      string    `json:"line"`
	StartedAt time.Time `json:"started_at"`
}

// LiveCalls lists the calls homewren thinks this bridge carries.
func (c *Client) LiveCalls(ctx context.Context) ([]LiveCall, error) {
	var out []LiveCall
	err := c.Do(ctx, "GET", "/bridge/calls", "", nil, &out)
	return out, err
}

// StartCall rings the owner in a portal for an incoming call.
func (c *Client) StartCall(ctx context.Context, conv, line string) (Call, error) {
	var r struct {
		Call Call `json:"call"`
	}
	err := c.Do(ctx, "POST", "/bridge/conversations/"+url.PathEscape(conv)+"/call", "", map[string]string{"line": line}, &r)
	return r.Call, err
}

// MissedCall logs a call that can't be taken, without ringing anyone.
func (c *Client) MissedCall(ctx context.Context, conv, line string) error {
	return c.Do(ctx, "POST", "/bridge/conversations/"+url.PathEscape(conv)+"/call", "", map[string]any{"line": line, "missed": true}, nil)
}

// Progress reports how a call goes at the far side.
func (c *Client) Progress(ctx context.Context, call, state, reason string) error {
	in := map[string]string{"state": state}
	if reason != "" {
		in["reason"] = reason
	}
	return c.Do(ctx, "POST", "/bridge/calls/"+url.PathEscape(call)+"/progress", "", in, nil)
}

// EndCall ends a call.
func (c *Client) EndCall(ctx context.Context, call string) error {
	return c.Do(ctx, "POST", "/bridge/calls/"+url.PathEscape(call)+"/end", "", map[string]string{}, nil)
}

// Cost reports what a call cost, about.
func (c *Client) Cost(ctx context.Context, call string, amount float64, currency string) error {
	return c.Do(ctx, "PUT", "/bridge/calls/"+url.PathEscape(call)+"/cost", "", map[string]any{"amount": amount, "currency": currency}, nil)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EscapeKey makes a reaction key safe in a path.
func EscapeKey(k string) string { return url.PathEscape(k) }

// TrimSlash keeps a base URL tidy.
func TrimSlash(s string) string { return strings.TrimRight(s, "/") }
