// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"hcp-bridges/phone/hcp"
	"hcp-bridges/phone/numbers"
	"hcp-bridges/phone/texts"
)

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
	st, now := l.b.st, time.Now().UTC()
	if !st.Get("started/"+l.ID, new(time.Time)) { // the first time: what's new from now on
		if err := st.Put("started/"+l.ID, now); err != nil {
			return err
		}
	}
	for _, src := range l.texts.Sources() {
		if !st.Get(l.polledKey(src), new(time.Time)) {
			if err := st.Put(l.polledKey(src), now); err != nil {
				return err
			}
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
		for i, src := range l.texts.Sources() {
			err := l.pollOnce(ctx, src)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				l.b.log.Printf("line %s: asking for texts: %v", l.ID, err)
				wait = max(every, l.b.short(time.Minute)) // don't hammer
			}
			if i == 0 { // the list that counts: the others only make it quicker or surer
				l.setBad(err)
			}
		}
		if err := l.askAgain(ctx); err != nil && ctx.Err() == nil {
			l.b.log.Printf("line %s: asking again for a text: %v", l.ID, err)
		}
	}
}

func (l *line) polledKey(src string) string { return "polled/" + l.ID + "/" + src }

// pollOnce reads one of the provider's lists. Its cursor moves on only when
// everything in it is home, or accounted for.
func (l *line) pollOnce(ctx context.Context, src string) error {
	var last time.Time
	l.b.st.Get(l.polledKey(src), &last)
	now := time.Now().UTC()
	since, oldest := last.Add(-overlap), now.Add(-time.Duration(l.b.cfg.CatchUpMaxAge))
	if since.Before(oldest) {
		since = oldest
	}
	batch, err := l.texts.Poll(ctx, src, since, func(id string) bool { return l.seen(id) || l.b.st.Get(l.laterKey(id), new(later)) })
	if err != nil {
		return err
	}
	for _, x := range batch.Later {
		if err := l.b.st.Put(l.laterKey(x.ID), later{Later: x, Since: now}); err != nil {
			return err
		}
	}
	if err := l.receive(ctx, batch); err != nil {
		return err
	}
	if last.Before(oldest) {
		text := fmt.Sprintf("Texts to %s from %s to %s may be missing here: the bridge couldn't ask for them for longer than its catch-up limit. Look for them at %s.",
			l.Label, last.Format("2 Jan 15:04"), oldest.Format("2 Jan 15:04 MST"), l.texts.Name())
		if err := l.b.tell(ctx, "gap:"+l.ID+":"+last.Format(time.RFC3339), text); err != nil {
			return err
		}
	}
	l.forget(oldest)
	return l.b.st.Put(l.polledKey(src), now)
}

func (l *line) seenKey(id string) string  { return "in/" + l.ID + "/" + id }
func (l *line) laterKey(id string) string { return "later/" + l.ID + "/" + id }

func (l *line) seen(id string) bool { return l.b.st.Get(l.seenKey(id), new(time.Time)) }

func (l *line) markSeen(id string) error { return l.b.st.Put(l.seenKey(id), time.Now().UTC()) }

// forget drops ids too old to be listed again (VoIP.ms lists whole days,
// and more than was asked for), and old records of refused texts.
func (l *line) forget(oldest time.Time) {
	for _, k := range l.b.st.Keys("in/" + l.ID + "/") {
		var at time.Time
		if l.b.st.Get(k, &at) && at.Before(oldest.Add(-96*time.Hour)) {
			l.b.st.Delete(k)
		}
	}
	for _, k := range l.b.st.Keys("refused/" + l.ID + "/") {
		var x refused
		if l.b.st.Get(k, &x) && time.Since(x.When) > 30*24*time.Hour {
			l.b.st.Delete(k)
		}
	}
}

// later is a text the provider has listed and not handed out.
type later struct {
	texts.Later
	Since time.Time `json:"since"`
	Next  time.Time `json:"next,omitzero"`
}

// askAgain asks for those: at every poll at first, then every ten minutes,
// for a day.
func (l *line) askAgain(ctx context.Context) error {
	for _, k := range l.b.st.Keys("later/" + l.ID + "/") {
		var x later
		if !l.b.st.Get(k, &x) || time.Now().Before(x.Next) {
			continue
		}
		if l.seen(x.ID) { // it came another way
			l.b.st.Delete(k)
			continue
		}
		in, ready, err := l.texts.Again(ctx, x.ID)
		var ae *texts.APIError
		if err != nil && !errors.As(err, &ae) {
			return err
		}
		age := time.Since(x.Since)
		switch {
		case err == nil && ready && in.ID == "": // another line's
			err = l.markSeen(x.ID)
		case err == nil && ready:
			err = l.receive(ctx, texts.Batch{In: []texts.In{in}})
		case age > 24*time.Hour:
			from, _ := numbers.Sender(x.From)
			err = l.refuse(ctx, texts.In{ID: x.ID, From: from, At: x.At}, l.texts.Name()+" lists it, but didn't hand it out for a day", false)
		default:
			if age > 10*time.Minute {
				x.Next = time.Now().Add(10 * time.Minute)
				if err := l.b.st.Put(k, x); err != nil {
					return err
				}
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := l.b.st.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// permanent reports an answer of the server's that asking again won't change.
func permanent(err error) bool {
	var e *hcp.Error
	return errors.As(err, &e) && e.Status >= 400 && e.Status < 500 && e.Status != 401 && e.Status != 408 && e.Status != 429 && !hcp.Transient(err)
}

// receive brings a batch home. It returns an error when the server didn't
// take all of it: what is missing then comes again. One text that can't be
// brought over now doesn't hold up other people's.
func (l *line) receive(ctx context.Context, batch texts.Batch) error {
	l.recv.Lock()
	defer l.recv.Unlock()
	var started time.Time
	l.b.st.Get("started/"+l.ID, &started)
	// Providers list the newest first, some with times in whole seconds:
	// turned around first, texts of the same second stay in order.
	slices.Reverse(batch.In)
	slices.SortStableFunc(batch.In, func(a, b texts.In) int { return a.At.Compare(b.At) })
	var failed error
	waiting := map[string]bool{} // people whose next texts must wait, to stay in order
	for _, in := range batch.In {
		if l.seen(in.ID) || waiting[in.From] {
			continue
		}
		if in.At.IsZero() || !in.At.Before(started.Add(-overlap)) { // else it's from before the bridge
			err := l.receiveOne(ctx, in)
			var ne *hcp.NetError
			var he *hcp.Error
			switch {
			case err == nil:
			case ctx.Err() != nil, errors.As(err, &ne), errors.As(err, &he) && (he.Status == 401 || he.Status == 429), len(waiting) >= 3:
				return err // it's the server, not this text
			default:
				failed = errors.Join(failed, err)
				waiting[in.From] = true
				continue
			}
		}
		if err := l.markSeen(in.ID); err != nil {
			return err
		}
	}
	for _, s := range batch.Status {
		if err := l.news(ctx, s); err != nil {
			return err
		}
	}
	return failed
}

// refused is the record of a text that wasn't brought over: who and when,
// not what it said.
type refused struct {
	From string    `json:"from"`
	At   time.Time `json:"at"`
	When time.Time `json:"when"`
	Why  string    `json:"why"`
}

// refuse gives up on a received text, and says so: the owner is told, and
// it is listed under "refused". If that can't be done the text isn't given
// up. daily: at most one such note a day.
func (l *line) refuse(ctx context.Context, in texts.In, why string, daily bool) error {
	now := time.Now().UTC()
	at := in.At
	if at.IsZero() {
		at = now
	}
	l.b.log.Printf("line %s: a text wasn't brought over: %s", l.ID, why)
	txn := "refused:" + l.ID + ":" + in.ID
	text := fmt.Sprintf("A text from %s to %s (%s) wasn't brought over: %s. You can read it at %s.", numbers.Format(in.From), l.Label, at.Format("2 Jan 15:04 MST"), why, l.texts.Name())
	if daily {
		txn = "refused:" + l.ID + ":" + now.Format("2006-01-02")
		text += " Others like it won't be mentioned again today: write \"refused\" here to list them."
	}
	if err := l.b.tell(ctx, txn, text); err != nil {
		return err
	}
	keys := l.b.st.Keys("refused/" + l.ID + "/")
	if err := l.b.st.Put("refused/"+l.ID+"/"+in.ID, refused{in.From, at, now, why}); err != nil {
		return err
	}
	if len(keys) >= 200 { // someone is flooding the line: the latest are enough
		slices.SortFunc(keys, func(a, b string) int {
			var x, y refused
			l.b.st.Get(a, &x)
			l.b.st.Get(b, &y)
			return x.When.Compare(y.When)
		})
		for _, k := range keys[:100] {
			l.b.st.Delete(k)
		}
	}
	return nil
}

// refusedList answers the owner's "refused".
func (b *Bridge) refusedList() string {
	var all []refused
	for _, k := range b.st.Keys("refused/") {
		var x refused
		if b.st.Get(k, &x) {
			all = append(all, x)
		}
	}
	if len(all) == 0 {
		return "No texts were refused in the last 30 days."
	}
	slices.SortFunc(all, func(x, y refused) int { return y.At.Compare(x.At) })
	out := []string{"Texts that weren't brought over, newest first. Your phone company still has them:"}
	for _, x := range all[:min(len(all), 30)] {
		out = append(out, fmt.Sprintf("%s, %s: %s", x.At.Format("2 Jan 15:04 MST"), numbers.Format(x.From), x.Why))
	}
	if n := len(all) - 30; n > 0 {
		out = append(out, fmt.Sprintf("and %d more", n))
	}
	return strings.Join(out, "\n")
}

// receiveOne brings one text home, or gives up on it out loud.
func (l *line) receiveOne(ctx context.Context, in texts.In) error {
	err := l.deliver(ctx, in)
	if hcp.IsCode(err, "not_found") { // the chat is gone: make it again, once
		l.b.st.Delete("portal/" + in.From)
		l.b.st.Delete("user/" + in.From)
		err = l.deliver(ctx, in)
	}
	switch {
	case hcp.IsCode(err, "reach.denied"):
		return l.refuse(ctx, in, "you declined this sender, or your contact rules refuse them", true)
	case permanent(err):
		var e *hcp.Error
		errors.As(err, &e)
		return l.refuse(ctx, in, "the server refused it ("+e.Message+")", false)
	}
	return err
}

func (l *line) deliver(ctx context.Context, in texts.In) error {
	b := l.b
	if in.Name != "" {
		if err := b.personAs(ctx, in.From, in.Name); err != nil {
			return err
		}
	}
	conv, err := b.portal(ctx, in.From, "")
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
			var r *texts.Refused
			if !errors.As(err, &r) && time.Since(in.At) < 10*time.Minute {
				return err // it may be there in a moment
			}
			text = strings.TrimSpace(text + "\n[A picture or file came with this text and couldn't be fetched.]")
			continue
		}
		if strings.HasPrefix(mime, "application/smil") { // MMS layout, nothing to see
			continue
		}
		f, err := b.hcp.Upload(ctx, data, mime)
		if permanent(err) && !hcp.IsCode(err, "forbidden") { // the words still come
			why := "the server refused it"
			switch {
			case hcp.IsCode(err, "limit.upload_size"):
				why = "it is too big for this server"
			case hcp.IsCode(err, "limit.upload_quota"):
				why = "the bridge's space on this server is full"
			}
			b.log.Printf("line %s: an attachment: %v", l.ID, err)
			text = strings.TrimSpace(text + "\n[A picture or file came with this text, but " + why + ". " + l.texts.Name() + " still has it.]")
			continue
		}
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
	if err != nil && !hcp.IsCode(err, "conflict.txn") {
		return err
	}
	return b.st.Put("contact/"+in.From, l.ID)
}

func extOf(mime string) string {
	return map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp", "image/heic": ".heic", "video/mp4": ".mp4",
		"video/3gpp": ".3gp", "audio/amr": ".amr", "audio/mpeg": ".mp3", "audio/mp4": ".m4a", "text/vcard": ".vcf", "text/x-vcard": ".vcf", "text/plain": ".txt", "application/pdf": ".pdf"}[mime]
}
