// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Emergencies whose phone is gone ("orphans").
//
// A raise is never refused, so one account could sign in, JOIN a new name,
// raise, sign out, and do it again: hundreds of emergencies, each shown on
// every phone of the agency and on the dispatch screen for 30 minutes,
// burying a real one. An emergency is an ORPHAN when the sign-in that
// raised it has ended AND its unit is offline. A live phone's emergency is
// never one (its sign-in or its unit is still there), so nothing here ever
// touches it, and a raise is never refused for it.
//
//   - At most max_orphan_emergencies_per_account orphans per login (default
//     5): past it the login's OLDEST orphan is cleared by the server, with a
//     log line and the usual clear to the agency and dispatch.
//   - An orphan is cleared after orphanEmergencyExpire (30 minutes) without
//     activity, as any other emergency. A phone that pressed the button and
//     then lost coverage or power is the most important emergency there
//     is, so it stays on the dispatch screen and on phones that keep it as
//     long as a live one. If the phone comes back, its app raises its
//     emergency again on reconnect. The activity log keeps it.

import (
	"log"
	"sort"
	"time"
)

const (
	orphanEmergencyExpire              = 30 * time.Minute
	defaultMaxOrphanEmergenciesPerAcct = 5
)

func init() {
	configEditable["max_orphan_emergencies_per_account"] = setNonNegInt(func(c *Config) *int { return &c.MaxOrphanEmergenciesPerAccount }, 100000)
}

// orphanEmergencyTick marks orphans and clears those past the per-login
// cap or the orphan expiry. Caller must not hold s.mu.
func (s *Server) orphanEmergencyTick(now time.Time) {
	type orphan struct {
		agency, user, acct string
		since              time.Time
		orphanSince, last  time.Time
	}
	var list []orphan
	s.mu.RLock()
	live := make(map[uint64]bool, len(s.authSessions))
	for _, as := range s.authSessions {
		live[as.sid] = true
	}
	s.emergMu.Lock()
	for agency, m := range s.emergCalls {
		for user, e := range m {
			if e.Account == "" || e.SessionID == 0 || live[e.SessionID] || s.clients[userKey(agency, user)] != nil {
				e.orphanSince = time.Time{}
				continue
			}
			if e.orphanSince.IsZero() {
				e.orphanSince = now
			}
			list = append(list, orphan{agency, user, e.Account, e.Since, e.orphanSince, e.LastActive})
		}
	}
	s.emergMu.Unlock()
	maxN := s.config.MaxOrphanEmergenciesPerAccount
	s.mu.RUnlock()
	if len(list) == 0 {
		return
	}
	if maxN <= 0 {
		maxN = defaultMaxOrphanEmergenciesPerAcct
	}
	type drop struct {
		orphan
		why string
	}
	var drops []drop
	per := map[string][]orphan{}
	for _, o := range list {
		if now.Sub(o.orphanSince) > orphanEmergencyExpire && now.Sub(o.last) > orphanEmergencyExpire {
			drops = append(drops, drop{o, "its phone signed out and has been offline for 30 minutes"})
			continue
		}
		per[o.acct] = append(per[o.acct], o)
	}
	for acct, os := range per {
		if len(os) <= maxN {
			continue
		}
		sort.Slice(os, func(i, j int) bool { return os[i].since.Before(os[j].since) })
		for _, o := range os[:len(os)-maxN] {
			drops = append(drops, drop{o, "more than " + itoa(maxN) + " emergencies of its login have no phone online; the oldest is cleared"})
		}
		if s.accountLimitNote.noteEvery("orphancap#"+acct, now, time.Minute) {
			log.Printf("Login %q has %d emergencies whose phones have signed out and are offline (max %d): the oldest are cleared. "+
				"Raise max_orphan_emergencies_per_account if this is expected.", acct, len(os), maxN)
		}
	}
	for _, d := range drops {
		// Only the same emergency (it may have been cleared and raised
		// again meanwhile).
		if cur := s.emergencyFor(d.agency, d.user); cur == nil || cur.Account != d.acct || !cur.Since.Equal(d.since) {
			continue
		}
		s.clearEmergency(d.agency, d.user, "the server ("+d.why+")")
	}
}
