// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"hcp-bridges/phone/hcp"
	"hcp-bridges/phone/numbers"
	"hcp-bridges/phone/texts"
)

const maxFile = 5 << 20 // what a text can carry; providers take less

// --- sending ---

// outText is a text on its way out. It is written down before the HCP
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
	Looks   int       `json:"looks,omitempty"` // how often we looked for it there
	ID      string    `json:"id,omitempty"`    // the provider's, once accepted
	Checked int       `json:"checked,omitempty"`
}

func (b *Bridge) queueText(number string, m *hcp.Message) error {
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
	err := b.hcp.Do(ctx, "POST", "/bridge/messages/"+url.PathEscape(msg)+"/status", "", in, nil)
	if hcp.IsCode(err, "not_found") { // deleted meanwhile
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
	if err := l.b.msgStatus(ctx, o.Msg, status, why, o.ID); err != nil && hcp.Transient(err) {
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

func (l *line) sendOne(ctx context.Context, o *outText) error {
	b, key := l.b, "out/"+o.Msg
	if o.ID != "" { // accepted; only the server doesn't know yet
		return l.finishOut(ctx, o, "sent", "")
	}
	if time.Since(o.At) > time.Duration(b.cfg.CatchUpMaxAge) {
		return l.finishOut(ctx, o, "failed", "The phone company couldn't be reached for too long. Send it again if it still matters.")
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
		out.At = o.Tried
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
			if found && !b.st.Get("id/"+l.ID+"/"+id, new(string)) {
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
	var m hcp.Message // again: its file addresses expire
	err := l.b.hcp.Do(ctx, "GET", "/messages/"+url.PathEscape(o.Msg), "", nil, &m)
	if hcp.IsCode(err, "not_found") || err == nil && m.Deleted {
		return &texts.Refused{Why: "The message was deleted before it could be sent."}
	}
	if err != nil {
		return err
	}
	for _, f := range m.Files {
		if f.Size > maxFile {
			return &texts.Refused{Why: "The picture or file is too big for a text."}
		}
		data, mime, err := l.b.hcp.Download(ctx, f.URL, maxFile)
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
			x.URL = l.b.publish(data, mime)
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

// --- receiving ---

func (l *line) setBad(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bad = ""
	if err != nil {
		l.bad = err.Error()
	}
}

func (l *line) textsBad() string { l.mu.Lock(); defer l.mu.Unlock(); return l.bad }

// overlap is how far back each poll looks again: texts can show up in a
// provider's list later than they were received.
const overlap = 15 * time.Minute

// pollLoop asks the provider for received texts, over and over. It is all
// that is needed: nothing has to reach this server.
func (l *line) pollLoop(ctx context.Context) error {
	key := "polled/" + l.ID
	if !l.b.st.Get(key, new(time.Time)) { // the first time: what's new from now on
		if err := l.b.st.Put(key, time.Now().UTC()); err != nil {
			return err
		}
	}
	every := time.Duration(l.Texts.Poll)
	for wait := time.Duration(0); ; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.poll:
		case <-time.After(wait):
		}
		wait = every
		if err := l.pollOnce(ctx, key); err != nil && ctx.Err() == nil {
			l.b.log.Printf("line %s: asking for texts: %v", l.ID, err)
			l.setBad(err)
			wait = max(every, l.b.short(time.Minute)) // don't hammer
		}
	}
}

func (l *line) pollOnce(ctx context.Context, key string) error {
	var last time.Time
	l.b.st.Get(key, &last)
	now := time.Now().UTC()
	since, oldest := last.Add(-overlap), now.Add(-time.Duration(l.b.cfg.CatchUpMaxAge))
	if since.Before(oldest) {
		since = oldest
	}
	batch, err := l.texts.Poll(ctx, since, l.seen)
	if err != nil {
		return err
	}
	if err := l.receive(ctx, batch); err != nil {
		return err
	}
	if last.Before(oldest) {
		text := fmt.Sprintf("Texts to %s from %s to %s weren't brought over: the bridge was away longer than its catch-up limit. Look for them at %s.",
			l.Label, last.Format("2 Jan 15:04"), oldest.Format("2 Jan 15:04 MST"), l.texts.Name())
		if err := l.b.tell(ctx, "gap:"+l.ID+":"+last.Format(time.RFC3339), text); err != nil {
			return err
		}
	}
	l.setBad(nil)
	l.forgetSeen(oldest)
	return l.b.st.Put(key, now)
}

func (l *line) seenKey(id string) string { return "in/" + l.ID + "/" + id }

func (l *line) seen(id string) bool { return l.b.st.Get(l.seenKey(id), new(time.Time)) }

// forgetSeen drops ids too old to be listed again.
func (l *line) forgetSeen(oldest time.Time) {
	for _, k := range l.b.st.Keys("in/" + l.ID + "/") {
		var at time.Time
		if l.b.st.Get(k, &at) && at.Before(oldest.Add(-48*time.Hour)) {
			l.b.st.Delete(k)
		}
	}
}

// receive brings a batch home. It returns an error when the server didn't
// take all of it: the same texts then come again.
func (l *line) receive(ctx context.Context, batch texts.Batch) error {
	l.recv.Lock()
	defer l.recv.Unlock()
	// Providers list the newest first, some with times in whole seconds:
	// turned around first, texts of the same second stay in order.
	slices.Reverse(batch.In)
	slices.SortStableFunc(batch.In, func(a, b texts.In) int { return a.At.Compare(b.At) })
	for _, in := range batch.In {
		if l.seen(in.ID) {
			continue
		}
		if err := l.receiveOne(ctx, in); err != nil {
			return err
		}
		if err := l.b.st.Put(l.seenKey(in.ID), time.Now().UTC()); err != nil {
			return err
		}
	}
	for _, s := range batch.Status {
		if err := l.news(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func (l *line) receiveOne(ctx context.Context, in texts.In) error {
	b := l.b
	conv, err := b.portal(ctx, in.From, "")
	if hcp.IsCode(err, "reach.denied") {
		b.log.Printf("line %s: dropped a text: the owner's contact rules refuse it", l.ID)
		return nil
	}
	if err != nil {
		return err
	}
	text := in.Text
	if len(in.Group) > 0 {
		var who []string
		for _, n := range in.Group {
			who = append(who, numbers.Format(n))
		}
		text = strings.TrimSpace("[Group text, also to " + strings.Join(who, ", ") + ". An answer here goes only to the sender.]\n" + text)
	}
	msg := hcp.SendInput{Txn: "tel:" + l.ID + ":" + in.ID, Type: "msg.text",
		Origin: &hcp.Origin{Net: Net, RemoteID: l.ID + ":" + in.ID, RemoteFrom: in.From, Line: l.ID}}
	if !in.At.IsZero() {
		msg.Sent = &in.At
	}
	for i, m := range in.Media {
		data, mime, err := l.texts.Fetch(ctx, m, 25<<20)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			b.log.Printf("line %s: fetching an attachment: %v", l.ID, err)
			var ae *texts.APIError
			if !errors.As(err, &ae) && time.Since(in.At) < 10*time.Minute {
				return err // the network, not the file: try again
			}
			text = strings.TrimSpace(text + "\n[A picture or file came with this text and couldn't be fetched.]")
			continue
		}
		if strings.HasPrefix(mime, "application/smil") { // MMS layout, nothing to see
			continue
		}
		f, err := b.hcp.Upload(ctx, data, mime)
		if err != nil {
			return err
		}
		msg.Files = append(msg.Files, hcp.FileRef{ID: f.ID, Mime: mime, Name: fmt.Sprintf("mms-%d%s", i+1, extOf(mime))})
	}
	if len(msg.Files) > 0 {
		msg.Type = "msg.file"
	}
	if text != "" {
		msg.Body = &hcp.Body{Text: text}
	}
	if msg.Body == nil && len(msg.Files) == 0 {
		msg.Body = &hcp.Body{Text: "[An empty text]"}
	}
	err = b.hcp.Do(ctx, "POST", "/conversations/"+url.PathEscape(conv)+"/messages", addrOf(in.From), msg, nil)
	if hcp.IsCode(err, "conflict.txn") {
		err = nil
	}
	if err != nil {
		return err
	}
	return b.st.Put("contact/"+in.From, l.ID)
}

func extOf(mime string) string {
	return map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp", "image/heic": ".heic", "video/mp4": ".mp4",
		"video/3gpp": ".3gp", "audio/amr": ".amr", "audio/mpeg": ".mp3", "audio/mp4": ".m4a", "text/vcard": ".vcf", "text/x-vcard": ".vcf", "text/plain": ".txt", "application/pdf": ".pdf"}[mime]
}

// --- webhooks, for those who can expose one ---

// published is an attachment the provider fetches from us.
type published struct {
	data    []byte
	mime    string
	expires time.Time
}

// publish offers a file at an unguessable address for an hour.
func (b *Bridge) publish(data []byte, mime string) string {
	id := randomID() + randomID()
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
