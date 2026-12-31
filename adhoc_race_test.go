// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net"
	"sync"
	"testing"
)

// Groups made at the same moment get numbers of their own: the second one on
// a number took the place of the first, which was gone without a word.
func TestAdhocGroupsMadeAtOnce(t *testing.T) {
	s, sink := xServer(t)
	phones := map[string]*net.UDPAddr{}
	for i := 0; i < 8; i++ {
		u := fmt.Sprintf("a%du%d", i%2+1, i)
		phones[u] = xPhoneOn(t, s, sink, u[:2], u, 1, true)
	}
	for round := 0; round < 60; round++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for u, a := range phones {
			wg.Add(1)
			go func() { defer wg.Done(); <-start; createGroup(s, a, u, u) }()
		}
		close(start)
		wg.Wait()
		seen := map[int]bool{}
		list := s.groupMgr.adhocGroupList()
		for _, g := range list {
			ch := g["channel"].(int)
			if seen[ch] {
				t.Fatalf("round %d: two groups on channel %d", round, ch)
			}
			seen[ch] = true
			s.groupMgr.removeAdhoc(channelKey(g["agency_id"].(string), ch))
		}
		if len(list) != len(phones) {
			t.Fatalf("round %d: %d groups of %d made", round, len(list), len(phones))
		}
	}
}
