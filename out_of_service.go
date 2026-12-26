// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Out of service hides a unit's position.
//
// While a unit's status (dispatch_ops.go) is Out of service, the server holds
// no position for it: the one it had is dropped when the status is set (by
// the unit, 0x2F, or by a dispatcher), its location reports (0x2E) and a web
// guest's browser fixes are ignored, the consoles' map and client list no
// longer show it, and its dot is withdrawn from TAK at once (tak_positions.go:
// a unit with no position is no candidate, and a dot no longer wanted is
// withdrawn in both its plain and contact form).
//
// Exception: a unit in an emergency of its own (s.emergCalls) keeps reporting
// as normal, Out of service or not. When that emergency ends while the unit is
// still Out of service, its position is dropped again.
//
// Any other status takes positions again from the unit's next report.
//
// Positions that phones send to each other (local network, or sealed inside
// the person-to-person relay, which this server passes on without reading)
// are not seen here: the phone itself stops sending those while Out of service.

// unitStatusOutOfService: the "Out of service" status code (unitStatusNames).
const unitStatusOutOfService uint8 = 5

// positionWithheld: agency's user is Out of service and has no emergency of
// its own, so its position is neither kept nor passed on. Takes the status
// lock and s.emergMu, one after the other; both are taken under s.mu
// elsewhere, so the caller may hold s.mu.
func (s *Server) positionWithheld(agency, user string) bool {
	o := s.ops()
	o.mu.Lock()
	st := o.status[userKey(agency, user)]
	oos := st != nil && st.Code == unitStatusOutOfService
	o.mu.Unlock()
	return oos && !s.emergencyActiveFor(agency, user)
}

// withholdPositionIfOutOfService drops the stored position of agency's user
// when positionWithheld says so, and asks the TAK relay for a pass, which
// withdraws its dot. Called whenever the status is set (setUnitStatus) and
// when the unit's emergency ends (clearEmergency). The check and the drop
// happen under s.mu, as a location report stores its fix, so a report
// racing the status change cannot leave a position behind. Caller must not
// hold s.mu.
func (s *Server) withholdPositionIfOutOfService(agency, user string) {
	s.mu.Lock()
	withheld := s.positionWithheld(agency, user)
	dropped := false
	if c := s.clients[userKey(agency, user)]; withheld && c != nil && c.Loc != nil {
		c.Loc = nil
		dropped = true
	}
	// No position, no video: the body cam address goes too (handset_viewer.go).
	if c := s.clients[userKey(agency, user)]; withheld && c != nil {
		s.bodycamGoneLocked(c) // the console's flag and any relay go now

	}
	s.mu.Unlock()
	if dropped {
		s.logEvery("oospos#"+userKey(agency, user), "Position of %q [%s] dropped: out of service", clipUTF8(user, 64), agency)
	}
	if withheld {
		s.takPositionsChanged() // its dot, if one is out, is withdrawn on the next pass
	}
}
