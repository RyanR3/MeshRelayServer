// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// R-C7 / C-7: dispatch (console-only) accounts count against the agency's
// max_users, on their own and in a CSV upload.
func TestDispatchAccountsCountAgainstMaxUsers(t *testing.T) {
	s := newWebTestServer(t)
	s.agencies["fire"].MaxUsers = 3 // desk1 (newWebTestServer) is one of them
	h := s.webHandler()
	if rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"u1","password":"Long-Password-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("user: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"desk2","password":"Long-Password-2","role":"dispatch"}`); rec.Code != http.StatusOK {
		t.Fatalf("dispatcher within the limit: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"desk3","password":"Long-Password-3","role":"dispatch"}`); rec.Code != http.StatusConflict {
		t.Fatalf("dispatcher past the limit: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"u2","password":"Long-Password-4"}`); rec.Code != http.StatusConflict {
		t.Fatalf("user past the limit (dispatchers counted): %d %s", rec.Code, rec.Body.String())
	}
	if _, ok := s.webAdmins[userKey("fire", "desk3")]; ok {
		t.Fatal("the refused dispatcher was created")
	}
}

// R-C7: an agency admin's agency has at most guest_events_per_agency guest
// events at once; the server admin is not limited.
func TestGuestEventsPerAgencyLimit(t *testing.T) {
	s := newWebTestServer(t)
	s.config.GuestEventsPerAgency = 3
	h := s.webHandler()
	for i := 0; i < 3; i++ {
		if rec := doReq(h, "POST", "/api/guest-events", "fireadmin", fmt.Sprintf(`{"name":"Event %d","channel":1}`, i)); rec.Code != http.StatusOK {
			t.Fatalf("event %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	rec := doReq(h, "POST", "/api/guest-events", "fireadmin", `{"name":"One too many","channel":1}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("event past the limit: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/guest-events", "super", `{"name":"Server event","channel":1}`); rec.Code != http.StatusOK {
		t.Fatalf("server admin's event: %d %s", rec.Code, rec.Body.String())
	}
	if n := len(s.guestEvents); n != 4 {
		t.Fatalf("%d guest events, want 4", n)
	}
}

// S-C4: a guest event's expiry must be at least 15 minutes and at most 366
// days ("1ms" and "-1h" made events that were already expired, so the
// per-agency limit never filled), and events created in the last hour count
// against the limit even after they were deleted or expired.
func TestSC4GuestEventExpiryAndHourlyLimit(t *testing.T) {
	s := newWebTestServer(t)
	s.config.GuestEventsPerAgency = 3
	h := s.webHandler()
	for _, bad := range []string{"1ms", "-1h", "0s", "14m", "9000h"} {
		if rec := doReq(h, "POST", "/api/guest-events", "fireadmin", `{"name":"Short","channel":1,"expires_in":"`+bad+`"}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("expires_in %q: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	for i := 0; i < 3; i++ {
		rec := doReq(h, "POST", "/api/guest-events", "fireadmin", fmt.Sprintf(`{"name":"Event %d","channel":1,"expires_in":"2h"}`, i))
		if rec.Code != http.StatusOK {
			t.Fatalf("event %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	s.mu.Lock()
	for id := range s.guestEvents { // deleted or expired: no longer active
		delete(s.guestEvents, id)
	}
	s.mu.Unlock()
	rec := doReq(h, "POST", "/api/guest-events", "fireadmin", `{"name":"Churn","channel":1,"expires_in":"2h"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "last hour") {
		t.Fatalf("fourth event within the hour: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/guest-events", "fireadmin", `{"name":"Long","channel":1,"expires_in":"168h"}`); rec.Code != http.StatusConflict {
		t.Fatalf("still refused within the hour: %d", rec.Code)
	}
}
