package main

import (
	"net"
	"net/netip"
	"sync"
)

// capped closes new connections of an address that has many open already, or
// when there are too many in all, so that nobody can fill the server's memory
// with them.
type capped struct {
	net.Listener
	each, all int
	proxies   []netip.Prefix // everyone comes through these

	mu    sync.Mutex
	open  map[netip.Prefix]int
	total int
}

func listenCapped(addr string, each, all int, proxies []netip.Prefix) (net.Listener, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &capped{Listener: l, each: each, all: all, proxies: proxies, open: map[netip.Prefix]int{}}, nil
}

// from gives the address, or the network that one customer has with IPv6.
func (l *capped) from(c net.Conn) (who netip.Prefix, limited bool) {
	a, err := netip.ParseAddrPort(c.RemoteAddr().String())
	if err != nil {
		return who, false
	}
	ip := a.Addr().Unmap().WithZone("")
	for _, n := range l.proxies {
		if n.Contains(ip) {
			return who, false
		}
	}
	bits := 32
	if ip.Is6() {
		bits = 64
	}
	who, _ = ip.Prefix(bits)
	return who, !ip.IsLoopback()
}

func (l *capped) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		who, limited := l.from(c)
		l.mu.Lock()
		if l.total >= l.all || limited && l.open[who] >= l.each {
			l.mu.Unlock()
			c.Close()
			continue
		}
		l.total++
		l.open[who]++
		l.mu.Unlock()
		return &cappedConn{Conn: c, done: sync.OnceFunc(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.total--
			if l.open[who]--; l.open[who] == 0 {
				delete(l.open, who)
			}
		})}, nil
	}
}

type cappedConn struct {
	net.Conn
	done func()
}

func (c *cappedConn) Close() error {
	defer c.done()
	return c.Conn.Close()
}
