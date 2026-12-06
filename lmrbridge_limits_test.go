// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// R-C8: an LMR bridge's gateway login, bridge name and channel name get the
// same checks as any other account or display name.
func TestLMRBridgeNamesValidated(t *testing.T) {
	s := newWebTestServer(t)
	s.users[userKey("fire", "chief")] = &UserAccount{Username: "chief", AgencyID: "fire", Role: "admin", Password: tv("chief", "x")}
	h := s.webHandler()
	bad := []string{
		`{"username":"<b>gw</b>","password":"Gateway-Pass-01"}`,
		`{"username":"CHIEF","password":"Gateway-Pass-01"}`, // case variant of an admin
		`{"username":"gw` + strings.Repeat("x", 3000) + `","password":"Gateway-Pass-01"}`,
		`{"username":"gw\u0007bell","password":"Gateway-Pass-01"}`,
		`{"username":"gw:1","password":"Gateway-Pass-01"}`,
		`{"username":"gw|x","password":"Gateway-Pass-01"}`,
		`{"username":"gw‮evil","password":"Gateway-Pass-01"}`,
		`{"username":"gw2","password":"Gateway-Pass-01","name":"<img src=x>"}`,
		`{"username":"gw3","password":"Gateway-Pass-01","channel_name":"` + strings.Repeat("y", 3000) + `"}`,
		`{"username":"gw4","password":"Gateway-Pass-01","name":"line\nbreak"}`,
	}
	for _, body := range bad {
		if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges", "fireadmin", body); rec.Code != http.StatusBadRequest && rec.Code != http.StatusConflict {
			t.Errorf("accepted %.60s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if n := len(s.lmrBridges); n != 0 {
		t.Fatalf("%d bridges created from bad names", n)
	}
	if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges", "fireadmin", `{"username":"gw-north","password":"Gateway-Pass-01","name":"North tower","channel_name":"Fire TAC"}`); rec.Code != http.StatusOK {
		t.Fatalf("a good bridge: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/lmr-bridges", "super", `{"username":"<x>","password":"Gateway-Pass-01","agencies":["ems"]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("server admin path accepted markup: %d", rec.Code)
	}
}

// R-C9: one agency cannot take the whole LMR block: it has a share
// (lmr_bridges_per_agency); others, and the server admin, still get one.
func TestLMRBridgesPerAgencyShare(t *testing.T) {
	s := newWebTestServer(t)
	s.config.LMRBridgesPerAgency = 3
	addTestSession(s, "emsadmin", "boss", "agency_admin", "ems")
	h := s.webHandler()
	for i := 0; i < 3; i++ {
		body := fmt.Sprintf(`{"username":"gw%d","password":"Gateway-Pass-01"}`, i)
		if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges", "fireadmin", body); rec.Code != http.StatusOK {
			t.Fatalf("bridge %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges", "fireadmin", `{"username":"gw9","password":"Gateway-Pass-01"}`); rec.Code != http.StatusConflict {
		t.Fatalf("bridge past the share: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges", "emsadmin", `{"username":"gw1","password":"Gateway-Pass-01"}`); rec.Code != http.StatusOK {
		t.Fatalf("another agency's bridge: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/lmr-bridges", "super", `{"username":"gw5","password":"Gateway-Pass-01","agencies":["fire"]}`); rec.Code != http.StatusOK {
		t.Fatalf("server admin past the share: %d %s", rec.Code, rec.Body.String())
	}
}
