// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux

package device

import (
	"fmt"
	"net/netip"
	"syscall"
	"testing"
)

func TestSkipWithoutIPv6(t *testing.T) {
	v6 := netip.MustParsePrefix("fdba:1100::647f:1/128")
	v4 := netip.MustParsePrefix("100.64.0.1/32")
	notSupported := fmt.Errorf("route add: %w", syscall.EOPNOTSUPP)
	for _, c := range []struct {
		name string
		p    netip.Prefix
		err  error
		want bool
	}{
		{"an IPv6 route the kernel has no support for", v6, notSupported, true},
		{"an IPv6 address with no address family", v6, syscall.EAFNOSUPPORT, true},
		{"an IPv4 route that failed the same way", v4, notSupported, false},
		{"an IPv6 route that failed for another reason", v6, syscall.ENETUNREACH, false},
		{"an IPv6 route without permission", v6, syscall.EPERM, false},
	} {
		if got := skipWithoutIPv6(c.p, c.err); got != c.want {
			t.Errorf("%s: skip = %v, want %v", c.name, got, c.want)
		}
	}
}
