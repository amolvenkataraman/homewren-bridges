// SPDX-License-Identifier: AGPL-3.0-or-later

// Package faketext pretends to be the web APIs of Telnyx, Twilio and
// VoIP.ms for tests: sending, listing, attachments and webhooks signed as
// each of them signs, with their error codes, repeats and outages.
package faketext

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Accounts and keys every fake takes.
const (
	Key     = "fake-key"
	Account = "AC00000000000000000000000000000000"
	Token   = "fake-auth-token"
	VMSUser = "alice@example.com"
)

// Message is a text at the provider.
type Message struct {
	ID       string
	In       bool
	From, To string
	Group    []string
	Text     string
	Media    []Media
	At       time.Time
	Status   string
	Code     int
	Key      string
	Ready    time.Time // Telnyx: before this, asking for the message is a 404
}

// Media is an attachment.
type Media struct {
	Mime string
	Data []byte
	URL  string // as the sender gave it
}

// Server is one pretend provider.
type Server struct {
	*httptest.Server
	Kind string // telnyx, twilio or voipms
	Pub  string // Telnyx's webhook key
	priv ed25519.PrivateKey

	mu       sync.Mutex
	Messages []*Message
	serial   int
	Down     bool           // no answers but 503
	Drop     int            // take this many sends, then hang up without an answer
	Refuse   map[string]int // error code by recipient
	NoList   bool           // Telnyx: detail records are missing
	NoLog    bool           // Telnyx: the webhook log stays empty
}

// New starts a fake.
func New(kind string) *Server {
	s := &Server{Kind: kind, Refuse: map[string]int{}}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	s.Pub, s.priv = base64.StdEncoding.EncodeToString(pub), priv
	h := map[string]http.HandlerFunc{"telnyx": s.telnyx, "twilio": s.twilio, "voipms": s.voipms}[kind]
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.Down {
			http.Error(w, "down", 503)
			return
		}
		if id, ok := strings.CutPrefix(r.URL.Path, "/media/"); ok {
			s.media(w, r, id)
			return
		}
		h(w, r)
	}))
	return s
}

func (s *Server) media(w http.ResponseWriter, r *http.Request, id string) {
	mid, n, _ := strings.Cut(id, "/")
	i, _ := strconv.Atoi(n)
	if m := s.find(mid); m != nil && i < len(m.Media) {
		w.Header().Set("Content-Type", m.Media[i].Mime)
		w.Write(m.Media[i].Data)
		return
	}
	http.NotFound(w, r)
}

func (s *Server) mediaURL(m *Message, i int) string {
	return fmt.Sprintf("%s/media/%s/%d", s.URL, m.ID, i)
}

// Set changes the fake's behaviour.
func (s *Server) Set(f func(*Server)) { s.mu.Lock(); defer s.mu.Unlock(); f(s) }

func (s *Server) id() string {
	s.serial++
	if s.Kind == "voipms" {
		return strconv.Itoa(1000 + s.serial)
	}
	return fmt.Sprintf("SM%030d", s.serial)
}

// Receive makes a text arrive at the provider from outside.
func (s *Server) Receive(m Message) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	m.In, m.ID, m.Status = true, s.id(), "received"
	if m.At.IsZero() {
		m.At = time.Now()
	}
	s.Messages = append(s.Messages, &m)
	return &m
}

// Sent lists the texts sent through the provider.
func (s *Server) Sent() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Message
	for _, m := range s.Messages {
		if !m.In {
			out = append(out, *m)
		}
	}
	return out
}

func (s *Server) find(id string) *Message {
	for _, m := range s.Messages {
		if m.ID == id {
			return m
		}
	}
	return nil
}

func (s *Server) newest() []*Message {
	out := make([]*Message, 0, len(s.Messages))
	for i := len(s.Messages) - 1; i >= 0; i-- {
		out = append(out, s.Messages[i])
	}
	return out
}

func write(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// take records a sent text; false when the answer is to be lost.
func (s *Server) take(w http.ResponseWriter, m *Message) bool {
	m.ID, m.At, m.Status = s.id(), time.Now(), "queued"
	s.Messages = append(s.Messages, m)
	if s.Drop > 0 {
		s.Drop--
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			c.Close()
		}
		return false
	}
	return true
}

type obj = map[string]any

func phone(n string) obj { return obj{"phone_number": n} }

// --- Telnyx ---

func (s *Server) telnyxMessage(m *Message) obj {
	dir, to := "outbound", []obj{{"phone_number": m.To, "status": m.Status}}
	if m.In {
		dir = "inbound"
	}
	media := []obj{}
	for i, x := range m.Media {
		media = append(media, obj{"url": s.mediaURL(m, i), "content_type": x.Mime, "size": len(x.Data)})
	}
	cc := []obj{}
	for _, g := range m.Group {
		cc = append(cc, phone(g))
	}
	o := obj{"record_type": "message", "direction": dir, "id": m.ID, "from": phone(m.From), "to": to, "cc": cc, "text": m.Text, "media": media,
		"received_at": m.At.UTC().Format(time.RFC3339Nano), "errors": []obj{}}
	if m.Text == "" {
		o["text"] = nil
	}
	if m.Code != 0 {
		o["errors"] = []obj{{"code": strconv.Itoa(m.Code), "detail": "refused"}}
	}
	return o
}

func (s *Server) telnyxEvent(m *Message) obj {
	typ := "message.received"
	if !m.In {
		typ = "message.finalized"
	}
	return obj{"record_type": "event", "event_type": typ, "id": "ev-" + m.ID, "occurred_at": m.At, "payload": s.telnyxMessage(m)}
}

func (s *Server) telnyx(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, c, d string) {
		write(w, code, obj{"errors": []obj{{"code": c, "title": d, "detail": d}}})
	}
	if r.Header.Get("Authorization") != "Bearer "+Key {
		fail(401, "10009", "Authentication failed")
		return
	}
	q := r.URL.Query()
	page := func(all []obj) {
		size, _ := strconv.Atoi(q.Get("page[size]"))
		n, _ := strconv.Atoi(q.Get("page[number]"))
		lo, hi := min(len(all), (n-1)*size), min(len(all), n*size)
		write(w, 200, obj{"data": all[lo:hi], "meta": obj{"total_pages": (len(all) + size - 1) / size, "page_number": n}})
	}
	switch {
	case r.Method == "POST" && r.URL.Path == "/messages":
		var in struct {
			From, To, Text string
			MediaURLs      []string `json:"media_urls"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		key := r.Header.Get("Idempotency-Key")
		for _, m := range s.Messages {
			if key != "" && m.Key == key {
				if s.Drop > 0 { // Go's HTTP client tries once more by itself
					s.Drop--
					panic(http.ErrAbortHandler)
				}
				same := m.Text == in.Text && len(m.Media) == len(in.MediaURLs)
				for i := range m.Media {
					same = same && m.Media[i].URL == in.MediaURLs[i]
				}
				if !same { // the key belongs to another request
					fail(422, "10027", "Idempotency key reused with different parameters")
					return
				}
				write(w, 200, obj{"data": s.telnyxMessage(m)})
				return
			}
		}
		if c := s.Refuse[in.To]; c != 0 {
			fail(400, strconv.Itoa(c), "refused")
			return
		}
		m := &Message{From: in.From, To: in.To, Text: in.Text, Key: key}
		for _, u := range in.MediaURLs {
			m.Media = append(m.Media, Media{URL: u})
		}
		if s.take(w, m) {
			write(w, 200, obj{"data": s.telnyxMessage(m)})
		}
	case strings.HasPrefix(r.URL.Path, "/messages/"):
		if m := s.find(strings.TrimPrefix(r.URL.Path, "/messages/")); m != nil && time.Now().After(m.Ready) {
			write(w, 200, obj{"data": s.telnyxMessage(m)})
			return
		}
		fail(404, "10005", "not found")
	case r.URL.Path == "/detail_records":
		if s.NoList {
			fail(500, "10007", "unavailable")
			return
		}
		out := []obj{}
		for _, m := range s.newest() {
			dir := map[bool]string{true: "inbound", false: "outbound"}[m.In]
			day := q.Get("filter[date_range]")
			today := m.At.UTC().Format("2006-01-02") == time.Now().UTC().Format("2006-01-02")
			if day == "today" && !today || day == "yesterday" && today {
				continue
			}
			out = append(out, obj{"uuid": m.ID, "direction": dir, "cli": m.From, "cld": m.To, "created_at": m.At.UTC().Format(time.RFC3339)})
		}
		page(out)
	case r.URL.Path == "/webhook_deliveries":
		since, _ := time.Parse(time.RFC3339, q.Get("filter[started_at][gte]"))
		out := []obj{}
		for _, m := range s.newest() {
			if m.In && !s.NoLog && !m.At.Before(since) {
				out = append(out, obj{"id": "d-" + m.ID, "status": "failed", "webhook": s.telnyxEvent(m)})
			}
		}
		page(out)
	default:
		fail(404, "10005", "not found")
	}
}

// --- Twilio ---

func (s *Server) twilioMessage(m *Message) obj {
	dir := "outbound-api"
	if m.In {
		dir = "inbound"
	}
	o := obj{"sid": m.ID, "from": m.From, "to": m.To, "body": m.Text, "status": m.Status, "direction": dir, "num_media": strconv.Itoa(len(m.Media)),
		"date_sent": m.At.UTC().Format(time.RFC1123Z), "date_created": m.At.UTC().Format(time.RFC1123Z), "error_code": nil, "error_message": nil}
	if m.Code != 0 {
		o["error_code"] = m.Code
	}
	return o
}

func (s *Server) twilio(w http.ResponseWriter, r *http.Request) {
	fail := func(code, c int) { write(w, code, obj{"code": c, "message": "refused", "status": code}) }
	if u, p, _ := r.BasicAuth(); u != Account || p != Key {
		fail(401, 20003)
		return
	}
	root := "/2010-04-01/Accounts/" + Account + "/Messages"
	p, ok := strings.CutPrefix(r.URL.Path, root)
	switch {
	case !ok:
		fail(404, 20404)
	case r.Method == "POST" && p == ".json":
		r.ParseForm()
		to := r.Form.Get("To")
		if c := s.Refuse[to]; c != 0 {
			fail(400, c)
			return
		}
		m := &Message{From: r.Form.Get("From"), To: to, Text: r.Form.Get("Body")}
		for _, u := range r.Form["MediaUrl"] {
			m.Media = append(m.Media, Media{URL: u})
		}
		if s.take(w, m) {
			write(w, 201, s.twilioMessage(m))
		}
	case p == ".json":
		q := r.URL.Query()
		all := []obj{}
		for _, m := range s.newest() {
			if (q.Get("To") == "" || q.Get("To") == m.To) && (q.Get("From") == "" || q.Get("From") == m.From) && m.At.UTC().Format("2006-01-02") >= q.Get("DateSent>") {
				all = append(all, s.twilioMessage(m))
			}
		}
		const size = 3 // small pages, so paging gets used
		at, _ := strconv.Atoi(q.Get("Page"))
		lo, hi := min(len(all), at*size), min(len(all), (at+1)*size)
		var next any
		if hi < len(all) {
			q.Set("Page", strconv.Itoa(at+1))
			next = r.URL.Path + "?" + q.Encode()
		}
		write(w, 200, obj{"messages": all[lo:hi], "next_page_uri": next})
	default:
		sid, rest, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
		m := s.find(strings.TrimSuffix(sid, ".json"))
		switch {
		case m == nil:
			fail(404, 20404)
		case rest == "":
			write(w, 200, s.twilioMessage(m))
		case rest == "Media.json":
			l := []obj{}
			for i, x := range m.Media {
				l = append(l, obj{"sid": fmt.Sprintf("ME%d", i), "content_type": x.Mime, "uri": fmt.Sprintf("%s/%s/Media/%d.json", root, m.ID, i)})
			}
			write(w, 200, obj{"media_list": l})
		default:
			s.media(w, r, m.ID+"/"+strings.TrimPrefix(rest, "Media/"))
		}
	}
}

// --- VoIP.ms ---

func (s *Server) voipms(w http.ResponseWriter, r *http.Request) {
	if r.ParseMultipartForm(20<<20) != nil {
		write(w, 200, obj{"status": "missing_credentials"})
		return
	}
	f := r.PostFormValue
	if f("api_username") != VMSUser || f("api_password") != Key {
		write(w, 200, obj{"status": "invalid_credentials"})
		return
	}
	method, kind := f("method"), "sms"
	if strings.HasSuffix(method, "MMS") {
		kind = "mms"
	}
	mms := func(m *Message) bool { return len(m.Media) > 0 || len(m.Text) > 160 }
	switch method {
	case "sendSMS", "sendMMS":
		if s.Refuse["+1"+f("dst")] != 0 {
			write(w, 200, obj{"status": "sms_apply_regulations"})
			return
		}
		if kind == "sms" && len(f("message")) > 160 {
			write(w, 200, obj{"status": "sms_toolong"})
			return
		}
		m := &Message{From: "+1" + f("did"), To: "+1" + f("dst"), Text: f("message")}
		for i := 1; i <= 3; i++ {
			if u := f("media" + strconv.Itoa(i)); u != "" {
				h, b, _ := strings.Cut(strings.TrimPrefix(u, "data:"), ";base64,")
				d, _ := base64.StdEncoding.DecodeString(b)
				m.Media = append(m.Media, Media{Mime: h, Data: d})
			}
		}
		if s.take(w, m) {
			id, _ := strconv.Atoi(m.ID)
			write(w, 200, obj{"status": "success", kind: id})
		}
	case "getSMS", "getMMS":
		ny, _ := time.LoadLocation("America/New_York")
		out := []obj{}
		for _, m := range s.newest() {
			typ, contact, did := "1", m.From, m.To
			if !m.In {
				typ, contact, did = "0", m.To, m.From
			}
			d := m.At.In(ny).Format("2006-01-02")
			if mms(m) != (kind == "mms") || f("type") != typ || "+1"+f("did") != did || f("contact") != "" && "+1"+f("contact") != contact || d < f("from") || d > f("to") {
				continue
			}
			o := obj{"id": m.ID, "date": m.At.In(ny).Format("2006-01-02 15:04:05"), "type": typ, "did": f("did"), "contact": strings.TrimPrefix(contact, "+1"), "message": m.Text}
			for i := range m.Media {
				o["col_media"+strconv.Itoa(i+1)] = s.mediaURL(m, i)
			}
			out = append(out, o)
		}
		if len(out) == 0 {
			write(w, 200, obj{"status": "no_sms"})
			return
		}
		write(w, 200, obj{"status": "success", "sms": out})
	default:
		write(w, 200, obj{"status": "invalid_method"})
	}
}

// --- webhooks ---

// Hook delivers a message's webhook to addr, signed as the provider does.
// forged signs it with another key.
func (s *Server) Hook(addr string, m *Message, forged bool) (int, string) {
	req := s.hook(addr, m, forged)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (s *Server) hook(addr string, m *Message, forged bool) *http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.Kind {
	case "telnyx":
		b, _ := json.Marshal(obj{"data": s.telnyxEvent(m), "meta": obj{"attempt": 1}})
		ts, key := strconv.FormatInt(time.Now().Unix(), 10), s.priv
		if forged {
			_, key, _ = ed25519.GenerateKey(rand.Reader)
		}
		req, _ := http.NewRequest("POST", addr, bytes.NewReader(b))
		req.Header.Set("telnyx-timestamp", ts)
		req.Header.Set("telnyx-signature-ed25519", base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(ts+"|"), b...))))
		return req
	case "twilio":
		v := url.Values{"MessageSid": {m.ID}, "AccountSid": {Account}, "From": {m.From}, "To": {m.To}}
		if m.In {
			v.Set("Body", m.Text)
			v.Set("NumMedia", strconv.Itoa(len(m.Media)))
			for i, x := range m.Media {
				v.Set(fmt.Sprintf("MediaUrl%d", i), s.mediaURL(m, i))
				v.Set(fmt.Sprintf("MediaContentType%d", i), x.Mime)
			}
		} else {
			v.Set("MessageStatus", m.Status)
			v.Set("ErrorCode", strconv.Itoa(m.Code))
		}
		key := Token
		if forged {
			key = "another"
		}
		req, _ := http.NewRequest("POST", addr, strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Twilio-Signature", sign(key, addr, v))
		return req
	}
	req, _ := http.NewRequest("GET", addr+"?id="+m.ID, nil)
	return req
}

func sign(key, addr string, v url.Values) string {
	var ks []string
	for k := range v {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		addr += k + v.Get(k)
	}
	h := hmac.New(sha1.New, []byte(key))
	h.Write([]byte(addr))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}
