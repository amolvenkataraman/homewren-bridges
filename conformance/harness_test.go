// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance

// The harness: a real homewren with its own database, the bridge under test as
// a child process, HFCP accounts driven over HTTP like apps, and a client for
// the bridge's remote control (the "people on the other network").

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	homewrenBin string
	bridgeCmd   []string
	setupErr    error
	discordBin  string
	discordErr  error
	dbSerial    int
)

func TestMain(m *testing.M) {
	code := func() int {
		if os.Getenv("DATABASE_URL") == "" {
			return m.Run()
		}
		dir, err := os.MkdirTemp("", "homewren-conformance-")
		if err != nil {
			setupErr = err
			return m.Run()
		}
		defer os.RemoveAll(dir)
		homewrenBin = os.Getenv("HOMEWREN_BIN")
		if homewrenBin == "" {
			src := os.Getenv("HOMEWREN_SRC")
			if src == "" {
				src, _ = filepath.Abs(filepath.Join("..", "..", "homewren"))
			}
			homewrenBin = filepath.Join(dir, "homewren")
			if setupErr = goBuild(src, "./cmd/homewren", homewrenBin); setupErr != nil {
				return m.Run()
			}
		}
		if c := os.Getenv("BRIDGE_CMD"); c != "" {
			bridgeCmd = strings.Fields(c)
		} else {
			// The reference bridge, by default.
			src, _ := filepath.Abs(filepath.Join("..", "loopback"))
			bin := filepath.Join(dir, "homewren-loopback")
			if setupErr = goBuild(src, "./cmd/homewren-loopback", bin); setupErr != nil {
				return m.Run()
			}
			bridgeCmd = []string{bin}
			// And the Discord bridge's adapter, for TestConformanceDiscord.
			src, _ = filepath.Abs(filepath.Join("..", "discord"))
			discordBin = filepath.Join(dir, "homewren-discord-conformance")
			discordErr = goBuild(src, "./cmd/homewren-discord-conformance", discordBin)
		}
		return m.Run()
	}()
	os.Exit(code)
}

func goBuild(dir, pkg, out string) error {
	cmd := exec.Command("go", "build", "-o", out, pkg)
	cmd.Dir = dir
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("building %s in %s: %v\n%s", pkg, dir, err, b)
	}
	return nil
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func psql(t *testing.T, sql string) {
	t.Helper()
	u, err := url.Parse(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/postgres"
	if out, err := exec.Command("psql", u.String(), "-v", "ON_ERROR_STOP=1", "-q", "-c", sql).CombinedOutput(); err != nil {
		t.Fatalf("psql %s: %v\n%s", sql, err, out)
	}
}

var portMu sync.Mutex
var portNext = os.Getpid() % 100

// port finds a free port in 19000–19099.
func port(t *testing.T) int {
	portMu.Lock()
	defer portMu.Unlock()
	for range 100 {
		p := 19000 + portNext%100
		portNext++
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			l.Close()
			return p
		}
	}
	t.Fatal("no free port in 19000-19099")
	return 0
}

// proc is a child process, logged to a file and stopped by its PID.
type proc struct {
	cmd *exec.Cmd
	log string
}

// start runs a child process, logging to a new file in dir (a directory
// that outlives subtests, so a log can be shown at the very end).
func start(t *testing.T, dir, name string, argv, environ []string) *proc {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = environ
	f, err := os.CreateTemp(dir, name+"-*.log")
	logPath := f.Name()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return &proc{cmd: cmd, log: logPath}
}

// kill stops the process at once (SIGKILL: a crash, not a shutdown).
func (p *proc) kill() {
	if p != nil && p.cmd.Process != nil {
		p.cmd.Process.Kill()
		p.cmd.Wait()
	}
}

func (p *proc) tail() string {
	b, err := os.ReadFile(p.log)
	if err != nil {
		return err.Error()
	}
	if len(b) > 3000 {
		b = b[len(b)-3000:]
	}
	return string(b)
}

func waitHTTP(t *testing.T, what, u string, p *proc) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := http.Get(u)
		if err == nil {
			res.Body.Close()
			if res.StatusCode < 500 {
				return
			}
		}
		if p.cmd.ProcessState != nil || time.Now().After(deadline) {
			t.Fatalf("%s didn't start: %v\n%s", what, err, p.tail())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// startHomewren runs homewren with an admin, Alice, and a deliberately small
// per-bridge rate limit, so every bridge meets rate_limited.
func startHomewren(t *testing.T) string {
	t.Helper()
	dbSerial++
	name := fmt.Sprintf("homewren_conformance_%d_%d", os.Getpid(), dbSerial)
	psql(t, "DROP DATABASE IF EXISTS "+name)
	psql(t, "CREATE DATABASE "+name)
	t.Cleanup(func() { psql(t, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, _ := url.Parse(os.Getenv("DATABASE_URL"))
	u.Path = "/" + name
	p := port(t)
	base := fmt.Sprintf("http://127.0.0.1:%d", p)
	environ := append(os.Environ(), "DATABASE_URL="+u.String(), fmt.Sprintf("HOMEWREN_LISTEN=127.0.0.1:%d", p),
		"HOMEWREN_DATA_DIR="+t.TempDir(), "HOMEWREN_PUBLIC_URL="+base, "HOMEWREN_CALLS=off", "HOMEWREN_ALLOW_REGISTER=true",
		"HOMEWREN_BRIDGE_BURST="+env("CONFORMANCE_BRIDGE_BURST", "40"), "HOMEWREN_BRIDGE_RATE="+env("CONFORMANCE_BRIDGE_RATE", "20"))
	admin := exec.Command(homewrenBin, "-create-admin", "alice")
	admin.Env, admin.Stdin = environ, strings.NewReader("alice-password\n")
	if out, err := admin.CombinedOutput(); err != nil {
		t.Fatalf("create admin: %v\n%s", err, out)
	}
	h := start(t, t.TempDir(), "homewren", []string{homewrenBin, "-insecure-plaintext-for-testing"}, environ)
	t.Cleanup(func() {
		h.kill()
		if t.Failed() {
			t.Logf("homewren log:\n%s", h.tail())
		}
	})
	waitHTTP(t, "homewren", base+"/.well-known/hfcp", h)
	return base + "/v1"
}

// --- HFCP accounts ---

type person struct {
	t     *testing.T
	base  string
	addr  string
	token string
	actAs string // HFCP-Act-As, for a bridge token
}

func login(t *testing.T, base, user, password string) *person {
	p := &person{t: t, base: base, addr: user}
	var out struct{ Token string }
	p.must("POST", "/auth/login", map[string]string{"username": user, "password": password}, &out)
	p.token = out.Token
	return p
}

func register(t *testing.T, base, user string) *person {
	(&person{t: t, base: base}).must("POST", "/auth/register", map[string]string{"username": user, "password": user + "-password",
		"display_name": strings.ToUpper(user[:1]) + user[1:]}, nil)
	return login(t, base, user, user+"-password")
}

// raw sends a request and returns the status and the body as it came.
// Requests with the bridge's token share its small per-bridge limit, so
// rate_limited is waited out (Retry-After) and sent again, like a bridge
// does.
func (p *person) raw(method, path string, in any) (int, []byte, error) {
	for attempt := 0; ; attempt++ {
		st, b, wait, err := p.once(method, path, in)
		if st != http.StatusTooManyRequests || attempt >= 20 {
			return st, b, err
		}
		time.Sleep(wait)
	}
}

func (p *person) once(method, path string, in any) (int, []byte, time.Duration, error) {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, p.base+path, body)
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	if p.actAs != "" {
		req.Header.Set("HFCP-Act-As", p.actAs)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, 0, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	wait := time.Second
	if n, e := strconv.Atoi(res.Header.Get("Retry-After")); e == nil && n > 0 {
		wait = time.Duration(n) * time.Second
	}
	return res.StatusCode, b, wait, err
}

// refused sends a request that should fail, and returns its status and
// error code (spec §9).
func (p *person) refused(method, path string, in any) (int, string) {
	p.t.Helper()
	st, b, err := p.raw(method, path, in)
	if err != nil {
		p.t.Fatal(err)
	}
	var e struct{ Error struct{ Code string } }
	json.Unmarshal(b, &e)
	return st, e.Error.Code
}

func (p *person) call(method, path string, in, out any) (int, error) {
	st, b, err := p.raw(method, path, in)
	if err != nil {
		return 0, err
	}
	if st >= 400 {
		return st, fmt.Errorf("%s %s: %d %s", method, path, st, b)
	}
	if out != nil && len(b) > 0 {
		return st, json.Unmarshal(b, out)
	}
	return st, nil
}

func (p *person) must(method, path string, in, out any) {
	p.t.Helper()
	if _, err := p.call(method, path, in, out); err != nil {
		p.t.Fatal(err)
	}
}

func (p *person) upload(data []byte, ctype string) string {
	p.t.Helper()
	req, _ := http.NewRequest("POST", p.base+"/media", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", ctype)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer res.Body.Close()
	var f struct{ ID string }
	json.NewDecoder(res.Body).Decode(&f)
	if f.ID == "" {
		p.t.Fatalf("upload: %d", res.StatusCode)
	}
	return f.ID
}

func (p *person) download(raw string) []byte {
	p.t.Helper()
	req, _ := http.NewRequest("GET", raw, nil)
	req.Header.Set("Authorization", "Bearer "+p.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		p.t.Fatalf("download: %d", res.StatusCode)
	}
	return b
}

// --- the remote control (README.md) ---

type remote struct {
	t    *testing.T
	base string
}

func (r *remote) call(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, r.base+path, body)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		return fmt.Errorf("remote %s %s: %d %s", method, path, res.StatusCode, b)
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (r *remote) must(method, path string, in, out any) {
	r.t.Helper()
	if err := r.call(method, path, in, out); err != nil {
		r.t.Fatal(err)
	}
}

// waitFor polls until ok, for up to 20 s.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
