// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Client records by agency. A roster (old or v2) lists the units of one
// agency and of the agencies linked to it; building it walked every client
// on the server, once per join and once more per roster v2 FULL: O(N) per
// sign-in, O(N^2) per sign-in storm. The index lets those walks visit only
// the agencies concerned.
//
// Every record is added through putClientLocked and removed through
// dropClientLocked. A record put into s.clients some other way (tests do)
// makes the counts differ, and the walks then fall back to every client, so
// the index can never hide a record.

// putClientLocked adds (or replaces) a client record. Caller holds s.mu for
// writing.
func (s *Server) putClientLocked(key string, c *Client) {
	if old := s.clients[key]; old != nil {
		s.unindexClientLocked(key, old)
	}
	s.clients[key] = c
	if s.byAgency == nil {
		s.byAgency = map[string]map[string]*Client{}
	}
	m := s.byAgency[c.AgencyID]
	if m == nil {
		m = map[string]*Client{}
		s.byAgency[c.AgencyID] = m
	}
	if _, had := m[key]; !had {
		s.byAgencyN++
	}
	m[key] = c
	c.indexedAgency = c.AgencyID
}

func (s *Server) unindexClientLocked(key string, c *Client) {
	m := s.byAgency[c.indexedAgency]
	if m == nil {
		return
	}
	if m[key] == c {
		delete(m, key)
		s.byAgencyN--
		if len(m) == 0 {
			delete(s.byAgency, c.indexedAgency)
		}
	}
}

// eachClientAtLocked calls fn for every client record that can be at addr:
// the records of the agency signed in there (a phone's callsigns are joined
// under its sign-in's agency, and follow it when it moves), or every record
// when nobody is signed in there. Callers still check the address. Caller
// holds s.mu.
func (s *Server) eachClientAtLocked(addr string, fn func(*Client)) {
	if ag := s.authenticatedAddrs[addr]; ag != "" {
		s.eachClientOfLocked(map[string]bool{ag: true}, fn)
		return
	}
	for _, c := range s.clients {
		fn(c)
	}
}

// eachClientOfLocked calls fn for every client record of the given agencies.
// Caller holds s.mu.
func (s *Server) eachClientOfLocked(agencies map[string]bool, fn func(*Client)) {
	if s.byAgency != nil && s.byAgencyN == len(s.clients) {
		// A record's agency is part of its key and never changes.
		for a := range agencies {
			for _, c := range s.byAgency[a] {
				fn(c)
			}
		}
		return
	}
	for _, c := range s.clients {
		if agencies[c.AgencyID] {
			fn(c)
		}
	}
}
