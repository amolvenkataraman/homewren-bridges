// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// A small client for the parts of the HFCP client API a bot uses (spec §7,
// §8, §11): a bearer token, JSON in and out, the long-poll event feed, and
// patient retries when the server says rate_limited.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type client struct {
	base  string // the API base from discovery, such as https://chat.home.example/v1
	token string // hfcp_bot_…
	http  *http.Client
}

// apiError is an HFCP error (spec §9).
type apiError struct {
	Status     int
	Code       string `json:"code"`
	Message    string `json:"message"`
	RetryAfter int    `json:"retry_after"`
}

func (e *apiError) Error() string { return fmt.Sprintf("hfcp %d %s: %s", e.Status, e.Code, e.Message) }

func isCode(err error, code string) bool {
	var e *apiError
	return errors.As(err, &e) && e.Code == code
}

func (c *client) do(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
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
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := c.http.Do(req)
		if err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
		res.Body.Close()
		if err != nil {
			return err
		}
		if res.StatusCode >= 400 {
			var eb struct{ Error apiError }
			json.Unmarshal(b, &eb)
			e := &eb.Error
			e.Status = res.StatusCode
			if e.Code == "rate_limited" && attempt < 10 {
				// Wait as told, then send the very same request again.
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

// --- the wire objects this bot reads (only the fields it needs) ---

type event struct {
	Seq  int64           `json:"seq"`
	Type string          `json:"type"`
	Conv string          `json:"conv"`
	Data json.RawMessage `json:"data"`
}

type span struct {
	T    string `json:"t"`
	S    int    `json:"s"`
	E    int    `json:"e"`
	Addr string `json:"addr,omitempty"`
}

type message struct {
	ID   string `json:"id"`
	Conv string `json:"conv"`
	From struct {
		Addr string `json:"addr"`
	} `json:"from"`
	Body *struct {
		Text  string `json:"text"`
		Spans []span `json:"spans"`
	} `json:"body"`
	ReplyTo *string `json:"reply_to"`
	Deleted bool    `json:"deleted"`
}

type interaction struct {
	ID      string                     `json:"id"`
	Kind    string                     `json:"kind"` // command or action
	Conv    string                     `json:"conv"`
	By      string                     `json:"by"`
	Command string                     `json:"command"`
	Options map[string]json.RawMessage `json:"options"`
	Message string                     `json:"message"`
	Action  string                     `json:"action"`
	Expired bool                       `json:"expired"`
}

type action struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Style string `json:"style,omitempty"`
}

// localpart drops any @domain, for comparing addresses.
func localpart(addr string) string {
	if i := strings.IndexByte(addr, '@'); i >= 0 {
		return addr[:i]
	}
	return addr
}
