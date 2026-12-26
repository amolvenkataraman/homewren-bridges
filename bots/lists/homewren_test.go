// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// The end-to-end test runs a real homewren (built from ../../../homewren, or
// $HOMEWREN_SRC) on a port in 19000–19099, against its own database, created and
// dropped with psql. It needs DATABASE_URL, as the server's tests do.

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
	"testing"
	"time"
)

var (
	homewrenBin string
	buildErr    error
)

func TestMain(m *testing.M) {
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

// port finds a free port in 19000–19099.
func port(t *testing.T) int {
	start := os.Getpid() % 100
	for i := range 100 {
		p := 19000 + (start+i)%100
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			l.Close()
			return p
		}
	}
	t.Fatal("no free port in 19000-19099")
	return 0
}

// startHomewren starts homewren with an admin account "alice" and returns its API base.
func startHomewren(t *testing.T) string {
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
	name := fmt.Sprintf("homewren_lists_e2e_%d", os.Getpid())
	psql(t, "DROP DATABASE IF EXISTS "+name)
	psql(t, "CREATE DATABASE "+name)
	t.Cleanup(func() { psql(t, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, _ := url.Parse(os.Getenv("DATABASE_URL"))
	u.Path = "/" + name
	p := port(t)
	base := fmt.Sprintf("http://127.0.0.1:%d", p)
	env := append(os.Environ(), "DATABASE_URL="+u.String(), fmt.Sprintf("HOMEWREN_LISTEN=127.0.0.1:%d", p),
		"HOMEWREN_DATA_DIR="+t.TempDir(), "HOMEWREN_PUBLIC_URL="+base, "HOMEWREN_CALLS=off", "HOMEWREN_ALLOW_REGISTER=true")
	admin := exec.Command(homewrenBin, "-create-admin", "alice")
	admin.Env, admin.Stdin = env, strings.NewReader("alice-password\n")
	if out, err := admin.CombinedOutput(); err != nil {
		t.Fatalf("create admin: %v\n%s", err, out)
	}
	cmd := exec.Command(homewrenBin, "-insecure-plaintext-for-testing")
	cmd.Env = env
	logf, _ := os.Create(filepath.Join(t.TempDir(), "homewren.log"))
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill() // by PID: this process only
		cmd.Wait()
		logf.Close()
		if t.Failed() {
			b, _ := os.ReadFile(logf.Name())
			if len(b) > 4000 {
				b = b[len(b)-4000:]
			}
			t.Logf("homewren log:\n%s", b)
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := http.Get(base + "/.well-known/hfcp")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("homewren didn't start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return base + "/v1"
}

// person is a signed-in account, driven over plain HTTP like an app.
type person struct {
	t     *testing.T
	base  string
	addr  string
	token string
}

func login(t *testing.T, base, user, password string) *person {
	p := &person{t: t, base: base, addr: user}
	var out struct {
		Token string `json:"token"`
	}
	p.must("POST", "/auth/login", map[string]string{"username": user, "password": password}, &out)
	p.token = out.Token
	return p
}

func register(t *testing.T, base, user string) *person {
	(&person{t: t, base: base}).must("POST", "/auth/register", map[string]string{"username": user, "password": user + "-password",
		"display_name": strings.ToUpper(user[:1]) + user[1:]}, nil)
	return login(t, base, user, user+"-password")
}

func (p *person) must(method, path string, in, out any) {
	p.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, p.base+path, body)
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 400 {
		p.t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			p.t.Fatal(err)
		}
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
