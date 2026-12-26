// SPDX-License-Identifier: AGPL-3.0-or-later

package discordapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultAPI is Discord's REST base.
const DefaultAPI = "https://discord.com/api/v10"

// UserAgent is the form Discord asks bots to send.
const UserAgent = "DiscordBot (homewren-bridges/discord, 0.1)"

// REST is a Discord REST client for one bot token.
type REST struct {
	Base  string // DefaultAPI, or a test server
	Token string // the bot token, without "Bot "
	HTTP  *http.Client
	// RetryWait is the first wait before trying a request again after a
	// server error or no answer (default one second); it doubles.
	RetryWait time.Duration

	mu          sync.Mutex
	buckets     map[string]*bucket // by route key
	globalUntil time.Time
}

type bucket struct {
	remaining int
	reset     time.Time
	known     bool
}

// Error is a Discord API error.
type Error struct {
	Status  int
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("discord %d (%d): %s", e.Status, e.Code, e.Message)
}

// IsNotFound reports a 404 (the message or channel is gone).
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == 404
}

// NetError is a request Discord didn't answer: the connection was refused
// or reset, or it timed out.
type NetError struct{ Err error }

func (e *NetError) Error() string { return "discord unreachable: " + e.Err.Error() }
func (e *NetError) Unwrap() error { return e.Err }

// Transient reports an error worth trying again later: Discord didn't
// answer, or answered with a server error or a rate limit.
func Transient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Status >= 500 || e.Status == 429
	}
	var ne *NetError
	return errors.As(err, &ne)
}

// retryMode says which failures Do tries again itself.
type retryMode int

const (
	retryAll  retryMode = iota // 429, 5xx and no answer, a few times
	retryNone                  // nothing (rate limits are still waited out first)
	// retrySafe is for posts a repeat would duplicate: only failures that
	// show Discord didn't act (429, a connection never made) are tried
	// again here. After a 5xx or a lost answer the post may have gone out;
	// the caller looks before posting again.
	retrySafe
)

// dialFailed reports a connection that was never made, so the request
// never reached Discord.
func dialFailed(err error) bool {
	var oe *net.OpError
	return errors.As(err, &oe) && oe.Op == "dial"
}

// IsCode reports a Discord error with this JSON code.
func IsCode(err error, code int) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// NewHTTPClient is an HTTP client for Discord's REST API and CDN: connects
// and TLS handshakes take at most 10 s, the answer's headers 30 s, and a
// whole request (an upload or a download of up to 10 MiB included) two
// minutes. The Gateway's WebSocket has its own timeouts.
func NewHTTPClient() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Timeout: 2 * time.Minute,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           d.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			ExpectContinueTimeout: time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   8,
			ForceAttemptHTTP2:     true,
		},
	}
}

var defaultHTTP = NewHTTPClient()

func (r *REST) client() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return defaultHTTP
}

func (r *REST) retryWait() time.Duration {
	if r.RetryWait > 0 {
		return r.RetryWait
	}
	return time.Second
}

func (r *REST) base() string {
	if r.Base != "" {
		return strings.TrimRight(r.Base, "/")
	}
	return DefaultAPI
}

// wait blocks until the route's bucket (and the global limit) allow a request.
func (r *REST) wait(ctx context.Context, route string) error {
	for {
		r.mu.Lock()
		if r.buckets == nil {
			r.buckets = map[string]*bucket{}
		}
		now := time.Now()
		until := r.globalUntil
		if b := r.buckets[route]; b != nil && b.known && b.remaining <= 0 && b.reset.After(until) {
			until = b.reset
		}
		if !until.After(now) {
			if b := r.buckets[route]; b != nil && b.known && b.remaining > 0 {
				b.remaining-- // reserve one, so concurrent callers don't overrun
			}
			r.mu.Unlock()
			return nil
		}
		r.mu.Unlock()
		t := time.NewTimer(until.Sub(now))
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}

// learn records the rate-limit headers of a response.
func (r *REST) learn(route string, h http.Header) {
	rem, err1 := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	after, err2 := strconv.ParseFloat(h.Get("X-RateLimit-Reset-After"), 64)
	if err1 != nil || err2 != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buckets[route] = &bucket{remaining: rem, reset: time.Now().Add(time.Duration(after * float64(time.Second))), known: true}
}

// Route keys: Discord limits per route and per "major parameter" (channel,
// guild, webhook). Message ids are folded so all messages in a channel share one.
func routeKey(method, path string) string {
	parts := strings.Split(strings.SplitN(path, "?", 2)[0], "/")
	for i := 1; i < len(parts); i++ {
		switch parts[i-1] {
		case "messages", "reactions", "attachments":
			parts[i] = ":id"
		}
	}
	if method == "DELETE" && len(parts) > 3 && parts[len(parts)-2] == "messages" {
		return "DELETE-msg " + strings.Join(parts, "/") // message deletes have their own limit
	}
	return method + " " + strings.Join(parts, "/")
}

// Do sends one request and decodes the answer into out, waiting out rate
// limits and retrying on 429 and 5xx (a few times).
func (r *REST) Do(ctx context.Context, method, path string, auth bool, in any, files []File, out any) error {
	return r.do(ctx, method, path, auth, in, files, out, retryAll)
}

func (r *REST) do(ctx context.Context, method, path string, auth bool, in any, files []File, out any, mode retryMode) error {
	var body []byte
	ctype := ""
	if len(files) > 0 {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		pj, err := json.Marshal(in)
		if err != nil {
			return err
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="payload_json"`)
		h.Set("Content-Type", "application/json")
		w, _ := mw.CreatePart(h)
		w.Write(pj)
		for i, f := range files {
			h := textproto.MIMEHeader{}
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files[%d]"; filename="%s"`, i, escapeQuotes(f.Name)))
			t := f.Type
			if t == "" {
				t = "application/octet-stream"
			}
			h.Set("Content-Type", t)
			w, _ := mw.CreatePart(h)
			w.Write(f.Data)
		}
		mw.Close()
		body, ctype = buf.Bytes(), mw.FormDataContentType()
	} else if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
		ctype = "application/json"
	}
	route := routeKey(method, path)
	for attempt := 0; ; attempt++ {
		if err := r.wait(ctx, route); err != nil {
			return err
		}
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, r.base()+path, rd)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", UserAgent)
		if auth {
			req.Header.Set("Authorization", "Bot "+r.Token)
		}
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		res, err := r.client().Do(req)
		var b []byte
		if err == nil {
			b, err = io.ReadAll(io.LimitReader(res.Body, 16<<20))
			res.Body.Close()
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if (mode == retryAll || mode == retrySafe && dialFailed(err)) && attempt < 3 {
				if sleep(ctx, r.retryWait()<<attempt) != nil {
					return ctx.Err()
				}
				continue
			}
			return &NetError{err}
		}
		r.learn(route, res.Header)
		if res.StatusCode == 429 && attempt < 6 && mode != retryNone {
			var rl struct {
				RetryAfter float64 `json:"retry_after"`
				Global     bool    `json:"global"`
			}
			json.Unmarshal(b, &rl)
			if rl.RetryAfter <= 0 {
				rl.RetryAfter, _ = strconv.ParseFloat(res.Header.Get("Retry-After"), 64)
			}
			if rl.RetryAfter <= 0 {
				rl.RetryAfter = 1
			}
			d := time.Duration(rl.RetryAfter * float64(time.Second))
			if rl.Global || res.Header.Get("X-RateLimit-Global") == "true" {
				r.mu.Lock()
				r.globalUntil = time.Now().Add(d)
				r.mu.Unlock()
			} else {
				r.mu.Lock()
				r.buckets[route] = &bucket{remaining: 0, reset: time.Now().Add(d), known: true}
				r.mu.Unlock()
			}
			continue
		}
		if res.StatusCode >= 500 && attempt < 3 && mode == retryAll {
			if sleep(ctx, r.retryWait()<<attempt) != nil {
				return ctx.Err()
			}
			continue
		}
		if res.StatusCode >= 400 {
			e := &Error{Status: res.StatusCode}
			json.Unmarshal(b, e)
			if e.Message == "" {
				e.Message = http.StatusText(res.StatusCode)
			}
			return e
		}
		if out != nil && len(b) > 0 {
			return json.Unmarshal(b, out)
		}
		return nil
	}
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

func escapeQuotes(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", "", "\n", "").Replace(s)
}

func attachmentsFor(s *Send) {
	s.Attachments = nil
	for i, f := range s.Files {
		s.Attachments = append(s.Attachments, map[string]any{"id": i, "filename": f.Name})
	}
}

// --- endpoints ---

// GatewayURL asks where to connect (GET /gateway/bot).
func (r *REST) GatewayURL(ctx context.Context) (string, error) {
	var g struct {
		URL string `json:"url"`
	}
	err := r.Do(ctx, "GET", "/gateway/bot", true, nil, nil, &g)
	return g.URL, err
}

// Ping asks Discord once whether it answers (GET /gateway/bot), without
// retrying.
func (r *REST) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return r.do(ctx, "GET", "/gateway/bot", true, nil, nil, nil, retryNone)
}

func (r *REST) Channel(ctx context.Context, id string) (Channel, error) {
	var c Channel
	err := r.Do(ctx, "GET", "/channels/"+url.PathEscape(id), true, nil, nil, &c)
	return c, err
}

// User looks a user up by id (GET /users/{id}).
func (r *REST) User(ctx context.Context, id string) (User, error) {
	var u User
	err := r.Do(ctx, "GET", "/users/"+url.PathEscape(id), true, nil, nil, &u)
	return u, err
}

// Member looks a user up in a server (GET /guilds/{guild}/members/{user});
// 404 with CodeUnknownMember when they aren't in it.
func (r *REST) Member(ctx context.Context, guild, user string) (Member, error) {
	var m Member
	err := r.Do(ctx, "GET", "/guilds/"+url.PathEscape(guild)+"/members/"+url.PathEscape(user), true, nil, nil, &m)
	return m, err
}

// CreateDM opens (or finds) the bot's DM channel with a user
// (POST /users/@me/channels).
func (r *REST) CreateDM(ctx context.Context, user string) (Channel, error) {
	var c Channel
	err := r.Do(ctx, "POST", "/users/@me/channels", true, map[string]string{"recipient_id": user}, nil, &c)
	return c, err
}

// MessagesAfter returns up to 100 of a channel's messages after the one
// with ID after, oldest first (GET /channels/{id}/messages?after=).
func (r *REST) MessagesAfter(ctx context.Context, channel, after string) ([]Message, error) {
	var ms []Message
	q := url.Values{"limit": {"100"}, "after": {after}}
	err := r.Do(ctx, "GET", "/channels/"+url.PathEscape(channel)+"/messages?"+q.Encode(), true, nil, nil, &ms)
	slices.SortFunc(ms, func(a, b Message) int { return CompareIDs(a.ID, b.ID) })
	return ms, err
}

// MessagesBefore returns up to 100 of a channel's messages before the one
// with ID before (the newest, when before is ""), newest first.
func (r *REST) MessagesBefore(ctx context.Context, channel, before string) ([]Message, error) {
	var ms []Message
	q := url.Values{"limit": {"100"}}
	if before != "" {
		q.Set("before", before)
	}
	err := r.Do(ctx, "GET", "/channels/"+url.PathEscape(channel)+"/messages?"+q.Encode(), true, nil, nil, &ms)
	slices.SortFunc(ms, func(a, b Message) int { return CompareIDs(b.ID, a.ID) })
	return ms, err
}

// CompareIDs orders snowflakes (decimal strings) as numbers.
func CompareIDs(a, b string) int {
	if len(a) != len(b) {
		return cmp.Compare(len(a), len(b))
	}
	return strings.Compare(a, b)
}

// CreateMessage posts as the bot. With an enforced nonce a repeat returns
// the same message, so it is tried again like any request; without one,
// only when it surely didn't arrive.
func (r *REST) CreateMessage(ctx context.Context, channel string, s Send) (Message, error) {
	attachmentsFor(&s)
	mode := retrySafe
	if s.Nonce != "" && s.EnforceNonce {
		mode = retryAll
	}
	var m Message
	err := r.do(ctx, "POST", "/channels/"+url.PathEscape(channel)+"/messages", true, s, s.Files, &m, mode)
	return m, err
}

func (r *REST) EditMessage(ctx context.Context, channel, id, content string) error {
	return r.Do(ctx, "PATCH", "/channels/"+url.PathEscape(channel)+"/messages/"+url.PathEscape(id), true,
		map[string]any{"content": content, "allowed_mentions": AllowedMentions{Parse: []string{}}}, nil, nil)
}

func (r *REST) DeleteMessage(ctx context.Context, channel, id string) error {
	return r.Do(ctx, "DELETE", "/channels/"+url.PathEscape(channel)+"/messages/"+url.PathEscape(id), true, nil, nil, nil)
}

// React adds (or removes) the bot's own reaction. emoji is a Unicode emoji.
func (r *REST) React(ctx context.Context, channel, id, emoji string, add bool) error {
	method := "PUT"
	if !add {
		method = "DELETE"
	}
	return r.Do(ctx, method, "/channels/"+url.PathEscape(channel)+"/messages/"+url.PathEscape(id)+"/reactions/"+url.PathEscape(emoji)+"/@me", true, nil, nil, nil)
}

func (r *REST) Webhooks(ctx context.Context, channel string) ([]Webhook, error) {
	var ws []Webhook
	err := r.Do(ctx, "GET", "/channels/"+url.PathEscape(channel)+"/webhooks", true, nil, nil, &ws)
	return ws, err
}

func (r *REST) CreateWebhook(ctx context.Context, channel, name string) (Webhook, error) {
	var w Webhook
	err := r.Do(ctx, "POST", "/channels/"+url.PathEscape(channel)+"/webhooks", true, map[string]string{"name": name}, nil, &w)
	return w, err
}

func webhookPath(id, token string) string {
	return "/webhooks/" + url.PathEscape(id) + "/" + url.PathEscape(token)
}

// ExecuteWebhook posts through a webhook and waits for the message.
// Webhooks take no nonce, so it is tried again only when it surely didn't
// arrive (a 429, a connection never made).
func (r *REST) ExecuteWebhook(ctx context.Context, id, token string, s Send) (Message, error) {
	attachmentsFor(&s)
	s.Nonce, s.EnforceNonce = "", false
	var m Message
	err := r.do(ctx, "POST", webhookPath(id, token)+"?wait=true", false, s, s.Files, &m, retrySafe)
	return m, err
}

func (r *REST) EditWebhookMessage(ctx context.Context, id, token, msg, content string) error {
	return r.Do(ctx, "PATCH", webhookPath(id, token)+"/messages/"+url.PathEscape(msg), false,
		map[string]any{"content": content, "allowed_mentions": AllowedMentions{Parse: []string{}}}, nil, nil)
}

func (r *REST) DeleteWebhookMessage(ctx context.Context, id, token, msg string) error {
	return r.Do(ctx, "DELETE", webhookPath(id, token)+"/messages/"+url.PathEscape(msg), false, nil, nil, nil)
}

// Download fetches an attachment or avatar from the CDN (no token is sent).
func (r *REST) Download(ctx context.Context, raw string, max int64) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", UserAgent)
	res, err := r.client().Do(req)
	if err != nil {
		return nil, "", &NetError{err}
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, "", &Error{Status: res.StatusCode, Message: "download: " + res.Status}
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
