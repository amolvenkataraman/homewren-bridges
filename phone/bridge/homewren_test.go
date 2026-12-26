// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge_test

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
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The end-to-end tests run a real homewren (built from ../../../homewren, or
// $HOMEWREN_SRC) against its own database, created and dropped with psql.
// They need DATABASE_URL, as the server's tests do.

var (
	homewrenBin string
	buildErr    error
	dbSerial    atomic.Int64
)

func TestMain(m *testing.M) {
	if p := os.Getenv("HOMEWREN_PHONE_TEST_PROCESS"); p != "" {
		bridgeProcess(p)
		return
	}
	code := func() int {
		if os.Getenv("DATABASE_URL") == "" {
			return m.Run()
		}
		dir, err := os.MkdirTemp("", "homewren-bin-")
		if err != nil {
			buildErr = err
			return m.Run()
		}
		defer os.RemoveAll(dir)
		src := os.Getenv("HOMEWREN_SRC")
		if src == "" {
			src, _ = filepath.Abs(filepath.Join("..", "..", "..", "homewren"))
		}
		homewrenBin = filepath.Join(dir, "homewren")
		cmd := exec.Command("go", "build", "-o", homewrenBin, "./cmd/homewren")
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("building homewren in %s: %v\n%s", src, err, out)
		}
		return m.Run()
	}()
	os.Exit(code)
}

// server is one homewren process with its own database.
type server struct {
	t    *testing.T
	base string // http://127.0.0.1:port
	cmd  *exec.Cmd
	env  []string
	logf *os.File
}

func psql(t *testing.T, sql string) {
	t.Helper()
	u, err := url.Parse(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/postgres"
	out, err := exec.Command("psql", u.String(), "-v", "ON_ERROR_STOP=1", "-q", "-c", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %s: %v\n%s", sql, err, out)
	}
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startHomewren starts homewren with an admin account "alice" (password "alice-password").
func startHomewren(t *testing.T) *server {
	t.Helper()
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("DATABASE_URL is not set")
	}
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql is needed to make the test database")
	}
	name := fmt.Sprintf("homewren_phone_e2e_%d_%d", os.Getpid(), dbSerial.Add(1))
	psql(t, "DROP DATABASE IF EXISTS "+name)
	psql(t, "CREATE DATABASE "+name)
	t.Cleanup(func() { psql(t, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, _ := url.Parse(os.Getenv("DATABASE_URL"))
	u.Path = "/" + name
	port := freePort(t)
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	env := append(os.Environ(),
		"DATABASE_URL="+u.String(),
		fmt.Sprintf("HOMEWREN_LISTEN=127.0.0.1:%d", port),
		"HOMEWREN_DATA_DIR="+t.TempDir(),
		"HOMEWREN_PUBLIC_URL="+base,
		"HOMEWREN_ALLOW_REGISTER=false", "HOMEWREN_AUTH_BURST=100",
		fmt.Sprintf("HOMEWREN_MEDIA_UDP=127.0.0.1:%d", freePort(t)), "HOMEWREN_MEDIA_TCP=off", "HOMEWREN_MEDIA_IPS=127.0.0.1",
	)
	admin := exec.Command(homewrenBin, "-create-admin", "alice")
	admin.Env, admin.Stdin = env, strings.NewReader("alice-password\n")
	if out, err := admin.CombinedOutput(); err != nil {
		t.Fatalf("create admin: %v\n%s", err, out)
	}
	logf, _ := os.Create(filepath.Join(t.TempDir(), "homewren.log"))
	s := &server{t: t, base: base, env: env, logf: logf}
	t.Cleanup(func() {
		s.kill()
		logf.Close()
		if t.Failed() {
			b, _ := os.ReadFile(logf.Name())
			t.Logf("homewren log:\n%s", tail(string(b), 4000))
		}
	})
	s.launch()
	return s
}

// launch starts homewren (again) and waits until it answers.
func (s *server) launch() {
	t := s.t
	t.Helper()
	cmd := exec.Command(homewrenBin, "-insecure-plaintext-for-testing")
	cmd.Env = s.env
	cmd.Stdout, cmd.Stderr = s.logf, s.logf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s.cmd = cmd
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := http.Get(s.base + "/.well-known/hfcp")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("homewren didn't start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// kill stops homewren, by PID: this process only. Its database stays, so
// launch can start it again (an outage).
func (s *server) kill() {
	if s.cmd == nil {
		return
	}
	s.cmd.Process.Kill()
	s.cmd.Wait()
	s.cmd = nil
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// person is a signed-in HFCP account.
type person struct {
	s     *server
	addr  string
	token string
	feed  *feed
}

func (s *server) login(user, password string) *person {
	p := &person{s: s, addr: user}
	var out struct {
		Token string `json:"token"`
	}
	p.must("POST", "/auth/login", map[string]string{"username": user, "password": password}, &out)
	p.token = out.Token
	return p
}

func (s *server) register(user string) *person {
	(&person{s: s}).must("POST", "/auth/register", map[string]string{"username": user, "password": user + "-password", "display_name": strings.ToUpper(user[:1]) + user[1:]}, nil)
	return s.login(user, user+"-password")
}

func (p *person) call(method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, p.s.base+"/v1"+path, body)
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 400 {
		return res.StatusCode, fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	if out != nil && len(b) > 0 {
		return res.StatusCode, json.Unmarshal(b, out)
	}
	return res.StatusCode, nil
}

func (p *person) must(method, path string, in, out any) {
	p.s.t.Helper()
	if _, err := p.call(method, path, in, out); err != nil {
		p.s.t.Fatal(err)
	}
}

func (p *person) upload(data []byte, ctype string) string {
	req, _ := http.NewRequest("POST", p.s.base+"/v1/media", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", ctype)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.s.t.Fatal(err)
	}
	defer res.Body.Close()
	var f struct {
		ID string `json:"id"`
	}
	json.NewDecoder(res.Body).Decode(&f)
	if f.ID == "" {
		p.s.t.Fatalf("upload: %d", res.StatusCode)
	}
	return f.ID
}

func (p *person) download(raw string) []byte {
	req, _ := http.NewRequest("GET", raw, nil)
	req.Header.Set("Authorization", "Bearer "+p.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.s.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		p.s.t.Fatalf("download %s: %d", raw, res.StatusCode)
	}
	return b
}

// waitFor polls until ok or fails after 10 s.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(30 * time.Millisecond)
	}
}
