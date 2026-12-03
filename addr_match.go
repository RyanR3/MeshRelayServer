// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"net/netip"
	"sync/atomic"
	"time"
)

// Comparing client addresses without formatting them. The scans over every
// client (a new JOIN making room for its callsign, a LEAVE, a monitor list,
// a look-up by address) called Addr.String() on each client: an allocation
// and formatting per client, O(N) per packet under the main lock.

// sameUDPAddr: a and b are the same ip:port (IPv4 and its IPv4-in-IPv6 form
// are the same, as their String() forms are).
func sameUDPAddr(a, b *net.UDPAddr) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Port == b.Port && a.IP.Equal(b.IP) && a.Zone == b.Zone
}

// addrMatcher compares client addresses with one address given as text.
type addrMatcher struct {
	ok bool
	ap netip.AddrPort
	s  string
}

func matchAddr(addr string) addrMatcher {
	ap, err := netip.ParseAddrPort(addr)
	return addrMatcher{ok: err == nil, ap: ap, s: addr}
}

func (m addrMatcher) is(a *net.UDPAddr) bool {
	if a == nil {
		return false
	}
	if !m.ok {
		return a.String() == m.s
	}
	if a.Port != int(m.ap.Port()) {
		return false
	}
	ip, ok := netip.AddrFromSlice(a.IP)
	return ok && ip.Unmap() == m.ap.Addr().WithZone("").Unmap() && a.Zone == m.ap.Addr().Zone()
}

// noteSeen: c was heard from now (its audio), without writing its record:
// callers hold s.mu for reading only. checkHeartbeats reads it through
// lastSeenLocked.
func (s *Server) noteSeen(c *Client, now time.Time) {
	v, ok := s.seen.Load(c)
	if !ok {
		v, _ = s.seen.LoadOrStore(c, new(atomic.Int64))
	}
	v.(*atomic.Int64).Store(now.UnixNano())
}

// lastSeenLocked: when c was last heard from (heartbeat, or any packet that
// refreshed it). Caller holds s.mu.
func (s *Server) lastSeenLocked(c *Client) time.Time {
	t := c.LastHeartbeat
	if v, ok := s.seen.Load(c); ok {
		if n := v.(*atomic.Int64).Load(); n > t.UnixNano() {
			return time.Unix(0, n)
		}
	}
	return t
}
