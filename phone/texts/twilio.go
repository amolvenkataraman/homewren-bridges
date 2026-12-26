// SPDX-License-Identifier: AGPL-3.0-or-later

package texts

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"homewren-bridges/phone/numbers"
)

// Twilio texts through the 2010-04-01 API. Its message list, received ones
// included, is the inbox we poll.
type Twilio struct {
	a          api
	root       string // for next_page_uri
	number     string
	service    string
	authToken  string
	webhookURL string
}

// NewTwilio makes the adapter. user and password are an API key's SID and
// secret, or the account SID and auth token. authToken and webhookURL, as
// configured in Twilio's console, are for webhooks only.
func NewTwilio(root, account, user, password, authToken, webhookURL, service, number string, hc *http.Client) *Twilio {
	if root == "" {
		root = "https://api.twilio.com"
	}
	return &Twilio{root: root, number: number, service: service, authToken: authToken, webhookURL: webhookURL,
		a: api{base: root + "/2010-04-01/Accounts/" + url.PathEscape(account), http: hc, auth: func(r *http.Request) { r.SetBasicAuth(user, password) }}}
}

func (t *Twilio) Name() string   { return "Twilio" }
func (t *Twilio) NeedsURL() bool { return true }

func twilioWhy(code int, msg string) string {
	switch code {
	case 21610:
		return whyStop
	case 30034, 30035, 21717:
		return fmt.Sprintf(whyRegister, "Twilio")
	case 21211, 21614, 21612, 30003, 30005, 30006:
		return whyBadNumber
	case 30007:
		return whySpam
	case 21408:
		return whyNotAllowed
	case 21606, 21659:
		return "Twilio says this line can't send texts. Check the number's messaging settings."
	case 12300, 30019, 21617:
		return whyTooBig
	case 30002, 20005:
		return whyMoney
	}
	if msg == "" {
		msg = "no reason given"
	}
	return fmt.Sprintf("Twilio didn't send this text (%d %s).", code, strings.TrimSuffix(msg, "."))
}

type twilioMessage struct {
	SID       string `json:"sid"`
	From      string `json:"from"`
	To        string `json:"to"`
	Body      string `json:"body"`
	Status    string `json:"status"`
	Direction string `json:"direction"`
	Media     string `json:"num_media"`
	Sent      string `json:"date_sent"`
	Created   string `json:"date_created"`
	ErrorCode *int   `json:"error_code"`
	ErrorMsg  string `json:"error_message"`
}

func (m twilioMessage) at() time.Time {
	for _, s := range []string{m.Sent, m.Created} {
		if t, err := time.Parse(time.RFC1123Z, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (t *Twilio) Send(ctx context.Context, o Out) (string, error) {
	f := url.Values{"To": {o.To}, "Body": {o.Text}, "From": {o.From}}
	if t.service != "" {
		f.Set("MessagingServiceSid", t.service)
	}
	for _, x := range o.Files {
		f.Add("MediaUrl", x.URL)
	}
	if t.webhookURL != "" {
		f.Set("StatusCallback", t.webhookURL)
	}
	st, b, sent, err := t.a.call(ctx, "POST", "/Messages.json", "application/x-www-form-urlencoded", []byte(f.Encode()), nil)
	if err != nil {
		if sent {
			return "", &Unsure{err}
		}
		return "", err
	}
	if st == 201 || st == 200 {
		var m twilioMessage
		if json.Unmarshal(b, &m) != nil || m.SID == "" {
			return "", &Unsure{errors.New("an answer without an id")}
		}
		return m.SID, nil
	}
	var e struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	json.Unmarshal(b, &e)
	ae := &APIError{st, strconv.Itoa(e.Code), e.Message}
	switch {
	case st >= 500:
		return "", &Unsure{ae}
	case st == 401 || st == 403 || st == 429:
		return "", ae
	}
	return "", &Refused{strconv.Itoa(e.Code), twilioWhy(e.Code, e.Message)}
}

// list pages through messages from a day on, newest first, until f says stop.
func (t *Twilio) list(ctx context.Context, q url.Values, since time.Time, f func(twilioMessage) bool) error {
	q.Set("PageSize", "200")
	next := "/Messages.json?" + q.Encode() + "&DateSent%3E=" + since.UTC().Format("2006-01-02")
	for range 100 {
		var r struct {
			Messages []twilioMessage `json:"messages"`
			Next     string          `json:"next_page_uri"`
		}
		if err := t.a.get(ctx, next, &r); err != nil {
			return err
		}
		for _, m := range r.Messages {
			if !f(m) {
				return nil
			}
		}
		if r.Next == "" {
			return nil
		}
		next = t.root + r.Next
	}
	return nil
}

func (t *Twilio) Find(ctx context.Context, o Out) (id string, found bool, err error) {
	err = t.list(ctx, url.Values{"To": {o.To}, "From": {o.From}}, o.At.Add(-time.Hour), func(m twilioMessage) bool {
		if strings.HasPrefix(m.Direction, "outbound") && m.Body == o.Text && !o.known(m.SID) && m.Media == strconv.Itoa(len(o.Files)) && !m.at().Before(o.At.Add(-2*time.Second)) {
			id, found = m.SID, true
		}
		return !found
	})
	return id, found, err
}

func (t *Twilio) status(id, state string, code int, msg string) Status {
	s := Status{ID: id, State: Sent}
	switch state {
	case "delivered", "read":
		s.State = Delivered
	case "failed", "undelivered", "canceled":
		s.State, s.Why = Failed, twilioWhy(code, msg)
	}
	return s
}

func (t *Twilio) Check(ctx context.Context, id string) (Status, error) {
	var m twilioMessage
	if err := t.a.get(ctx, "/Messages/"+url.PathEscape(id)+".json", &m); err != nil {
		return Status{}, err
	}
	code := 0
	if m.ErrorCode != nil {
		code = *m.ErrorCode
	}
	return t.status(id, m.Status, code, m.ErrorMsg), nil
}

func (t *Twilio) Sources() []string { return []string{"messages"} }

// Again: Twilio lists a message only once it can be read.
func (t *Twilio) Again(context.Context, string) (In, bool, error) { return In{}, false, nil }

func (t *Twilio) Poll(ctx context.Context, _ string, since time.Time, seen func(string) bool) (Batch, error) {
	var b Batch
	var bad error
	err := t.list(ctx, url.Values{"To": {t.number}}, since, func(m twilioMessage) bool {
		if m.Direction != "inbound" || seen(m.SID) {
			return true
		}
		if at := m.at(); !at.IsZero() && at.Before(since) {
			return true
		}
		in := In{ID: m.SID, To: t.number, Text: m.Body, At: m.at()}
		in.From, in.Name = numbers.Sender(m.From)
		if n, _ := strconv.Atoi(m.Media); n > 0 {
			var r struct {
				List []struct {
					URI  string `json:"uri"`
					Mime string `json:"content_type"`
				} `json:"media_list"`
			}
			if err := t.a.get(ctx, "/Messages/"+url.PathEscape(m.SID)+"/Media.json", &r); err != nil {
				bad = err
				return false
			}
			for _, x := range r.List {
				in.Media = append(in.Media, Media{t.root + strings.TrimSuffix(x.URI, ".json"), x.Mime})
			}
		}
		b.In = append(b.In, in)
		return true
	})
	if err == nil {
		err = bad
	}
	return b, err
}

// signature is Twilio's: the address, then every form field sorted by name.
func (t *Twilio) signature(addr string, form url.Values) string {
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := hmac.New(sha1.New, []byte(t.authToken))
	h.Write([]byte(addr))
	for _, k := range keys {
		for _, v := range form[k] {
			h.Write([]byte(k + v))
		}
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func (t *Twilio) Webhook(r *http.Request, body []byte) (Batch, error) {
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return Batch{}, err
	}
	got := []byte(r.Header.Get("X-Twilio-Signature"))
	ok := false
	if u, err := url.Parse(t.webhookURL); err == nil && t.authToken != "" && t.webhookURL != "" {
		tries := []string{t.webhookURL}
		if u.Port() == "" { // Twilio sometimes signs with the port, sometimes without
			v := *u
			v.Host += ":443"
			tries = append(tries, v.String())
		}
		for _, a := range tries {
			ok = ok || hmac.Equal(got, []byte(t.signature(a, form)))
		}
	}
	if !ok {
		return Batch{}, ErrSignature
	}
	sid := form.Get("MessageSid")
	if st := form.Get("MessageStatus"); st != "" {
		code, _ := strconv.Atoi(form.Get("ErrorCode"))
		return Batch{Status: []Status{t.status(sid, st, code, "")}}, nil
	}
	to, _ := numbers.Parse(form.Get("To"))
	if to != t.number || sid == "" {
		return Batch{}, nil
	}
	from, name := numbers.Sender(form.Get("From"))
	in := In{ID: sid, From: from, Name: name, To: to, Text: form.Get("Body"), At: time.Now()}
	n, _ := strconv.Atoi(form.Get("NumMedia"))
	for i := range min(n, 10) {
		in.Media = append(in.Media, Media{form.Get(fmt.Sprintf("MediaUrl%d", i)), form.Get(fmt.Sprintf("MediaContentType%d", i))})
	}
	return Batch{In: []In{in}}, nil
}

func (t *Twilio) Fetch(ctx context.Context, m Media, max int64) ([]byte, string, error) {
	own, _ := url.Parse(t.root)
	return t.a.fetch(ctx, m, max, func(h string) bool { return own != nil && h == own.Hostname() })
}
