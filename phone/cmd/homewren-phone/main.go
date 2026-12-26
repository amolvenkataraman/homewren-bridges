// SPDX-License-Identifier: AGPL-3.0-or-later

// Command homewren-phone gives an HFCP server real phone numbers. See README.md.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"homewren-bridges/phone/bridge"
)

func main() {
	cfgPath := flag.String("config", "phone.json", "configuration file")
	check := flag.Bool("check", false, "read the configuration, say whether it is right, and stop")
	flag.Parse()
	cfg, err := bridge.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	if *check {
		log.Print("the configuration is fine")
		return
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
