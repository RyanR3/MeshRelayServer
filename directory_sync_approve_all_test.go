// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Approve all (handleDirSyncApproveAll): several waiting agencies at once,
// checked as a whole with the rules of a single approval, all or none.

// approveAllSetup: three directory agencies waiting, and a kick channel
// that counts the passes asked for.
func approveAllSetup(t *testing.T) (*Server, http.Handler, chan struct{}) {
	t.Helper()
	s, _, h, _, _ := dirSyncSetup(t,
		akUserRec(501, "501fire", pFire, true), akUserRec(502, "502ems", pEMS, true), akUserRec(503, "503other", pOther, true))
	mustPass(t, s, "ok")
	kick := make(chan struct{}, 16)
	s.dsync.mu.Lock()
	s.dsync.kick = kick
	s.dsync.mu.Unlock()
	return s, h, kick
}

func approveAll(h http.Handler, session string, items ...map[string]interface{}) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]interface{}{"agencies": items})
	return doReq(h, "POST", "/api/directory-sync/agencies/approve-all", session, string(b))
}

func apItem(dir, id string) map[string]interface{} {
	return map[string]interface{}{"directory_id": dir, "id": id}
}

type approveAllRefusals struct {
	Error string `json:"error"`
	Items []struct {
		Index       int    `json:"index"`
		DirectoryID string `json:"directory_id"`
		Error       string `json:"error"`
	} `json:"items"`
}

func refusalsOf(t *testing.T, rec *httptest.ResponseRecorder) approveAllRefusals {
	t.Helper()
	var out approveAllRefusals
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("answer: %v: %s", err, rec.Body.String())
	}
	return out
}

func dirAgencyState(s *Server, id string) string {
	s.dsync.mu.Lock()
	defer s.dsync.mu.Unlock()
	if a := s.dsync.state.Agencies[id]; a != nil {
		return a.State
	}
	return ""
}

// assertNothingApproved: no agency was created and every directory agency
// still waits; no pass was asked for.
func assertNothingApproved(t *testing.T, s *Server, kick chan struct{}, agencies int, waiting ...string) {
	t.Helper()
	s.mu.RLock()
	n := len(s.agencies)
	s.mu.RUnlock()
	if n != agencies {
		t.Fatalf("agencies: %d, want %d (something was created)", n, agencies)
	}
	for _, id := range waiting {
		if st := dirAgencyState(s, id); st != "pending" {
			t.Fatalf("directory agency %s is %q, want pending", id, st)
		}
	}
	if len(kick) != 0 {
		t.Fatalf("%d passes asked for after a refusal", len(kick))
	}
}

func TestDirSyncApproveAllAppliesAllAndOnePass(t *testing.T) {
	s, h, kick := approveAllSetup(t)
	// The status proposes an ID for each waiting agency.
	var st struct {
		Agencies []struct {
			AgencyID   string `json:"agency_id"`
			State      string `json:"state"`
			ProposedID string `json:"proposed_id"`
		} `json:"agencies"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/directory-sync", "super", "").Body.Bytes(), &st)
	proposed := map[string]string{}
	for _, a := range st.Agencies {
		if a.State == "pending" && a.ProposedID == "" {
			t.Fatalf("no proposed ID for %s", a.AgencyID)
		}
		proposed[a.AgencyID] = a.ProposedID
	}

	rec := approveAll(h, "super", apItem(pFire, "county-fire"), apItem(pEMS, "county-ems"),
		map[string]interface{}{"directory_id": pOther, "id": "", "name": "Rescue Squad", "max_users": 30})
	mustCode(t, rec, 200, "approve all: "+rec.Body.String())
	for dir, id := range map[string]string{pFire: "county-fire", pEMS: "county-ems", pOther: proposed[pOther]} {
		a := s.agencies[id]
		if a == nil || a.ExternalSource != dirSyncAgencySource || a.ExternalID != dir {
			t.Fatalf("agency %s for %s: %+v", id, dir, a)
		}
		if st := dirAgencyState(s, dir); st != "linked" {
			t.Fatalf("directory agency %s is %q", dir, st)
		}
	}
	if a := s.agencies[proposed[pOther]]; a.Name != "Rescue Squad" || a.MaxUsers != 30 {
		t.Fatalf("name or max users not applied: %+v", a)
	}
	if a := s.agencies["county-fire"]; a.Name != "Example County Fire" || a.MaxUsers != 100 {
		t.Fatalf("defaults of a single approval not applied: %+v", a)
	}
	if len(kick) != 1 {
		t.Fatalf("%d passes asked for, want 1", len(kick))
	}
	acts, _ := json.Marshal(s.activityLog.GetRecent(50))
	if !strings.Contains(string(acts), "Approve all: 3 agencies") || strings.Count(string(acts), "agency_created") != 3 {
		t.Fatalf("activity log: %s", acts)
	}
	if res := mustPass(t, s, "ok"); res.Counts["created"] != 3 {
		t.Fatalf("pass after approve all: %v (%s)", res.Counts, skippedReasons(s))
	}
}

// One bad row: nothing is created, the refusal names that row.
func TestDirSyncApproveAllOneInvalidChangesNothing(t *testing.T) {
	s, h, kick := approveAllSetup(t)
	before := len(s.agencies)
	for _, tc := range []struct {
		bad  map[string]interface{}
		want string
	}{
		{apItem(pEMS, "bad id!"), "agency ID must be"},
		{apItem(pEMS, "a1"), "exists already"},
		{apItem(pEMS, "A1"), "exists already"}, // any letter case
		{map[string]interface{}{"directory_id": pEMS, "id": "ems-ok", "name": "<b>x</b>\x01"}, "agency name"},
		{apItem("0a1b2c3d-0000-4000-8000-0000000000ff", "ghost"), "no such agency"},
	} {
		rec := approveAll(h, "super", apItem(pFire, "county-fire"), tc.bad, apItem(pOther, "county-other"))
		mustCode(t, rec, 409, "approve all with a bad row: "+rec.Body.String())
		out := refusalsOf(t, rec)
		if len(out.Items) != 1 || out.Items[0].Index != 1 || !strings.Contains(out.Items[0].Error, tc.want) ||
			!strings.Contains(out.Error, "nothing was changed") {
			t.Fatalf("refusal for %v: %s", tc.bad, rec.Body.String())
		}
		assertNothingApproved(t, s, kick, before, pFire, pEMS, pOther)
	}
}

// The same ID twice in the list (any letter case), or the same agency
// twice: refused, nothing created.
func TestDirSyncApproveAllDuplicatesInList(t *testing.T) {
	s, h, kick := approveAllSetup(t)
	before := len(s.agencies)
	rec := approveAll(h, "super", apItem(pFire, "county-1"), apItem(pEMS, "County-1"), apItem(pOther, "county-other"))
	mustCode(t, rec, 409, "duplicate IDs")
	out := refusalsOf(t, rec)
	if len(out.Items) != 2 || out.Items[0].Index != 0 || out.Items[1].Index != 1 || !strings.Contains(out.Items[1].Error, "more than one agency") {
		t.Fatalf("duplicate IDs: %s", rec.Body.String())
	}
	assertNothingApproved(t, s, kick, before, pFire, pEMS, pOther)

	rec = approveAll(h, "super", apItem(pFire, "county-fire"), apItem(pFire, "county-fire-2"))
	mustCode(t, rec, 409, "same agency twice")
	if out = refusalsOf(t, rec); len(out.Items) != 1 || out.Items[0].Index != 1 || !strings.Contains(out.Items[0].Error, "more than once") {
		t.Fatalf("same agency twice: %s", rec.Body.String())
	}
	assertNothingApproved(t, s, kick, before, pFire, pEMS, pOther)

	// An empty ID is never proposed as one another row gives: the
	// directory's token for EMS is made "fire" here, and another row
	// asks for "fire" itself.
	s.dsync.mu.Lock()
	s.dsync.state.Agencies[pEMS].Token = "fire"
	s.dsync.state.Agencies[pFire].Token = "fire"
	s.dsync.mu.Unlock()
	rec = approveAll(h, "super", apItem(pEMS, ""), apItem(pFire, "fire"), apItem(pOther, ""))
	mustCode(t, rec, 200, "proposed IDs: "+rec.Body.String())
	if s.agencies["fire"] == nil || s.agencies["fire"].ExternalID != pFire || s.agencies["fire-2"] == nil || s.agencies["fire-2"].ExternalID != pEMS {
		t.Fatalf("proposed IDs collided: fire=%+v fire-2=%+v", s.agencies["fire"], s.agencies["fire-2"])
	}
}

// The status proposes distinct IDs for waiting agencies that would
// otherwise get the same one.
func TestDirSyncApproveAllProposedIDsDistinct(t *testing.T) {
	s, h, _ := approveAllSetup(t)
	s.dsync.mu.Lock()
	for _, id := range []string{pFire, pEMS, pOther} {
		s.dsync.state.Agencies[id].Token = "county"
	}
	s.dsync.mu.Unlock()
	var st struct {
		Agencies []struct {
			ProposedID string `json:"proposed_id"`
		} `json:"agencies"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/directory-sync", "super", "").Body.Bytes(), &st)
	seen := map[string]bool{}
	for _, a := range st.Agencies {
		if seen[a.ProposedID] {
			t.Fatalf("proposed ID %q twice: %+v", a.ProposedID, st.Agencies)
		}
		seen[a.ProposedID] = true
	}
	if !seen["county"] || !seen["county-2"] || !seen["county-3"] {
		t.Fatalf("proposed IDs: %+v", st.Agencies)
	}
}

// An agency approved, linked or ignored meanwhile no longer waits: the
// list is refused and nothing else is created.
func TestDirSyncApproveAllNoLongerWaiting(t *testing.T) {
	s, h, kick := approveAllSetup(t)
	approve(t, s, h, pFire, "county-fire")
	rec := doReq(h, "POST", "/api/directory-sync/agencies/"+pEMS+"/ignore", "super", "{}")
	mustCode(t, rec, 200, "ignore")
	for len(kick) > 0 {
		<-kick
	}
	before := len(s.agencies)
	rec = approveAll(h, "super", apItem(pFire, "fire-again"), apItem(pEMS, "county-ems"), apItem(pOther, "county-other"))
	mustCode(t, rec, 409, "no longer waiting")
	out := refusalsOf(t, rec)
	if len(out.Items) != 2 || out.Items[0].DirectoryID != pFire || !strings.Contains(out.Items[0].Error, "linked") ||
		out.Items[1].DirectoryID != pEMS || !strings.Contains(out.Items[1].Error, "ignored") {
		t.Fatalf("refusals: %s", rec.Body.String())
	}
	assertNothingApproved(t, s, kick, before, pOther)

	// Linked to an existing agency meanwhile.
	rec = doReq(h, "POST", "/api/directory-sync/agencies/"+pOther+"/link", "super", `{"agency":"a2"}`)
	mustCode(t, rec, 200, "link: "+rec.Body.String())
	for len(kick) > 0 {
		<-kick
	}
	rec = approveAll(h, "super", apItem(pOther, "county-other"))
	mustCode(t, rec, 409, "linked meanwhile")
	assertNothingApproved(t, s, kick, before)
}

// Super admins only; agency admins and no session are refused, and the
// route is not readable by them either.
func TestDirSyncApproveAllSuperAdminOnly(t *testing.T) {
	s, h, kick := approveAllSetup(t)
	before := len(s.agencies)
	for _, sess := range []string{"a1admin", ""} {
		rec := approveAll(h, sess, apItem(pFire, "county-fire"), apItem(pEMS, "county-ems"))
		if rec.Code != 401 && rec.Code != 403 {
			t.Fatalf("session %q: HTTP %d, want 401 or 403", sess, rec.Code)
		}
		assertNothingApproved(t, s, kick, before, pFire, pEMS, pOther)
	}
}

// Over the cap, empty, or not JSON: refused before anything is read.
func TestDirSyncApproveAllLimits(t *testing.T) {
	s, h, kick := approveAllSetup(t)
	before := len(s.agencies)
	items := make([]map[string]interface{}, dirApproveAllMax+1)
	for i := range items {
		items[i] = apItem(fmt.Sprintf("dir-%d", i), fmt.Sprintf("ag-%d", i))
	}
	rec := approveAll(h, "super", items...)
	mustCode(t, rec, 400, "over the cap")
	if !strings.Contains(rec.Body.String(), fmt.Sprintf("at most %d", dirApproveAllMax)) {
		t.Fatalf("over the cap: %s", rec.Body.String())
	}
	mustCode(t, approveAll(h, "super"), 400, "empty list")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/approve-all", "super", `[`), 400, "not JSON")
	big := `{"agencies":[{"directory_id":"` + strings.Repeat("x", 300<<10) + `"}]}`
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/approve-all", "super", big), 400, "body too large")
	assertNothingApproved(t, s, kick, before, pFire, pEMS, pOther)
}

// The single approval keeps its rules after they moved to checkDirApproval.
func TestDirSyncSingleApproveSameRules(t *testing.T) {
	s, h, _ := approveAllSetup(t)
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"id":"bad id!"}`, 400},
		{`{"id":"A1"}`, 409},
		{`{"id":"ok-id","name":"bad\u0001"}`, 400},
	} {
		rec := doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/approve", "super", tc.body)
		mustCode(t, rec, tc.code, tc.body+": "+rec.Body.String())
	}
	rec := doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/approve", "super", "")
	mustCode(t, rec, 200, "empty body: "+rec.Body.String())
	rec = doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/approve", "super", `{"id":"again"}`)
	mustCode(t, rec, 409, "linked already")
	if s.agencies["again"] != nil {
		t.Fatal("a linked agency was approved again")
	}
}
