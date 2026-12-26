// SPDX-License-Identifier: AGPL-3.0-or-later

// Package fakesip is a pretend phone company for tests: a SIP provider
// with a registrar, digest passwords, TLS, SRTP and phones that answer,
// talk and listen. Nothing in it touches a real network. Its dialogs are
// sipgo's own, not the bridge's, so the two check each other.
package fakesip

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"

	"homewren-bridges/phone/audio"
)

// Host is the provider's address. The bridge under test is on 127.0.0.1.
const Host = "127.0.0.2"

// Phone is how a number behaves when called.
type Phone struct {
	Code   int           // refuse with this status; 0 answers
	Ring   time.Duration // before answering or refusing
	Early  bool          // an announcement plays before the answer
	Tone   float64       // what the person's voice is
	NoSRTP bool          // answer without encryption
	Codec  audio.Codec
}

// Provider is the pretend company.
type Provider struct {
	User, Password string
	Transport      string // tls or udp
	MinExpires     int    // refuse shorter registrations with 423
	Roots          *x509.CertPool
	PEM            []byte // the same, for another process
	Session        int    // session timers of this many seconds; 0: the provider has none
	MinSE          int    // refuse shorter ones with 422
	NoUpdate       bool   // refresh by re-INVITE only
	Refresher      string // who it says refreshes: uac if empty, "-" to name nobody
	Lenient        bool   // it agrees to a timer and never ends a call by it
	RefuseRefresh  int    // the status it answers refreshes with
	NAT            *NAT   // nil: no router in between

	ua   *sipgo.UserAgent
	srv  *sipgo.Server
	cl   *sipgo.Client
	port int
	ctx  context.Context
	stop context.CancelFunc
	dlg  sipgo.DialogUA
	open sync.Map // dialogs by Call-ID

	mu       sync.Mutex
	phones   map[string]Phone
	contact  *sip.Uri // where the registered line is: its connection, not its Contact
	source   string
	until    time.Time
	nonces   map[string]bool
	down     bool
	Calls    []*Call // everything ever dialled through or to us
	Requests map[string]int
	conns    []net.Conn
}

// New starts a provider; transport is tls or udp.
func New(transport string, nat *NAT) (*Provider, error) {
	p := &Provider{User: "homeline", Password: "correct horse", Transport: transport, NAT: nat, phones: map[string]Phone{}, nonces: map[string]bool{}, Requests: map[string]int{}}
	p.ctx, p.stop = context.WithCancel(context.Background())
	var err error
	if p.ua, err = sipgo.NewUA(sipgo.WithUserAgent("fakeco")); err != nil {
		return nil, err
	}
	p.srv, _ = sipgo.NewServer(p.ua)
	p.srv.OnRegister(p.onRegister)
	p.srv.OnInvite(p.onInvite)
	p.srv.OnAck(func(r *sip.Request, tx sip.ServerTransaction) {
		if d, ok := p.dialog(r).(*sipgo.DialogServerSession); ok {
			d.ReadAck(r, tx)
		}
	})
	p.srv.OnBye(p.onBye)
	p.srv.OnUpdate(p.onRefresh)
	var opts []sipgo.ClientOption
	if transport == "udp" {
		c, err := net.ListenPacket("udp4", Host+":0")
		if err != nil {
			return nil, err
		}
		p.port = c.LocalAddr().(*net.UDPAddr).Port
		if nat != nil {
			c = nat.Wrap(c)
		}
		go p.srv.ServeUDP(c)
		opts = append(opts, sipgo.WithClientAddr(p.Addr()), sipgo.WithClientConnectionAddr(p.Addr()))
		go func() { <-p.ctx.Done(); c.Close() }()
	} else {
		cert, roots, err := selfSigned()
		if err != nil {
			return nil, err
		}
		p.Roots, p.PEM = roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
		ln, err := net.Listen("tcp4", Host+":0")
		if err != nil {
			return nil, err
		}
		p.port = ln.Addr().(*net.TCPAddr).Port
		go p.srv.ServeTLS(tls.NewListener(&tracker{ln, p}, &tls.Config{Certificates: []tls.Certificate{cert}}))
		opts = append(opts, sipgo.WithClientAddr(p.Addr()))
		go func() { <-p.ctx.Done(); ln.Close() }()
	}
	p.cl, _ = sipgo.NewClient(p.ua, opts...)
	con := sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "gw", Host: Host, Port: p.port, UriParams: sip.HeaderParams{{K: "transport", V: transport}}}}
	p.dlg = sipgo.DialogUA{Client: p.cl, ContactHDR: con, RewriteContact: true}
	return p, nil
}

type tracker struct {
	net.Listener
	p *Provider
}

func (t *tracker) Accept() (net.Conn, error) {
	c, err := t.Listener.Accept()
	if err == nil {
		t.p.mu.Lock()
		if t.p.down {
			t.p.mu.Unlock()
			c.Close()
			return t.Accept()
		}
		c = &wire{Conn: c}
		t.p.conns = append(t.p.conns, c)
		t.p.mu.Unlock()
	}
	return c, err
}

// wire is a connection that can go dead without a word, as one does when a
// router in between restarts.
type wire struct {
	net.Conn
	dead atomic.Bool
}

func (w *wire) Read(b []byte) (int, error) {
	for {
		n, err := w.Conn.Read(b)
		if err != nil || !w.dead.Load() {
			return n, err
		}
	}
}

func (w *wire) Write(b []byte) (int, error) {
	if w.dead.Load() {
		return len(b), nil
	}
	return w.Conn.Write(b)
}

// Forget makes the connections there are now dead. New ones work.
func (p *Provider) Forget() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.(*wire).dead.Store(true)
	}
}

// Addr is host:port for SIP.
func (p *Provider) Addr() string { return Host + ":" + strconv.Itoa(p.port) }

// Close stops it.
func (p *Provider) Close() { p.stop(); p.ua.Close() }

// Down cuts every connection and refuses new ones (tls), or answers
// nothing (udp), until Down(false).
func (p *Provider) Down(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = on
	if on {
		for _, c := range p.conns {
			c.Close()
		}
		p.conns, p.contact = nil, nil
	}
}

// SetPhone says how a number behaves.
func (p *Provider) SetPhone(number string, ph Phone) {
	p.mu.Lock()
	p.phones[number] = ph
	p.mu.Unlock()
}

// Registered reports a line that is registered now.
func (p *Provider) Registered() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.contact != nil && time.Now().Before(p.until)
}

// Count is how many requests of a method came.
func (p *Provider) Count(method string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Requests[method]
}

// Last is the newest call.
func (p *Provider) Last() *Call {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.Calls) == 0 {
		return nil
	}
	return p.Calls[len(p.Calls)-1]
}

// Live counts calls up now.
func (p *Provider) Live() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.Calls {
		if c.Up() {
			n++
		}
	}
	return n
}

func (p *Provider) authed(r *sip.Request, tx sip.ServerTransaction, code int) bool {
	ask, answer := "WWW-Authenticate", "Authorization"
	if code == 407 {
		ask, answer = "Proxy-Authenticate", "Proxy-Authorization"
	}
	if h := r.GetHeader(answer); h != nil {
		cred, err := digest.ParseCredentials(h.Value())
		if err == nil && cred.Username == p.User {
			p.mu.Lock()
			known := p.nonces[cred.Nonce]
			p.mu.Unlock()
			want, err := digest.Digest(&digest.Challenge{Realm: "fakeco", Nonce: cred.Nonce, Algorithm: "MD5", QOP: []string{"auth"}},
				digest.Options{Method: r.Method.String(), URI: cred.URI, Username: p.User, Password: p.Password, Cnonce: cred.Cnonce, Count: cred.Nc})
			if known && err == nil && want.Response == cred.Response {
				return true
			}
		}
	}
	nonce := sip.GenerateTagN(24)
	p.mu.Lock()
	p.nonces[nonce] = true
	p.mu.Unlock()
	res := sip.NewResponseFromRequest(r, code, "Authentication Required", nil)
	res.AppendHeader(sip.NewHeader(ask, fmt.Sprintf(`Digest realm="fakeco", nonce="%s", algorithm=MD5, qop="auth"`, nonce)))
	tx.Respond(res)
	return false
}

func (p *Provider) count(r *sip.Request) (down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Requests[r.Method.String()]++
	return p.down
}

func (p *Provider) onRegister(r *sip.Request, tx sip.ServerTransaction) {
	if p.count(r) || !p.authed(r, tx, 401) {
		return
	}
	n, _ := strconv.Atoi(r.GetHeader("Expires").Value())
	if n > 0 && n < p.MinExpires {
		res := sip.NewResponseFromRequest(r, 423, "Interval Too Brief", nil)
		res.AppendHeader(sip.NewHeader("Min-Expires", strconv.Itoa(p.MinExpires)))
		tx.Respond(res)
		return
	}
	p.mu.Lock()
	u := r.Contact().Address
	p.contact, p.source, p.until = &u, r.Source(), time.Now().Add(time.Duration(n)*time.Second)
	if n == 0 {
		p.contact = nil
	}
	p.mu.Unlock()
	res := sip.NewResponseFromRequest(r, 200, "OK", nil)
	res.AppendHeader(sip.NewHeader("Expires", strconv.Itoa(n)))
	tx.Respond(res)
}

func (p *Provider) onBye(r *sip.Request, tx sip.ServerTransaction) {
	if p.count(r) {
		return
	}
	if d, ok := p.dialog(r).(interface {
		ReadBye(*sip.Request, sip.ServerTransaction) error
	}); ok && d.ReadBye(r, tx) == nil {
		return
	}
	tx.Respond(sip.NewResponseFromRequest(r, 481, "Call/Transaction Does Not Exist", nil))
}

func (p *Provider) dialog(r *sip.Request) any {
	d, _ := p.open.Load(r.CallID().Value())
	return d
}

// onInvite is the bridge calling a number.
func (p *Provider) onInvite(r *sip.Request, tx sip.ServerTransaction) {
	if r.To().Params.Has("tag") {
		p.onRefresh(r, tx)
		return
	}
	if p.count(r) || !p.authed(r, tx, 407) {
		return
	}
	asked := 0
	if h := r.GetHeader("Session-Expires"); h != nil {
		asked, _ = strconv.Atoi(strings.Split(h.Value(), ";")[0])
	}
	if p.MinSE > 0 && asked < p.MinSE {
		res := sip.NewResponseFromRequest(r, 422, "Session Interval Too Small", nil)
		res.AppendHeader(sip.NewHeader("Min-SE", strconv.Itoa(p.MinSE)))
		tx.Respond(res)
		return
	}
	num := r.Recipient.User
	p.mu.Lock()
	ph, ok := p.phones[num]
	p.mu.Unlock()
	d, err := p.dlg.ReadInvite(r, tx)
	if err != nil {
		return
	}
	p.open.Store(r.CallID().Value(), d)
	if !ok {
		d.Respond(404, "Not Found", nil)
		return
	}
	c, err := p.newCall(num, ph)
	if err != nil {
		return
	}
	c.CallerID = r.GetHeader("P-Asserted-Identity").Value()
	c.srv = d
	go func() { <-d.Context().Done(); c.over() }()
	if err := c.remoteSDP(string(r.Body())); err != nil {
		d.Respond(488, "Not Acceptable Here", nil)
		return
	}
	if ph.Early {
		c.talk()
		d.Respond(183, "Session Progress", c.sdp(), sip.NewHeader("Content-Type", "application/sdp"))
	} else {
		d.Respond(180, "Ringing", nil)
	}
	select {
	case <-time.After(ph.Ring):
	case <-d.Context().Done():
		c.mu.Lock()
		c.Cancelled = true
		c.mu.Unlock()
		return
	}
	if ph.Code != 0 {
		d.Respond(ph.Code, "Refused", nil)
		return
	}
	c.talk()
	c.setUp()
	hs := []sip.Header{sip.NewHeader("Content-Type", "application/sdp")}
	if p.Session > 0 && asked > 0 {
		hs = append(hs, sip.NewHeader("Require", "timer"), sip.NewHeader("Session-Expires", p.expires()))
		if !p.NoUpdate {
			hs = append(hs, sip.NewHeader("Allow", "INVITE, ACK, BYE, CANCEL, UPDATE"))
		}
		c.renew()
	}
	if err := d.Respond(200, "OK", c.sdp(), hs...); err != nil {
		c.over()
	}
}

// onRefresh is the bridge saying that a call is still on.
func (p *Provider) onRefresh(r *sip.Request, tx sip.ServerTransaction) {
	if p.count(r) {
		return
	}
	if p.RefuseRefresh != 0 {
		tx.Respond(sip.NewResponseFromRequest(r, p.RefuseRefresh, "No", nil))
		return
	}
	for _, c := range p.all() {
		if c.srv != nil && c.srv.InviteRequest.CallID().Value() == r.CallID().Value() && c.Up() {
			var body []byte
			if r.IsInvite() {
				body = c.sdp()
			}
			res := sip.NewResponseFromRequest(r, 200, "OK", body)
			if body != nil {
				res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
			}
			res.AppendHeader(sip.NewHeader("Session-Expires", p.expires()))
			tx.Respond(res)
			c.renew()
			return
		}
	}
	tx.Respond(sip.NewResponseFromRequest(r, 481, "Call/Transaction Does Not Exist", nil))
}

func (p *Provider) expires() string {
	switch p.Refresher {
	case "":
		return fmt.Sprintf("%d;refresher=uac", p.Session)
	case "-":
		return strconv.Itoa(p.Session)
	}
	return fmt.Sprintf("%d;refresher=%s", p.Session, p.Refresher)
}

func (p *Provider) all() []*Call {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*Call(nil), p.Calls...)
}

// renew starts the session timer afresh: without another the call ends.
func (c *Call) renew() {
	if c.p.Lenient {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expiry != nil {
		c.expiry.Stop()
	}
	c.expiry = time.AfterFunc(time.Duration(c.p.Session)*time.Second, c.over)
}

// Call rings the registered line from a number, as an outside caller. It
// returns at once; Answered closes when somebody picks up.
func (p *Provider) Call(from, to string, ph Phone) (*Call, error) {
	p.mu.Lock()
	reg, src := p.contact, p.source
	p.mu.Unlock()
	if reg == nil {
		return nil, errors.New("the line isn't registered")
	}
	dst := reg.Clone()
	c, err := p.newCall(from, ph)
	if err != nil {
		return nil, err
	}
	host, port, _ := net.SplitHostPort(src) // the connection it registered on, as providers do for NAT
	dst.Host = host
	dst.Port, _ = strconv.Atoi(port)
	r := sip.NewRequest(sip.INVITE, *dst)
	r.SetTransport(strings.ToUpper(p.Transport))
	r.SetDestination(src)
	fh := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", User: from, Host: "fakeco"}, Params: sip.NewParams()}
	fh.Params.Add("tag", sip.GenerateTagN(12))
	r.AppendHeader(fh)
	r.AppendHeader(&sip.ToHeader{Address: sip.Uri{Scheme: "sip", User: to, Host: "fakeco"}, Params: sip.NewParams()})
	r.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	if p.Session > 0 {
		r.AppendHeader(sip.NewHeader("Supported", "timer"))
		r.AppendHeader(sip.NewHeader("Session-Expires", strconv.Itoa(p.Session)))
	}
	r.SetBody(c.sdp())
	ctx, cancel := context.WithCancel(p.ctx)
	c.cancel = cancel
	d, err := p.dlg.WriteInvite(ctx, r)
	if err != nil {
		cancel()
		return nil, err
	}
	c.cli = d
	p.open.Store(r.CallID().Value(), d)
	go func() {
		err := d.WaitAnswer(ctx, sipgo.AnswerOptions{OnResponse: func(res *sip.Response) error {
			if res.StatusCode == 180 {
				c.once.Do(func() { close(c.Ringing) })
			}
			return nil
		}})
		if err != nil {
			var e *sipgo.ErrDialogResponse
			if errors.As(err, &e) {
				c.mu.Lock()
				c.Code = e.Res.StatusCode
				c.mu.Unlock()
			}
			c.over()
			return
		}
		if err := c.remoteSDP(string(d.InviteResponse.Body())); err != nil {
			c.over()
			return
		}
		if h := d.InviteResponse.GetHeader("Session-Expires"); h != nil {
			c.mu.Lock()
			c.Timer = h.Value()
			c.mu.Unlock()
		}
		d.Ack(ctx)
		c.setUp()
		c.talk()
		<-d.Context().Done()
		c.over()
	}()
	return c, nil
}

// Call is one call from the outside person's end.
type Call struct {
	Number   string
	CallerID string
	Ringing  chan struct{}
	Answered chan struct{}
	Done     chan struct{}

	p       *Provider
	ph      Phone
	conn    net.PacketConn
	key     []byte
	srv     *sipgo.DialogServerSession
	cli     *sipgo.DialogClientSession
	cancel  context.CancelFunc
	version int
	once    sync.Once

	mu        sync.Mutex
	expiry    *time.Timer
	Timer     string // the session timer the bridge agreed to
	Code      int    // how it was refused
	Cancelled bool   // the bridge gave up before we answered
	up, ended bool
	talking   bool
	muted     bool
	enc, dec  *srtp.Context
	remote    net.Addr
	dir       string
	theirDir  string
	heard     []int16
	expectSeq uint16
	Lost      int
	Packets   int
	Keys      string
	keyTS     uint32
	Marks     int
	secure    bool
	tone      float64
	dtmf      []rune
}

func (p *Provider) newCall(number string, ph Phone) (*Call, error) {
	conn, err := net.ListenPacket("udp4", Host+":0")
	if err != nil {
		return nil, err
	}
	if p.NAT != nil {
		conn = p.NAT.Wrap(conn)
	}
	c := &Call{Number: number, Ringing: make(chan struct{}), Answered: make(chan struct{}), Done: make(chan struct{}), p: p, ph: ph, conn: conn, key: make([]byte, 30), tone: ph.Tone, secure: !ph.NoSRTP}
	rand.Read(c.key)
	c.enc, _ = srtp.CreateContext(c.key[:16], c.key[16:], srtp.ProtectionProfileAes128CmHmacSha1_80)
	p.mu.Lock()
	p.Calls = append(p.Calls, c)
	p.mu.Unlock()
	go c.listen()
	return c, nil
}

func (c *Call) setUp() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.up && !c.ended {
		c.up = true
		close(c.Answered)
	}
}

func (c *Call) over() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ended {
		c.ended, c.up = true, false
		c.conn.Close()
		close(c.Done)
	}
}

// Up reports a call in progress.
func (c *Call) Up() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.up }

// Hangup is the outside person hanging up, or giving up while it rings.
func (c *Call) Hangup() {
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	switch {
	case !c.Up() && c.cancel != nil:
		c.cancel()
	case c.srv != nil:
		c.srv.Bye(ctx)
	case c.cli != nil:
		c.cli.Bye(ctx)
	}
	c.over()
}

// sdp describes our audio, much as Telnyx does: a suite the bridge doesn't
// have first, then the common one.
func (c *Call) sdp() []byte {
	c.version++
	profile, crypto := "RTP/SAVP", fmt.Sprintf("a=crypto:1 AEAD_AES_256_GCM_8 inline:%s\r\na=crypto:2 AES_CM_128_HMAC_SHA1_80 inline:%s|2^31\r\n",
		base64.StdEncoding.EncodeToString(make([]byte, 44)), base64.StdEncoding.EncodeToString(c.key))
	if c.ph.NoSRTP {
		profile, crypto = "RTP/AVP", ""
	}
	pts := "9 0 8 101"
	if c.ph.Codec == audio.PCMA {
		pts = "8 101"
	}
	c.mu.Lock()
	dir := c.dir
	c.mu.Unlock()
	if dir == "" {
		dir = "sendrecv"
	}
	host, port, _ := net.SplitHostPort(c.conn.LocalAddr().String())
	return []byte(fmt.Sprintf("v=0\r\no=fakeco 1 %d IN IP4 %s\r\ns=fakeco\r\nc=IN IP4 %s\r\nt=0 0\r\nm=audio %s %s %s\r\n%sa=rtpmap:0 PCMU/8000\r\na=rtpmap:101 telephone-event/8000\r\na=ptime:20\r\na=%s\r\n",
		c.version, host, host, port, profile, pts, crypto, dir))
}

var (
	mRE   = regexp.MustCompile(`m=audio (\d+) (RTP/S?AVP) ([\d ]+)`)
	dirRE = regexp.MustCompile(`(sendrecv|sendonly|recvonly|inactive)`)
	cRE   = regexp.MustCompile(`c=IN IP4 (\S+)`)
	keyRE = regexp.MustCompile(`a=crypto:\d+ AES_CM_128_HMAC_SHA1_80 inline:([A-Za-z0-9+/=]+)`)
)

func (c *Call) remoteSDP(s string) error {
	m, h := mRE.FindStringSubmatch(s), cRE.FindStringSubmatch(s)
	if m == nil || h == nil {
		return errors.New("bad SDP")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if (m[2] == "RTP/SAVP") != c.secure {
		return fmt.Errorf("asked for %s", m[2])
	}
	if c.secure {
		k := keyRE.FindStringSubmatch(s)
		if k == nil {
			return errors.New("no key")
		}
		key, _ := base64.StdEncoding.DecodeString(k[1])
		c.dec, _ = srtp.CreateContext(key[:16], key[16:], srtp.ProtectionProfileAes128CmHmacSha1_80)
	}
	port, _ := strconv.Atoi(m[1])
	if c.remote == nil {
		c.remote = &net.UDPAddr{IP: net.ParseIP(h[1]), Port: port}
	}
	return nil
}

func (c *Call) listen() {
	buf := make([]byte, 2048)
	for {
		n, from, err := c.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		b := append([]byte(nil), buf[:n]...)
		c.mu.Lock()
		if c.secure {
			if c.dec == nil {
				c.mu.Unlock()
				continue
			}
			if b, err = c.dec.DecryptRTP(nil, b, nil); err != nil {
				c.mu.Unlock()
				continue
			}
		}
		var p rtp.Packet
		if p.Unmarshal(b) == nil {
			c.remote = from // symmetric RTP: send back to where it comes from
			c.Packets++
			switch p.PayloadType {
			case 0, 8:
				if gap := int16(p.SequenceNumber - c.expectSeq); c.Packets > 1 && gap > 0 && gap < 1000 {
					c.Lost += int(gap)
				}
				c.expectSeq = p.SequenceNumber + 1
				if p.Marker {
					c.Marks++
				}
				c.heard = append(c.heard, audio.Codec(p.PayloadType).DecodeAll(p.Payload)...)
			case 101:
				c.expectSeq = p.SequenceNumber + 1
				if p.Timestamp != c.keyTS {
					c.keyTS = p.Timestamp
					c.Keys += string("0123456789*#ABCD"[p.Payload[0]&15])
				}
			}
		}
		c.mu.Unlock()
	}
}

// Heard returns, and forgets, what the outside person heard since last asked.
func (c *Call) Heard() []int16 {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.heard
	c.heard = nil
	return h
}

// Say changes the person's voice; 0 is silence.
func (c *Call) Say(tone float64) { c.mu.Lock(); c.tone = tone; c.mu.Unlock() }

// Press presses a dial-pad key.
func (c *Call) Press(k rune) { c.mu.Lock(); c.dtmf = append(c.dtmf, k); c.mu.Unlock() }

// Mute stops sending packets altogether.
func (c *Call) Mute(on bool) { c.mu.Lock(); c.muted = on; c.mu.Unlock() }

// Hold re-INVITEs with a direction, and returns the answer's.
func (c *Call) Hold(dir string) (string, error) {
	c.mu.Lock()
	c.dir = dir
	c.mu.Unlock()
	if err := c.Refresh(false); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.theirDir, nil
}

// Refresh re-INVITEs, as providers do to check a long call is alive. move
// also moves the audio to a new port.
func (c *Call) Refresh(move bool) error {
	if move {
		conn, err := net.ListenPacket("udp4", Host+":0")
		if err != nil {
			return err
		}
		if c.p.NAT != nil {
			conn = c.p.NAT.Wrap(conn)
		}
		c.mu.Lock()
		old := c.conn
		c.conn = conn
		c.mu.Unlock()
		old.Close()
		go c.listen()
	}
	r := sip.NewRequest(sip.INVITE, sip.Uri{})
	r.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	r.SetBody(c.sdp())
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	var res *sip.Response
	var err error
	if c.srv != nil {
		r.Recipient = c.srv.InviteRequest.Contact().Address
		r.SetDestination(c.srv.InviteRequest.Source())
		res, err = c.srv.Do(ctx, r)
	} else {
		r.Recipient = c.cli.InviteResponse.Contact().Address
		r.SetDestination(c.cli.InviteResponse.Source())
		res, err = c.cli.Do(ctx, r)
	}
	if err != nil {
		return err
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("re-INVITE: %d", res.StatusCode)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.theirDir = dirRE.FindString(string(res.Body()))
	return nil
}

// talk sends the person's voice, a tone, until the call ends.
func (c *Call) talk() {
	c.mu.Lock()
	if c.talking {
		c.mu.Unlock()
		return
	}
	c.talking = true
	c.mu.Unlock()
	go func() {
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		var n int
		ssrc := uint32(0xfa4e)
		for seq := uint16(100); ; seq++ {
			select {
			case <-c.Done:
				return
			case <-t.C:
			}
			c.mu.Lock()
			f, codec := c.tone, c.ph.Codec
			pt, pl := uint8(codec), []byte(nil)
			if len(c.dtmf) > 0 {
				k := strings.IndexRune("0123456789*#ABCD", c.dtmf[0])
				c.dtmf = c.dtmf[1:]
				pt, pl = 101, []byte{byte(k), 0x8a, 0, 160}
			} else if f == 0 {
				pl = codec.EncodeAll(make([]int16, audio.Frame))
			} else {
				pl = codec.EncodeAll(audio.Tone{Freqs: []float64{f}, On: 1 << 30, Level: 0.3}.Samples(n, audio.Frame))
			}
			n += audio.Frame
			if c.remote == nil || c.muted {
				c.mu.Unlock()
				continue
			}
			h := rtp.Header{Version: 2, PayloadType: pt, SequenceNumber: seq, Timestamp: uint32(n), SSRC: ssrc}
			b, _ := (&rtp.Packet{Header: h, Payload: pl}).Marshal()
			if c.secure {
				b, _ = c.enc.EncryptRTP(nil, b, nil)
			}
			to, conn := c.remote, c.conn
			c.mu.Unlock()
			conn.WriteTo(b, to)
		}
	}()
}

func selfSigned() (tls.Certificate, *x509.CertPool, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fakeco"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP(Host)}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}, pool, nil
}

// Stranger sends a call straight to an address, as SIP scanners do, and
// reports whether anything came back within a second.
func Stranger(to netip.AddrPort, number string) (answered bool, err error) {
	c, err := net.ListenPacket("udp4", "127.0.0.9:0")
	if err != nil {
		return false, err
	}
	defer c.Close()
	me := c.LocalAddr().String()
	msg := fmt.Sprintf("INVITE sip:%s@%s SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bKx1;rport\r\nFrom: <sip:100@1.1.1.1>;tag=a\r\nTo: <sip:%s@%s>\r\nCall-ID: scan1\r\nCSeq: 1 INVITE\r\nContact: <sip:100@%s>\r\nMax-Forwards: 70\r\nContent-Length: 0\r\n\r\n", number, to, me, number, to, me)
	c.WriteTo([]byte(msg), net.UDPAddrFromAddrPort(to))
	c.SetReadDeadline(time.Now().Add(time.Second))
	_, _, err = c.ReadFrom(make([]byte, 2000))
	return err == nil, nil
}

// KeysPressed are the dial-pad keys the outside person's side received.
func (c *Call) KeysPressed() string { c.mu.Lock(); defer c.mu.Unlock(); return c.Keys }

// WasCancelled: the bridge gave up before the answer.
func (c *Call) WasCancelled() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.Cancelled }
