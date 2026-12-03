// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"sort"
	"testing"
)

func agencyWalk(s *Server, ag ...string) []string {
	m := map[string]bool{}
	for _, a := range ag {
		m[a] = true
	}
	var out []string
	s.eachClientOfLocked(m, func(c *Client) { out = append(out, c.AgencyID+":"+c.Username) })
	sort.Strings(out)
	return out
}

// The index visits exactly the records of the agencies asked for, and a
// record put into s.clients behind its back is still visited.
func TestAgencyIndex(t *testing.T) {
	s := &Server{clients: map[string]*Client{}}
	for i := 0; i < 30; i++ {
		ag := fmt.Sprintf("a%d", i%3)
		s.putClientLocked(userKey(ag, fmt.Sprintf("u%02d", i)), &Client{Username: fmt.Sprintf("u%02d", i), AgencyID: ag})
	}
	if got := agencyWalk(s, "a1"); len(got) != 10 {
		t.Fatalf("a1: %v", got)
	}
	s.dropClientLocked(userKey("a1", "u01"))
	if got := agencyWalk(s, "a1", "a2"); len(got) != 19 || s.byAgencyN != 29 {
		t.Fatalf("after a drop: %d (%d indexed)", len(got), s.byAgencyN)
	}
	s.clients[userKey("a1", "direct")] = &Client{Username: "direct", AgencyID: "a1"} // not through putClientLocked
	got := agencyWalk(s, "a1")
	if len(got) != 10 || got[0] != "a1:direct" {
		t.Fatalf("a record added directly is missed: %v", got)
	}
}
