// SPDX-License-Identifier: AGPL-3.0-or-later

package texts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"time"
	_ "time/tzdata" // its times are New York's, also where the system has no time zones

	"homewren-bridges/phone/numbers"
)

// VoIPms texts through voip.ms's REST API, which has a real inbox (getSMS
// and getMMS). Its web hooks aren't signed, so one only means "poll now".
type VoIPms struct {
	a              api
	user, password string
	number         string
	zone           *time.Location
}

// NewVoIPms makes the adapter. password is the API password, not the
// account's.
func NewVoIPms(base, user, password, number string, hc *http.Client) *VoIPms {
	if base == "" {
		base = "https://voip.ms/api/v1/rest.php"
	}
	z, err := time.LoadLocation("America/New_York") // what its times are in
	if err != nil {
		z = time.UTC
	}
	return &VoIPms{user: user, password: password, number: number, zone: z, a: api{base: base, http: hc, auth: func(*http.Request) {}}}
}

func (v *VoIPms) Name() string   { return "VoIP.ms" }
func (v *VoIPms) NeedsURL() bool { return false }

func voipmsWhy(s string) string {
	switch s {
	case "invalid_dst", "missing_dst":
		return whyBadNumber
	case "sms_apply_regulations":
		return fmt.Sprintf(whyRegister, "VoIP.ms")
	case "sms_toolong":
		return "This text is too long for VoIP.ms."
	case "limit_reached", "api_limit_exceeded":
		return "VoIP.ms allows only so many texts a day through its API, and this line has used them. Try again tomorrow, or ask VoIP.ms to raise it."
	case "invalid_did", "missing_did":
		return "VoIP.ms says this line isn't yours or can't text. Turn on SMS for the number in its settings."
	}
	return "VoIP.ms didn't send this text (" + s + ")."
}

// post calls a method. The password goes in the body, never in an address
// that ends up in logs. sent says whether the method may have run.
func (v *VoIPms) post(ctx context.Context, method string, args map[string]string, out any) (status string, sent bool, err error) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	w.WriteField("api_username", v.user)
	w.WriteField("api_password", v.password)
	w.WriteField("method", method)
	w.WriteField("content_type", "json")
	for k, x := range args {
		w.WriteField(k, x)
	}
	w.Close()
	st, res, sent, err := v.a.call(ctx, "POST", "", w.FormDataContentType(), b.Bytes(), nil)
	if err != nil {
		return "", sent, err
	}
	if st != 200 {
		return "", st >= 500, &APIError{Status: st}
	}
	var s struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(res, &s); err != nil {
		return "", true, errors.New("VoIP.ms sent something that isn't JSON")
	}
	switch s.Status {
	case "ip_not_enabled":
		return s.Status, false, errors.New("VoIP.ms doesn't accept its API from this server's internet address: add the address under Main Menu › SOAP and REST/JSON API")
	case "api_not_enabled", "invalid_credentials", "missing_credentials":
		return s.Status, false, errors.New("VoIP.ms refused the API user name or password (" + s.Status + ")")
	}
	return s.Status, true, json.Unmarshal(res, out)
}

func (v *VoIPms) did() string { return numbers.National(v.number) }

const smsBytes = 160 // what sendSMS takes at once

func mmsOut(o Out) bool { return len(o.Files) > 0 || len(o.Text) > smsBytes } // a long text goes as one MMS, whole

func (v *VoIPms) Send(ctx context.Context, o Out) (string, error) {
	dst := numbers.National(o.To)
	if dst == "" {
		return "", &Refused{"", "VoIP.ms texts only Canada and the US."}
	}
	method, args := "sendSMS", map[string]string{"did": v.did(), "dst": dst, "message": o.Text}
	if mmsOut(o) {
		method = "sendMMS"
		if len(o.Files) > 3 {
			return "", &Refused{"", "VoIP.ms sends at most three pictures in one text."}
		}
		for i, f := range o.Files {
			args[fmt.Sprintf("media%d", i+1)] = "data:" + f.Mime + ";base64," + base64.StdEncoding.EncodeToString(f.Data)
		}
		if len(o.Text) > 2048 {
			return "", &Refused{"sms_toolong", voipmsWhy("sms_toolong")}
		}
	}
	var r struct {
		SMS flex `json:"sms"`
		MMS flex `json:"mms"`
	}
	st, sent, err := v.post(ctx, method, args, &r)
	switch {
	case err != nil && sent:
		return "", &Unsure{err}
	case err != nil:
		return "", err
	case st == "sms_failed":
		return "", &Unsure{errors.New(st)}
	case st != "success":
		return "", &Refused{st, voipmsWhy(st)}
	case method == "sendMMS":
		return "mms:" + string(r.MMS), nil
	}
	return "sms:" + string(r.SMS), nil
}

type voipmsMessage struct {
	ID      flex     `json:"id"`
	Date    string   `json:"date"`
	Type    flex     `json:"type"` // 1 received, 0 sent
	Contact flex     `json:"contact"`
	Message string   `json:"message"`
	Media1  string   `json:"col_media1"`
	Media2  string   `json:"col_media2"`
	Media3  string   `json:"col_media3"`
	Media   []string `json:"media"`
}

// at reads a time of theirs. An hour that happens twice, when summer time
// ends, is taken to be the later one.
func (v *VoIPms) at(s string) time.Time {
	const form = "2006-01-02 15:04:05"
	t, err := time.ParseInLocation(form, s, v.zone)
	if err != nil {
		return time.Time{}
	}
	if later := t.Add(time.Hour); later.Format(form) == s {
		return later
	}
	return t
}

// list reads one of the two inboxes. A day on each side covers time zones.
func (v *VoIPms) list(ctx context.Context, kind string, since time.Time, typ, contact string) ([]voipmsMessage, error) {
	args := map[string]string{"did": v.did(), "type": typ, "limit": "5000", "from": since.Add(-24 * time.Hour).Format("2006-01-02"), "to": time.Now().Add(24 * time.Hour).Format("2006-01-02")}
	if contact != "" {
		args["contact"] = contact
	}
	method := "getSMS"
	if kind == "mms" {
		method = "getMMS"
	}
	var r struct {
		SMS []voipmsMessage `json:"sms"`
	}
	st, _, err := v.post(ctx, method, args, &r)
	if err != nil {
		return nil, err
	}
	if st != "success" && st != "no_sms" && st != "no_mms" {
		return nil, &APIError{200, st, ""}
	}
	return r.SMS, nil
}

func (v *VoIPms) Find(ctx context.Context, o Out) (string, bool, error) {
	kind := "sms"
	if mmsOut(o) {
		kind = "mms"
	}
	ms, err := v.list(ctx, kind, o.At, "0", numbers.National(o.To))
	for _, m := range ms {
		if m.Type == "0" && m.Message == o.Text && !o.known(kind+":"+string(m.ID)) && !v.at(m.Date).Before(o.At.Add(-2*time.Second)) {
			return kind + ":" + string(m.ID), true, nil
		}
	}
	return "", false, err
}

// Check: the API reports no delivery, so a sent text stays sent.
func (v *VoIPms) Check(_ context.Context, id string) (Status, error) {
	return Status{ID: id, State: Sent}, nil
}

func (v *VoIPms) Sources() []string { return []string{"sms", "mms"} }

// Again: VoIP.ms lists a message only once it can be read.
func (v *VoIPms) Again(context.Context, string) (In, bool, error) { return In{}, false, nil }

// Poll lists whole days, and leaves nothing out by its time: that time has
// no zone, so only the ids say what is new.
func (v *VoIPms) Poll(ctx context.Context, kind string, since time.Time, seen func(string) bool) (Batch, error) {
	var b Batch
	ms, err := v.list(ctx, kind, since, "1", "")
	if err != nil {
		return b, err
	}
	for _, m := range ms {
		id := kind + ":" + string(m.ID)
		if m.Type != "1" || seen(id) {
			continue
		}
		in := In{ID: id, To: v.number, Text: m.Message, At: v.at(m.Date)}
		in.From, in.Name = numbers.Sender(string(m.Contact))
		urls := m.Media
		if len(urls) == 0 {
			urls = []string{m.Media1, m.Media2, m.Media3}
		}
		for _, u := range urls {
			if u != "" {
				in.Media = append(in.Media, Media{URL: u})
			}
		}
		b.In = append(b.In, in)
	}
	return b, nil
}

// Webhook: nothing in it is believed. The secret in its address got it here.
func (v *VoIPms) Webhook(*http.Request, []byte) (Batch, error) { return Batch{Poll: true}, nil }

func (v *VoIPms) Fetch(ctx context.Context, m Media, max int64) ([]byte, string, error) {
	return v.a.fetch(ctx, m, max, func(string) bool { return false })
}
