// SPDX-License-Identifier: AGPL-3.0-or-later

// Package texts sends and receives SMS and MMS through a phone company's
// web API. Every provider works with nothing reachable from the internet:
// Poll asks for new messages. Webhooks, for those who can expose one,
// only make texts arrive sooner; both may bring the same message, and the
// bridge keeps each once by its id.
package texts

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

// In is a received text.
type In struct {
	ID    string   // the provider's, unique per provider
	From  string   // E.164, a short code, or an odd sender (numbers.Sender)
	Name  string   // an odd sender as the provider wrote it
	To    string   // the line's number
	Group []string // the other numbers of a group MMS
	Text  string
	Media []Media
	At    time.Time
}

// Media is an attachment to fetch.
type Media struct{ URL, Mime string }

// Out is a text to send.
type Out struct {
	Key      string // ours, the same on every try of the same text
	From, To string
	Text     string
	Files    []File
	At       time.Time            // the first try
	Last     time.Time            // the last one, if there was another
	Again    bool                 // an earlier try may have gone out
	Known    func(id string) bool // this message is another text of ours
}

func (o Out) known(id string) bool { return o.Known != nil && o.Known(id) }

// File is an attachment to send: its bytes, and a public address when the
// provider fetches files itself (NeedsURL).
type File struct {
	Name, Mime string
	Data       []byte
	URL        string
}

// State of a sent text.
type State string

const (
	Sent      State = "sent" // on its way
	Delivered State = "delivered"
	Failed    State = "failed"
)

// Status is news about a sent text.
type Status struct {
	ID    string
	State State
	Why   string // Failed: for the person
}

// Batch is what a webhook or a poll brought.
type Batch struct {
	In     []In
	Later  []Later // listed, but not to be had yet: ask Again
	Status []Status
	Poll   bool // only a hint that there is something to poll for
}

// Later is a received text the provider lists but doesn't hand out yet.
type Later struct {
	ID   string
	From string // as the provider wrote it
	At   time.Time
}

// Provider is one phone company's texting.
type Provider interface {
	Name() string
	// Send sends a text once. A *Refused error is final; *Unsure means it
	// may have gone out (ask Find before trying again); anything else
	// means it didn't.
	Send(ctx context.Context, o Out) (id string, err error)
	// Find looks for a text an earlier, unsure try may have sent.
	Find(ctx context.Context, o Out) (id string, found bool, err error)
	// Check asks how a sent text is doing.
	Check(ctx context.Context, id string) (Status, error)
	// Sources are the provider's separate lists of received texts, the one
	// that counts first. Each is read on its own, so one that is away
	// can't hide what the others brought, or lose what only it has.
	Sources() []string
	// Poll lists the texts in a source received since a time, and may list
	// older ones. seen skips ids already had.
	Poll(ctx context.Context, source string, since time.Time, seen func(id string) bool) (Batch, error)
	// Again asks for a text a poll listed in Later; false: not yet.
	Again(ctx context.Context, id string) (In, bool, error)
	// Webhook reads and verifies a request from the provider. ErrSignature:
	// it isn't theirs.
	Webhook(r *http.Request, body []byte) (Batch, error)
	// Fetch downloads a received attachment.
	Fetch(ctx context.Context, m Media, max int64) ([]byte, string, error)
	// NeedsURL: attachments are sent by public address, not as bytes.
	NeedsURL() bool
}

// ErrSignature is a webhook that didn't come from the provider.
var ErrSignature = errors.New("bad webhook signature")

// Refused is a text the provider won't send.
type Refused struct{ Code, Why string }

// MayHaveGone is the Code of a refusal to try again: an earlier try may
// have gone out, and nobody can tell.
const MayHaveGone = "may_have_gone"

func unsureForGood() error { return &Refused{MayHaveGone, whyUnsure} }

func (e *Refused) Error() string { return e.Why }

// Unsure is a try that got no clear answer.
type Unsure struct{ Err error }

func (e *Unsure) Error() string { return "no clear answer: " + e.Err.Error() }
func (e *Unsure) Unwrap() error { return e.Err }

// APIError is an error answer that isn't about the text itself.
type APIError struct {
	Status int
	Code   string
	Msg    string
}

func (e *APIError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("the provider answered %d %s %s", e.Status, e.Code, e.Msg))
}

// Words for the common refusals, whoever says them.
const (
	whyStop       = "This number replied STOP, so the phone company blocks texts to it. They can text START to undo that."
	whyRegister   = "US phone companies refuse texts from numbers that aren't registered for texting (10DLC). Register this line with %s; the phone bridge's README explains how."
	whyBadNumber  = "That number can't get texts. It may be a landline or not in service."
	whySpam       = "The phone companies' spam filter blocked this text."
	whyTooBig     = "The picture or file is too big for a text."
	whyMoney      = "The phone company account is out of money or over its spending limit."
	whyNotAllowed = "This line isn't allowed to text that country."
	whyUnsure     = "The phone company didn't say whether this text went out, so it wasn't sent again. Ask before you send it again."
)

var defaultHTTP = &http.Client{Timeout: 30 * time.Second,
	Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
		IdleConnTimeout:     90 * time.Second,
	},
	CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 3 || r.URL.Scheme != "https" && via[0].URL.Scheme == "https" {
			return errors.New("refusing the redirect")
		}
		if r.URL.Host != via[0].URL.Host { // files are often handed to a storage host
			r.Header.Del("Authorization")
		}
		return nil
	}}

type api struct {
	base string
	http *http.Client
	auth func(*http.Request)
}

func (a *api) client() *http.Client {
	if a.http != nil {
		return a.http
	}
	return defaultHTTP
}

// call makes one request and returns the status and body. err means no
// answer; sent says whether the request may have reached the provider.
func (a *api) call(ctx context.Context, method, path, ctype string, body []byte, hdr map[string]string) (status int, b []byte, sent bool, err error) {
	u := path
	if !strings.HasPrefix(path, "http") {
		u = a.base + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, false, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	a.auth(req)
	res, err := a.client().Do(req)
	if err != nil {
		var op *net.OpError
		return 0, nil, !(errors.As(err, &op) && op.Op == "dial"), scrub(err)
	}
	defer res.Body.Close()
	b, err = io.ReadAll(io.LimitReader(res.Body, 32<<20))
	return res.StatusCode, b, true, scrub(err)
}

// scrub takes the address out of an HTTP error: it can hold phone numbers.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// get reads a JSON answer.
func (a *api) get(ctx context.Context, path string, out any) error {
	st, b, _, err := a.call(ctx, "GET", path, "", nil, nil)
	if err != nil {
		return err
	}
	if st != 200 {
		return &APIError{Status: st, Msg: http.StatusText(st)}
	}
	return json.Unmarshal(b, out)
}

func (a *api) fetch(ctx context.Context, m Media, max int64, own func(host string) bool) ([]byte, string, error) {
	u, err := url.Parse(m.URL)
	if err != nil || u.Scheme != "https" && u.Hostname() != "127.0.0.1" {
		return nil, "", errors.New("refusing an attachment that isn't https")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", m.URL, nil)
	if err != nil {
		return nil, "", err
	}
	if own(u.Hostname()) { // the key goes only to the provider itself
		a.auth(req)
	}
	res, err := a.client().Do(req)
	if err != nil {
		return nil, "", scrub(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, "", &APIError{Status: res.StatusCode, Msg: "for an attachment"}
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err == nil && int64(len(b)) > max {
		return nil, "", &Refused{Why: whyTooBig}
	}
	mime := m.Mime
	if mime == "" {
		mime, _, _ = strings.Cut(res.Header.Get("Content-Type"), ";")
	}
	return b, mime, err
}

// flex reads ids that are sometimes strings and sometimes numbers.
type flex string

func (f *flex) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*f = flex(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = flex(n.String())
	return nil
}

func unixAbs(s string, now time.Time) (time.Duration, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return now.Sub(time.Unix(n, 0)).Abs(), true
}
