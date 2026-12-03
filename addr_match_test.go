// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
)

// The fast comparisons agree with comparing String() forms.
func TestAddrMatchAgreesWithString(t *testing.T) {
	addrs := []*net.UDPAddr{
		{IP: net.IPv4(10, 0, 0, 1), Port: 5000},
		{IP: net.ParseIP("10.0.0.1").To4(), Port: 5000},
		{IP: net.ParseIP("::ffff:10.0.0.1"), Port: 5000},
		{IP: net.IPv4(10, 0, 0, 1), Port: 5001},
		{IP: net.IPv4(10, 0, 0, 2), Port: 5000},
		{IP: net.ParseIP("2001:db8::1"), Port: 5000},
		{IP: net.ParseIP("fe80::1"), Port: 5000, Zone: "en0"},
		{IP: net.ParseIP("fe80::1"), Port: 5000},
		{IP: net.IPv4(127, 0, 0, 2), Port: 1},
	}
	for _, a := range addrs {
		for _, b := range addrs {
			want := a.String() == b.String()
			if got := sameUDPAddr(a, b); got != want {
				t.Errorf("sameUDPAddr(%v, %v) = %v", a, b, got)
			}
			if got := matchAddr(a.String()).is(b); got != want {
				t.Errorf("matchAddr(%v).is(%v) = %v", a, b, got)
			}
		}
	}
	if matchAddr("not an address").is(addrs[0]) {
		t.Error("junk matched")
	}
}
