// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"homewren-bridges/phone/bridge"
	"homewren-bridges/phone/fakesip"
	"homewren-bridges/phone/hfcp"
)

// process is what a bridge in a process of its own is told: its config,
// and what the config file never has.
type process struct {
	Config                   bridge.Config
	Token, Password, Key, CA string
}

func bridgeProcess(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	var p process
	if err := json.Unmarshal(b, &p); err != nil {
		log.Fatal(err)
	}
	cfg := p.Config
	cfg.HFCPToken, cfg.Fast = p.Token, true
	l := &cfg.Lines[0]
	l.SIP.Password, l.Texts.Key, l.SIP.RootCAs = p.Password, p.Key, x509.NewCertPool()
	l.SIP.RootCAs.AppendCertsFromPEM([]byte(p.CA))
	br, err := bridge.New(cfg, nil)
	if err != nil {
		log.Fatal(err)
	}
	log.Fatal(br.Run(context.Background()))
}

// killed runs the bridge as its own process, puts a call through it, and
// kills it with SIGKILL while Alice and her friend talk.
func (r *rig) killed() (*fakesip.Call, hfcp.Call) {
	t := r.t
	t.Helper()
	r.stop()
	l := r.cfg.Lines[0]
	b, err := json.Marshal(process{Config: r.cfg, Token: r.cfg.HFCPToken, Password: l.SIP.Password, Key: l.Texts.Key, CA: string(r.sip.PEM)})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "process.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "HOMEWREN_PHONE_TEST_PROCESS="+path)
	cmd.Stdout, cmd.Stderr = r.logs, r.logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	dead := false
	kill := func() {
		if !dead {
			dead = true
			cmd.Process.Kill()
			cmd.Wait()
		}
	}
	defer kill()
	waitFor(t, "registration", r.sip.Registered)
	r.connected()
	r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone})
	k := r.place(r.alice, r.open(r.alice, friend))
	a := r.alice.media(k.ID, aliceTone)
	r.alice.seen("an answer", state("active"))
	r.hear("connected", hearing{"Alice", a, friendTone})
	c := r.sip.Last()
	kill()
	time.Sleep(300 * time.Millisecond)
	if !c.Up() {
		t.Fatal("the call ended by itself")
	}
	return c, k
}

// The bridge is killed in a call. The next start works, and ends the call
// at the phone company and here.
func TestKilledInACall(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	c, k := r.killed()
	r.start()
	down(t, c)
	r.alice.seen("the end", func(c hfcp.Call) bool { return c.ID == k.ID && c.State == "ended" })
	// And it all works again.
	r.place(r.alice, r.open(r.alice, friend))
	r.alice.seen("an answer", state("active"))
}

// The same with a server that is away: the phone company hears of the end
// all the same, and callers can leave a message meanwhile.
func TestKilledWithServerDown(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	c, _ := r.killed()
	r.s.kill()
	n := r.sip.Count("REGISTER")
	failed := r.run()
	down(t, c)
	waitFor(t, "a new registration", func() bool { return r.sip.Count("REGISTER") >= n+2 })
	time.Sleep(300 * time.Millisecond)
	in := r.call(fakesip.Phone{})
	up(t, in)
	time.Sleep(intro)
	in.Say(friendTone)
	time.Sleep(2 * time.Second)
	in.Hangup()
	r.s.launch()
	message := func(m message) bool { return m.Type == "msg.file" }
	for end := time.Now().Add(30 * time.Second); r.alice.count(message) == 0 && time.Now().Before(end); { // it asks every 8 s
		time.Sleep(100 * time.Millisecond)
	}
	r.alice.got("the message", message)
	select {
	case err := <-failed:
		t.Fatal(err)
	default:
	}
}

// And with one that refuses the bridge, or that something else answers for.
func TestKilledWithServerUnusable(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"refuses": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(401)
			w.Write([]byte(`{"error":{"code":"unauthorized","message":"no"}}`))
		},
		"nonsense": func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("<html>Welcome to our Wi-Fi")) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "telnyx", nil)
			c, _ := r.killed()
			s := httptest.NewServer(answer)
			defer s.Close()
			r.cfg.HFCPURL = s.URL + "/v1"
			failed := r.run()
			down(t, c)
			if name == "refuses" { // nothing is left to do: it says so and stops
				select {
				case <-failed:
				case <-time.After(20 * time.Second):
					t.Error("it goes on")
				}
			}
		})
	}
}

// What the bridge reads, against what a real homewren sends while a call is on:
// everything decodes, and nothing the bridge goes by is missing.
func TestWireTypes(t *testing.T) {
	r := newRig(t, "telnyx", nil)
	r.sip.SetPhone(friend, fakesip.Phone{Tone: friendTone})
	conv := r.open(r.alice, friend)
	k := r.place(r.alice, conv)
	r.alice.seen("an answer", state("active"))
	msg := r.alice.say(conv, "hello")
	cl := &hfcp.Client{Base: r.cfg.HFCPURL, Token: r.cfg.HFCPToken}
	ctx := t.Context()

	live, err := cl.LiveCalls(ctx)
	if err != nil || len(live) != 1 || live[0].ID != k.ID || live[0].State != "active" || live[0].Line != r.id+"/us" || live[0].StartedAt.IsZero() {
		t.Errorf("/bridge/calls: %+v, %v", live, err)
	}
	var self hfcp.Bridge
	if err := cl.Do(ctx, "GET", "/bridge", "", nil, &self); err != nil || self.ID != r.id || self.Owner != "alice" || self.User == "" || self.Net != "tel" || len(self.Features) == 0 {
		t.Errorf("/bridge: %+v, %v", self, err)
	}
	var c hfcp.Conversation
	if err := cl.Do(ctx, "GET", "/conversations/"+conv, "", nil, &c); err != nil || c.Type != "direct" || !c.Has("alice") || !c.Has("tel/"+friend) {
		t.Errorf("/conversations: %+v, %v", c, err)
	}
	var m hfcp.Message
	if err := cl.Do(ctx, "GET", "/messages/"+msg, "", nil, &m); err != nil || m.Text() != "hello" || m.From.Addr != "alice" || m.Conv != conv {
		t.Errorf("/messages: %+v, %v", m, err)
	}
	file, err := cl.Upload(ctx, []byte("hello"), "text/plain")
	if err != nil || file.ID == "" || file.Size != 5 {
		t.Errorf("/media: %+v, %v", file, err)
	}
	_, evs, err := cl.Events(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, ev := range evs {
		var err error
		ok := true
		switch {
		case strings.HasPrefix(ev.Type, "call."):
			var x hfcp.Call
			err = json.Unmarshal(ev.Data, &x)
			ok = x.ID == k.ID && x.By == "alice" && x.Remote.Addr == "tel/"+friend && x.Remote.State != "" && x.Line.ID == r.id+"/us" && !x.StartedAt.IsZero()
		case ev.Type == "msg.new":
			var x hfcp.Message
			err = json.Unmarshal(ev.Data, &x)
			ok = x.ID != "" && x.From.Addr != "" && x.Conv != ""
		case ev.Type == "bridge.open":
			var x hfcp.Open
			err = json.Unmarshal(ev.Data, &x)
			ok = x.ID != "" && x.Target == friend && x.By == "alice"
		default:
			continue
		}
		seen[ev.Type] = true
		if err != nil || !ok {
			t.Errorf("%s: %v: %s", ev.Type, err, ev.Data)
		}
	}
	for _, x := range []string{"call.started", "call.updated", "msg.new", "bridge.open"} {
		if !seen[x] {
			t.Errorf("no %s", x)
		}
	}
}
