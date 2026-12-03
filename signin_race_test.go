// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"sync"
	"testing"
)

// An encrypted sign-in reads the account only under the server lock, so a
// dashboard rename at the same moment is not a data race (go test -race).
func TestSecureSignInVersusRenameNoRace(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	u := s.users[userKey("a1", "unit1")]
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			s.mu.Lock()
			u.Username, u.AgencyID = "unit1", "a1" // what handleUpdateUser writes
			s.mu.Unlock()
		}
	}()
	for i := 0; i < 20; i++ {
		p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 60), Port: 7000 + i}}
		if p.signIn("unit1", "a1", "pw-unit1") != 1 {
			t.Fatal("sign-in failed")
		}
	}
	close(stop)
	wg.Wait()
}
