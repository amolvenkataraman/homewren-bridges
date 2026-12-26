// SPDX-License-Identifier: AGPL-3.0-or-later

// Package bridge relays between Discord and one HFCP owner's portals (spec
// §10): linked text channels are group portals, DMs with the bot are direct
// portals. Discord users become bridged users discord/<id>, "Name
// (Discord)"; HFCP people reach a channel through its webhook under their
// own name, and a DM as the bot (the owner plain, anyone else labelled);
// edits, deletes, replies, reactions and files cross both ways.
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/hfcp"
	"homewren-bridges/discord/state"
)

// Net is the bridge's network name in HFCP.
const Net = "discord"

const defaultWebhookName = "HFCP bridge"

// Features are what this bridge carries (spec §10.1). Discord has no read
// receipts, so `read` is not among them.
var Features = []string{"edit", "delete", "reactions", "replies", "files"}

// Link is a channel to bridge, from the config file. Its portal belongs to
// the bridge's owner.
type Link struct {
	Channel string `json:"channel"`
	Owner   string `json:"owner,omitempty"` // old format: ignored (the bridge's owner owns every portal)
}

// Config is the bridge's configuration file, plus tokens from the environment.
type Config struct {
	HFCPURL        string   `json:"hfcp_url"`        // the API base, such as https://chat.home.example/v1
	DiscordAPI     string   `json:"discord_api"`     // default https://discord.com/api/v10
	DiscordGateway string   `json:"discord_gateway"` // default: ask Discord
	DiscordCDN     []string `json:"discord_cdn"`     // origins files may be fetched from
	State          string   `json:"state"`           // the mapping file
	Links          []Link   `json:"links"`
	Admins         []string `json:"admins,omitempty"` // old format: ignored (only the owner gives commands)
	MaxFileBytes   int64    `json:"max_file_bytes"`   // per file, both ways (default 10 MiB, Discord's limit)
	WebhookName    string   `json:"webhook_name"`     // default "HFCP bridge"
	// The catch-up after missed events brings over at most this much: the
	// messages of the last CatchUpMaxAge (default 72h), at most
	// CatchUpMaxMessages per channel (default 1000), newest kept.
	CatchUpMaxAge      Duration `json:"catchup_max_age"`
	CatchUpMaxMessages int      `json:"catchup_max_messages"`

	HFCPToken    string `json:"-"` // HOMEWREN_BRIDGE_TOKEN, or the file HOMEWREN_BRIDGE_TOKEN_FILE names
	DiscordToken string `json:"-"` // DISCORD_BOT_TOKEN, or the file DISCORD_BOT_TOKEN_FILE names

	// For tests.
	HTTP       *http.Client  `json:"-"`
	MinBackoff time.Duration `json:"-"`
}

// LoadConfig reads the JSON file and the two tokens from the environment
// (HOMEWREN_BRIDGE_TOKEN and DISCORD_BOT_TOKEN, or files named by
// HOMEWREN_BRIDGE_TOKEN_FILE and DISCORD_BOT_TOKEN_FILE).
func LoadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := renamed(path, b); err != nil {
		return c, err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	// Files from the address-range model (spec §10.9) still load.
	if len(c.Admins) > 0 {
		log.Printf("%s: ignoring \"admins\": the bridge now serves only its owner", path)
		c.Admins = nil
	}
	for i, l := range c.Links {
		if l.Owner != "" {
			log.Printf("%s: ignoring \"owner\" of link %s: the bridge's owner owns every portal", path, l.Channel)
			c.Links[i].Owner = ""
		}
	}
	if c.HFCPToken, err = secret("HOMEWREN_BRIDGE_TOKEN"); err != nil {
		return c, err
	}
	if c.DiscordToken, err = secret("DISCORD_BOT_TOKEN"); err != nil {
		return c, err
	}
	return c, c.check()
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
	for _, k := range []string{"BRIDGE_TOKEN", "BRIDGE_TOKEN_FILE"} {
		if os.Getenv("HCP_"+k) != "" {
			out = append(out, "HCP_"+k+" is now HOMEWREN_"+k)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return errors.New("renamed settings: " + strings.Join(out, ", "))
}

// secret reads a token from the environment: NAME itself, or the file
// NAME_FILE names (a systemd credential, say: %d/name). Setting both is an
// error, and so is a named file that can't be read or is empty: a token
// file never falls back to anything.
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

// Duration is a time.Duration written as a string in JSON ("72h", "90m").
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("a duration is a string such as \"72h\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (c *Config) check() error {
	if c.HFCPURL == "" || c.HFCPToken == "" || c.DiscordToken == "" {
		return errors.New("hfcp_url, HOMEWREN_BRIDGE_TOKEN (or HOMEWREN_BRIDGE_TOKEN_FILE) and DISCORD_BOT_TOKEN (or DISCORD_BOT_TOKEN_FILE) are required")
	}
	if c.CatchUpMaxAge < 0 || c.CatchUpMaxMessages < 0 {
		return errors.New("catchup_max_age and catchup_max_messages can't be negative")
	}
	if c.CatchUpMaxAge == 0 {
		c.CatchUpMaxAge = Duration(72 * time.Hour)
	}
	if c.CatchUpMaxMessages == 0 {
		c.CatchUpMaxMessages = 1000
	}
	if c.State == "" {
		c.State = "discord-state.json"
	}
	if c.MaxFileBytes <= 0 {
		c.MaxFileBytes = 10 << 20
	}
	if c.WebhookName == "" {
		c.WebhookName = defaultWebhookName
	}
	if c.DiscordAPI == "" {
		c.DiscordAPI = discordapi.DefaultAPI
	}
	if len(c.DiscordCDN) == 0 {
		c.DiscordCDN = []string{"https://cdn.discordapp.com", "https://media.discordapp.net"}
	}
	return nil
}

// Bridge is one running bridge.
type Bridge struct {
	cfg  Config
	hfcp *hfcp.Client
	dc   *discordapi.REST
	gw   *discordapi.Gateway
	st   *state.Store
	log  *log.Logger
	self hfcp.Bridge

	mu       sync.Mutex
	botID    string                        // the bot's Discord user id, from READY
	guilds   map[string]bool               // servers the bot is in
	channels map[string]discordapi.Channel // text channels the bot can see
	convs    map[string]*hfcp.Conversation // HFCP conversations, cached
	ready    chan struct{}

	catchUpReq chan struct{} // a catch-up is wanted (after an outage)
	waits      atomic.Int64  // transient failures persist waited out

	pres presences // Discord people's presence (presence.go)
}

// New prepares a bridge; Run starts it.
func New(cfg Config, logger *log.Logger) (*Bridge, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	st, err := state.Open(cfg.State)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = log.Default()
	}
	rest := &discordapi.REST{Base: cfg.DiscordAPI, Token: cfg.DiscordToken, HTTP: cfg.HTTP, RetryWait: cfg.MinBackoff}
	gw := discordapi.NewGateway(rest, discordapi.BridgeIntents)
	gw.Optional = discordapi.IntentGuildPresences // presence.go
	gw.URL, gw.Log, gw.MinBackoff = cfg.DiscordGateway, logger, cfg.MinBackoff
	b := &Bridge{
		cfg: cfg, st: st, log: logger, dc: rest, gw: gw,
		hfcp:     &hfcp.Client{Base: hfcp.TrimSlash(cfg.HFCPURL), Token: cfg.HFCPToken, HTTP: cfg.HTTP},
		guilds:   map[string]bool{},
		channels: map[string]discordapi.Channel{},
		convs:    map[string]*hfcp.Conversation{},
		ready:    make(chan struct{}),

		catchUpReq: make(chan struct{}, 1),
		pres:       newPresences(),
	}
	b.hfcp.OnLost = b.presenceAgain // homewren may have restarted, and it keeps presence in memory only
	return b, nil
}

// Close releases the state without running (Run closes it itself).
func (b *Bridge) Close() error { return b.st.Close() }

// Gateway exposes the Discord session (tests read its counters).
func (b *Bridge) Gateway() *discordapi.Gateway { return b.gw }

// State exposes the mapping table.
func (b *Bridge) State() *state.Store { return b.st }

// Run bridges until ctx ends or something fatal happens. If homewren isn't up
// yet (or answers with a server error), it waits for it, trying again with
// backoff; a refused token or a wrong registration ends it at once.
//
// Run closes the state (releasing its lock) when it returns, after its
// goroutines have stopped; a Bridge runs once.
func (b *Bridge) Run(ctx context.Context) error {
	defer b.st.Close()
	min := b.minBackoff()
	for backoff := min; ; {
		err := b.hello(ctx)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !transient(err) {
			return err
		}
		b.log.Printf("waiting for homewren: %v; trying again in %v", err, backoff)
		if sleepCtx(ctx, backoff) != nil {
			return ctx.Err()
		}
		if backoff *= 2; backoff > 60*min {
			backoff = 60 * min
		}
	}
	b.markLinked()
	var wg sync.WaitGroup
	defer wg.Wait() // after cancel, before closing the state
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 5)
	spawn := func(f func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- f(ctx)
		}()
	}
	spawn(b.pruneLoop)
	spawn(b.gw.Run)
	spawn(b.discordLoop)
	spawn(b.presenceLoop)

	select {
	case <-b.ready:
	case err := <-errs:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
	for _, l := range b.cfg.Links {
		if _, err := b.link(ctx, l.Channel, ""); err != nil {
			b.log.Printf("link %s: %v", l.Channel, err)
		}
	}
	spawn(b.hfcpLoop)
	err := <-errs
	cancel()
	return err
}

// pruneLoop caps the mapping table (state.Prune): at start, then daily.
func (b *Bridge) pruneLoop(ctx context.Context) error {
	for {
		if n, err := b.st.Prune(time.Now()); err != nil {
			b.log.Printf("pruning the mapping table: %v", err)
		} else if n > 0 {
			b.log.Printf("pruned %d old message mappings", n)
		}
		if sleepCtx(ctx, 24*time.Hour) != nil {
			return ctx.Err()
		}
	}
}

// hello checks the bridge's registration with homewren, declares what it
// carries and, the first time, starts the event cursor at now.
func (b *Bridge) hello(ctx context.Context) error {
	if err := b.hfcp.Do(ctx, "GET", "/bridge", "", nil, &b.self); err != nil {
		return fmt.Errorf("hfcp: %w", err)
	}
	if b.self.Net != Net {
		return fmt.Errorf("this HFCP bridge is registered for %q, not %q", b.self.Net, Net)
	}
	if b.self.Owner == "" {
		return errors.New("this HFCP bridge has no owner yet: an admin must name one (PATCH /admin/bridges/{id} {owner})")
	}
	// Other household members in the owner's channels are relayed under
	// their own names (webhook usernames; a name prefix in DMs), §10.6.
	if err := b.hfcp.Do(ctx, "PATCH", "/bridge", "", map[string]any{"features": Features, "relays_household": true}, &b.self); err != nil {
		return fmt.Errorf("hfcp: declaring features: %w", err)
	}
	if b.st.Cursor() == 0 {
		// Start from now: the bridge relays what's new, not the past.
		var s struct {
			Seq int64 `json:"seq"`
		}
		if err := b.hfcp.Do(ctx, "GET", "/sync?limit=1", "", nil, &s); err != nil {
			return fmt.Errorf("hfcp: %w", err)
		}
		if err := b.st.SetCursor(s.Seq); err != nil {
			return err
		}
	}
	return nil
}

// errNotText: only a server's text channels become group portals.
var errNotText = errors.New("only a server's text channels can be linked")

// link makes (or finds) the group portal for a server text channel, owned
// by the bridge's owner, and the channel's webhook. open is the bridge.open
// it answers, if any.
func (b *Bridge) link(ctx context.Context, channel, open string) (*state.Portal, error) {
	if p := b.st.Portal(channel); p != nil && !p.DM {
		return p, nil
	}
	ch, err := b.dc.Channel(ctx, channel)
	if err != nil {
		return nil, fmt.Errorf("discord channel %s: %w", channel, err)
	}
	if !ch.GuildText() {
		return nil, errNotText
	}
	title := "#" + ch.Name
	var conv hfcp.Conversation
	body := map[string]any{"type": "group", "title": title, "members": []string{}, "remote_id": channel}
	if open != "" {
		body["open"] = open
	}
	err = b.hfcp.Do(ctx, "POST", "/bridge/conversations", "", body, &conv)
	if err != nil {
		return nil, err
	}
	p := state.Portal{Channel: channel, Guild: ch.GuildID, Name: ch.Name, Conv: conv.ID, Linked: discordapi.SnowflakeAt(time.Now())}
	if wh, err := b.webhook(ctx, channel); err != nil {
		b.log.Printf("no webhook for #%s (%v): HFCP messages will be posted by the bot, prefixed with names", ch.Name, err)
	} else {
		p.WebhookID, p.WebhookToken = wh.ID, wh.Token
	}
	b.mu.Lock()
	b.convs[conv.ID] = &conv
	b.mu.Unlock()
	return &p, b.st.PutPortal(p)
}

// oldWebhookName is what webhook_name's default was: webhooks made then
// still have it.
const oldWebhookName = "HCP bridge"

// webhook finds the bridge's webhook in a channel, or makes one
// (the bot needs Manage Webhooks).
func (b *Bridge) webhook(ctx context.Context, channel string) (discordapi.Webhook, error) {
	whs, err := b.dc.Webhooks(ctx, channel)
	if err == nil {
		b.mu.Lock()
		bot := b.botID
		b.mu.Unlock()
		for _, w := range whs {
			ours := w.Name == b.cfg.WebhookName || w.Name == oldWebhookName && b.cfg.WebhookName == defaultWebhookName
			if ours && w.Token != "" && w.User != nil && w.User.ID == bot {
				return w, nil
			}
		}
	}
	return b.dc.CreateWebhook(ctx, channel, b.cfg.WebhookName)
}

func (b *Bridge) unlink(channel string) error { return b.st.RemovePortal(channel) }

// conv returns a conversation, from the cache or the server.
func (b *Bridge) conv(ctx context.Context, id string) (*hfcp.Conversation, error) {
	b.mu.Lock()
	c := b.convs[id]
	b.mu.Unlock()
	if c != nil {
		return c, nil
	}
	c = &hfcp.Conversation{}
	if err := b.hfcp.Do(ctx, "GET", "/conversations/"+url.PathEscape(id), "", nil, c); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.convs[id] = c
	b.mu.Unlock()
	return c, nil
}

func (b *Bridge) forgetConv(id string) {
	b.mu.Lock()
	delete(b.convs, id)
	b.mu.Unlock()
}

// addr is the bridged user for a Discord user id (spec §10.3).
func addr(discordID string) string { return Net + "/" + discordID }

// ours reports whether an HFCP address is one the bridge drives: its own
// user or a bridged user of its net.
func (b *Bridge) ours(a string) bool {
	a = strings.ToLower(a)
	return strings.HasPrefix(a, Net+"/") || a == strings.ToLower(b.self.User)
}

// owner reports whether an address is the bridge's owner.
func (b *Bridge) owner(a string) bool { return a != "" && strings.EqualFold(a, b.self.Owner) }

// allowedCDN reports whether a Discord file URL may be fetched.
func (b *Bridge) allowedCDN(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	for _, o := range b.cfg.DiscordCDN {
		if c, err := url.Parse(o); err == nil && c.Scheme == u.Scheme && c.Host == u.Host {
			return true
		}
	}
	return false
}
