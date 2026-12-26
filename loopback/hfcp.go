// SPDX-License-Identifier: AGPL-3.0-or-later

package loopback

// A small client for the HFCP API as a bridge uses it (spec §7, §8, §10):
// the bridge token, HFCP-Act-As, uploads and downloads, and patient retries
// on rate_limited (wait retry_after, send the same request again: the txn
// in it makes that safe).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type hfcpClient struct {
	base  string // the API base, such as https://chat.home.example/v1
	token string // hfcp_bridge_…
	http  *http.Client
}

// HFCPError is an HFCP protocol error (spec §9).
type HFCPError struct {
	Status     int
	Code       string `json:"code"`
	Message    string `json:"message"`
	RetryAfter int    `json:"retry_after"`
}

func (e *HFCPError) Error() string { return fmt.Sprintf("hfcp %d %s: %s", e.Status, e.Code, e.Message) }

func isCode(err error, code string) bool {
	var e *HFCPError
	return errors.As(err, &e) && e.Code == code
}

// do sends JSON (or raw bytes with ctype), acting as actAs when set.
func (c *hfcpClient) do(ctx context.Context, method, path, actAs string, in, out any) error {
	var body []byte
	ctype := "application/json"
	switch v := in.(type) {
	case nil:
	case rawBody:
		body, ctype = v.data, v.ctype
	default:
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		if in != nil {
			req.Header.Set("Content-Type", ctype)
		}
		if actAs != "" {
			req.Header.Set("HFCP-Act-As", actAs)
		}
		res, err := c.http.Do(req)
		if err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
		res.Body.Close()
		if err != nil {
			return err
		}
		if res.StatusCode >= 400 {
			var eb struct{ Error HFCPError }
			json.Unmarshal(b, &eb)
			e := &eb.Error
			e.Status = res.StatusCode
			if e.Code == "rate_limited" && attempt < 20 {
				wait := e.RetryAfter
				if wait < 1 {
					wait, _ = strconv.Atoi(res.Header.Get("Retry-After"))
				}
				select {
				case <-time.After(time.Duration(max(wait, 1)) * time.Second):
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return e
		}
		if out != nil && len(b) > 0 {
			return json.Unmarshal(b, out)
		}
		return nil
	}
}

type rawBody struct {
	data  []byte
	ctype string
}

// upload stores a file as the bridge (POST /media); it may then send it as
// anyone it acts as.
func (c *hfcpClient) upload(ctx context.Context, data []byte, ctype string) (string, error) {
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	var f struct {
		ID string `json:"id"`
	}
	err := c.do(ctx, "POST", "/media", "", rawBody{data, ctype}, &f)
	return f.ID, err
}

// download fetches a file from the HFCP server, and nowhere else.
func (c *hfcpClient) download(ctx context.Context, raw string, limit int64) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	base, _ := url.Parse(c.base)
	if u.Scheme != base.Scheme || u.Host != base.Host {
		return nil, fmt.Errorf("refusing to fetch %s: not the HFCP server", u.Host)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("download: HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("file over %d bytes", limit)
	}
	return b, err
}

// --- the wire objects the bridge reads ---

type hfcpEvent struct {
	Seq  int64           `json:"seq"`
	Type string          `json:"type"`
	Conv string          `json:"conv"`
	Data json.RawMessage `json:"data"`
}

type hfcpOrigin struct {
	Net        string `json:"net"`
	RemoteID   string `json:"remote_id,omitempty"`
	RemoteFrom string `json:"remote_from,omitempty"`
}

type hfcpFile struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Mime string `json:"mime,omitempty"`
	URL  string `json:"url,omitempty"`
}

type hfcpMessage struct {
	ID   string `json:"id"`
	From struct {
		Addr   string `json:"addr"`
		Device string `json:"device"`
	} `json:"from"`
	Body *struct {
		Text string `json:"text"`
	} `json:"body"`
	ReplyTo *string     `json:"reply_to"`
	Files   []hfcpFile  `json:"files"`
	Origin  *hfcpOrigin `json:"origin"`
	Deleted bool        `json:"deleted"`
}

type hfcpConv struct {
	ID      string `json:"id"`
	Members []struct {
		Addr        string `json:"addr"`
		DisplayName string `json:"display_name"`
	} `json:"members"`
}

// hfcpBridge is GET /bridge (§10.1): the bridge's network, its owner (the
// one person it works for), its own user (*loop/<owner>) and the device
// its sends carry.
type hfcpBridge struct {
	ID     string `json:"id"`
	Net    string `json:"net"`
	Owner  string `json:"owner"`
	User   string `json:"user"`
	Device string `json:"device"`
}
