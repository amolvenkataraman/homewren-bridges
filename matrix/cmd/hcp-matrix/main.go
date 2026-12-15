// SPDX-License-Identifier: AGPL-3.0-or-later

// hcp-matrix connects HCP to Matrix: it runs its owner's ordinary Matrix
// account as a client device, and relays their rooms to HCP portals through
// hcpd's Bridges profile (spec §10). The owner is the person the bridge
// token belongs to (GET /bridge).
//
//	hcp-matrix gen-key              print a new HCPM_SECRET_KEY
//	hcp-matrix register             create a Matrix account for the owner (registration token)
//	hcp-matrix login <@user:hs>     link the owner's existing account (password on stdin)
//	hcp-matrix recovery             set up cross-signing; prints the recovery key once
//	hcp-matrix start-dm <@user:hs>  open a DM and its portal
//	hcp-matrix run                  run the gateway (default)
//
// The owner can also log in and out from HCP, in their chat with the
// bridge's own user (send "help" there). Account commands change the store,
// so run them while the gateway is stopped.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"maunium.net/go/mautrix/id"

	"hcp-bridges/matrix/internal/gateway"
	"hcp-bridges/matrix/internal/hcp"
	"hcp-bridges/matrix/internal/secret"
	"hcp-bridges/matrix/internal/store"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	if f := os.Getenv(key + "_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return def
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "hcp-matrix:", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, args []string) error {
	cmd := "run"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	if cmd == "gen-key" {
		fmt.Println(secret.NewKey())
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	key := env("HCPM_SECRET_KEY", "")
	if key == "" {
		return errors.New("HCPM_SECRET_KEY (or HCPM_SECRET_KEY_FILE) is required; make one with 'hcp-matrix gen-key'")
	}
	box, err := secret.Parse(key)
	if err != nil {
		return err
	}
	api, token := env("HCPM_HCP_API", ""), env("HCPM_HCP_TOKEN", "")
	if api == "" || token == "" {
		return errors.New("HCPM_HCP_API and HCPM_HCP_TOKEN (the bridge token from POST /v1/me/bridges) are required")
	}
	st, err := store.Open(env("HCPM_STORE", "hcp-matrix-state.json"))
	if err != nil {
		return err
	}
	defer st.Close()

	if p := env("HCPM_PREFIX", ""); p != "" {
		log.Info("HCPM_PREFIX is ignored: Matrix people are matrix/<user>:<server> addresses now", "HCPM_PREFIX", p)
	}
	homeserver := env("HCPM_HOMESERVER", "")
	cfg := gateway.Config{
		DeviceName:  env("HCPM_DEVICE_NAME", "HCP gateway"),
		Homeserver:  homeserver,
		SyncTimeout: 30 * time.Second,
		Log:         log,
	}
	if hs := env("HCPM_ALLOWED_HOMESERVERS", ""); hs != "" {
		cfg.AllowedHomeservers = strings.Split(hs, ",")
	}
	if dbURL := env("HCPM_CRYPTO_DB", ""); dbURL != "" {
		if cfg.Crypto, err = gateway.NewCrypto(ctx, dbURL); err != nil {
			return err
		}
	} else if gateway.CryptoAvailable {
		log.Warn("HCPM_CRYPTO_DB is not set: encrypted Matrix rooms won't be bridged")
	}
	gw := gateway.New(cfg, hcp.New(api, token), st, box)
	defer gw.Close()
	if err := gw.LoadRefused(ctx); err != nil {
		return fmt.Errorf("fetching hcpd's third-party list: %w", err)
	}
	b, err := gw.Hello(ctx)
	if err != nil {
		return fmt.Errorf("hcp: %w", err)
	}
	log.Info("bridge", "id", b.ID, "owner", b.Owner, "user", b.User)
	// An argument naming an HCP person (the old form of these commands)
	// must name the owner.
	ownerArg := func(n int) error {
		if len(args) > n && !strings.HasPrefix(args[0], "@") {
			if args[0] != gw.Owner() {
				return fmt.Errorf("this bridge belongs to %s, not %s", gw.Owner(), args[0])
			}
			args = args[1:]
		}
		return nil
	}

	switch cmd {
	case "register":
		if err := ownerArg(0); err != nil {
			return err
		}
		if len(args) != 0 || homeserver == "" {
			return errors.New("usage: HCPM_HOMESERVER=… HCPM_REGISTRATION_TOKEN=… hcp-matrix register")
		}
		a, err := gw.Register(ctx, homeserver, env("HCPM_REGISTRATION_TOKEN", ""))
		if err != nil {
			return err
		}
		fmt.Printf("Registered %s as %s (device %s).\n", a.Addr, a.UserID, a.DeviceID)
		return nil
	case "login":
		if err := ownerArg(1); err != nil {
			return err
		}
		if len(args) != 1 || homeserver == "" {
			return errors.New("usage: HCPM_HOMESERVER=… hcp-matrix login <@user:server>  (password on stdin)")
		}
		fmt.Fprint(os.Stderr, "Matrix password (used once, never stored): ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return err
		}
		a, err := gw.Login(ctx, homeserver, args[0], strings.TrimRight(line, "\r\n"))
		if err != nil {
			return err
		}
		fmt.Printf("Linked %s to %s (new device %s). Log out the old Matrix apps afterwards.\n", a.Addr, a.UserID, a.DeviceID)
		return nil
	}

	if err := gw.LoadAccounts(ctx); err != nil {
		return err
	}
	switch cmd {
	case "recovery":
		if err := ownerArg(0); err != nil {
			return err
		}
		if len(args) != 0 {
			return errors.New("usage: hcp-matrix recovery")
		}
		rk, err := gw.SetUpRecovery(ctx)
		if err != nil {
			return err
		}
		fmt.Println("Recovery key (shown once; give it to the person, keep it offline):")
		fmt.Println(rk)
		return nil
	case "start-dm":
		if err := ownerArg(1); err != nil {
			return err
		}
		if len(args) != 1 {
			return errors.New("usage: hcp-matrix start-dm <@user:server>")
		}
		conv, err := gw.StartDirect(ctx, id.UserID(args[0]))
		if err != nil {
			return err
		}
		fmt.Println("Started", conv)
		return nil
	case "run":
		log.Info("hcp-matrix running", "encryption", cfg.Crypto != nil)
		err := gw.Run(ctx)
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	return fmt.Errorf("unknown command %q", cmd)
}
