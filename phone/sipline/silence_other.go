// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !linux

package sipline

import (
	"net"
	"time"
)

// userTimeout: there is no such setting here. A dead connection is noticed
// at the next request.
func userTimeout(*net.TCPConn, time.Duration) {}
