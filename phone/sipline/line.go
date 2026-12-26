// SPDX-License-Identifier: AGPL-3.0-or-later

// Package sipline makes and takes calls through a SIP provider. A line
// normally registers with the provider over TLS and keeps that one
// connection open, so incoming calls arrive on it and nothing has to be
// reachable from the internet: no open port, no STUN, no TURN. A trunk
// (no registration) can call out the same way; taking calls on one needs a
// listening address.
package sipline

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"homewren-bridges/phone/audio"
	"homewren-bridges/phone/numbers"
)

// Config is one line's SIP settings.
type Config struct {
	Name            string // for the log
	Number          string // E.164: what we call from and are called on
	Server          string // host[:port] of the provider
	Domain          string // the SIP domain, when it isn't Server's host
	User            string
	Password        string
	Trunk           bool   // don't register
	Transport       string // tls (default), tcp or udp
	Plaintext       bool   // allow calls whose audio isn't encrypted
	Expires         time.Duration
	Media           []netip.Prefix // where the provider's audio comes from, besides its SIP servers
	Signal          []netip.Prefix // trunk: who may call us
	Listen          string         // trunk: address to take calls on, "" for none
	Cert            *tls.Certificate
	RTPLow, RTPHigh int            // local UDP ports; 0 for any
	RootCAs         *x509.CertPool // tests
	Keepalive       time.Duration  // tests; 25 s
	Journal         Journal        // the calls to end after a crash
	Session         int            // tests: seconds of session timer
	Fast            bool           // tests: short waits
}

// Line is a running line.
type Line struct {
	cfg    Config
	log    *log.Logger
	host   string
	port   int
	domain string
	OnCall func(*Leg) // an incoming call; set before Run
	// OnStuck hears of a call that is over here while the provider can't be
	// told so; set before Run.
	OnStuck func(Dialog)

	ua    *sipgo.UserAgent
	cl    *sipgo.Client
	srv   *sipgo.Server
	udp   net.PacketConn
	laddr sip.Addr // UDP: the one socket everything uses

	mu         sync.Mutex
	peers      []netip.Addr // the provider's servers, from DNS
	peer       netip.AddrPort
	local      netip.Addr
	legs       map[string]*Leg // by Call-ID
	registered bool
	why        string
	poke       chan struct{}
	ready      chan struct{} // closes when the line works again
	open       int           // calls being ended

	ctx     context.Context // ends when Run does
	stop    context.CancelFunc
	closers sync.WaitGroup
}

func init() { sip.SetDefaultLogger(slog.New(slog.DiscardHandler)) } // it logs whole messages, numbers and all

// New prepares a line; Run starts it.
func New(cfg Config, logger *log.Logger) (*Line, error) {
	if cfg.Transport == "" {
		cfg.Transport = "tls"
	}
	if cfg.Expires == 0 {
		cfg.Expires = 10 * time.Minute
	}
	if cfg.Keepalive == 0 {
		cfg.Keepalive = 25 * time.Second
	}
	l := &Line{cfg: cfg, log: logger, legs: map[string]*Leg{}, why: "not connected yet", poke: make(chan struct{}, 1), ready: make(chan struct{})}
	l.ctx, l.stop = context.WithCancel(context.Background())
	if l.cfg.Journal == nil {
		l.cfg.Journal = &memory{}
	}
	host, port, err := net.SplitHostPort(cfg.Server)
	if err != nil {
		host, port = cfg.Server, "5060"
		if cfg.Transport == "tls" {
			port = "5061"
		}
	}
	l.host, l.domain = host, cfg.Domain
	if l.domain == "" {
		l.domain = host
	}
	if l.port, err = strconv.Atoi(port); err != nil {
		return nil, fmt.Errorf("line %s: bad server %q", cfg.Name, cfg.Server)
	}
	switch cfg.Transport {
	case "tls", "tcp", "udp":
	default:
		return nil, fmt.Errorf("line %s: transport is tls, tcp or udp", cfg.Name)
	}
	if l.ua, err = sipgo.NewUA(sipgo.WithUserAgent("homewren-phone"),
		sipgo.WithUserAgenTLSConfig(&tls.Config{ServerName: host, RootCAs: cfg.RootCAs, MinVersion: tls.VersionTLS12}),
		sipgo.WithUserAgentTransportLayerOptions(sip.WithTransportLayerReadFilter(l.filter)),
		sipgo.WithUserAgentTransactionLayerOptions(sip.WithTransactionLayerTerminateOnConnClose())); err != nil {
		return nil, err
	}
	if l.cl, err = sipgo.NewClient(l.ua, sipgo.WithClientNAT()); err != nil {
		return nil, err
	}
	if l.srv, err = sipgo.NewServer(l.ua); err != nil {
		return nil, err
	}
	l.srv.OnInvite(l.onInvite)
	l.srv.OnAck(l.onAck)
	l.srv.OnBye(l.onBye)
	l.srv.OnUpdate(l.onUpdate)
	l.srv.OnInfo(func(r *sip.Request, tx sip.ServerTransaction) { l.respond(r, tx, 200, "OK") })
	l.srv.OnOptions(func(r *sip.Request, tx sip.ServerTransaction) { l.respond(r, tx, 200, "OK") })
	l.srv.OnCancel(func(r *sip.Request, tx sip.ServerTransaction) {
		l.respond(r, tx, 481, "Call/Transaction Does Not Exist")
	})
	return l, nil
}

func (l *Line) respond(r *sip.Request, tx sip.ServerTransaction, code int, reason string) {
	tx.Respond(sip.NewResponseFromRequest(r, code, reason, nil))
}

// Number is the line's own number.
func (l *Line) Number() string { return l.cfg.Number }

// Status says whether calls work on this line, and why not.
func (l *Line) Status() (bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.registered, l.why
}

func (l *Line) setStatus(ok bool, why string) {
	l.mu.Lock()
	changed := l.registered != ok || l.why != why
	l.registered, l.why = ok, why
	if changed && ok {
		close(l.ready)
		l.ready = make(chan struct{})
	}
	l.mu.Unlock()
	if !changed {
		return
	}
	if ok {
		l.log.Printf("line %s: ready", l.cfg.Name)
	} else {
		l.log.Printf("line %s: calls don't work: %s", l.cfg.Name, why)
	}
}

// signalOK: this address may send us SIP.
func (l *Line) signalOK(ip netip.Addr) bool {
	ip = ip.Unmap()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, p := range l.peers {
		if p == ip {
			return true
		}
	}
	for _, p := range l.cfg.Signal {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// mediaOK: this address may send us a call's audio.
func (l *Line) mediaOK(ip netip.Addr) bool {
	for _, p := range l.cfg.Media {
		if p.Contains(ip.Unmap()) {
			return true
		}
	}
	return l.signalOK(ip)
}

var errStranger = errors.New("not the provider")

// filter drops everything that isn't from the provider before it is even
// parsed: scanners get no answer at all.
func (l *Line) filter(p sip.TransportReadProps, b []byte) ([]byte, error) {
	ap, err := netip.ParseAddrPort(p.RemoteAddr.String())
	if err == nil && l.signalOK(ap.Addr()) {
		return b, nil
	}
	if p.Transport == "UDP" {
		return nil, nil
	}
	return nil, errStranger
}

// connect resolves the provider and picks a server: the next one after a
// failure. The whole line then talks to that one address, over one
// connection.
func (l *Line) connect(ctx context.Context, next bool) error {
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", l.host)
	if err != nil {
		return fmt.Errorf("can't find %s: %w", l.host, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	i := 0
	for j, ip := range ips {
		ips[j] = ip.Unmap()
		if ips[j] == l.peer.Addr() {
			i = j
			if next {
				i = (j + 1) % len(ips)
			}
		}
	}
	l.peers = ips
	l.peer = netip.AddrPortFrom(ips[i], uint16(l.port))
	c, err := net.Dial("udp", l.peer.String()) // sends nothing: which of our addresses faces them
	if err != nil {
		return err
	}
	l.local = c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	c.Close()
	return nil
}

// Run keeps the line up until ctx ends.
func (l *Line) Run(ctx context.Context) error {
	defer l.ua.Close()
	defer l.hangupAll()
	l.leftovers()
	if l.cfg.Transport == "udp" {
		addr := ":0"
		if l.cfg.Trunk && l.cfg.Listen != "" {
			addr = l.cfg.Listen
		}
		c, err := net.ListenPacket("udp4", addr)
		if err != nil {
			return err
		}
		l.udp = c
		a := c.LocalAddr().(*net.UDPAddr)
		l.laddr = sip.Addr{IP: a.IP, Port: a.Port}
		defer c.Close()
		go l.srv.ServeUDP(c)
	} else if l.cfg.Listen != "" {
		ln, err := net.Listen("tcp", l.cfg.Listen)
		if err != nil {
			return err
		}
		defer ln.Close()
		if l.cfg.Transport == "tls" {
			if l.cfg.Cert == nil {
				return fmt.Errorf("line %s: listening for TLS needs a certificate", l.cfg.Name)
			}
			go l.srv.ServeTLS(tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{*l.cfg.Cert}, MinVersion: tls.VersionTLS12}))
		} else {
			go l.srv.ServeTCP(ln)
		}
	}
	if l.cfg.Trunk {
		return l.runTrunk(ctx)
	}
	return l.runRegister(ctx)
}

func (l *Line) runTrunk(ctx context.Context) error {
	for {
		if err := l.connect(ctx, false); err != nil {
			l.setStatus(false, err.Error())
		} else {
			l.setStatus(true, "")
		}
		if sleep(ctx, time.Minute, nil) != nil {
			return ctx.Err()
		}
	}
}

func (l *Line) runRegister(ctx context.Context) error {
	reg := &registration{callID: token(), tag: token()}
	defer func() { // tell the provider we're gone, so callers don't ring a dead line
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if ok, _ := l.Status(); ok {
			l.register(c, reg, 0)
		}
	}()
	fails := 0
	for {
		err := l.connect(ctx, fails > 0)
		var expires time.Duration
		if err == nil {
			rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			expires, err = l.register(rctx, reg, l.cfg.Expires)
			cancel()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			l.setStatus(false, err.Error())
			l.dropConn()
			fails++
			wait := min(time.Second<<min(fails, 7), 2*time.Minute)
			var ae *authError
			if errors.As(err, &ae) {
				wait = 5 * time.Minute // hammering with a wrong password gets us blocked
			}
			if sleep(ctx, wait/2+rand.N(wait/2), l.poke) != nil {
				return ctx.Err()
			}
			continue
		}
		fails = 0
		l.setStatus(true, "")
		// Register again well before it runs out. Over UDP do it every
		// minute at most: a router that gave us a new public address makes
		// the provider's idea of where we are wrong until we do.
		again := expires / 2
		if l.cfg.Transport == "udp" {
			again = min(again, time.Minute)
		}
		l.noticeSilence()
		ping := time.Now().Add(l.cfg.Keepalive)
		for end := time.Now().Add(again); time.Now().Before(end); {
			if err := sleep(ctx, min(l.cfg.Keepalive, 5*time.Second, time.Until(end)), l.poke); err != nil {
				return ctx.Err()
			}
			if !l.connected() {
				break // the connection is gone: register now
			}
			if time.Now().Before(ping) {
				continue
			}
			ping = time.Now().Add(l.cfg.Keepalive)
			if !l.keepalive() {
				break
			}
		}
	}
}

func (l *Line) conn() sip.Connection {
	l.mu.Lock()
	peer := l.peer
	l.mu.Unlock()
	addr := peer.String()
	if l.udp != nil {
		return nil
	}
	c, err := l.ua.TransportLayer().GetConnection(l.cfg.Transport, addr)
	if err != nil || c == nil {
		return nil
	}
	return c
}

func (l *Line) connected() bool {
	if l.udp != nil {
		return true
	}
	c := l.conn()
	if c == nil {
		return false
	}
	c.TryClose()
	return true
}

// silence is how long what we sent may go unconfirmed before the connection
// counts as dead. A router that restarted forgets it without a word, and by
// itself the system goes on trying for a quarter of an hour: no call could
// come in, and none could be ended.
const silence = 15 * time.Second

func (l *Line) noticeSilence() {
	c := l.conn()
	if c == nil {
		return
	}
	defer c.TryClose()
	t, ok := c.(*sip.TCPConnection)
	if !ok {
		return
	}
	n := t.Conn
	if s, ok := n.(*tls.Conn); ok {
		n = s.NetConn()
	}
	if s, ok := n.(*net.TCPConn); ok {
		userTimeout(s, silence)
	}
}

// deaf: a request got no answer at all. Over TCP that is a dead connection:
// the next try must be on a new one.
func (l *Line) deaf() {
	if l.udp != nil {
		return
	}
	l.dropConn()
	select {
	case l.poke <- struct{}{}:
	default:
	}
}

// keepalive holds the router's mapping open (RFC 5626) and notices a dead
// connection.
func (l *Line) keepalive() bool {
	if l.udp != nil {
		l.mu.Lock()
		peer := l.peer
		l.mu.Unlock()
		l.udp.WriteTo([]byte("\r\n\r\n"), net.UDPAddrFromAddrPort(peer))
		return true
	}
	c := l.conn()
	if c == nil {
		return false
	}
	defer c.TryClose()
	w, ok := c.(io.Writer)
	if !ok {
		return true
	}
	_, err := w.Write([]byte("\r\n\r\n"))
	return err == nil
}

func (l *Line) dropConn() {
	if c := l.conn(); c != nil {
		c.Close()
	}
}

type registration struct {
	callID, tag string
	seq         uint32
}

// ErrPassword: the provider refused the user name or password.
var ErrPassword error = &authError{"the provider refused the user name or password"}

type authError struct{ s string }

func (e *authError) Error() string { return e.s }

func (l *Line) contact() *sip.ContactHeader {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := sip.Uri{Scheme: "sip", User: l.cfg.User, Host: l.local.String(), UriParams: sip.NewParams()}
	if u.User == "" {
		u.User = l.cfg.Number
	}
	switch {
	case l.udp != nil:
		u.Port = l.laddr.Port
	case l.cfg.Listen != "":
		_, p, _ := net.SplitHostPort(l.cfg.Listen)
		u.Port, _ = strconv.Atoi(p)
	}
	u.UriParams.Add("transport", l.cfg.Transport)
	return &sip.ContactHeader{Address: u}
}

// request builds a request to the provider.
func (l *Line) request(method sip.RequestMethod, uri sip.Uri, from, to sip.Header, callID string, seq uint32) *sip.Request {
	r := sip.NewRequest(method, uri)
	r.AppendHeader(from)
	r.AppendHeader(to)
	id := sip.CallIDHeader(callID)
	r.AppendHeader(&id)
	r.AppendHeader(&sip.CSeqHeader{SeqNo: seq, MethodName: method})
	mf := sip.MaxForwardsHeader(70)
	r.AppendHeader(&mf)
	r.AppendHeader(l.contact())
	r.AppendHeader(sip.NewHeader("User-Agent", "homewren-phone"))
	r.SetTransport(strings.ToUpper(l.cfg.Transport))
	l.mu.Lock()
	r.SetDestination(l.peer.String())
	l.mu.Unlock()
	if l.udp != nil {
		r.Laddr = l.laddr
	}
	r.SetBody(nil)
	return r
}

func (l *Line) via(c *sipgo.Client, r *sip.Request) error {
	r.RemoveHeader("Via")
	if err := sipgo.ClientRequestAddVia(c, r); err != nil {
		return err
	}
	if l.udp != nil {
		l.mu.Lock()
		r.Via().Host, r.Via().Port = l.local.String(), l.laddr.Port
		l.mu.Unlock()
	}
	return nil
}

func (l *Line) send(ctx context.Context, r *sip.Request) (sip.ClientTransaction, error) {
	return l.cl.TransactionRequest(ctx, r, l.via)
}

// do sends a request and waits for its final answer.
func (l *Line) do(ctx context.Context, r *sip.Request) (*sip.Response, error) {
	tx, err := l.send(ctx, r)
	if err != nil {
		return nil, err
	}
	defer tx.Terminate()
	for {
		select {
		case res := <-tx.Responses():
			if !res.IsProvisional() {
				return res, nil
			}
		case <-tx.Done():
			if err := tx.Err(); err != nil {
				return nil, err
			}
			return nil, errors.New("no answer")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// authorize answers a digest challenge on r.
func (l *Line) authorize(r *sip.Request, res *sip.Response) error {
	ask, answer := "WWW-Authenticate", "Authorization"
	if res.StatusCode == 407 {
		ask, answer = "Proxy-Authenticate", "Proxy-Authorization"
	}
	h := res.GetHeader(ask)
	if h == nil || l.cfg.Password == "" {
		return &authError{"the provider wants a password (user and password in the config)"}
	}
	chal, err := digest.ParseChallenge(h.Value())
	if err != nil {
		return err
	}
	if chal.Algorithm != "" {
		chal.Algorithm = strings.ToUpper(chal.Algorithm)
	}
	cred, err := digest.Digest(chal, digest.Options{Method: r.Method.String(), URI: r.Recipient.String(), Username: l.cfg.User, Password: l.cfg.Password})
	if err != nil {
		return err
	}
	r.RemoveHeader(answer)
	r.AppendHeader(sip.NewHeader(answer, cred.String()))
	return nil
}

func (l *Line) register(ctx context.Context, reg *registration, expires time.Duration) (time.Duration, error) {
	aor := sip.Uri{Scheme: "sip", User: l.cfg.User, Host: l.domain}
	tried := false
	var auth *sip.Response
	for {
		reg.seq++
		from := &sip.FromHeader{Address: aor, Params: sip.NewParams()}
		from.Params.Add("tag", reg.tag)
		r := l.request(sip.REGISTER, sip.Uri{Scheme: "sip", Host: l.domain}, from, &sip.ToHeader{Address: aor, Params: sip.NewParams()}, reg.callID, reg.seq)
		r.AppendHeader(sip.NewHeader("Expires", strconv.Itoa(int(expires.Seconds()))))
		if auth != nil {
			if err := l.authorize(r, auth); err != nil {
				return 0, err
			}
		}
		res, err := l.do(ctx, r)
		if err != nil {
			return 0, fmt.Errorf("no answer from %s: %w", l.host, err)
		}
		switch res.StatusCode {
		case 200:
			got := expires
			if h := res.GetHeader("Expires"); h != nil {
				if n, err := strconv.Atoi(strings.TrimSpace(h.Value())); err == nil {
					got = time.Duration(n) * time.Second
				}
			}
			if h := res.Contact(); h != nil {
				if v, ok := h.Params.Get("expires"); ok {
					if n, err := strconv.Atoi(v); err == nil {
						got = time.Duration(n) * time.Second
					}
				}
			}
			return max(got, 2*time.Second), nil
		case 401, 407:
			h := res.GetHeader("WWW-Authenticate")
			if tried && (h == nil || !strings.Contains(strings.ToLower(h.Value()), "stale=true")) {
				return 0, ErrPassword
			}
			tried, auth = true, res
		case 403:
			return 0, &authError{"the provider refused this account (403 " + res.Reason + ")"}
		case 423:
			n := 0
			if h := res.GetHeader("Min-Expires"); h != nil {
				n, _ = strconv.Atoi(strings.TrimSpace(h.Value()))
			}
			if m := time.Duration(n) * time.Second; m > expires && m <= time.Hour {
				l.cfg.Expires, expires = m, m
				continue
			}
			return 0, errors.New("the provider refused the registration time")
		default:
			return 0, fmt.Errorf("the provider answered %d %s", res.StatusCode, res.Reason)
		}
	}
}

// --- requests from the provider ---

func (l *Line) leg(r *sip.Request) *Leg {
	if r.CallID() == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.legs[r.CallID().Value()]
}

func user(u sip.Uri) string {
	s, _, _ := strings.Cut(u.User, ";")
	return s
}

// forUs: the call is for this line's number, or for the account that
// registered.
func (l *Line) forUs(r *sip.Request) bool {
	us := []string{user(r.Recipient)}
	if r.To() != nil {
		us = append(us, user(r.To().Address))
	}
	for _, u := range us {
		if !l.cfg.Trunk && u == l.cfg.User {
			return true
		}
		if n, err := numbers.Parse(u); err == nil && n == l.cfg.Number {
			return true
		}
	}
	return false
}

// caller reads who is calling: the number the network vouches for, else
// what the caller says. "" is a hidden number: networks may send it along
// all the same, marked as not to be shown (RFC 3323, 3325).
func caller(r *sip.Request) string {
	for _, h := range r.GetHeaders("Privacy") {
		for _, p := range strings.FieldsFunc(strings.ToLower(h.Value()), func(c rune) bool { return c == ';' || c == ',' || c == ' ' }) {
			if p == "id" || p == "user" || p == "header" {
				return ""
			}
		}
	}
	if h := r.GetHeader("Remote-Party-ID"); h != nil && strings.Contains(strings.ToLower(h.Value()), "privacy=full") {
		return ""
	}
	for _, name := range []string{"P-Asserted-Identity", "Remote-Party-ID"} {
		if h := r.GetHeader(name); h != nil {
			v := h.Value()
			if _, rest, ok := strings.Cut(v, ":"); ok {
				rest, _, _ = strings.Cut(rest, "@")
				rest, _, _ = strings.Cut(rest, ">")
				rest, _, _ = strings.Cut(rest, ";")
				if n, err := numbers.Parse(rest); err == nil {
					return n
				}
			}
		}
	}
	if n, err := numbers.Parse(user(r.From().Address)); err == nil {
		return n
	}
	return ""
}

func (l *Line) onInvite(r *sip.Request, tx sip.ServerTransaction) {
	if r.CallID() == nil || r.From() == nil || r.To() == nil || r.CSeq() == nil || r.Contact() == nil {
		l.respond(r, tx, 400, "Bad Request")
		return
	}
	if leg := l.leg(r); leg != nil {
		leg.reinvite(r, tx)
		return
	}
	if r.To().Params.Has("tag") {
		l.respond(r, tx, 481, "Call/Transaction Does Not Exist")
		return
	}
	if !l.forUs(r) || l.OnCall == nil {
		l.log.Printf("line %s: refused a call that isn't for %s", l.cfg.Name, numbers.Format(l.cfg.Number))
		l.respond(r, tx, 404, "Not Found")
		return
	}
	d, err := parseSDP(r.Body())
	if err == nil && !l.cfg.Plaintext {
		if !d.secure || d.key == nil {
			err = errNoCrypto
		}
	} else if err == nil && d.secure && d.key == nil {
		err = errNoCrypto
	}
	if err != nil {
		l.log.Printf("line %s: refused an incoming call: %v", l.cfg.Name, err)
		l.respond(r, tx, 488, "Not Acceptable Here")
		return
	}
	leg, err := l.newLeg(caller(r), r.CallID().Value())
	if err != nil {
		l.log.Printf("line %s: %v", l.cfg.Name, err)
		l.respond(r, tx, 500, "Server Internal Error")
		return
	}
	leg.Incoming, leg.theirs, leg.session.update = true, d, lists(r, "Allow", "UPDATE")
	leg.accept(r, tx)
}

func (l *Line) onAck(r *sip.Request, _ sip.ServerTransaction) {
	if leg := l.leg(r); leg != nil {
		select {
		case leg.acked <- struct{}{}:
		default:
		}
	}
}

func (l *Line) onBye(r *sip.Request, tx sip.ServerTransaction) {
	leg := l.leg(r)
	if leg == nil || !leg.mine(r) {
		l.respond(r, tx, 481, "Call/Transaction Does Not Exist")
		return
	}
	l.respond(r, tx, 200, "OK")
	l.cfg.Journal.Drop(leg.id) // the provider knows
	leg.finish(Event{Kind: Ended, Code: 200, Far: true})
}

func (l *Line) onUpdate(r *sip.Request, tx sip.ServerTransaction) {
	if leg := l.leg(r); leg != nil && leg.mine(r) {
		leg.reinvite(r, tx)
		return
	}
	l.respond(r, tx, 481, "Call/Transaction Does Not Exist")
}

func (l *Line) hangupAll() {
	l.mu.Lock()
	var legs []*Leg
	for _, g := range l.legs {
		legs = append(legs, g)
	}
	l.mu.Unlock()
	var wg sync.WaitGroup
	for _, g := range legs {
		wg.Go(func() { g.Hangup(); <-g.gone })
	}
	done := make(chan struct{})
	go func() { wg.Wait(); l.closers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second): // the journal has the rest, for the next start
	}
	l.stop()
}

func token() string { return sip.GenerateTagN(20) }

// sleep waits for d, ctx or a poke.
func sleep(ctx context.Context, d time.Duration, poke <-chan struct{}) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-poke:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

var ourCodecs = []audio.Codec{audio.PCMU, audio.PCMA}
