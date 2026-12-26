// SPDX-License-Identifier: AGPL-3.0-or-later

package discordapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Dispatch is one Gateway event for the application.
type Dispatch struct {
	Type string
	Data json.RawMessage
}

// FatalError ends the Gateway: Discord refused the token or the intents.
type FatalError struct {
	Code   websocket.StatusCode
	Reason string
}

func (e *FatalError) Error() string {
	hint := ""
	switch e.Code {
	case 4004:
		hint = " (the bot token is wrong)"
	case 4014:
		hint = " (switch on the Message Content intent in the Discord developer portal)"
	}
	return fmt.Sprintf("discord gateway closed %d %s%s", e.Code, e.Reason, hint)
}

// Gateway keeps one bot session open: hello, heartbeats, identify, resume
// after drops, and dispatches handed to Events in order.
type Gateway struct {
	REST    *REST
	URL     string // optional: skip GET /gateway/bot (tests)
	Intents int
	// Optional intents are asked for too, and given up if Discord refuses
	// them (privileged ones that are off in the developer portal).
	Optional int
	Log      *log.Logger
	// MinBackoff is the first wait before reconnecting (default one second).
	MinBackoff time.Duration

	Events chan Dispatch // dispatches, in order (READY and RESUMED included)

	mu        sync.Mutex
	seq       int64
	sessionID string
	resumeURL string

	live       atomic.Bool // identified or resumed, and still connected
	identifies atomic.Int64
	resumes    atomic.Int64
}

// NewGateway makes a Gateway; read Events while Run runs.
func NewGateway(rest *REST, intents int) *Gateway {
	return &Gateway{REST: rest, Intents: intents, Events: make(chan Dispatch, 1024)}
}

// Counts reports identifies and resumes so far (for tests and logs).
func (g *Gateway) Counts() (identifies, resumes int64) { return g.identifies.Load(), g.resumes.Load() }

// Live reports whether the session is up: what Discord last said holds.
func (g *Gateway) Live() bool { return g.live.Load() }

func (g *Gateway) logf(f string, a ...any) {
	if g.Log != nil {
		g.Log.Printf(f, a...)
	}
}

// Run connects and reconnects until ctx ends or Discord refuses the bot.
func (g *Gateway) Run(ctx context.Context) error {
	min := g.MinBackoff
	if min <= 0 {
		min = time.Second
	}
	backoff := min
	for {
		start := time.Now()
		err := g.session(ctx)
		g.live.Store(false)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var fe *FatalError
		if errors.As(err, &fe) {
			if fe.Code != 4014 || g.Optional == 0 {
				return err
			}
			// Discord doesn't say which intent it refused: try without the
			// optional ones; if one of the others is off, that ends it.
			g.Optional = 0
			g.logf("discord gateway: connecting without the Presence Intent, so people's Discord presence isn't shown (switch it on in the Discord developer portal if you want it)")
			wait := 5 * time.Second // Discord takes one identify every five seconds
			if g.MinBackoff > 0 {
				wait = g.MinBackoff
			}
			if sleep(ctx, wait) != nil {
				return ctx.Err()
			}
			continue
		}
		g.logf("discord gateway: %v; reconnecting", err)
		if time.Since(start) > time.Minute {
			backoff = min
		}
		if sleep(ctx, backoff+time.Duration(rand.Int64N(int64(backoff)))) != nil {
			return ctx.Err()
		}
		if backoff < time.Minute {
			backoff *= 2
		}
	}
}

type invalidSession struct{ resumable bool }

func (e invalidSession) Error() string { return "invalid session" }

// session runs one connection.
func (g *Gateway) session(ctx context.Context) error {
	g.mu.Lock()
	target, resuming := g.resumeURL, g.sessionID != ""
	g.mu.Unlock()
	if !resuming || target == "" {
		target = g.URL
		if target == "" {
			u, err := g.REST.GatewayURL(ctx)
			if err != nil {
				var de *Error
				if errors.As(err, &de) && de.Status == 401 {
					return &FatalError{Code: 4004, Reason: "unauthorized"}
				}
				return err
			}
			target = u
		}
	}
	u, err := url.Parse(target)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("v", "10")
	q.Set("encoding", "json")
	u.RawQuery = q.Encode()
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	conn, _, err := websocket.Dial(dctx, u.String(), nil)
	cancel()
	if err != nil {
		return err
	}
	conn.SetReadLimit(32 << 20) // GUILD_CREATE for a big server is large
	defer conn.CloseNow()

	cctx, stop := context.WithCancel(ctx)
	defer stop()
	var wmu sync.Mutex
	send := func(p any) error {
		b, err := json.Marshal(p)
		if err != nil {
			return err
		}
		wmu.Lock()
		defer wmu.Unlock()
		wctx, cancel := context.WithTimeout(cctx, 10*time.Second)
		defer cancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}
	read := func() (Payload, error) {
		var p Payload
		_, b, err := conn.Read(cctx)
		if err != nil {
			if c := websocket.CloseStatus(err); c >= 4000 {
				switch c {
				case 4004, 4010, 4011, 4012, 4013, 4014:
					return p, &FatalError{Code: c, Reason: closeReason(err)}
				case 4007, 4009: // bad seq, session timed out: start over
					g.forget()
				}
			}
			return p, err
		}
		err = json.Unmarshal(b, &p)
		return p, err
	}

	hello, err := read()
	if err != nil {
		return err
	}
	if hello.Op != OpHello {
		return fmt.Errorf("expected hello, got op %d", hello.Op)
	}
	var h struct {
		Interval int64 `json:"heartbeat_interval"`
	}
	json.Unmarshal(hello.D, &h)
	if h.Interval <= 0 {
		return fmt.Errorf("bad heartbeat interval")
	}
	interval := time.Duration(h.Interval) * time.Millisecond

	var acked atomic.Bool
	acked.Store(true)
	beat := func() error {
		g.mu.Lock()
		s := g.seq
		g.mu.Unlock()
		var d any
		if s > 0 {
			d = s
		}
		return send(map[string]any{"op": OpHeartbeat, "d": d})
	}
	go func() {
		t := time.NewTimer(time.Duration(rand.Float64() * float64(interval)))
		defer t.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case <-t.C:
			}
			if !acked.Load() {
				g.logf("discord gateway: no heartbeat ACK; reconnecting")
				conn.Close(4000, "zombie") // not 1000: keeps the session resumable
				return
			}
			acked.Store(false)
			if beat() != nil {
				return
			}
			t.Reset(interval)
		}
	}()

	g.mu.Lock()
	sid, seq := g.sessionID, g.seq
	g.mu.Unlock()
	if sid != "" {
		g.resumes.Add(1)
		err = send(map[string]any{"op": OpResume, "d": map[string]any{"token": g.REST.Token, "session_id": sid, "seq": seq}})
	} else {
		g.identifies.Add(1)
		err = send(map[string]any{"op": OpIdentify, "d": map[string]any{
			"token":      g.REST.Token,
			"intents":    g.Intents | g.Optional,
			"properties": map[string]string{"os": "linux", "browser": "homewren-bridges", "device": "homewren-bridges"},
		}})
	}
	if err != nil {
		return err
	}

	for {
		p, err := read()
		if err != nil {
			return err
		}
		switch p.Op {
		case OpDispatch:
			if p.S != nil {
				g.mu.Lock()
				g.seq = *p.S
				g.mu.Unlock()
			}
			if p.T == "READY" || p.T == "RESUMED" {
				g.live.Store(true)
			}
			if p.T == "READY" {
				var r Ready
				json.Unmarshal(p.D, &r)
				g.mu.Lock()
				g.sessionID, g.resumeURL = r.SessionID, r.ResumeGatewayURL
				g.mu.Unlock()
			}
			select {
			case g.Events <- Dispatch{Type: p.T, Data: p.D}:
			case <-ctx.Done():
				return ctx.Err()
			}
		case OpHeartbeat:
			if err := beat(); err != nil {
				return err
			}
		case OpHeartbeatACK:
			acked.Store(true)
		case OpReconnect:
			conn.Close(4000, "reconnect")
			return fmt.Errorf("discord asked to reconnect")
		case OpInvalidSession:
			var resumable bool
			json.Unmarshal(p.D, &resumable)
			if !resumable {
				g.forget()
			}
			conn.Close(4000, "invalid session")
			// Discord asks for a short random wait before identifying again.
			if g.MinBackoff <= 0 {
				sleep(ctx, time.Second+time.Duration(rand.Int64N(int64(4*time.Second))))
			}
			return invalidSession{resumable}
		}
	}
}

func (g *Gateway) forget() {
	g.mu.Lock()
	g.sessionID, g.resumeURL, g.seq = "", "", 0
	g.mu.Unlock()
}

func closeReason(err error) string {
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		return strings.TrimSpace(ce.Reason)
	}
	return ""
}
