// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Active emergencies for a phone that signs in (docs/EMERGENCY.md section 6).
//
// An emergency's alert is broadcast when it is raised (and at the caller's
// re-sends). A phone that was out of coverage then never learned of it.
// So the first JOIN of each new session (a sign-in, not a channel switch)
// is sent the active emergencies of its own agency, once each:
//
//   - not its own (same agency and callsign): the app re-raises its own
//     after a reconnect, and the server's set is its confirmation;
//   - never to a radio gateway login;
//   - at most once per emergency per phone (callsign) every
//     emergencySyncQuiet, so a phone in a reconnect loop is not sent it
//     over and over.
//
// Other agencies' emergencies reach a signed-in phone through the
// cross-agency evaluation (emergency_cross.go), which already sends the set
// to a phone that is new to an emergency; the same phone back on a new
// session or address is sent it again within the same once-per-quiet rule.
//
// The cost: the published apps (V4.1.0, V4.2.0, plugin 1.3) implement Hide
// as remove, so a phone that hid an alert and then signs in again rings
// for it once more (at most once per emergencySyncQuiet). App 4.3 keeps
// hidden alerts hidden. In exchange, a phone that comes into coverage
// during an emergency is told about it. No periodic re-send is made.

import (
	"net"
	"sync"
	"time"
)

// emergencySyncQuiet: a phone is sent the same emergency on sign-in at
// most once in this time.
const emergencySyncQuiet = 5 * time.Minute

// emergencySyncLog remembers when each phone was last sent each emergency
// on a sign-in. Entries go with the emergency.
type emergencySyncLog struct {
	mu sync.Mutex
	m  map[string]map[string]time.Time // agency|unit -> phone key -> when
}

// allow reports whether phone may be sent emergency em now, and if so
// records it.
func (l *emergencySyncLog) allow(em, phone string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]map[string]time.Time{}
	}
	p := l.m[em]
	if p == nil {
		p = map[string]time.Time{}
		l.m[em] = p
	}
	if last, ok := p[phone]; ok && now.Sub(last) < emergencySyncQuiet {
		return false
	}
	if len(p) > 20000 { // bounded: older entries no longer hold anything back
		for k, v := range p {
			if now.Sub(v) >= emergencySyncQuiet {
				delete(p, k)
			}
		}
	}
	p[phone] = now
	return true
}

// forget drops an emergency's entries (it ended).
func (l *emergencySyncLog) forget(em string) {
	l.mu.Lock()
	delete(l.m, em)
	l.mu.Unlock()
}

// newSessionJoinLocked: is this JOIN the first of addr's session? Marks the
// session so later JOINs are not. Caller holds s.mu (write).
func (s *Server) newSessionJoinLocked(addr string) bool {
	as, ok := s.authSessions[addr]
	if !ok || as.joined {
		return false
	}
	as.joined = true
	s.authSessions[addr] = as
	return true
}

// sendActiveEmergenciesOnSignIn sends a phone that just signed in (its first
// JOIN) the active emergencies of its agency it has not been sent lately.
// Caller must not hold s.mu.
func (s *Server) sendActiveEmergenciesOnSignIn(agency, callsign string, addr *net.UDPAddr) {
	calls := s.activeEmergencyCalls(agency)
	if len(calls) == 0 {
		return
	}
	phone := userKey(agency, callsign)
	x := &s.xemerg
	// As for a raise: a clear of the same emergency cannot overtake it.
	x.reconcile.Lock()
	defer x.reconcile.Unlock()
	now := time.Now()
	for _, e := range calls {
		if e.User == callsign {
			continue // its own: the app raises it again itself
		}
		if !s.emergencyActiveFor(agency, e.User) {
			continue // cleared meanwhile
		}
		if !s.emergencySync.allow(crossCallKey(agency, e.User), phone, now) {
			continue
		}
		s.sendPacket(s.emergencyAlertPacket(channelKey(agency, e.WorkingChannel), e.WorkingChannel, e.User, true), addr)
	}
}
