// SPDX-License-Identifier: AGPL-3.0-or-later

// Command lists is a household shopping-list bot for HFCP (spec §11). It
// talks only to your own HFCP server: no other host, no cloud, no AI. See
// README.md.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

func main() {
	if err := renamed(); err != nil {
		log.Fatal(err)
	}
	base, token := os.Getenv("HOMEWREN_URL"), os.Getenv("HOMEWREN_BOT_TOKEN")
	if base == "" || token == "" {
		log.Fatal("HOMEWREN_URL (the server's API base, such as https://chat.home.example/v1) and HOMEWREN_BOT_TOKEN are required")
	}
	state := os.Getenv("LISTS_STATE")
	if state == "" {
		state = "lists.json"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runBot(ctx, base, token, state, log.New(os.Stderr, "lists: ", log.LstdFlags)); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

func runBot(ctx context.Context, base, token, state string, logger *log.Logger) error {
	u, err := url.Parse(base)
	if err != nil {
		return err
	}
	// The token must never cross the network in the clear.
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost")) {
		return errors.New("HOMEWREN_URL must be https (plain http only to this machine, for testing)")
	}
	st, err := openStore(state)
	if err != nil {
		return err
	}
	b := &bot{c: &client{base: strings.TrimRight(base, "/"), token: token, http: http.DefaultClient}, st: st, log: logger}
	return b.run(ctx)
}

// renamed says which settings still have their old names: they would
// otherwise be ignored.
func renamed() error {
	var out []string
	for _, k := range []string{"URL", "BOT_TOKEN"} {
		if os.Getenv("HCP_"+k) != "" {
			out = append(out, "HCP_"+k+" is now HOMEWREN_"+k)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return errors.New("renamed settings: " + strings.Join(out, ", "))
}
