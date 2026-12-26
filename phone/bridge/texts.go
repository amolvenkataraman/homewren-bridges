// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"homewren-bridges/phone/hfcp"
	"homewren-bridges/phone/texts"
)

const maxFile = 5 << 20 // what a text can carry; providers take less

// --- sending ---

// outText is a text on its way out. It is written down before the HFCP
// cursor moves on, and again before each step, so a crash or an outage
// neither loses it nor sends it twice.
type outText struct {
	Msg     string    `json:"msg"`
	Conv    string    `json:"conv"`
	To      string    `json:"to"`
	Line    string    `json:"line"`
	Text    string    `json:"text"`
	Seq     int64     `json:"seq"`
	At      time.Time `json:"at"`
	Tried   time.Time `json:"tried,omitzero"`  // handed to the provider then, outcome unknown
	First   time.Time `json:"first,omitzero"`  // the first such try: a provider remembers our key only for so long
	Looks   int       `json:"looks,omitempty"` // how often we looked for it there
	ID      string    `json:"id,omitempty"`    // the provider's, once accepted
	Checked int       `json:"checked,omitempty"`
	Offers  []string  `json:"offers,omitempty"` // where its files are published: the same for every try
}

func (b *Bridge) queueText(number string, m *hfcp.Message) error {
	key := "out/" + m.ID
	if b.st.Get(key, new(outText)) || b.st.Get("sent/"+m.ID, new(outText)) {
		return nil
	}
	l := b.lineFor(number)
	if l == nil {
		b.report(func(ctx context.Context) { b.msgStatus(ctx, m.ID, "failed", "None of your lines sends texts.", "") })
		return nil
	}
	o := outText{Msg: m.ID, Conv: m.Conv, To: number, Line: l.ID, Text: m.Text(), Seq: m.N, At: time.Now().UTC()}
	if err := b.st.Put(key, o); err != nil {
		return err
	}
	poke(l.out)
	return nil
}

// lineFor is the line a contact last used, or was told to; else the first.
func (b *Bridge) lineFor(number string) *line {
	var id string
	b.st.Get("contact/"+number, &id)
	if l := b.line(id); l != nil && l.texts != nil {
		return l
	}
	for _, l := range b.lines {
		if l.texts != nil {
			return l
		}
	}
	return nil
}

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (b *Bridge) msgStatus(ctx context.Context, msg, status, reason, remote string) error {
	in := map[string]string{"status": status}
	if reason != "" {
		in["reason"] = reason
	}
	if remote != "" {
		in["remote_id"] = remote
	}
	err := b.hfcp.Do(ctx, "POST", "/bridge/messages/"+url.PathEscape(msg)+"/status", "", in, nil)
	if hfcp.IsCode(err, "not_found") { // deleted meanwhile
		return nil
	}
	return err
}

// sendLoop sends the line's texts, one after another in order. A text the
// provider can't take now holds up the rest, as a phone out of range would.
func (l *line) sendLoop(ctx context.Context) error {
	b := l.b
	wait := b.short(5 * time.Second)
	check := time.NewTicker(b.short(10 * time.Second))
	defer check.Stop()
	for {
		again := false
		for _, o := range l.queue("out/") {
			err := l.sendOne(ctx, &o)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				b.log.Printf("line %s: sending a text (tried again): %v", l.ID, err)
				l.setBad(err)
				again = true
				break
			}
		}
		var t <-chan time.Time
		if again {
			t = time.After(wait)
			wait = min(2*wait, b.short(5*time.Minute))
		} else {
			wait = b.short(5 * time.Second)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.out:
		case <-t:
		case <-check.C:
			l.checkSent(ctx)
		}
	}
}

func (l *line) queue(prefix string) []outText {
	var out []outText
	for _, k := range l.b.st.Keys(prefix) {
		var o outText
		if l.b.st.Get(k, &o) && o.Line == l.ID {
			out = append(out, o) // message ids sort by time
		}
	}
	return out
}

func (l *line) finishOut(ctx context.Context, o *outText, status, why string) error {
	if err := l.b.msgStatus(ctx, o.Msg, status, why, o.ID); err != nil && hfcp.Transient(err) {
		return err
	}
	if o.ID != "" && status == "sent" {
		if err := l.b.st.Put("sent/"+o.Msg, o); err != nil {
			return err
		}
	}
	return l.b.st.Delete("out/" + o.Msg)
}

// lookAfter is how long after an unclear answer to look whether the text
// went out after all: providers take a moment to list it.
var lookAfter = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second}

func tooLong(o *outText) string {
	if !o.Tried.IsZero() {
		return "The phone company couldn't be reached for too long, and didn't say whether this text went out. Ask before you send it again."
	}
	return "The phone company couldn't be reached for too long. Send it again if it still matters."
}

func (l *line) sendOne(ctx context.Context, o *outText) error {
	b, key := l.b, "out/"+o.Msg
	if o.ID != "" { // accepted; only the server doesn't know yet
		return l.finishOut(ctx, o, "sent", "")
	}
	if time.Since(o.At) > time.Duration(b.cfg.CatchUpMaxAge) {
		return l.finishOut(ctx, o, "failed", tooLong(o))
	}
	if err := l.allowed(o.To, true); err != nil {
		return l.finishOut(ctx, o, "failed", err.Error())
	}
	out := texts.Out{Key: o.Msg, From: l.Number, To: o.To, Text: o.Text, At: o.At}
	if err := l.attach(ctx, o, &out); err != nil {
		var r *texts.Refused
		if errors.As(err, &r) {
			return l.finishOut(ctx, o, "failed", r.Why)
		}
		return err
	}
	if out.Text == "" && len(out.Files) == 0 {
		return l.finishOut(ctx, o, "failed", "There is nothing in it a text can carry.")
	}
	if !o.Tried.IsZero() { // it may have gone out before
		out.At, out.Last, out.Again = o.First, o.Tried, true
		out.Known = func(id string) bool { return b.st.Get("id/"+l.ID+"/"+id, new(string)) }
		for ; o.Looks < len(lookAfter); o.Looks++ {
			if err := sleepCtx(ctx, time.Until(o.Tried.Add(b.short(lookAfter[o.Looks])))); err != nil {
				return err
			}
			id, found, err := l.texts.Find(ctx, out)
			var r *texts.Refused
			if errors.As(err, &r) {
				return l.finishOut(ctx, o, "failed", r.Why)
			}
			if err != nil {
				return err
			}
			if found {
				return l.accepted(ctx, o, id)
			}
		}
	} else {
		if l.used().Texts >= l.MaxTextsPerDay {
			return l.finishOut(ctx, o, "failed", "This line has sent all its texts for today. (A limit against surprise bills, set in the phone bridge's config.)")
		}
		if err := l.spend(use{Texts: 1}); err != nil {
			return err
		}
	}
	o.Tried, o.Looks = time.Now().UTC(), 0
	if !out.Again {
		o.First = o.Tried
	}
	if err := b.st.Put(key, o); err != nil {
		return err
	}
	id, err := l.texts.Send(ctx, out)
	var r *texts.Refused
	var unsure *texts.Unsure
	switch {
	case err == nil:
		l.setBad(nil)
		return l.accepted(ctx, o, id)
	case errors.As(err, &r):
		return l.finishOut(ctx, o, "failed", r.Why)
	case errors.As(err, &unsure), ctx.Err() != nil:
		return err // Tried stays: look before sending again
	}
	if out.Again { // this try didn't, but an earlier one may have
		return err
	}
	o.Tried = time.Time{} // it surely didn't go out
	if e := l.spend(use{Texts: -1}); e != nil {
		return e
	}
	return errors.Join(err, b.st.Put(key, o))
}

func (l *line) accepted(ctx context.Context, o *outText, id string) error {
	o.ID = id
	if err := errors.Join(l.b.st.Put("id/"+l.ID+"/"+id, o.Msg), l.b.st.Put("out/"+o.Msg, o)); err != nil {
		return err
	}
	return l.finishOut(ctx, o, "sent", "")
}

// attach fetches the message's files from the server.
func (l *line) attach(ctx context.Context, o *outText, out *texts.Out) error {
	var m hfcp.Message // again: its file addresses expire
	err := l.b.hfcp.Do(ctx, "GET", "/messages/"+url.PathEscape(o.Msg), "", nil, &m)
	if hfcp.IsCode(err, "not_found") || err == nil && m.Deleted {
		return &texts.Refused{Why: "The message was deleted before it could be sent."}
	}
	if err != nil {
		return err
	}
	for i, f := range m.Files {
		if f.Size > maxFile {
			return &texts.Refused{Why: "The picture or file is too big for a text."}
		}
		data, mime, err := l.b.hfcp.Download(ctx, f.URL, maxFile)
		if err != nil {
			return err
		}
		if f.Mime != "" {
			mime = f.Mime
		}
		x := texts.File{Name: f.Name, Mime: mime, Data: data}
		if l.texts.NeedsURL() {
			if l.b.cfg.Webhook.Listen == "" {
				return &texts.Refused{Why: l.texts.Name() + " only sends pictures it can fetch from the internet, and this server isn't reachable from there. Send the text without the picture."}
			}
			// Telnyx takes a second try for the same text only if it asks
			// for exactly the same.
			if i >= len(o.Offers) {
				o.Offers = append(o.Offers, randomID()+randomID())
				if err := l.b.st.Put("out/"+o.Msg, o); err != nil {
					return err
				}
			}
			x.URL = l.b.publish(o.Offers[i], data, mime)
		}
		out.Files = append(out.Files, x)
	}
	return nil
}

// checkWhen is when to ask how a text did, after it was accepted.
var checkWhen = []time.Duration{10 * time.Second, time.Minute, 10 * time.Minute, time.Hour, 12 * time.Hour}

// checkSent asks after texts whose fate the provider hasn't told us.
func (l *line) checkSent(ctx context.Context) {
	for _, o := range l.queue("sent/") {
		if o.Checked >= len(checkWhen) {
			l.settled(o.Msg, o.ID)
			continue
		}
		if time.Since(o.Tried) < l.b.short(checkWhen[o.Checked]) {
			continue
		}
		s, err := l.texts.Check(ctx, o.ID)
		if err != nil {
			if ctx.Err() == nil {
				l.b.log.Printf("line %s: asking about a sent text: %v", l.ID, err)
			}
			return
		}
		o.Checked++
		l.b.st.Put("sent/"+o.Msg, o)
		l.news(ctx, s)
	}
}

// news passes on what became of a sent text.
func (l *line) news(ctx context.Context, s texts.Status) error {
	var msg string
	if s.State == texts.Sent || !l.b.st.Get("id/"+l.ID+"/"+s.ID, &msg) || !l.b.st.Get("sent/"+msg, new(outText)) {
		return nil
	}
	if s.State == texts.Failed {
		if err := l.b.msgStatus(ctx, msg, "failed", s.Why, ""); err != nil {
			return err
		}
	}
	return l.settled(msg, s.ID)
}

// settled forgets a sent text whose fate is known.
func (l *line) settled(msg, id string) error {
	return errors.Join(l.b.st.Delete("sent/"+msg), l.b.st.Delete("id/"+l.ID+"/"+id))
}

// --- webhooks, for those who can expose one ---

// published is an attachment the provider fetches from us.
type published struct {
	data    []byte
	mime    string
	expires time.Time
}

// publish offers a file at an unguessable address for another hour.
func (b *Bridge) publish(id string, data []byte, mime string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, f := range b.files {
		if time.Now().After(f.expires) {
			delete(b.files, k)
		}
	}
	b.files[id] = published{data, mime, time.Now().Add(time.Hour)}
	return strings.TrimRight(b.cfg.Webhook.PublicURL, "/") + "/file/" + id
}

// webhooks serves the optional listener. It answers two kinds of address:
// the hook, whose path holds a secret and whose body must carry the
// provider's signature, and files on their way out. Everything else is 404.
func (b *Bridge) webhooks(ctx context.Context) error {
	if b.cfg.Webhook.Listen == "" {
		<-ctx.Done()
		return ctx.Err()
	}
	ln, err := net.Listen("tcp", b.cfg.Webhook.Listen)
	if err != nil {
		return err
	}
	s := &http.Server{Handler: b.hookHandler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	go func() { <-ctx.Done(); s.Close() }()
	return s.Serve(ln)
}

func (b *Bridge) hookHandler() http.Handler {
	busy := make(chan struct{}, 8)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := strings.CutPrefix(r.URL.Path, "/file/"); ok && (r.Method == "GET" || r.Method == "HEAD") {
			b.mu.Lock()
			f, ok := b.files[id]
			b.mu.Unlock()
			if ok && time.Now().Before(f.expires) {
				w.Header().Set("Content-Type", f.mime)
				w.Header().Set("X-Content-Type-Options", "nosniff")
				if r.Method == "GET" {
					w.Write(f.data)
				}
				return
			}
		}
		for _, l := range b.lines {
			if l.texts != nil && subtle.ConstantTimeCompare([]byte(r.URL.Path), []byte(b.cfg.hookPath(&l.LineConfig))) == 1 {
				select {
				case busy <- struct{}{}:
					defer func() { <-busy }()
					l.hook(w, r)
				default:
					http.Error(w, "busy", http.StatusServiceUnavailable)
				}
				return
			}
		}
		http.NotFound(w, r)
	})
}

func (l *line) hook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil {
		http.Error(w, "too big", http.StatusRequestEntityTooLarge)
		return
	}
	batch, err := l.texts.Webhook(r, body)
	if err != nil {
		l.b.log.Printf("line %s: refused a webhook: %v", l.ID, err)
		http.Error(w, "no", http.StatusForbidden)
		return
	}
	if batch.Poll {
		poke(l.poll)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	if err := l.receive(ctx, batch); err != nil { // it isn't home yet: the provider tries again, and so does the poll
		l.b.log.Printf("line %s: a webhook's text: %v", l.ID, err)
		http.Error(w, "try again", http.StatusServiceUnavailable)
		return
	}
	io.WriteString(w, l.hookAnswer())
}

// hookAnswer is what each provider wants to hear.
func (l *line) hookAnswer() string {
	if strings.HasPrefix(l.Provider, "twilio") {
		return "<Response/>"
	}
	return "ok"
}
