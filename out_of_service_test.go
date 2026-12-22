// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"testing"
	"time"
)

// consoleLocation: the "location" the console client list shows for
// agency's user (nil: none).
func consoleLocation(s *Server, agency, user string) map[string]interface{} {
	for _, c := range s.GetClients(agency) {
		if c["username"] == user {
			loc, _ := c["location"].(map[string]interface{})
			return loc
		}
	}
	return nil
}

func reportFix(t *testing.T, s *Server, c *Client, lat, lon float64) {
	t.Helper()
	p, err := ParseLocationReport(locationPayload(lat, lon))
	if err != nil {
		t.Fatal(err)
	}
	s.handleLocationReport(p, c.Addr)
}

// The unit sets Out of service itself: its position goes, reports are
// ignored (the session stays alive), and come back with any other status.
func TestOutOfServiceDropsAndIgnoresPositions(t *testing.T) {
	s, _, _, _ := dispatchTestServer(t)
	signInAll(s)
	alice := s.clients[userKey("ag", "alice")]

	s.handleUnitStatus(&UnitStatusPacket{Code: 1}, alice.Addr) // Available
	reportFix(t, s, alice, 41.1, -74.1)
	if loc := consoleLocation(s, "ag", "alice"); loc == nil || loc["lat"] != 41.1 {
		t.Fatalf("Available: report not stored: %v", loc)
	}

	s.handleUnitStatus(&UnitStatusPacket{Code: unitStatusOutOfService}, alice.Addr)
	if alice.Loc != nil || consoleLocation(s, "ag", "alice") != nil {
		t.Fatal("Out of service: the stored position was not dropped")
	}

	alice.LastHeartbeat = time.Time{}
	reportFix(t, s, alice, 41.2, -74.2)
	if alice.Loc != nil || consoleLocation(s, "ag", "alice") != nil {
		t.Fatal("Out of service: a report was stored")
	}
	if alice.LastHeartbeat.IsZero() {
		t.Fatal("Out of service: a report must still keep the session alive")
	}

	s.handleUnitStatus(&UnitStatusPacket{Code: 2}, alice.Addr) // Busy
	if alice.Loc != nil {
		t.Fatal("no position should come back without a new report")
	}
	reportFix(t, s, alice, 41.3, -74.3)
	if loc := consoleLocation(s, "ag", "alice"); loc == nil || loc["lat"] != 41.3 {
		t.Fatalf("back in service: report not stored: %v", loc)
	}
}

// A dispatcher setting Out of service does the same.
func TestOutOfServiceSetByDispatcher(t *testing.T) {
	s, _, key, _ := dispatchTestServer(t)
	signInAll(s)
	alice := s.clients[userKey("ag", "alice")]
	reportFix(t, s, alice, 41.1, -74.1)
	if alice.Loc == nil {
		t.Fatal("report not stored")
	}
	s.consoleSetStatus(s.clients[key], "ag", "alice", unitStatusOutOfService)
	if alice.Loc != nil || consoleLocation(s, "ag", "alice") != nil {
		t.Fatal("dispatcher's Out of service did not drop the position")
	}
	reportFix(t, s, alice, 41.2, -74.2)
	if alice.Loc != nil {
		t.Fatal("report stored while Out of service")
	}
	s.consoleSetStatus(s.clients[key], "ag", "alice", 1)
	reportFix(t, s, alice, 41.3, -74.3)
	if alice.Loc == nil || alice.Loc.Lat != 41.3 {
		t.Fatal("report not stored after the dispatcher set Available")
	}
}

// A unit in an emergency of its own is still placed while Out of service;
// when the emergency ends its position goes again.
func TestOutOfServiceEmergencyStillReports(t *testing.T) {
	s, _ := emergencyTestServer(t)
	medic := s.clients[userKey("ag", "medic")]
	s.setUnitStatus("ag", "medic", unitStatusOutOfService, "", "")

	s.raiseEmergency("ag", "medic", 0)
	reportFix(t, s, medic, 41.4, -74.4)
	if medic.Loc == nil || medic.Loc.Lat != 41.4 {
		t.Fatal("emergency: report not stored while Out of service")
	}
	if lat, _, ok := s.unitPosition("ag", "medic"); !ok || lat != 41.4 {
		t.Fatalf("emergency position: %v %v", lat, ok)
	}
	// Setting Out of service again during the emergency keeps it.
	s.setUnitStatus("ag", "medic", unitStatusOutOfService, "", "")
	if medic.Loc == nil {
		t.Fatal("emergency: position dropped while the emergency is on")
	}

	if !s.clearEmergency("ag", "medic", "sup") {
		t.Fatal("emergency not cleared")
	}
	if medic.Loc != nil {
		t.Fatal("emergency over, still Out of service: position not dropped")
	}
	reportFix(t, s, medic, 41.5, -74.5)
	if medic.Loc != nil {
		t.Fatal("emergency over, still Out of service: report stored")
	}
}

// Its TAK dot is withdrawn at once (plain and contact form) and nothing is
// sent while Out of service, even if a position were held.
func TestOutOfServiceWithdrawsTakPosition(t *testing.T) {
	for _, contacts := range []bool{false, true} {
		r := newPosRig(t)
		own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
		r.on("alpha", TakPositions{Contacts: contacts})
		r.step(0)
		if shown, _ := posEvents(t, own.take(t)); len(shown) != 1 {
			t.Fatalf("contacts=%v: not sent", contacts)
		}

		r.s.setUnitStatus("alpha", "medic", unitStatusOutOfService, "", "")
		if r.s.clients[userKey("alpha", "medic")].Loc != nil {
			t.Fatalf("contacts=%v: position kept", contacts)
		}
		r.step(time.Second)
		if shown, deleted := posEvents(t, own.take(t)); len(deleted) != 1 || len(shown) != 1 {
			// The withdraw is a stale-now copy plus a delete.
			t.Fatalf("contacts=%v: not withdrawn at once: shown %d deleted %v", contacts, len(shown), deleted)
		}

		// A position put back by any other way is still not sent.
		r.fix("alpha", "medic", 41.6, -74.6)
		r.step(time.Minute)
		if shown, deleted := posEvents(t, own.take(t)); len(shown)+len(deleted) != 0 {
			t.Fatalf("contacts=%v: sent while Out of service", contacts)
		}

		// Back in service: sent again from the next fix.
		r.s.setUnitStatus("alpha", "medic", 1, "", "")
		r.fix("alpha", "medic", 41.7, -74.7)
		r.step(time.Second)
		if shown, _ := posEvents(t, own.take(t)); len(shown) != 1 || shown[0].Point.Lat != 41.7 {
			t.Fatalf("contacts=%v: not sent again after Available", contacts)
		}
	}
}
