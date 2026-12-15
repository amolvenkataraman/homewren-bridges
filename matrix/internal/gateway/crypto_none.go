// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !goolm

package gateway

import (
	"context"
	"errors"
)

// CryptoAvailable reports whether this build can encrypt (built with -tags goolm).
const CryptoAvailable = false

// ErrNoCrypto means the binary was built without end-to-end encryption.
var ErrNoCrypto = errors.New("hcp-matrix was built without encryption; rebuild with -tags goolm")

// NewCrypto is unavailable in this build.
func NewCrypto(ctx context.Context, dbURL string) (CryptoProvider, error) { return nil, ErrNoCrypto }

// SetUpRecovery is unavailable in this build.
func (gw *Gateway) SetUpRecovery(ctx context.Context) (string, error) {
	return "", ErrNoCrypto
}
