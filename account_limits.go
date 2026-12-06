// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Per-agency limits on what an agency admin can create: guest events and LMR
// bridges. The server admin is not limited by them. Dispatch (console-only)
// accounts count against the agency's max_users like phone accounts
// (checkAgencyRoomLocked, server.go).

import (
	"errors"
	"fmt"
	"time"
)

const (
	guestEventsDefaultPerAgency = 100
	lmrBridgesDefaultPerAgency  = 10
)

// errAgencyLimit marks a refusal for a per-agency limit (HTTP 409).
var errAgencyLimit = errors.New("agency limit")

func (s *Server) guestEventsPerAgency() int {
	if s.config != nil && s.config.GuestEventsPerAgency > 0 {
		return s.config.GuestEventsPerAgency
	}
	return guestEventsDefaultPerAgency
}

func (s *Server) lmrBridgesPerAgency() int {
	if s.config != nil && s.config.LMRBridgesPerAgency > 0 {
		return s.config.LMRBridgesPerAgency
	}
	return lmrBridgesDefaultPerAgency
}

// Guest-event expiry bounds: a very short or negative expiry made an event
// that was already expired when the limit below was next checked, so the
// limit never filled (retest S-C4).
const (
	guestEventMinExpiry = 15 * time.Minute
	guestEventMaxExpiry = 366 * 24 * time.Hour
)

// checkGuestEventExpiry validates an event's expires_in ("" = never).
func checkGuestEventExpiry(d time.Duration) error {
	if d < guestEventMinExpiry || d > guestEventMaxExpiry {
		return fmt.Errorf("an event must last at least 15 minutes and at most 366 days (or never expire)")
	}
	return nil
}

// guestEventRoomLocked: may agency (an agency admin's; "" = the server admin)
// have one more guest event? Events that have expired do not count; events
// created in the last hour count whatever happened to them since (deleted,
// expired), up to the same limit, so creating and dropping events cannot
// churn without bound. Caller holds s.mu for writing.
func (s *Server) guestEventRoomLocked(agency string, now time.Time) error {
	if agency == "" {
		return nil
	}
	n := 0
	for _, ev := range s.guestEvents {
		if ev.OwnerAgencyID == agency && (ev.ExpiresAt == nil || ev.ExpiresAt.After(now)) {
			n++
		}
	}
	max := s.guestEventsPerAgency()
	if n >= max {
		return fmt.Errorf("%w: this agency already has %d guest events; delete one, or a server admin can raise guest_events_per_agency", errAgencyLimit, max)
	}
	recent := s.guestEventsMade[agency][:0]
	for _, t := range s.guestEventsMade[agency] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	if s.guestEventsMade == nil {
		s.guestEventsMade = map[string][]time.Time{}
	}
	if len(recent) == 0 {
		delete(s.guestEventsMade, agency)
	} else {
		s.guestEventsMade[agency] = recent
	}
	if len(recent) >= max {
		return fmt.Errorf("%w: this agency created %d guest events in the last hour; try again later, or a server admin can raise guest_events_per_agency", errAgencyLimit, max)
	}
	return nil
}

// noteGuestEventMadeLocked counts a created event for the hourly limit.
// Caller holds s.mu for writing.
func (s *Server) noteGuestEventMadeLocked(agency string, now time.Time) {
	if agency == "" {
		return
	}
	if s.guestEventsMade == nil {
		s.guestEventsMade = map[string][]time.Time{}
	}
	s.guestEventsMade[agency] = append(s.guestEventsMade[agency], now)
}

// lmrBridgeRoomLocked: may agency (an agency admin's) own one more LMR
// bridge? Bridges a server admin made for the agency count too. Caller holds
// s.mu.
func (s *Server) lmrBridgeRoomLocked(agency string) error {
	n := 0
	for _, b := range s.lmrBridges {
		if b.ownerAgency() == agency {
			n++
		}
	}
	if max := s.lmrBridgesPerAgency(); n >= max {
		return fmt.Errorf("this agency already has %d LMR bridges (lmr_bridges_per_agency); delete one, or a server admin can raise the limit", max)
	}
	return nil
}
