// SPDX-License-Identifier: AGPL-3.0-or-later

package sipline

import (
	"net"
	"syscall"
	"time"
)

const tcpUserTimeout = 0x12 // TCP_USER_TIMEOUT, tcp(7)

func userTimeout(c *net.TCPConn, d time.Duration) {
	r, err := c.SyscallConn()
	if err != nil {
		return
	}
	r.Control(func(fd uintptr) {
		syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout, int(d.Milliseconds()))
	})
}
