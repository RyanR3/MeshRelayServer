// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Bounds on the last-channel list (last_channels.json).
//
// The channel each callsign last JOINed is kept across restarts (server.go,
// lastChannelFor). Every new callsign used to add an entry for ever: one
// phone JOINing new names in a loop grew the list, the file rewritten every
// two seconds, and the server's memory without limit (170,000 entries in
// 20 s), and every such name then counted as "known" to the callsign rules.
//
// Now:
//   - an account's own login name (a unit's login, a radio gateway) is
//     always kept, as before;
//   - any other callsign is kept for the account that JOINed it, at most
//     lastChannelsPerAccount per account (its oldest goes), at most
//     lastChannelsOthers on the server (the oldest goes), and is dropped
//     after lastChannelsIdle without a JOIN;
//   - each sign-in (session) may JOIN new callsigns (a record not online
//     yet) newCallsignSessionBurst at once, then one a second: counted per
//     session, so one holder of a shared login cannot spend its
//     colleagues' share, and a server restart, when every phone JOINs
//     once, never comes near;
//   - past lastChannelsOthers the oldest name of the agency holding the
//     most goes, so one agency cannot push everyone else's names out;
//   - a file larger than lastChannelsOthers (written by an older server) is
//     cut down at start-up: account names are kept, then the names that
//     pass the callsign rules, then the rest, taking the agencies in turn
//     so the agency with the most names is cut first.
//
// The file keeps its format (name -> channel), so an older server still
// reads it. When an entry was last used is held in memory only: an entry
// read from the file counts as used at start-up.

import (
	"log"
	"sort"
	"time"
)

const (
	lastChannelsPerAccount = 100
	lastChannelsOthers     = 20000
	lastChannelsIdle       = 30 * 24 * time.Hour
	newCallsignEvery       = time.Second
	// newCallsignSessionBurst: new callsigns one session may JOIN at once
	// (a phone holds at most 3; renaming a few times in a row).
	newCallsignSessionBurst = 10
)

type lastChannelMeta struct {
	account string // the login account that JOINed it; "" when read from the file
	at      time.Time
	skel    string // callsignSkeleton of the name (callsign_skeleton.go)
}

// newCallsignAllowedLocked: may the session at addr (signed in as
// account) make another new callsign record now? Caller holds s.mu (write).
func (s *Server) newCallsignAllowedLocked(account, addr string, now time.Time) bool {
	if account == "" {
		return true
	}
	if s.newCallsignRate == nil {
		s.newCallsignRate = map[string]*tokenBucket{}
	}
	key := account + "|" + itoa(int(s.authSessions[addr].sid)) + "|" + addr
	b := s.newCallsignRate[key]
	if b == nil {
		if len(s.newCallsignRate) >= legacyGroupRateAccounts {
			full := monoNanos(now) - int64(newCallsignSessionBurst)*newCallsignEvery.Nanoseconds()
			for k, v := range s.newCallsignRate {
				if v.last < full {
					delete(s.newCallsignRate, k)
				}
			}
		}
		b = &tokenBucket{}
		s.newCallsignRate[key] = b
	}
	return b.take(monoNanos(now), 1/newCallsignEvery.Seconds(), newCallsignSessionBurst)
}

// rememberLastChannelLocked records ck's channel within the bounds above.
// Caller holds s.mu (write).
func (s *Server) rememberLastChannelLocked(ck string, channel int, account string, now time.Time) {
	if s.lastChannel == nil {
		s.lastChannel = make(map[string]int)
	}
	if s.lastChannelMeta == nil {
		s.lastChannelMeta = map[string]lastChannelMeta{}
	}
	prev, had := s.lastChannel[ck]
	m := s.lastChannelMeta[ck]
	m.at = now
	if m.skel == "" {
		_, name := splitUserKey(ck)
		m.skel = callsignSkeleton(name)
	}
	if account != "" {
		m.account = account
	}
	s.lastChannelMeta[ck] = m
	if had && prev == channel {
		return
	}
	s.lastChannel[ck] = channel
	if !had {
		if _, isAccount := s.users[ck]; !isAccount {
			s.boundLastChannelsLocked(ck, m.account)
		}
	}
	s.scheduleSaveLastChannels()
}

// boundLastChannelsLocked drops the oldest entries past the per-account and
// server-wide bounds after ck (of account) was added. Past the server-wide
// bound the oldest entry of the agency that holds the most goes, so one
// agency's accounts cannot push every other agency's names out. Caller
// holds s.mu.
func (s *Server) boundLastChannelsLocked(ck, account string) {
	others, mine := 0, 0
	oldestMine := ""
	perAgency := map[string]int{}
	for k := range s.lastChannel {
		if _, isAccount := s.users[k]; isAccount || k == ck {
			continue
		}
		others++
		ag, _ := splitUserKey(k)
		perAgency[ag]++
		m := s.lastChannelMeta[k]
		if account != "" && m.account == account {
			mine++
			if oldestMine == "" || m.at.Before(s.lastChannelMeta[oldestMine].at) {
				oldestMine = k
			}
		}
	}
	switch {
	case mine >= lastChannelsPerAccount && oldestMine != "":
		s.forgetLastChannelLocked(oldestMine)
	case others >= lastChannelsOthers:
		big, n := "", -1
		for ag, c := range perAgency {
			if c > n || (c == n && ag < big) {
				big, n = ag, c
			}
		}
		oldest := ""
		for k := range s.lastChannel {
			if _, isAccount := s.users[k]; isAccount || k == ck {
				continue
			}
			if ag, _ := splitUserKey(k); ag != big {
				continue
			}
			if oldest == "" || s.lastChannelMeta[k].at.Before(s.lastChannelMeta[oldest].at) {
				oldest = k
			}
		}
		if oldest != "" {
			s.forgetLastChannelLocked(oldest)
		}
	}
}

func (s *Server) forgetLastChannelLocked(k string) {
	delete(s.lastChannel, k)
	delete(s.lastChannelMeta, k)
}

// pruneLastChannelsLocked drops entries of callsigns (not account names)
// not JOINed for lastChannelsIdle, and cuts a list larger than the bounds
// (one read from an older server's file). Caller holds s.mu (write).
func (s *Server) pruneLastChannelsLocked(now time.Time) int {
	dropped := 0
	var others []string
	for k := range s.lastChannel {
		if _, isAccount := s.users[k]; isAccount {
			continue
		}
		if m, ok := s.lastChannelMeta[k]; ok && now.Sub(m.at) > lastChannelsIdle {
			s.forgetLastChannelLocked(k)
			dropped++
			continue
		}
		others = append(others, k)
	}
	if len(others) <= lastChannelsOthers {
		return dropped
	}
	// Keep the names the callsign rules would accept as new first, then
	// the rest; within each, take the agencies in turn (one name of each,
	// in name order, stable across restarts), so the agency with the most
	// names is cut first and an older server's file flooded by one agency
	// keeps everyone else's names.
	keep := make(map[string]bool, lastChannelsOthers)
	for _, wantGood := range []bool{true, false} {
		byAgency := map[string][]string{}
		for _, k := range others {
			_, name := splitUserKey(k)
			if (s.newCallsignProblemLocked(name) == "") == wantGood {
				ag, _ := splitUserKey(k)
				byAgency[ag] = append(byAgency[ag], k)
			}
		}
		agencies := make([]string, 0, len(byAgency))
		for ag, list := range byAgency {
			sort.Strings(list)
			agencies = append(agencies, ag)
		}
		sort.Strings(agencies)
		for r := 0; len(keep) < lastChannelsOthers; r++ {
			more := false
			for _, ag := range agencies {
				if list := byAgency[ag]; r < len(list) && len(keep) < lastChannelsOthers {
					keep[list[r]] = true
					more = true
				}
			}
			if !more {
				break
			}
		}
	}
	for _, k := range others {
		if !keep[k] {
			s.forgetLastChannelLocked(k)
			dropped++
		}
	}
	return dropped
}

// pruneLastChannelsAfterLoad runs once the accounts are loaded (loadStores).
func (s *Server) pruneLastChannelsAfterLoad() {
	s.mu.Lock()
	before := len(s.lastChannel)
	n := s.pruneLastChannelsLocked(time.Now())
	if n > 0 {
		s.scheduleSaveLastChannels()
	}
	s.mu.Unlock()
	if n > 0 {
		log.Printf("last_channels.json: kept %d of %d entries (account names, then at most %d other callsigns)",
			before-n, before, lastChannelsOthers)
	}
}

// splitUserKey is the inverse of userKey ("agency:name").
func splitUserKey(k string) (agency, name string) {
	for i := 0; i < len(k); i++ {
		if k[i] == ':' {
			return k[:i], k[i+1:]
		}
	}
	return "", k
}
