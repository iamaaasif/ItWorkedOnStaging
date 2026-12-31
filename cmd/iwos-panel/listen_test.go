package main

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

type fakeConn struct {
	net.Conn
	from string
}

func (c fakeConn) RemoteAddr() net.Addr { a, _ := net.ResolveTCPAddr("tcp", c.from); return a }
func (c fakeConn) Close() error         { return nil }

type fakeListener struct{ conns chan net.Conn }

func (l fakeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-time.After(20 * time.Millisecond):
		return nil, net.ErrClosed
	}
}
func (l fakeListener) Close() error   { return nil }
func (l fakeListener) Addr() net.Addr { return nil }

func TestConnectionsAreCapped(t *testing.T) {
	in := fakeListener{make(chan net.Conn, 100)}
	l := &capped{Listener: in, each: 2, all: 6, proxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, open: map[netip.Prefix]int{}}
	got := func(from string) net.Conn {
		in.conns <- fakeConn{from: from}
		c, _ := l.Accept()
		return c
	}
	first := got("192.0.2.1:1")
	if first == nil || got("192.0.2.1:2") == nil {
		t.Fatal("two should fit")
	}
	if got("192.0.2.1:3") != nil {
		t.Fatal("a third one from the same address")
	}
	first.Close()
	first.Close() // counts once
	if got("192.0.2.1:4") == nil || got("192.0.2.1:5") != nil {
		t.Fatal("closing one makes room for one")
	}
	if got("[2001:db8::1]:1") == nil || got("[2001:db8::2]:1") == nil || got("[2001:db8::3]:1") != nil {
		t.Fatal("an IPv6 network counts as one")
	}
	if got("10.0.0.1:1") == nil || got("10.0.0.1:2") == nil {
		t.Fatal("a proxy isn't one visitor")
	}
	if got("10.0.0.1:3") != nil {
		t.Fatal("more than fit in all")
	}
}
