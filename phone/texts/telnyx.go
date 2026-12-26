// SPDX-License-Identifier: AGPL-3.0-or-later

package texts

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"homewren-bridges/phone/numbers"
)

// Telnyx texts through api.telnyx.com/v2.
//
// Telnyx documents only webhooks for received texts and has no inbox to
// list. Two of its own logs serve instead, both asked from here, and a
// text found in either is delivered once:
//   - the messaging detail records, which list every message, and
//     GET /messages/{id}, which returns a received one with its text and
//     attachments for ten days;
//   - webhook_deliveries, which keeps the full payload of webhooks it
//     tried to deliver, whether or not anything answered.
//
// That a record's uuid is the message's id, and that messaging webhooks
// appear in webhook_deliveries, is read from the docs, not tried.
type Telnyx struct {
	a      api
	number string
	key    ed25519.PublicKey
	now    func() time.Time
}

// NewTelnyx makes the adapter. publicKey (webhooks only) is the account's,
// base64, from the portal.
func NewTelnyx(base, apiKey, publicKey, number string, hc *http.Client) (*Telnyx, error) {
	if base == "" {
		base = "https://api.telnyx.com/v2"
	}
	t := &Telnyx{number: number, now: time.Now, a: api{base: base, http: hc, auth: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+apiKey) }}}
	if publicKey != "" {
		k, err := base64.StdEncoding.DecodeString(publicKey)
		if err != nil || len(k) != ed25519.PublicKeySize {
			return nil, errors.New("telnyx: the public key is 32 bytes in base64")
		}
		t.key = k
	}
	return t, nil
}

func (t *Telnyx) Name() string   { return "Telnyx" }
func (t *Telnyx) NeedsURL() bool { return true }

type telnyxErrors struct {
	Errors []struct {
		Code   flex   `json:"code"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
	} `json:"errors"`
}

func (e telnyxErrors) code() string {
	if len(e.Errors) == 0 {
		return ""
	}
	return string(e.Errors[0].Code)
}

func telnyxWhy(code, detail string) string {
	switch code {
	case "40300":
		return whyStop
	case "40010":
		return fmt.Sprintf(whyRegister, "Telnyx")
	case "40001", "40012", "40310":
		return whyBadNumber
	case "40002", "40003", "40015", "40017", "40322":
		return whySpam
	case "40309":
		return whyNotAllowed
	case "40317":
		return whyTooBig
	case "40302":
		return "This text is too long to send: more than 10 parts. Send it in pieces."
	case "40333", "20100", "20012":
		return whyMoney
	case "40150", "40329":
		return "Telnyx refuses texts from this toll-free number until it is verified. Do that in the Telnyx portal."
	case "40305":
		return "Telnyx says this number isn't on a messaging profile. Check the number's messaging settings."
	}
	if detail == "" {
		detail = "no reason given"
	}
	return "Telnyx didn't send this text (" + strings.TrimSpace(code+" "+strings.TrimSuffix(detail, ".")) + ")."
}

func (t *Telnyx) Send(ctx context.Context, o Out) (string, error) {
	m := map[string]any{"from": o.From, "to": o.To, "text": o.Text}
	var urls []string
	for _, f := range o.Files {
		urls = append(urls, f.URL)
	}
	if urls != nil {
		m["media_urls"], m["type"] = urls, "MMS"
	}
	b, _ := json.Marshal(m)
	st, res, sent, err := t.a.call(ctx, "POST", "/messages", "application/json", b, map[string]string{"Idempotency-Key": o.Key})
	if err != nil {
		if sent {
			return "", &Unsure{err}
		}
		return "", err
	}
	if st >= 200 && st < 300 {
		var r struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(res, &r) != nil || r.Data.ID == "" {
			return "", &Unsure{errors.New("an answer without an id")}
		}
		return r.Data.ID, nil
	}
	var e telnyxErrors
	json.Unmarshal(res, &e)
	detail := ""
	if len(e.Errors) > 0 {
		detail = e.Errors[0].Detail
	}
	switch {
	case st == 409 || st >= 500: // still working on the same key, or it broke
		return "", &Unsure{&APIError{st, e.code(), detail}}
	case e.code() == "40333" || e.code() == "20100" || e.code() == "20012":
		// It says 429 like a passing "too many requests", but it lasts until
		// somebody pays or midnight: the person should know now.
	case st == 401 || st == 403 && e.code() == "" || st == 429 || e.code() == "40318":
		return "", &APIError{st, e.code(), detail}
	}
	if o.Again && st == 422 { // the key was taken by the first try: that one may well have gone out
		if id := t.sentBefore(ctx, o); id != "" {
			return id, nil
		}
		return "", unsureForGood()
	}
	return "", &Refused{e.code(), telnyxWhy(e.code(), detail)}
}

// Find has little to look up: the idempotency key makes sending again
// return the first try's message instead of a second text, for 24 hours.
func (t *Telnyx) Find(ctx context.Context, o Out) (string, bool, error) {
	if t.now().Sub(o.At) > 23*time.Hour {
		if id := t.sentBefore(ctx, o); id != "" {
			return id, true, nil
		}
		return "", false, unsureForGood()
	}
	return "", false, nil
}

// sentBefore looks through the message records for an earlier try of o: of
// the messages that say the same, the one nearest to the first try, and none
// from after the last one. The same words sent again later are another text.
func (t *Telnyx) sentBefore(ctx context.Context, o Out) (id string) {
	const slack = 2 * time.Minute // until it is listed, and between the clocks
	last := o.Last
	if last.Before(o.At) {
		last = o.At
	}
	far := func(at time.Time) time.Duration {
		if at.IsZero() {
			return 1 << 62 // better than nothing
		}
		return at.Sub(o.At).Abs()
	}
	var best time.Duration
	t.records(ctx, o.At.Add(-time.Minute), func(d telnyxRecord) error {
		if n, err := numbers.ParseSender(d.To); d.Direction != "outbound" || err != nil || n != o.To {
			return nil
		}
		if d.At.After(last.Add(slack)) || id != "" && far(d.At) >= best || o.known(d.UUID) {
			return nil
		}
		var m struct {
			Data telnyxMessage `json:"data"`
		}
		if t.a.get(ctx, "/messages/"+url.PathEscape(d.UUID), &m) == nil && m.Data.Text == o.Text && len(m.Data.Media) == len(o.Files) {
			id, best = d.UUID, far(d.At)
		}
		return nil
	})
	return id
}

type telnyxPhone struct {
	Number string `json:"phone_number"`
	Status string `json:"status"`
}

func (p *telnyxPhone) UnmarshalJSON(b []byte) error { // an object, or a bare number in group messages
	if json.Unmarshal(b, &p.Number) == nil {
		return nil
	}
	type plain telnyxPhone
	return json.Unmarshal(b, (*plain)(p))
}

type telnyxMessage struct {
	ID        string        `json:"id"`
	Direction string        `json:"direction"`
	From      telnyxPhone   `json:"from"`
	To        []telnyxPhone `json:"to"`
	CC        []telnyxPhone `json:"cc"`
	Text      string        `json:"text"`
	Media     []struct {
		URL  string `json:"url"`
		Mime string `json:"content_type"`
	} `json:"media"`
	ReceivedAt time.Time `json:"received_at"`
	Errors     []struct {
		Code   flex   `json:"code"`
		Detail string `json:"detail"`
	} `json:"errors"`
}

// in reads a received message; false when it is another line's.
func (t *Telnyx) in(m telnyxMessage) (In, bool) {
	if m.ID == "" {
		return In{}, false
	}
	in := In{ID: m.ID, Text: m.Text, At: m.ReceivedAt}
	in.From, in.Name = numbers.Sender(m.From.Number)
	for _, p := range append(m.To, m.CC...) {
		n, _ := numbers.Sender(p.Number)
		if n == t.number {
			in.To = n
		} else if p.Number != "" {
			in.Group = append(in.Group, n)
		}
	}
	for _, x := range m.Media {
		in.Media = append(in.Media, Media{x.URL, x.Mime})
	}
	return in, in.To != ""
}

func (t *Telnyx) status(m telnyxMessage) (Status, bool) {
	s := Status{ID: m.ID, State: Sent}
	if len(m.To) == 0 || m.ID == "" {
		return s, false
	}
	switch m.To[0].Status {
	case "delivered", "read":
		s.State = Delivered
	case "sending_failed", "delivery_failed", "expired":
		s.State, s.Why = Failed, telnyxWhy("", "the phone company couldn't deliver it")
		if len(m.Errors) > 0 {
			s.Why = telnyxWhy(string(m.Errors[0].Code), m.Errors[0].Detail)
		}
	}
	return s, true
}

type telnyxEvent struct {
	Type    string        `json:"event_type"`
	Payload telnyxMessage `json:"payload"`
}

func (t *Telnyx) event(e telnyxEvent, b *Batch) {
	switch e.Type {
	case "message.received":
		if in, ok := t.in(e.Payload); ok {
			b.In = append(b.In, in)
		}
	case "message.sent", "message.finalized":
		if s, ok := t.status(e.Payload); ok {
			b.Status = append(b.Status, s)
		}
	}
}

func (t *Telnyx) Check(ctx context.Context, id string) (Status, error) {
	var r struct {
		Data telnyxMessage `json:"data"`
	}
	if err := t.a.get(ctx, "/messages/"+url.PathEscape(id), &r); err != nil {
		return Status{}, err
	}
	s, _ := t.status(r.Data)
	s.ID = id
	return s, nil
}

// The two logs, each with its own cursor.
const (
	telnyxRecords    = "records"
	telnyxDeliveries = "deliveries"
)

func (t *Telnyx) Sources() []string { return []string{telnyxRecords, telnyxDeliveries} }

func (t *Telnyx) Poll(ctx context.Context, source string, since time.Time, seen func(string) bool) (Batch, error) {
	if source == telnyxDeliveries {
		return t.pollDeliveries(ctx, since, seen)
	}
	return t.pollRecords(ctx, since, seen)
}

type telnyxRecord struct {
	UUID      string    `json:"uuid"`
	Direction string    `json:"direction"`
	From      string    `json:"cli"`
	To        string    `json:"cld"`
	At        time.Time `json:"created_at"`
}

// records reads the messaging detail records since a time.
func (t *Telnyx) records(ctx context.Context, since time.Time, f func(telnyxRecord) error) error {
	// Whose midnight "today" goes by isn't documented: ask for yesterday too.
	ranges := []string{"today", "yesterday"}
	if d := t.now().Sub(since); d > 6*24*time.Hour {
		ranges = []string{"last_30_days", "today"}
	} else if d > 23*time.Hour {
		ranges = []string{"last_7_days", "today"}
	}
	for _, rg := range ranges {
		for page := 1; ; page++ {
			if page > 200 {
				return errors.New("Telnyx lists more message records than can be read")
			}
			var r struct {
				Data []telnyxRecord `json:"data"`
				Meta struct {
					Pages int `json:"total_pages"`
				} `json:"meta"`
			}
			q := url.Values{"filter[record_type]": {"messaging"}, "filter[date_range]": {rg}, "page[size]": {"50"}, "page[number]": {fmt.Sprint(page)}}
			if err := t.a.get(ctx, "/detail_records?"+q.Encode(), &r); err != nil {
				return err
			}
			for _, d := range r.Data {
				if d.UUID == "" || !d.At.IsZero() && d.At.Before(since) {
					continue
				}
				if err := f(d); err != nil {
					return err
				}
			}
			if page >= r.Meta.Pages || len(r.Data) == 0 {
				break
			}
		}
	}
	return nil
}

func (t *Telnyx) pollRecords(ctx context.Context, since time.Time, seen func(string) bool) (Batch, error) {
	var b Batch
	got := map[string]bool{}
	err := t.records(ctx, since, func(d telnyxRecord) error {
		if d.Direction != "inbound" || got[d.UUID] || seen(d.UUID) {
			return nil
		}
		if n, err := numbers.Parse(d.To); err == nil && n != t.number {
			return nil // another line's
		}
		got[d.UUID] = true
		in, ready, err := t.Again(ctx, d.UUID)
		var ae *APIError
		switch {
		case err == nil && ready:
			if in.ID != "" {
				b.In = append(b.In, in)
			}
		case err == nil, errors.As(err, &ae) && ae.Status < 500 && ae.Status != 401 && ae.Status != 429:
			b.Later = append(b.Later, Later{d.UUID, d.From, d.At}) // this one, not Telnyx: the rest goes on
		default:
			return err
		}
		return nil
	})
	if err != nil {
		return b, fmt.Errorf("reading Telnyx's message records: %w", err)
	}
	return b, nil
}

// Again fetches one received message. Its record can be there before it.
func (t *Telnyx) Again(ctx context.Context, id string) (In, bool, error) {
	var m struct {
		Data telnyxMessage `json:"data"`
	}
	err := t.a.get(ctx, "/messages/"+url.PathEscape(id), &m)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == 404 {
		return In{}, false, nil
	}
	if err != nil {
		return In{}, false, err
	}
	in, ok := t.in(m.Data)
	if !ok {
		return In{}, true, nil // another line's after all
	}
	in.ID = id
	return in, true, nil
}

func (t *Telnyx) pollDeliveries(ctx context.Context, since time.Time, seen func(string) bool) (Batch, error) {
	var b Batch
	got := map[string]bool{}
	for page := 1; ; page++ {
		if page > 100 {
			return b, errors.New("Telnyx's webhook log is longer than can be read")
		}
		var r struct {
			Data []struct {
				Webhook telnyxEvent `json:"webhook"`
			} `json:"data"`
			Meta struct {
				Pages int `json:"total_pages"`
			} `json:"meta"`
		}
		q := url.Values{"filter[event_type]": {"message.received"}, "filter[started_at][gte]": {since.UTC().Format(time.RFC3339)}, "page[size]": {"250"}, "page[number]": {fmt.Sprint(page)}}
		if err := t.a.get(ctx, "/webhook_deliveries?"+q.Encode(), &r); err != nil {
			return b, fmt.Errorf("reading Telnyx's webhook log: %w", err)
		}
		for _, d := range r.Data {
			id := d.Webhook.Payload.ID
			if got[id] || seen(id) {
				continue
			}
			got[id] = true
			t.event(d.Webhook, &b)
		}
		if page >= r.Meta.Pages || len(r.Data) == 0 {
			break
		}
	}
	return b, nil
}

func (t *Telnyx) Webhook(r *http.Request, body []byte) (Batch, error) {
	ts := r.Header.Get("telnyx-timestamp")
	sig, err := base64.StdEncoding.DecodeString(r.Header.Get("telnyx-signature-ed25519"))
	age, ok := unixAbs(ts, t.now())
	if t.key == nil || err != nil || !ok || age > 5*time.Minute || !ed25519.Verify(t.key, append([]byte(ts+"|"), body...), sig) {
		return Batch{}, ErrSignature
	}
	var e struct {
		Data telnyxEvent `json:"data"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		return Batch{}, err
	}
	var b Batch
	t.event(e.Data, &b)
	return b, nil
}

func (t *Telnyx) Fetch(ctx context.Context, m Media, max int64) ([]byte, string, error) {
	return t.a.fetch(ctx, m, max, func(h string) bool { return h == "telnyx.com" || strings.HasSuffix(h, ".telnyx.com") })
}
