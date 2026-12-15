// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build goolm

package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"

	_ "github.com/lib/pq" // Postgres driver for the crypto and state stores
	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/sqlstatestore"
)

// CryptoAvailable reports whether this build can encrypt (built with -tags goolm).
const CryptoAvailable = true

// Goolm is end-to-end encryption through mautrix-go's crypto package with
// goolm, its pure Go Olm and Megolm (no cgo, no libolm). The owner's account
// is one device with its own Olm account, kept in the database keyed by
// Matrix user ID.
type Goolm struct {
	// DB holds the crypto and room state stores. Nil keeps them in memory,
	// which only tests should do: keys are lost on restart.
	DB *dbutil.Database
}

// NewCrypto opens the crypto database (a Postgres URL, ideally a schema of
// hcpd's database) and returns the provider. An empty URL means in memory.
func NewCrypto(ctx context.Context, dbURL string) (CryptoProvider, error) {
	if dbURL == "" {
		return &Goolm{}, nil
	}
	db, err := dbutil.NewWithDialect(dbURL, "postgres")
	if err != nil {
		return nil, err
	}
	db.Owner = "hcp-matrix"
	return &Goolm{DB: db}, nil
}

// Attach implements CryptoProvider.
func (g *Goolm) Attach(ctx context.Context, cli *mautrix.Client, pickleKey []byte) (io.Closer, error) {
	var store any
	if g.DB == nil {
		store = crypto.NewMemoryStore(nil)
	} else {
		ss := sqlstatestore.NewSQLStateStore(g.DB, dbutil.ZeroLogger(zerolog.Nop()), false)
		if err := ss.Upgrade(ctx); err != nil {
			return nil, fmt.Errorf("state store: %w", err)
		}
		cli.StateStore = ss // room members survive restarts, so encryption reaches everyone
		cs := crypto.NewSQLCryptoStore(g.DB, dbutil.ZeroLogger(zerolog.Nop()), cli.UserID.String(), cli.DeviceID, pickleKey)
		if err := cs.DB.Upgrade(ctx); err != nil {
			return nil, fmt.Errorf("crypto store: %w", err)
		}
		store = cs
	}
	helper, err := cryptohelper.NewCryptoHelper(cli, pickleKey, store)
	if err != nil {
		return nil, err
	}
	if err := helper.Init(ctx); err != nil {
		return nil, err
	}
	cli.Crypto = helper
	return helper, nil
}

// SetUpRecovery creates cross-signing keys and secret storage for the
// owner's device and returns the recovery key, to be shown to the person
// once. Run it once, right after logging in.
func (gw *Gateway) SetUpRecovery(ctx context.Context) (string, error) {
	gw.mu.Lock()
	a := gw.acct
	gw.mu.Unlock()
	if a == nil {
		return "", errors.New("no Matrix account is logged in")
	}
	helper, ok := a.cli.Crypto.(*cryptohelper.CryptoHelper)
	if !ok {
		return "", errors.New("encryption is not enabled")
	}
	return helper.Machine().GenerateAndVerifyWithRecoveryKey(ctx)
}
