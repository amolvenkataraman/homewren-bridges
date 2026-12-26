// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"homewren-bridges/phone/audio"
	"homewren-bridges/phone/numbers"
	"homewren-bridges/phone/sipline"
	"homewren-bridges/phone/texts"
)

// Config is the bridge's configuration file. Passwords and keys never go in
// it: they come from the environment, or files it names (see secret).
type Config struct {
	HFCPURL  string       `json:"hfcp_url"`  // the API base, such as https://chat.home.example/v1
	StateDir string       `json:"state_dir"` // what the bridge remembers, and voicemail on its way to the server
	Lines    []LineConfig `json:"lines"`
	Webhook  Webhook      `json:"webhook"`
	// After an outage texts are brought over from at most this far back.
	CatchUpMaxAge Duration `json:"catchup_max_age"` // 72h

	HFCPToken     string `json:"-"` // HOMEWREN_BRIDGE_TOKEN
	WebhookSecret string `json:"-"` // HOMEWREN_PHONE_WEBHOOK_SECRET

	HTTP *http.Client `json:"-"` // tests
	Fast bool         `json:"-"` // tests: short waits between tries
}

// Webhook is the optional way for texts to arrive at once. Everything works
// without it.
type Webhook struct {
	Listen    string `json:"listen"`     // such as 127.0.0.1:8099, behind a reverse proxy
	PublicURL string `json:"public_url"` // its address on the internet
}

// LineConfig is one phone number.
type LineConfig struct {
	ID       string `json:"id"`       // short name: a-z, 0-9 and _
	Number   string `json:"number"`   // +14155550100
	Label    string `json:"label"`    // what people see; default the number
	Provider string `json:"provider"` // telnyx, twilio, twilio-trunk, voipms or sip

	SIP   SIPConfig  `json:"sip"`
	Texts TextConfig `json:"texts"`

	MaxCalls                  int      `json:"max_calls"`                     // at once; 3, the last one only for calls out
	MaxCallsPerDay            int      `json:"max_calls_per_day"`             // out; 50
	MaxMinutesPerDay          int      `json:"max_minutes_per_day"`           // out; 300
	MaxMinutesInPerDay        int      `json:"max_minutes_in_per_day"`        // in, voicemail included; 600
	MaxVoicemailMinutesPerDay int      `json:"max_voicemail_minutes_per_day"` // 60
	MaxTextsPerDay            int      `json:"max_texts_per_day"`             // 200
	MaxCallMinutes            int      `json:"max_call_minutes"`              // one call; 240
	AllowPremium              bool     `json:"allow_premium"`                 // 900 numbers, satellites, paid ranges abroad
	AllowInternational        bool     `json:"allow_international"`           // everywhere but the paid ones
	AllowPrefixes             []string `json:"allow_prefixes"`                // some countries: ["+44", "+1876"]
	Cost                      *Cost    `json:"cost"`                          // default: about what the provider charges
	Voicemail                 VMConfig `json:"voicemail"`
}

// SIPConfig says how calls reach the provider. A provider's preset fills in
// what is left out.
type SIPConfig struct {
	Off              bool     `json:"off"` // texts only
	Server           string   `json:"server"`
	Domain           string   `json:"domain"`
	User             string   `json:"user"`
	Transport        string   `json:"transport"`         // tls
	AllowUnencrypted bool     `json:"allow_unencrypted"` // DANGER: calls anyone on the way can hear
	Expires          Duration `json:"expires"`
	MediaRanges      []string `json:"media_ranges"`
	RTPPorts         string   `json:"rtp_ports"`  // "40000-40100"; any port when empty
	Listen           string   `json:"listen"`     // trunk: where the provider calls in, if it can reach us
	AllowFrom        []string `json:"allow_from"` // trunk: who may
	CertFile         string   `json:"cert_file"`
	KeyFile          string   `json:"key_file"`

	Password string         `json:"-"` // HOMEWREN_PHONE_<LINE>_SIP_PASSWORD
	RootCAs  *x509.CertPool `json:"-"` // tests
}

// TextConfig says how texts reach the provider.
type TextConfig struct {
	Off     bool     `json:"off"`
	Account string   `json:"account"` // Twilio: AC…; VoIP.ms: the e-mail you log in with
	KeyID   string   `json:"key_id"`  // Twilio: an API key's SK…; default the account
	Service string   `json:"messaging_service"`
	Poll    Duration `json:"poll"` // how often to ask for new texts; 0 the provider's default
	API     string   `json:"api"`  // another base address (tests)

	Key        string `json:"-"` // HOMEWREN_PHONE_<LINE>_API_KEY: Telnyx API key, Twilio secret, VoIP.ms API password
	WebhookKey string `json:"-"` // HOMEWREN_PHONE_<LINE>_WEBHOOK_KEY: Telnyx public key, Twilio auth token
}

// Cost is what a minute costs, for the estimate people see.
type Cost struct {
	Out      float64 `json:"out_per_minute"`
	In       float64 `json:"in_per_minute"`
	Currency string  `json:"currency"`
}

// VMConfig is a line's voicemail.
type VMConfig struct {
	Off      bool     `json:"off"`
	After    Duration `json:"after"`    // ring this long first; 25s
	Greeting string   `json:"greeting"` // a WAV file: 16-bit mono 8 kHz; it should say a message is being recorded
	Max      Duration `json:"max"`      // 3m
	Silence  Duration `json:"silence"`  // stop after this much of it; 8s
}

// preset is what we know about a provider.
type preset struct {
	server  string
	expires time.Duration
	media   []string
	trunk   bool
	cost    Cost
	poll    time.Duration
}

var presets = map[string]preset{
	"telnyx": {server: "sip.telnyx.com", expires: 3 * time.Minute, cost: Cost{0.005, 0.0032, "USD"}, poll: 20 * time.Second,
		// Published at sip.telnyx.com, read 2026-12-22.
		media: []string{"36.255.198.128/25", "50.114.136.128/25", "50.114.144.0/21", "64.16.226.0/24", "64.16.227.0/24", "64.16.228.0/24",
			"64.16.229.0/24", "64.16.230.0/24", "64.16.248.0/24", "64.16.249.0/24", "103.115.244.128/25", "103.115.247.0/24",
			"185.246.41.128/25", "185.246.42.128/28", "185.246.43.0/24"}},
	// Twilio: a SIP Domain the bridge registers with. expires: Twilio refuses less than ten minutes.
	"twilio": {expires: 10 * time.Minute, cost: Cost{0.018, 0.0125, "USD"}, poll: 10 * time.Second,
		media: []string{"168.86.128.0/18"}},
	"twilio-trunk": {trunk: true, cost: Cost{0.0100, 0.0045, "USD"}, poll: 10 * time.Second,
		media: []string{"168.86.128.0/18"}},
	"voipms": {expires: 5 * time.Minute, cost: Cost{0.009, 0.009, "USD"}, poll: 30 * time.Second},
	"sip":    {expires: 5 * time.Minute},
}

// Duration is a time.Duration written as a string in JSON ("72h", "25s").
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("a duration is a string such as \"25s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	*d = Duration(v)
	return err
}

// renamed says which settings still have their old names, all at once: they
// would otherwise be ignored, or refused without saying why.
func renamed(path string, file []byte) error {
	var out []string
	var old struct {
		URL json.RawMessage `json:"hcp_url"`
	}
	if json.Unmarshal(file, &old) == nil && old.URL != nil {
		out = append(out, fmt.Sprintf("\"hcp_url\" in %s is now \"hfcp_url\"", path))
	}
	env := os.Environ()
	slices.Sort(env)
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		name, ok := strings.CutPrefix(k, "HCP_")
		if ok && v != "" && (name == "BRIDGE_TOKEN" || name == "BRIDGE_TOKEN_FILE" || strings.HasPrefix(name, "PHONE_")) {
			out = append(out, k+" is now HOMEWREN_"+name)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return errors.New("renamed settings: " + strings.Join(out, ", "))
}

// secret reads a secret from the environment: NAME itself, or the file
// NAME_FILE names (a systemd credential, say). Setting both is an error,
// and so is a named file that can't be read or is empty.
func secret(name string) (string, error) {
	v, file := os.Getenv(name), os.Getenv(name+"_FILE")
	if file == "" {
		return v, nil
	}
	if v != "" {
		return "", fmt.Errorf("both %s and %s_FILE are set: use one", name, name)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("%s_FILE: %w", name, err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("%s_FILE: %s is empty", name, file)
	}
	return t, nil
}

// LoadConfig reads the file and the secrets.
func LoadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := renamed(path, b); err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if c.StateDir != "" && !filepath.IsAbs(c.StateDir) {
		c.StateDir = filepath.Join(filepath.Dir(path), c.StateDir)
	}
	get := func(name string, to *string) {
		if err == nil {
			*to, err = secret(name)
		}
	}
	get("HOMEWREN_BRIDGE_TOKEN", &c.HFCPToken)
	get("HOMEWREN_PHONE_WEBHOOK_SECRET", &c.WebhookSecret)
	for i := range c.Lines {
		l := &c.Lines[i]
		p := "HOMEWREN_PHONE_" + strings.ToUpper(l.ID)
		get(p+"_SIP_PASSWORD", &l.SIP.Password)
		get(p+"_API_KEY", &l.Texts.Key)
		get(p+"_WEBHOOK_KEY", &l.Texts.WebhookKey)
	}
	if err != nil {
		return c, err
	}
	return c, c.check()
}

var lineIDRE = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

func orInt(p *int, d int) {
	if *p == 0 {
		*p = d
	}
}

func orDur(p *Duration, d time.Duration) {
	if *p == 0 {
		*p = Duration(d)
	}
}

func (c *Config) check() error {
	if c.HFCPURL == "" || c.HFCPToken == "" {
		return errors.New("hfcp_url and HOMEWREN_BRIDGE_TOKEN (or HOMEWREN_BRIDGE_TOKEN_FILE) are required")
	}
	if len(c.Lines) == 0 {
		return errors.New("lines: at least one phone number is needed")
	}
	orDur(&c.CatchUpMaxAge, 72*time.Hour)
	if c.StateDir == "" {
		c.StateDir = "phone-state"
	}
	if c.Webhook.Listen != "" {
		if len(c.WebhookSecret) < 20 {
			return errors.New("webhook: HOMEWREN_PHONE_WEBHOOK_SECRET (20 characters or more, part of the address) is required")
		}
		if u, err := url.Parse(c.Webhook.PublicURL); err != nil || u.Scheme != "https" && !c.Fast {
			return errors.New("webhook: public_url is the https address that reaches listen")
		}
	}
	seen := map[string]bool{}
	for i := range c.Lines {
		l := &c.Lines[i]
		if !lineIDRE.MatchString(l.ID) || seen[l.ID] {
			return fmt.Errorf("line %q: an id is short, unique, and made of a-z, 0-9 and _", l.ID)
		}
		n, err := numbers.Parse(l.Number)
		if err != nil || seen[n] {
			return fmt.Errorf("line %s: number is a phone number, once each, such as +14155550100", l.ID)
		}
		l.Number, seen[l.ID], seen[n] = n, true, true
		if l.Label == "" {
			l.Label = numbers.Format(n)
		}
		p, ok := presets[l.Provider]
		if !ok {
			return fmt.Errorf("line %s: provider is telnyx, twilio, twilio-trunk, voipms or sip", l.ID)
		}
		orInt(&l.MaxCalls, 3)
		orInt(&l.MaxCallsPerDay, 50)
		orInt(&l.MaxMinutesPerDay, 300)
		orInt(&l.MaxMinutesInPerDay, 600)
		orInt(&l.MaxVoicemailMinutesPerDay, 60)
		orInt(&l.MaxTextsPerDay, 200)
		orInt(&l.MaxCallMinutes, 240)
		orDur(&l.Voicemail.After, 25*time.Second)
		orDur(&l.Voicemail.Max, 3*time.Minute)
		orDur(&l.Voicemail.Silence, 8*time.Second)
		// The server stops ringing after 45 s.
		if a := time.Duration(l.Voicemail.After); a < 0 || a > 40*time.Second {
			return fmt.Errorf("line %s: voicemail.after is at most 40s", l.ID)
		}
		if m := time.Duration(l.Voicemail.Max); m < 0 || m > 10*time.Minute {
			return fmt.Errorf("line %s: voicemail.max is at most 10m", l.ID)
		}
		if l.Cost == nil {
			cost := p.cost
			l.Cost = &cost
		}
		orDur(&l.Texts.Poll, p.poll)
		if l.Provider == "sip" {
			l.Texts.Off = true
		}
		if l.SIP.Off && l.Texts.Off {
			return fmt.Errorf("line %s: neither calls nor texts are on", l.ID)
		}
		if !l.SIP.Off {
			if l.SIP.Server == "" {
				l.SIP.Server = p.server
			}
			if l.SIP.Server == "" {
				return fmt.Errorf("line %s: sip.server is required for %s (see the README)", l.ID, l.Provider)
			}
			orDur(&l.SIP.Expires, p.expires)
			if !p.trunk && (l.SIP.User == "" || l.SIP.Password == "") {
				return fmt.Errorf("line %s: sip.user and HOMEWREN_PHONE_%s_SIP_PASSWORD (or …_FILE) are required", l.ID, strings.ToUpper(l.ID))
			}
			if p.trunk && l.SIP.Listen != "" && len(l.SIP.AllowFrom) == 0 {
				return fmt.Errorf("line %s: sip.listen needs sip.allow_from: the provider's addresses", l.ID)
			}
			if l.SIP.MediaRanges == nil {
				l.SIP.MediaRanges = p.media
			}
			if _, err := l.sip(); err != nil {
				return err
			}
		}
		if !l.Texts.Off {
			if l.Texts.Key == "" {
				return fmt.Errorf("line %s: HOMEWREN_PHONE_%s_API_KEY (or …_FILE) is required for texts; \"texts\": {\"off\": true} goes without", l.ID, strings.ToUpper(l.ID))
			}
			if l.Provider != "telnyx" && l.Texts.Account == "" {
				return fmt.Errorf("line %s: texts.account is required for %s", l.ID, l.Provider)
			}
			if c.Webhook.Listen != "" && l.Provider != "voipms" && l.Texts.WebhookKey == "" {
				return fmt.Errorf("line %s: HOMEWREN_PHONE_%s_WEBHOOK_KEY (or …_FILE) is required to check webhooks", l.ID, strings.ToUpper(l.ID))
			}
		}
	}
	return nil
}

func prefixes(ss []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range ss {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, err2 := netip.ParseAddr(s)
			if err2 != nil {
				return nil, err
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		out = append(out, p)
	}
	return out, nil
}

// sip is the line's sipline.Config.
func (l *LineConfig) sip() (sipline.Config, error) {
	s, bad := l.SIP, func(err error) (sipline.Config, error) {
		return sipline.Config{}, fmt.Errorf("line %s: sip: %w", l.ID, err)
	}
	c := sipline.Config{Name: l.ID, Number: l.Number, Server: s.Server, Domain: s.Domain, User: s.User, Password: s.Password,
		Trunk: presets[l.Provider].trunk, Transport: s.Transport, Plaintext: s.AllowUnencrypted, Expires: time.Duration(s.Expires), Listen: s.Listen, RootCAs: s.RootCAs}
	var err error
	if c.Media, err = prefixes(s.MediaRanges); err != nil {
		return bad(err)
	}
	if c.Signal, err = prefixes(s.AllowFrom); err != nil {
		return bad(err)
	}
	if s.RTPPorts != "" {
		if _, err := fmt.Sscanf(s.RTPPorts, "%d-%d", &c.RTPLow, &c.RTPHigh); err != nil || c.RTPLow < 1024 || c.RTPHigh > 65535 || c.RTPHigh < c.RTPLow {
			return bad(errors.New("rtp_ports is like 40000-40100"))
		}
	}
	if s.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(s.CertFile, s.KeyFile)
		if err != nil {
			return bad(err)
		}
		c.Cert = &cert
	}
	return c, nil
}

func (c *Config) hookPath(l *LineConfig) string { return "/hook/" + c.WebhookSecret + "/" + l.ID }

// provider makes the line's texting adapter.
func (c *Config) provider(l *LineConfig) (texts.Provider, error) {
	t := l.Texts
	switch l.Provider {
	case "telnyx":
		return texts.NewTelnyx(t.API, t.Key, t.WebhookKey, l.Number, c.HTTP)
	case "twilio", "twilio-trunk":
		user, hook := t.KeyID, ""
		if user == "" {
			user = t.Account
		}
		if c.Webhook.Listen != "" {
			hook = strings.TrimRight(c.Webhook.PublicURL, "/") + c.hookPath(l)
		}
		return texts.NewTwilio(t.API, t.Account, user, t.Key, t.WebhookKey, hook, t.Service, l.Number, c.HTTP), nil
	case "voipms":
		return texts.NewVoIPms(t.API, t.Account, t.Key, l.Number, c.HTTP), nil
	}
	return nil, fmt.Errorf("line %s: %s has no texts", l.ID, l.Provider)
}

// allowed says whether the line may reach a number, or why not.
func (l *LineConfig) allowed(number string, text bool) error {
	if numbers.IsEmergency(number) {
		return numbers.ErrEmergency
	}
	if numbers.Short(number) {
		if text {
			return nil
		}
		return errors.New("Short numbers like this one only take texts.")
	}
	if text && !numbers.Answerable(number) {
		return errors.New("This sender can't be answered by text.")
	}
	k := numbers.Classify(number)
	if k == numbers.Ordinary || k == numbers.International && l.AllowInternational || k == numbers.Premium && l.AllowPremium {
		return nil
	}
	for _, p := range l.AllowPrefixes { // "+44" opens Britain, not its paid numbers: those only by name
		if len(p) > 1 && strings.HasPrefix(number, p) && (k != numbers.Premium || numbers.Classify(p) == numbers.Premium) {
			return nil
		}
	}
	if k == numbers.Premium {
		return errors.New("Calls and texts to numbers like this one can cost a lot (paid services, satellite phones, numbers of no country), and this line isn't set to reach those.")
	}
	return errors.New("This line isn't set to reach other countries. (Some +1 numbers are in the Caribbean and cost much more.)")
}

// greeting is the line's voicemail greeting, beep not included.
func (l *LineConfig) greeting() ([]int16, error) {
	if l.Voicemail.Greeting == "" {
		return audio.Greeting(), nil
	}
	b, err := os.ReadFile(l.Voicemail.Greeting)
	if err != nil {
		return nil, err
	}
	return audio.ReadWAV(b)
}
