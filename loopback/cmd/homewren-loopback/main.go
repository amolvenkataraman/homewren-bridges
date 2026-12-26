// SPDX-License-Identifier: AGPL-3.0-or-later

// Command homewren-loopback runs the reference bridge to Loop, the imaginary
// network. See ../../README.md.
//
// Environment:
//
//	HOMEWREN_URL           the server's API base, such as https://chat.home.example/v1
//	HOMEWREN_BRIDGE_TOKEN  the bridge token (hfcp_bridge_…)
//	BRIDGE_STATE_DIR       where its cursors and Loop itself are kept (default ./loopback-state)
//	REMOTE_CONTROL_ADDR    optional loopback address for Loop's remote control (tests)
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"homewren-bridges/loopback"
)

func main() {
	if err := renamed(); err != nil {
		log.Fatal(err)
	}
	dir := os.Getenv("BRIDGE_STATE_DIR")
	if dir == "" {
		dir = "loopback-state"
	}
	b, err := loopback.New(loopback.Config{
		HFCPURL:     os.Getenv("HOMEWREN_URL"),
		Token:       os.Getenv("HOMEWREN_BRIDGE_TOKEN"),
		StateDir:    dir,
		ControlAddr: os.Getenv("REMOTE_CONTROL_ADDR"),
		Log:         log.New(os.Stderr, "loopback: ", log.LstdFlags),
	})
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := b.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

// renamed says which settings still have their old names: they would
// otherwise be ignored.
func renamed() error {
	var out []string
	for _, k := range []string{"URL", "BRIDGE_TOKEN"} {
		if os.Getenv("HCP_"+k) != "" {
			out = append(out, "HCP_"+k+" is now HOMEWREN_"+k)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return errors.New("renamed settings: " + strings.Join(out, ", "))
}
