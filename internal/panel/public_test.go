package panel

import (
	"net/netip"
	"testing"
)

func TestPublic(t *testing.T) {
	for ip, want := range map[string]bool{"203.0.113.9": true, "100.63.0.1": true, "2a03:b0c0::1": true, "::ffff:203.0.113.9": true,
		"10.0.0.2": false, "192.168.1.4": false, "100.101.102.103": false, "127.0.0.1": false, "::1": false, "169.254.1.1": false, "fe80::1": false, "fd00::1": false, "::ffff:192.168.1.4": false, "0.0.0.0": false, "0.1.2.3": false, "64:ff9b::a9fe:a9fe": false, "2002:7f00:1::1": false, "::7f00:1": false} {
		if got := public(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: %v", ip, got)
		}
	}
}
