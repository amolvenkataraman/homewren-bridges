// SPDX-License-Identifier: AGPL-3.0-or-later

// Command homewren-discord bridges Discord channels into an HFCP server, as a
// Discord bot. See README.md.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"homewren-bridges/discord/bridge"
)

func main() {
	cfgPath := flag.String("config", "discord-bridge.json", "configuration file")
	flag.Parse()
	cfg, err := bridge.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	b, err := bridge.New(cfg, log.New(os.Stderr, "", log.LstdFlags))
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := b.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
