// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gateway is hcp-matrix's core. It runs its owner's ordinary Matrix
// account as a client device and connects their Matrix rooms to HCP portals
// through hcpd's Bridges profile (spec §10). A bridge has exactly one owner
// (§10.1): other household members in the owner's portals are relayed
// through the owner's account, labelled with their names (§10.6).
//
// Concurrency: every change, in either direction, runs under one mutex. A
// household's traffic is small, and this keeps the mapping simple and makes
// echo suppression exact.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"hcp-bridges/matrix/internal/hcp"
	"hcp-bridges/matrix/internal/mxid"
	"hcp-bridges/matrix/internal/secret"
	"hcp-bridges/matrix/internal/store"
)

// Net is the network name in origin.net (spec §10.1).
const Net = "matrix"

// Features are what the gateway carries to Matrix (spec §10.1): everything
// HCP's defaults name, read markers included.
var Features = []string{"edit", "delete", "reactions", "replies", "read", "files"}

// CryptoProvider adds end-to-end encryption to one account's client: it sets
// cli.Crypto so that sends to encrypted rooms are encrypted and encrypted
// events are decrypted and dispatched again as cleartext. A nil provider
// means the gateway has no encryption: encrypted rooms are reported, not
// bridged. See crypto_goolm.go and the README's encryption plan.
type CryptoProvider interface {
	Attach(ctx context.Context, cli *mautrix.Client, pickleKey []byte) (io.Closer, error)
}

// Config configures a Gateway.
type Config struct {
	DeviceName         string         // shown in the person's Matrix device list
	Homeserver         string         // client API URL for the owner's "login" command; "" discovers it from the user ID's server
	AllowedHomeservers []string       // hosts accounts may live on; empty allows any host not refused by hcpd
	Crypto             CryptoProvider // nil: no end-to-end encryption
	HTTPClient         *http.Client   // for Matrix requests (tests); nil uses mautrix's default
	SyncTimeout        time.Duration  // long-poll time for /sync and /events
	Log                *slog.Logger
}

// Gateway connects HCP and Matrix.
type Gateway struct {
	cfg      Config
	hcp      *hcp.Client
	st       *store.Store
	box      *secret.Box
	log      *slog.Logger
	mu       sync.Mutex       // every change in either direction
	idMu     sync.Mutex       // owner and botUser, set by Hello before anything else runs
	owner    string           // the owner's HCP address (GET /bridge)
	botUser  string           // the bridge's own user, *matrix/<owner>
	acct     *account         // the owner's Matrix account, once loaded
	botChats map[string]bool  // conversation → it is the owner's chat with botUser
	blocked  *hcp.BlockedList // hcpd's third-party list (spec §5.4)
}

type account struct {
	addr   string
	cli    *mautrix.Client
	syncer *mautrix.DefaultSyncer
	crypto io.Closer
	synced bool // a /sync has succeeded since loading (logged once)
}

// New makes a Gateway. Call Hello, then LoadAccounts, before syncing.
func New(cfg Config, h *hcp.Client, st *store.Store, box *secret.Box) *Gateway {
	if cfg.DeviceName == "" {
		cfg.DeviceName = "HCP gateway"
	}
	if cfg.SyncTimeout == 0 {
		cfg.SyncTimeout = 30 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Gateway{cfg: cfg, hcp: h, st: st, box: box, log: cfg.Log, botChats: map[string]bool{}}
}

// Hello learns the bridge's own registration (GET /bridge): its owner, its
// own user and its device. It checks that the token belongs to a Matrix
// bridge and declares what the gateway carries (PATCH /bridge): its
// features, and that it relays other household members' messages labelled
// (relays_household, §10.6).
func (g *Gateway) Hello(ctx context.Context) (*hcp.Bridge, error) {
	b, err := g.hcp.Self(ctx)
	if err != nil {
		return nil, err
	}
	if b.Net != Net {
		return nil, fmt.Errorf("this HCP bridge is registered for %q, not %q", b.Net, Net)
	}
	if b.Owner == "" {
		return nil, errors.New("this HCP bridge has no owner: an admin must name one (PATCH /admin/bridges/{id} {owner})")
	}
	g.idMu.Lock()
	g.owner, g.botUser = hcp.Bare(b.Owner), hcp.Bare(b.User)
	g.idMu.Unlock()
	if !equalStrings(b.Features, Features) || !b.RelaysHousehold {
		if b, err = g.hcp.Declare(ctx, Features, true); err != nil {
			return nil, fmt.Errorf("declaring features: %w", err)
		}
	}
	if b.Device != "" {
		err = g.st.Update(func(d *store.Data) error { d.BridgeDevice = b.Device; return nil })
	}
	g.st.View(func(d *store.Data) {
		for addr := range d.Accounts {
			if addr != g.owner {
				g.log.Warn("ignoring a stored Matrix account that isn't the bridge owner's", "addr", addr, "owner", g.owner)
			}
		}
	})
	return b, err
}

// Owner returns the owner's HCP address, known after Hello.
func (g *Gateway) Owner() string {
	g.idMu.Lock()
	defer g.idMu.Unlock()
	return g.owner
}

// LoadRefused fetches hcpd's third-party list, which decides where
// accounts may live (see hostRefused).
func (g *Gateway) LoadRefused(ctx context.Context) error {
	l, err := g.hcp.BlockedHosts(ctx)
	if err != nil {
		return err
	}
	g.blocked = l
	return nil
}

// hostRefused returns the list entry that keeps an account off host, or
// nil. A refused host is allowed only when it is run by one company whose
// chats are end-to-end encrypted (level middleman, platforms-e2ee: the
// owner's rule of 2026-12-15 puts matrix.org there, with Signal). Every
// other refused host (non-E2EE platforms, big tech, level compromised) and
// any entry whose category the list doesn't describe stays refused (fail
// closed). Each matching entry counts, the host's own and its parents', so
// an admin's stricter entry for a subdomain wins.
func (g *Gateway) hostRefused(host string) *hcp.BlockedHost {
	if g.blocked == nil {
		return &hcp.BlockedHost{Host: host, Category: "unknown", Action: "refuse"} // no list: fail closed
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for i, e := range g.blocked.Hosts {
		h := strings.ToLower(e.Host)
		if host != h && !strings.HasSuffix(host, "."+h) {
			continue
		}
		c, known := g.blocked.Categories[e.Category]
		switch {
		case !known:
			return &g.blocked.Hosts[i]
		case e.Action != "refuse" && c.Action != "refuse":
			continue // warned (a tunnel, cloud hosting): shown by hcpd, not refused
		case e.Level == "middleman" && c.Level == "middleman" && c.Action == "refuse":
			continue // one company, end-to-end encrypted: amber, allowed
		default:
			return &g.blocked.Hosts[i]
		}
	}
	return nil
}

// checkHomeserver applies the gateway's rules for where accounts may live.
func (g *Gateway) checkHomeserver(hsURL, userID string) error {
	u, err := url.Parse(hsURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("homeserver URL %q is not valid", hsURL)
	}
	host := u.Hostname()
	server := mxid.Server(userID)
	if sh, _, err := net.SplitHostPort(server); err == nil {
		server = sh
	}
	for _, h := range []string{host, server} {
		if h == "" {
			continue
		}
		if e := g.hostRefused(h); e != nil {
			return fmt.Errorf("%s is on HCP's refused list as %s (%s, spec §5.4): an account there would show that company everything", h, e.Host, e.Category)
		}
	}
	if len(g.cfg.AllowedHomeservers) > 0 {
		for _, a := range g.cfg.AllowedHomeservers {
			if strings.EqualFold(a, host) {
				return nil
			}
		}
		return fmt.Errorf("homeserver %s is not in HCPM_ALLOWED_HOMESERVERS", host)
	}
	return nil
}

func (g *Gateway) newClient(hsURL string, userID id.UserID, token string) (*mautrix.Client, error) {
	cli, err := mautrix.NewClient(hsURL, userID, token)
	if err != nil {
		return nil, err
	}
	if g.cfg.HTTPClient != nil {
		cli.Client = g.cfg.HTTPClient
	}
	cli.UserAgent = "hcp-matrix/0.1"
	return cli, nil
}

func randomPassword() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Register creates a new Matrix account for the owner with a registration
// token, using their HCP username as the localpart. The random password is
// discarded: the gateway's device token is the account's only credential,
// so keep the store and HCPM_SECRET_KEY backed up.
func (g *Gateway) Register(ctx context.Context, hsURL, regToken string) (*store.Account, error) {
	addr := g.Owner()
	if addr == "" {
		return nil, errNoOwner
	}
	if err := g.checkHomeserver(hsURL, ""); err != nil {
		return nil, err
	}
	cli, err := g.newClient(hsURL, "", "")
	if err != nil {
		return nil, err
	}
	req := &mautrix.ReqRegister[any]{Username: addr, Password: randomPassword(), InitialDeviceDisplayName: g.cfg.DeviceName}
	var resp *mautrix.RespRegister
	for step := 0; step < 4; step++ {
		var uia *mautrix.RespUserInteractive
		resp, uia, err = cli.Register(ctx, req)
		if err == nil && resp != nil {
			break
		}
		if uia == nil {
			return nil, fmt.Errorf("register: %w", err)
		}
		stage := nextStage(uia)
		switch stage {
		case "m.login.registration_token":
			req.Auth = map[string]any{"type": stage, "token": regToken, "session": uia.Session}
		case "m.login.dummy":
			req.Auth = map[string]any{"type": stage, "session": uia.Session}
		default:
			return nil, fmt.Errorf("register: the server wants %q, which the gateway can't do", stage)
		}
	}
	if resp == nil {
		return nil, errors.New("register: too many steps")
	}
	return g.saveAccount(hsURL, string(resp.UserID), string(resp.DeviceID), resp.AccessToken)
}

// errNoOwner: Hello hasn't run, so the gateway doesn't know its owner.
var errNoOwner = errors.New("the bridge's owner isn't known yet (GET /bridge)")

// nextStage picks the first unfinished stage of a flow the gateway can do.
func nextStage(uia *mautrix.RespUserInteractive) string {
	done := map[string]bool{}
	for _, c := range uia.Completed {
		done[c] = true
	}
	for _, f := range uia.Flows {
		ok := true
		for _, s := range f.Stages {
			if s != "m.login.registration_token" && s != "m.login.dummy" {
				ok = false
			}
		}
		if !ok {
			continue
		}
		for _, s := range f.Stages {
			if !done[string(s)] {
				return string(s)
			}
		}
	}
	if len(uia.Flows) > 0 && len(uia.Flows[0].Stages) > 0 {
		return string(uia.Flows[0].Stages[0])
	}
	return ""
}

// Login links the owner's existing Matrix account by logging in as a new
// device, replacing any account stored before. The password is used once
// and never stored.
func (g *Gateway) Login(ctx context.Context, hsURL, userID, password string) (*store.Account, error) {
	if g.Owner() == "" {
		return nil, errNoOwner
	}
	if err := g.checkHomeserver(hsURL, userID); err != nil {
		return nil, err
	}
	cli, err := g.newClient(hsURL, "", "")
	if err != nil {
		return nil, err
	}
	resp, err := cli.Login(ctx, &mautrix.ReqLogin{
		Type:                     mautrix.AuthTypePassword,
		Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: userID},
		Password:                 password,
		InitialDeviceDisplayName: g.cfg.DeviceName,
	})
	if err != nil {
		return nil, fmt.Errorf("login: %w", err)
	}
	return g.saveAccount(hsURL, string(resp.UserID), string(resp.DeviceID), resp.AccessToken)
}

// saveAccount stores the owner's account, its token sealed and bound to the
// owner's address.
func (g *Gateway) saveAccount(hsURL, userID, deviceID, token string) (*store.Account, error) {
	addr := g.Owner()
	a := &store.Account{
		Addr: addr, UserID: userID, DeviceID: deviceID, Homeserver: hsURL,
		Token: g.box.Seal("token:"+addr, token), Created: time.Now().Unix(),
	}
	err := g.st.Update(func(d *store.Data) error { d.PutAccount(a); return nil })
	return a, err
}

// LoadAccounts starts a client for the owner's stored account, if there is
// one. Accounts stored for anyone else (from the time the gateway ran one per
// household member) stay in the store, unused.
func (g *Gateway) LoadAccounts(ctx context.Context) error {
	owner := g.Owner()
	if owner == "" {
		return errNoOwner
	}
	var sa *store.Account
	g.st.View(func(d *store.Data) {
		if a := d.Accounts[owner]; a != nil {
			c := *a
			sa = &c
		}
	})
	if sa == nil {
		g.log.Info("no Matrix account yet: the owner can send \"login\" to the bridge", "owner", owner)
		return nil
	}
	a, err := g.loadAccount(ctx, *sa)
	if err != nil {
		g.log.Error("loading Matrix account", "addr", sa.Addr, "err", err)
		return nil
	}
	g.mu.Lock()
	g.acct = a
	g.mu.Unlock()
	return nil
}

// loadAccount starts a client for a stored account. The caller makes it the
// gateway's account.
func (g *Gateway) loadAccount(ctx context.Context, sa store.Account) (*account, error) {
	token, err := g.box.Open("token:"+sa.Addr, sa.Token)
	if err != nil {
		return nil, err
	}
	cli, err := g.newClient(sa.Homeserver, id.UserID(sa.UserID), token)
	if err != nil {
		return nil, err
	}
	cli.DeviceID = id.DeviceID(sa.DeviceID)
	cli.StateStore = mautrix.NewMemoryStateStore()
	syncer, ok := cli.Syncer.(*mautrix.DefaultSyncer)
	if !ok {
		return nil, errors.New("unexpected syncer")
	}
	a := &account{addr: sa.Addr, cli: cli, syncer: syncer}
	syncer.OnEvent(cli.StateStoreSyncHandler)
	if g.cfg.Crypto != nil {
		c, err := g.cfg.Crypto.Attach(ctx, cli, g.box.Derive("crypto-pickle")) // one pickle key for the shared crypto DB, as mautrix requires
		if err != nil {
			return nil, fmt.Errorf("encryption: %w", err)
		}
		a.crypto = c
	}
	syncer.OnEvent(g.onMatrixEvent(a))
	g.log.Info("Matrix account loaded", "addr", sa.Addr, "user", sa.UserID, "device", sa.DeviceID, "encryption", a.crypto != nil)
	return a, nil
}

// Close stops the crypto machine.
func (g *Gateway) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.acct != nil && g.acct.crypto != nil {
		g.acct.crypto.Close()
	}
}

// ownerAcct returns the owner's Matrix account if it is loaded and healthy
// (Matrix hasn't signed it out). Callers hold g.mu.
func (g *Gateway) ownerAcct() *account {
	a := g.acct
	if a == nil {
		return nil
	}
	ok := false
	g.st.View(func(d *store.Data) {
		sa := d.Accounts[a.addr]
		ok = sa != nil && sa.Problem == ""
	})
	if !ok {
		return nil
	}
	return a
}

// isGhost reports whether addr is a bridged Matrix user (matrix/…).
func isGhost(addr string) bool { return mxid.IsAddr(addr) }

// syncRun collects handler errors during one /sync response.
type syncRun struct{ err error }

type runKey struct{}

func record(ctx context.Context, err error) {
	if run, ok := ctx.Value(runKey{}).(*syncRun); ok && run.err == nil {
		run.err = err
	}
}

// initialFilter keeps a first /sync small: one timeline event per room.
const initialFilter = `{"room":{"timeline":{"limit":1}}}`

// errNoAccount: the owner hasn't logged in to Matrix (or Matrix signed the
// device out), so there is nothing to sync.
var errNoAccount = errors.New("the owner has no working Matrix account")

// SyncOnce runs one /sync for the owner's account and handles what it
// returns. The sync token is saved only if every handler succeeded (or
// failed permanently), so a transient failure replays the batch; replays are
// safe because every write is keyed by the Matrix event ID.
func (g *Gateway) SyncOnce(ctx context.Context, timeout time.Duration) error {
	g.mu.Lock()
	a := g.ownerAcct()
	g.mu.Unlock()
	if a == nil {
		return errNoAccount
	}
	addr := a.addr
	var since string
	g.st.View(func(d *store.Data) {
		if sa := d.Accounts[addr]; sa != nil {
			since = sa.NextBatch
		}
	})
	filter := ""
	if since == "" {
		filter = initialFilter
	}
	resp, err := a.cli.SyncRequest(ctx, int(timeout.Milliseconds()), since, filter, false, event.PresenceOffline)
	if err != nil {
		if errors.Is(err, mautrix.MUnknownToken) {
			_ = g.st.Update(func(d *store.Data) error {
				if sa := d.Accounts[addr]; sa != nil && sa.DeviceID == a.cli.DeviceID.String() {
					sa.Problem = "Matrix signed this device out; send \"login\" to the bridge again"
				}
				return nil
			})
		}
		return err
	}
	run := &syncRun{}
	if err := a.syncer.ProcessResponse(context.WithValue(ctx, runKey{}, run), resp, since); err != nil {
		return err
	}
	if run.err != nil {
		return run.err
	}
	if err := g.onInvites(ctx, a, resp); err != nil {
		return err
	}
	if err := g.st.Update(func(d *store.Data) error {
		if sa := d.Accounts[addr]; sa != nil {
			sa.NextBatch = resp.NextBatch
		}
		return nil
	}); err != nil {
		return err
	}
	if !a.synced { // only this account's sync loop touches it
		a.synced = true
		g.log.Info("Matrix /sync working", "addr", addr, "joined_rooms", len(resp.Rooms.Join), "invites", len(resp.Rooms.Invite))
	}
	return nil
}

// PollHCP reads one batch of hcpd's event feed and relays it to Matrix.
func (g *Gateway) PollHCP(ctx context.Context, timeout int) error {
	var cursor int64
	var started bool
	g.st.View(func(d *store.Data) { cursor, started = d.Cursor, d.Started })
	if !started {
		// A new gateway starts at the current position, not at seq 0 (spec §8).
		seq, err := g.hcp.SyncSeq(ctx)
		if err != nil {
			return err
		}
		cursor = seq
		if err := g.st.Update(func(d *store.Data) error { d.Cursor, d.Started = seq, true; return nil }); err != nil {
			return err
		}
	}
	events, next, err := g.hcp.Events(ctx, cursor, timeout)
	if err != nil {
		return err
	}
	// The position is saved once per batch, not per event: each save
	// rewrites the whole store, and under load that was most of the
	// gateway's time. A transient error saves the events done so far first.
	// A crash in the middle of a batch replays it from its start, which is
	// safe because every write is keyed (message ID, feed seq); the one
	// visible effect is that a replayed msg.edited whose echo was already
	// taken can send Matrix an identical m.replace again (txn "hcp.e.<seq>",
	// which homeservers normally de-duplicate).
	done := cursor
	save := func() error {
		if done == cursor {
			return nil
		}
		c := done
		return g.st.Update(func(d *store.Data) error { d.Cursor = c; return nil })
	}
	for _, ev := range events {
		if err := g.handleHCP(ctx, ev); err != nil {
			if transient(err) {
				if serr := save(); serr != nil {
					return serr
				}
				return err
			}
			g.log.Warn("relaying an HCP event failed", "seq", ev.Seq, "type", ev.Type, "err", err)
		}
		done = ev.Seq
	}
	if len(events) == 0 && next > done {
		done = next
	}
	return save()
}

// Run syncs the owner's Matrix account and the HCP feed until ctx ends. The
// Matrix side waits while there is no account; the owner's "login" command
// starts it.
func (g *Gateway) Run(ctx context.Context) error {
	if _, err := g.Hello(ctx); err != nil {
		return fmt.Errorf("hcp: %w", err)
	}
	if err := g.ResumePending(ctx); err != nil {
		g.log.Warn("answering invitations left from before", "err", err)
	}
	var wg sync.WaitGroup
	loop := func(name string, step func() error) {
		defer wg.Done()
		backoff := time.Second
		for ctx.Err() == nil {
			if err := step(); err != nil {
				if ctx.Err() != nil {
					return
				}
				if errors.Is(err, errNoAccount) {
					select {
					case <-time.After(time.Second):
					case <-ctx.Done():
						return
					}
					continue
				}
				g.log.Warn("sync failed; retrying", "loop", name, "err", err, "in", backoff)
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return
				}
				backoff = min(backoff*2, 5*time.Minute)
				continue
			}
			backoff = time.Second
		}
	}
	wg.Add(2)
	go loop("matrix", func() error { return g.SyncOnce(ctx, g.cfg.SyncTimeout) })
	go loop("hcp", func() error { return g.PollHCP(ctx, int(g.cfg.SyncTimeout.Seconds())) })
	wg.Wait()
	return ctx.Err()
}

// transient reports whether an error may go away on retry.
func transient(err error) bool {
	var he *hcp.Error
	if errors.As(err, &he) {
		return he.Transient()
	}
	var me mautrix.HTTPError
	if errors.As(err, &me) {
		if me.Response == nil {
			return true
		}
		return me.Response.StatusCode == http.StatusTooManyRequests || me.Response.StatusCode >= 500
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF)
}

func shortHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ghostUserID finds the Matrix user ID of a bridged user's address.
func ghostUserID(d *store.Data, addr string) string {
	if gh := d.GhostByAddr(addr); gh != nil {
		return gh.UserID
	}
	return ""
}

// matrixID returns the Matrix user ID behind an HCP member address: a
// bridged user's, or the owner's own account.
func (g *Gateway) matrixID(d *store.Data, addr string) string {
	if isGhost(addr) {
		return ghostUserID(d, addr)
	}
	if addr == g.owner {
		if sa := d.Accounts[addr]; sa != nil {
			return sa.UserID
		}
	}
	return ""
}

// refreshServers recomputes and reports a portal's Matrix servers (§10.4).
// Callers hold g.mu.
func (g *Gateway) refreshServers(ctx context.Context, p *store.Portal) error {
	set := map[string]bool{}
	g.st.View(func(d *store.Data) {
		// The owner's own homeserver always counts, joined yet or not: a
		// one-company server holding the account is in the path (§10.7).
		if sa := d.Accounts[p.Owner]; sa != nil {
			set[serverHost(mxid.Server(sa.UserID))] = true
		}
		for addr := range p.Members {
			if uid := g.matrixID(d, addr); uid != "" {
				set[serverHost(mxid.Server(uid))] = true
			}
		}
	})
	delete(set, "")
	servers := make([]string, 0, len(set))
	for s := range set {
		servers = append(servers, s)
	}
	sortStrings(servers)
	enc := p.Encrypted
	if equalStrings(servers, p.Servers) && p.ReportedEncrypted != nil && *p.ReportedEncrypted == enc {
		return nil
	}
	if _, err := g.hcp.PutServers(ctx, p.ConvID, servers, enc); err != nil {
		return err
	}
	return g.st.Update(func(d *store.Data) error { p.Servers, p.ReportedEncrypted = servers, &enc; return nil })
}

// serverHost is a Matrix server name without its port: the lock names
// hosts (spec §10.7).
func serverHost(server string) string {
	if h, _, err := net.SplitHostPort(server); err == nil {
		return strings.Trim(h, "[]")
	}
	return server
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
