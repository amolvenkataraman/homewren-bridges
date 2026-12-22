// SPDX-License-Identifier: AGPL-3.0-or-later

package fakesip

import (
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"time"
)

// NAT is a home router as the provider sees it. A socket wrapped by it
// sees packets from the bridge's private address as coming from the
// router's public one, and can reach the bridge only through a mapping the
// bridge opened by sending to that very socket. Anything sent to the
// private address goes nowhere. It can also lose and delay packets.
type NAT struct {
	Private, Public netip.Addr

	mu     sync.Mutex
	next   uint16
	out    map[netip.AddrPort]netip.AddrPort // private -> public
	in     map[netip.AddrPort]netip.AddrPort // public -> private
	open   map[pinhole]time.Time
	loss   float64
	jitter time.Duration

	Blocked int // packets that had no mapping
}

type pinhole struct {
	inside netip.AddrPort
	socket string
}

// NewNAT puts a router in front of the bridge at private.
func NewNAT(private, public string) *NAT {
	return &NAT{Private: netip.MustParseAddr(private), Public: netip.MustParseAddr(public), next: 40000,
		out: map[netip.AddrPort]netip.AddrPort{}, in: map[netip.AddrPort]netip.AddrPort{}, open: map[pinhole]time.Time{}}
}

// Weather sets packet loss (0 to 1) and extra random delay, both ways.
func (n *NAT) Weather(loss float64, jitter time.Duration) {
	n.mu.Lock()
	n.loss, n.jitter = loss, jitter
	n.mu.Unlock()
}

// Rebind forgets every mapping, as a router does when it restarts or gets
// a new address: the bridge's next packets come from new public ports.
func (n *NAT) Rebind() {
	n.mu.Lock()
	clear(n.out)
	clear(n.in)
	clear(n.open)
	n.mu.Unlock()
}

// Wrap puts the router between a socket of the provider's and the bridge.
func (n *NAT) Wrap(c net.PacketConn) net.PacketConn {
	return &natConn{PacketConn: c, n: n, name: c.LocalAddr().String()}
}

type natConn struct {
	net.PacketConn
	n    *NAT
	name string
}

func (c *natConn) weather() (drop bool, wait time.Duration) {
	c.n.mu.Lock()
	defer c.n.mu.Unlock()
	if c.n.jitter > 0 {
		wait = rand.N(c.n.jitter)
	}
	return rand.Float64() < c.n.loss, wait
}

func (c *natConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		k, a, err := c.PacketConn.ReadFrom(b)
		if err != nil {
			return k, a, err
		}
		from := a.(*net.UDPAddr).AddrPort()
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		if from.Addr() != c.n.Private {
			return k, a, nil
		}
		c.n.mu.Lock()
		pub, ok := c.n.out[from]
		if !ok {
			c.n.next++
			pub = netip.AddrPortFrom(c.n.Public, c.n.next)
			c.n.out[from], c.n.in[pub] = pub, from
		}
		c.n.open[pinhole{from, c.name}] = time.Now()
		drop := rand.Float64() < c.n.loss
		c.n.mu.Unlock()
		if drop {
			continue
		}
		return k, net.UDPAddrFromAddrPort(pub), nil
	}
}

func (c *natConn) WriteTo(b []byte, a net.Addr) (int, error) {
	to := a.(*net.UDPAddr).AddrPort()
	to = netip.AddrPortFrom(to.Addr().Unmap(), to.Port())
	if to.Addr() != c.n.Private && to.Addr() != c.n.Public {
		return c.PacketConn.WriteTo(b, a)
	}
	c.n.mu.Lock()
	inside, ok := c.n.in[to]
	if ok {
		_, ok = c.n.open[pinhole{inside, c.name}]
	}
	if !ok { // a private address, or a port nobody opened
		c.n.Blocked++
		c.n.mu.Unlock()
		return len(b), nil
	}
	c.n.mu.Unlock()
	drop, wait := c.weather()
	if drop {
		return len(b), nil
	}
	if wait > 0 {
		p := append([]byte(nil), b...)
		time.AfterFunc(wait, func() { c.PacketConn.WriteTo(p, net.UDPAddrFromAddrPort(inside)) })
		return len(b), nil
	}
	return c.PacketConn.WriteTo(b, net.UDPAddrFromAddrPort(inside))
}
