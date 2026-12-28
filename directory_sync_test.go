// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- a fake Authentik on loopback ----------------------------------------------------

const testDirToken = "dir-test-token-7f3a9c1e5b"

// fakeAuthentik serves /api/v3/core/users/ the way Authentik does: page
// numbers from 1, a page size capped by the server, and a pagination block.
type fakeAuthentik struct {
	mu       sync.Mutex
	users    []map[string]interface{}
	pageSize int           // the server's cap
	failPage int           // this page answers 500
	skewPage int           // this page (-1: every page) reports one more user than there are
	badPage  int           // this page is not JSON
	block    chan struct{} // when set, requests wait for it (or for the client to give up)
	requests int
	auths    []string
	// withGroups: requests that asked for groups; noGroups: never send them.
	withGroups int
	noGroups   bool
}

func (f *fakeAuthentik) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests++
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	block := f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
	}
	if r.URL.Path != "/api/v3/core/users/" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testDirToken {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"detail":"Authentication credentials were not provided."}`))
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if size <= 0 || size > f.pageSize {
		size = f.pageSize
	}
	count := len(f.users)
	pages := max(1, (count+size-1)/size)
	if page < 1 || page > pages {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"detail":"Invalid page."}`))
		return
	}
	switch page {
	case f.failPage:
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"detail":"database unavailable"}`))
		return
	case f.badPage:
		w.Write([]byte(`<html>proxy error</html>`))
		return
	}
	lo, hi := (page-1)*size, min(page*size, count)
	results := []map[string]interface{}{}
	if hi > lo {
		results = f.users[lo:hi]
	}
	// groups_obj is sent only when asked for, as Authentik does.
	groups := r.URL.Query().Get("include_groups") != "false"
	if groups {
		f.withGroups++
	}
	if !groups || f.noGroups {
		bare := make([]map[string]interface{}, len(results))
		for i, u := range results {
			bare[i] = map[string]interface{}{}
			for k, v := range u {
				if k != "groups_obj" {
					bare[i][k] = v
				}
			}
			bare[i]["groups_obj"] = nil
		}
		results = bare
	}
	next := 0
	if page < pages {
		next = page + 1
	}
	c := count
	if page == f.skewPage || f.skewPage == -1 {
		c++
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"pagination": map[string]int{"next": next, "previous": page - 1, "count": c, "current": page, "total_pages": pages},
		"results":    results,
	})
}

func (f *fakeAuthentik) set(fn func(f *fakeAuthentik)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// Portal agencies of the tests.
const (
	pFire  = "0a1b2c3d-0000-4000-8000-000000000001"
	pEMS   = "0a1b2c3d-0000-4000-8000-000000000002"
	pOther = "0a1b2c3d-0000-4000-8000-000000000003"
)

var portalAgencyNames = map[string]string{pFire: "Example County Fire", pEMS: "Example County EMS", pOther: "Example Rescue Squad"}

func akUUID(pk int) string { return fmt.Sprintf("5e0f0c2a-0000-4000-8000-%012d", pk) }
func akUID(pk int) string  { return fmt.Sprintf("%064d", pk) }

// akUser: a TAK Portal user as Authentik lists it.
func akUserRec(pk int, username, agency string, active bool) map[string]interface{} {
	attrs := map[string]interface{}{"badge_number": strconv.Itoa(pk), "role": "Team Member", "agency_color": "#1F6FEB"}
	if agency != "" {
		attrs["agency_id"] = agency
		attrs["agency"] = strings.ToLower(strings.Fields(portalAgencyNames[agency])[2])
		attrs["agency_name"] = portalAgencyNames[agency]
		attrs["agency_abbreviation"] = strings.ToUpper(attrs["agency"].(string))
	}
	return map[string]interface{}{
		"pk": pk, "uuid": akUUID(pk), "uid": akUID(pk), "username": username, "name": "Unit, Number " + strconv.Itoa(pk),
		"is_active": active, "type": "internal", "path": "users", "attributes": attrs, "email": "", "groups": []string{},
	}
}

func (f *fakeAuthentik) user(pk int) map[string]interface{} {
	for _, u := range f.users {
		if u["pk"] == pk {
			return u
		}
	}
	return nil
}

func (f *fakeAuthentik) remove(pk int) {
	out := f.users[:0]
	for _, u := range f.users {
		if u["pk"] != pk {
			out = append(out, u)
		}
	}
	f.users = out
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// dirSyncSetup: the identity test server (agencies a1, a2; sessions
// "super" and "a1admin") with the sync on, pointed at a fake Authentik on
// loopback holding users.
func dirSyncSetup(t *testing.T, users ...map[string]interface{}) (*Server, *secSink, http.Handler, *fakeAuthentik, *testClock) {
	t.Helper()
	s, sink, h := identityServer(t)
	fake := &fakeAuthentik{users: users, pageSize: 2}
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)
	s.config.DirectorySync = &DirectorySyncConfig{Enabled: true, AuthentikURL: ts.URL, token: testDirToken}
	clk := &testClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	s.dsync.now = clk.now
	return s, sink, h, fake, clk
}

func mustPass(t *testing.T, s *Server, want string) *dirPassResult {
	t.Helper()
	res, err := s.runDirectorySync("test")
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	if res.Result != want {
		t.Fatalf("pass result %q (%s), want %q; counts %v", res.Result, res.Error, want, res.Counts)
	}
	return res
}

// approve: a pass shows the agency, then a super admin approves it.
func approve(t *testing.T, s *Server, h http.Handler, portal, id string) {
	t.Helper()
	mustPass(t, s, "ok")
	rec := doReq(h, "POST", "/api/directory-sync/agencies/"+portal+"/approve", "super", `{"id":"`+id+`"}`)
	mustCode(t, rec, 200, "approve "+portal+": "+rec.Body.String())
}

func syncedUser(s *Server, pk int) *UserAccount {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.userByExternalIDLocked(dirSyncUserSource, akUUID(pk))
}

func skippedReasons(s *Server) string {
	s.dsync.mu.Lock()
	defer s.dsync.mu.Unlock()
	var out []string
	for _, e := range s.dsync.skipped {
		out = append(out, e.Kind+" "+e.Username+": "+e.Reason)
	}
	return strings.Join(out, "\n")
}

// --- first sync, approval, the accounts it makes ---------------------------------------

// A new agency waits for a super admin; nothing is created for its users
// until it is approved. The accounts made then are plain users with no
// password and no dashboard login, linked to the directory user, and found
// by the identifiers a single sign-on can name them by.
func TestDirSyncFirstSyncWaitsForApprovalThenCreates(t *testing.T) {
	s, sink, h, _, _ := dirSyncSetup(t,
		akUserRec(101, "101fire", pFire, true), akUserRec(102, "102fire", pFire, true), akUserRec(103, "103fire", pFire, true))
	users := len(s.users)

	res := mustPass(t, s, "ok")
	if len(s.users) != users || res.Counts["waiting"] != 3 || res.Counts["created"] != 0 {
		t.Fatalf("first pass created accounts for an agency nobody approved: %v", res.Counts)
	}
	s.dsync.mu.Lock()
	ar := s.dsync.state.Agencies[pFire]
	s.dsync.mu.Unlock()
	if ar == nil || ar.State != "pending" || ar.Users != 3 || ar.Name != "Example County Fire" {
		t.Fatalf("pending agency: %+v", ar)
	}
	if !strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), "directory_sync_agencies") {
		t.Fatal("no notice for the pending agency")
	}

	approve(t, s, h, pFire, "county-fire")
	if a := s.agencies["county-fire"]; a == nil || a.Name != "Example County Fire" || a.ExternalSource != dirSyncAgencySource || a.ExternalID != pFire {
		t.Fatalf("approved agency: %+v", a)
	}
	res = mustPass(t, s, "ok")
	if res.Counts["created"] != 3 {
		t.Fatalf("counts after approval: %v (%s)", res.Counts, skippedReasons(s))
	}
	u := s.users[userKey("county-fire", "101fire")]
	if u == nil || u.Role != "user" || u.Password != nil || u.PasswordHash != "" || u.Name != "Unit, Number 101" ||
		u.ExternalSource != dirSyncUserSource || u.ExternalID != akUUID(101) {
		t.Fatalf("synced account: %+v", u)
	}
	for k, a := range s.webAdmins {
		if strings.Contains(k, "fire") && a.AgencyID == "county-fire" {
			t.Fatalf("a dashboard login was made: %s", k)
		}
	}
	for _, sub := range []string{akUID(101), akUUID(101)} {
		if ag, name, ok := s.LookupUserByDirectorySubject(sub); !ok || ag != "county-fire" || name != "101fire" {
			t.Fatalf("LookupUserByDirectorySubject(%s) = %s %s %v", sub, ag, name, ok)
		}
	}
	// Never by the pk (an OIDC "sub" in user_id mode), the username or an
	// unknown value.
	for _, sub := range []string{"nobody", "101", "pk:101", "101fire"} {
		if _, _, ok := s.LookupUserByDirectorySubject(sub); ok {
			t.Fatalf("subject %q found", sub)
		}
	}
	// An account with no password cannot sign in by password at all.
	if st, _ := secTry(t, s, sink, 6002, "101fire", "county-fire", "anything-at-all-1"); st == 1 {
		t.Fatal("a password signed in to a synced account")
	}
	// The Users page shows it as the directory's.
	var list []map[string]interface{}
	json.Unmarshal(doReq(h, "GET", "/api/users?agency=county-fire", "super", "").Body.Bytes(), &list)
	if len(list) != 3 || list[0]["directory"] != true {
		t.Fatalf("users list: %v", list)
	}
	// A second pass with nothing new changes nothing.
	if res = mustPass(t, s, "ok"); dirChanged(res.Counts) {
		t.Fatalf("second pass changed something: %v", res.Counts)
	}
}

// On the Users page the directory owns login name, agency, delete and the
// password: refused with the reason. Display name, disable and QR codes
// stay with the admins.
func TestDirSyncOwnedFieldsRefusedOnUsersPage(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(201, "201fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	for _, c := range []struct{ method, path, body, want string }{
		{"PUT", "/api/users/201fire?agency=county-fire", `{"new_username":"other"}`, "renamed"},
		{"PUT", "/api/users/201fire?agency=county-fire", `{"new_agency_id":"a1"}`, "moved"},
		{"PUT", "/api/users/201fire?agency=county-fire", `{"password":"Longer-password-123"}`, "no password"},
		{"PUT", "/api/users/201fire/password?agency=county-fire", `{"password":"Longer-password-123"}`, "QR code"},
		{"DELETE", "/api/users/201fire?agency=county-fire", "", "deleted here"},
	} {
		rec := doReq(h, c.method, c.path, "super", c.body)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), c.want) {
			t.Fatalf("%s %s %s: %d %s", c.method, c.path, c.body, rec.Code, rec.Body.String())
		}
	}
	if u := s.users[userKey("county-fire", "201fire")]; u == nil || u.Password != nil {
		t.Fatalf("account changed: %+v", u)
	}
	// The display name is the directory's too (the next pass would undo
	// an edit); sending the name it has is not a change.
	if rec := doReq(h, "PUT", "/api/users/201fire?agency=county-fire", "super", `{"name":"Local Label"}`); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "managed by the directory") || !strings.Contains(rec.Body.String(), "display name") {
		t.Fatalf("display name: %d %s", rec.Code, rec.Body.String())
	}
	cur, _ := json.Marshal(map[string]string{"name": s.users[userKey("county-fire", "201fire")].Name})
	mustCode(t, doReq(h, "PUT", "/api/users/201fire?agency=county-fire", "super", string(cur)), 200, "the same display name")
	mustCode(t, doReq(h, "POST", "/api/users/201fire/disable?agency=county-fire", "super", `{}`), 200, "disable")
	// With the external ID cleared it is a local account again.
	mustCode(t, doReq(h, "PUT", "/api/users/201fire/external-id?agency=county-fire", "super", `{"external_source":"","external_id":""}`), 200, "clear")
	mustCode(t, doReq(h, "PUT", "/api/users/201fire/password?agency=county-fire", "super", `{"password":"Longer-password-123"}`), 200, "password once local")
	mustCode(t, doReq(h, "PUT", "/api/users/201fire?agency=county-fire", "super", `{"name":"Local Label"}`), 200, "display name once local")
}

// --- rename and move ---------------------------------------------------------------

// A username change in the directory is a rename through the dashboard's
// rename path: the phone enrolled under the old name keeps signing in with
// its device key.
func TestDirSyncRenameKeepsEnrolledPhone(t *testing.T) {
	s, sink, h, fake, _ := dirSyncSetup(t, akUserRec(301, "301fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	_, key := enrollSecure(t, s, sink, 6101, "301fire", "county-fire")

	fake.set(func(f *fakeAuthentik) { f.user(301)["username"] = "301newtoken" })
	res := mustPass(t, s, "ok")
	if res.Counts["renamed"] != 1 {
		t.Fatalf("counts: %v (%s)", res.Counts, skippedReasons(s))
	}
	u := syncedUser(s, 301)
	if u == nil || u.Username != "301newtoken" || s.users[userKey("county-fire", "301fire")] != nil {
		t.Fatalf("after rename: %+v", u)
	}
	if len(u.FormerLogins) != 1 || u.FormerLogins[0].Name != "301fire" || u.FormerLogins[0].ChangedBy != dirSyncActor {
		t.Fatalf("former logins: %+v", u.FormerLogins)
	}
	if st, msg := secTry(t, s, sink, 6102, "301fire", "county-fire", key); st != 1 {
		t.Fatalf("enrolled phone after the rename: %d %q", st, msg)
	}
	found := false
	for _, d := range activityDetails(s, "user_renamed") {
		found = found || strings.Contains(d, "by "+dirSyncActor)
	}
	if !found {
		t.Fatal("no activity entry by the directory sync")
	}
	if ag, name, ok := s.LookupUserByDirectorySubject(akUID(301)); !ok || ag != "county-fire" || name != "301newtoken" {
		t.Fatalf("lookup after rename: %s %s %v", ag, name, ok)
	}
}

// An agency change in the directory is never applied on its own: the move
// waits for a super admin (a dashboard notice; the account stays where it
// is, enabled; a rename is still followed in place). Approved, the next
// pass moves it. A move into an agency that waits for approval leaves the
// account where it is (never deleted).
func TestDirSyncAgencyMove(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(401, "401fire", pFire, true), akUserRec(402, "402fire", pFire, true),
		akUserRec(499, "499ems", pEMS, true))
	approve(t, s, h, pFire, "county-fire")
	// EMS is linked to an existing MeshRelay agency instead.
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pEMS+"/link", "super", `{"agency":"a2"}`), 200, "link")
	mustPass(t, s, "ok")
	if syncedUser(s, 499) == nil || syncedUser(s, 499).AgencyID != "a2" {
		t.Fatal("user of the linked agency not created there")
	}

	fake.set(func(f *fakeAuthentik) {
		u := f.user(401)
		u["username"] = "401ems"
		a := u["attributes"].(map[string]interface{})
		a["agency_id"], a["agency_name"] = pEMS, portalAgencyNames[pEMS]
		b := f.user(402)["attributes"].(map[string]interface{})
		b["agency_id"], b["agency_name"] = pOther, portalAgencyNames[pOther]
	})
	res := mustPass(t, s, "ok")
	if u := syncedUser(s, 401); u == nil || u.AgencyID != "county-fire" || u.Username != "401ems" || u.Disabled != nil ||
		res.Counts["moved"] != 0 || res.Counts["moves_pending"] != 1 {
		t.Fatalf("moved without approval: %+v %v", u, res.Counts)
	}
	if !strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), "directory_sync_moves") {
		t.Fatal("no notice for the pending move")
	}
	var st struct {
		Moves []dirPendingMove `json:"moves"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/directory-sync", "super", "").Body.Bytes(), &st)
	if len(st.Moves) != 1 || st.Moves[0].Ext != akUUID(401) || st.Moves[0].State != "pending" || st.Moves[0].To != "a2" || st.Moves[0].From != "county-fire" {
		t.Fatalf("pending moves: %+v", st.Moves)
	}
	// Still pending on the next pass; then approved by a super admin only.
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/moves/"+akUUID(401)+"/approve", "a1admin", `{}`), 403, "agency admin")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/moves/nobody/approve", "super", `{}`), 404, "unknown move")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/moves/"+akUUID(401)+"/approve", "super", `{}`), 200, "approve move")
	res = mustPass(t, s, "ok")
	if u := syncedUser(s, 401); u == nil || u.AgencyID != "a2" || u.Username != "401ems" || res.Counts["moved"] != 1 {
		t.Fatalf("approved move: %+v %v", u, res.Counts)
	}
	s.dsync.mu.Lock()
	left := len(s.dsync.state.Moves)
	s.dsync.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d moves left after the move", left)
	}
	if u := syncedUser(s, 402); u == nil || u.AgencyID != "county-fire" || u.Disabled != nil {
		t.Fatalf("a user moved to a pending agency was changed: %+v", u)
	}
	if !strings.Contains(skippedReasons(s), "waits for a super admin") {
		t.Fatalf("waiting user not listed: %s", skippedReasons(s))
	}
	// Linked existing agencies do not follow the directory's name; approved
	// ones do, when all their users agree.
	fake.set(func(f *fakeAuthentik) {
		f.users = append(f.users, akUserRec(403, "403fire", pFire, true), akUserRec(404, "404fire", pFire, true))
		for _, u := range f.users {
			a := u["attributes"].(map[string]interface{})
			if a["agency_id"] == pEMS {
				a["agency_name"] = "Renamed EMS"
			}
			if a["agency_id"] == pFire {
				a["agency_name"] = "Renamed Fire"
			}
		}
	})
	mustPass(t, s, "ok")
	if s.agencies["a2"].Name == "Renamed EMS" || s.agencies["county-fire"].Name != "Renamed Fire" {
		t.Fatalf("agency names: a2 %q, county-fire %q", s.agencies["a2"].Name, s.agencies["county-fire"].Name)
	}
}

// A refused move stays refused (the account stays, enabled) until the
// directory changes the agency again; then it is asked again.
func TestDirSyncMoveRefused(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(451, "451fire", pFire, true), akUserRec(452, "452fire", pFire, true),
		akUserRec(461, "461ems", pEMS, true))
	approve(t, s, h, pFire, "county-fire")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pEMS+"/link", "super", `{"agency":"a2"}`), 200, "link")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) {
		f.user(451)["attributes"].(map[string]interface{})["agency_id"] = pEMS
	})
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/moves/"+akUUID(451)+"/refuse", "super", `{}`), 200, "refuse")
	for i := 0; i < 2; i++ {
		mustPass(t, s, "ok")
		if u := syncedUser(s, 451); u.AgencyID != "county-fire" || u.Disabled != nil {
			t.Fatalf("refused move applied: %+v", u)
		}
	}
	if !strings.Contains(skippedReasons(s), "was refused by") {
		t.Fatalf("refusal not listed:\n%s", skippedReasons(s))
	}
	if strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), "directory_sync_moves") {
		t.Fatal("a notice for a refused move")
	}
	// Back in Fire, then to EMS again: a new decision.
	fake.set(func(f *fakeAuthentik) { f.user(451)["attributes"].(map[string]interface{})["agency_id"] = pFire })
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) { f.user(451)["attributes"].(map[string]interface{})["agency_id"] = pEMS })
	mustPass(t, s, "ok")
	s.dsync.mu.Lock()
	m := s.dsync.state.Moves[akUUID(451)]
	s.dsync.mu.Unlock()
	if m == nil || m.State != "pending" {
		t.Fatalf("move after the directory changed again: %+v", m)
	}
}

// One user of another agency claiming a linked agency's agency_id (and a
// name for it) is not moved into it, and does not rename it: an agency's
// name is taken only when all its users in the directory agree.
func TestDirSyncAgencyClaimByOneUser(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t,
		akUserRec(101, "101fire", pFire, true), akUserRec(102, "102fire", pFire, true),
		akUserRec(201, "201ems", pEMS, true), akUserRec(202, "202ems", pEMS, true))
	approve(t, s, h, pFire, "county-fire")
	rec := doReq(h, "POST", "/api/directory-sync/agencies/"+pEMS+"/approve", "super", `{"id":"county-ems"}`)
	mustCode(t, rec, 200, rec.Body.String())
	mustPass(t, s, "ok")
	if u := syncedUser(s, 202); u == nil || u.AgencyID != "county-ems" {
		t.Fatalf("setup: %+v", u)
	}
	fake.set(func(f *fakeAuthentik) {
		a := f.user(202)["attributes"].(map[string]interface{})
		a["agency_id"] = pFire
		a["agency_name"] = "Owned By EMS"
	})
	res := mustPass(t, s, "ok")
	if u := syncedUser(s, 202); u.AgencyID != "county-ems" || u.Disabled != nil {
		t.Errorf("moved into another agency with no approval: %+v (%v)", u, res.Counts)
	}
	if n := s.agencies["county-fire"].Name; n != "Example County Fire" {
		t.Errorf("agency renamed by one user's attribute: %q", n)
	}
	s.dsync.mu.Lock()
	name := s.dsync.state.Agencies[pFire].Name
	s.dsync.mu.Unlock()
	if name != "Example County Fire" {
		t.Errorf("recorded agency name changed by one user: %q", name)
	}
}

// --- disable and enable --------------------------------------------------------------

// is_active=false disables (marked as the sync's); true again enables only
// the sync's own disable. An admin's disable is never undone.
func TestDirSyncDisableEnableAndLocalDisableKept(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(501, "501fire", pFire, true), akUserRec(502, "502fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")

	fake.set(func(f *fakeAuthentik) { f.user(501)["is_active"] = false })
	mustPass(t, s, "ok")
	u := syncedUser(s, 501)
	if u.Disabled == nil || u.Disabled.By != dirSyncActor || u.Disabled.Reason != "disabled in the directory" {
		t.Fatalf("not disabled by the sync: %+v", u.Disabled)
	}
	fake.set(func(f *fakeAuthentik) { f.user(501)["is_active"] = true })
	if res := mustPass(t, s, "ok"); res.Counts["enabled"] != 1 || syncedUser(s, 501).Disabled != nil {
		t.Fatalf("not enabled again: %v", res.Counts)
	}

	// An admin disables 502 here: the sync leaves it disabled.
	mustCode(t, doReq(h, "POST", "/api/users/502fire/disable?agency=county-fire", "super", `{"reason":"lost phone"}`), 200, "local disable")
	mustPass(t, s, "ok")
	if d := syncedUser(s, 502).Disabled; d == nil || d.Reason != "lost phone" {
		t.Fatalf("local disable undone: %+v", d)
	}
	// The directory disables it too, then enables it: still the admin's.
	fake.set(func(f *fakeAuthentik) { f.user(502)["is_active"] = false })
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) { f.user(502)["is_active"] = true })
	mustPass(t, s, "ok")
	if d := syncedUser(s, 502).Disabled; d == nil || d.Reason != "lost phone" {
		t.Fatalf("local disable undone after a directory round trip: %+v", d)
	}
	// The sync disabled 501: an admin cannot enable it here (the directory
	// decides), not even a super admin; enabled in the directory, the sync
	// enables it.
	fake.set(func(f *fakeAuthentik) { f.user(501)["is_active"] = false })
	mustPass(t, s, "ok")
	rec := doReq(h, "POST", "/api/users/501fire/enable?agency=county-fire", "super", ``)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "disabled by the directory sync") {
		t.Fatalf("enable of the sync's disable: %d %s", rec.Code, rec.Body.String())
	}
	if syncedUser(s, 501).Disabled == nil {
		t.Fatal("enabled anyway")
	}
	fake.set(func(f *fakeAuthentik) { f.user(501)["is_active"] = true })
	mustPass(t, s, "ok")
	if d := syncedUser(s, 501).Disabled; d != nil {
		t.Fatalf("not enabled by the directory: %+v", d)
	}
}

// An agency admin cannot enable an account the directory disabled either.
func TestDirSyncAgencyAdminCannotEnableSyncDisable(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(551, "551fire", pFire, true), akUserRec(552, "552fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) { f.user(551)["is_active"] = false })
	mustPass(t, s, "ok")
	rec := doReq(h, "POST", "/api/users/551fire/enable", "a1admin", ``)
	if rec.Code != http.StatusConflict || syncedUser(s, 551).Disabled == nil {
		t.Fatalf("agency admin enabled the sync's disable: %d %s", rec.Code, rec.Body.String())
	}
	// Its own disable of another account it can undo.
	mustCode(t, doReq(h, "POST", "/api/users/552fire/disable", "a1admin", `{"reason":"lost phone"}`), 200, "disable")
	mustCode(t, doReq(h, "POST", "/api/users/552fire/enable", "a1admin", ``), 200, "enable")
}

// --- missing users ---------------------------------------------------------------------

// A user gone from the directory is disabled at once and deleted only after
// delete_after_days (test clock); one that comes back in time is enabled.
func TestDirSyncMissingDisabledThenDeleted(t *testing.T) {
	s, _, h, fake, clk := dirSyncSetup(t, akUserRec(601, "601fire", pFire, true), akUserRec(602, "602fire", pFire, true),
		akUserRec(603, "603fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")

	fake.set(func(f *fakeAuthentik) { f.remove(601); f.remove(602) })
	res := mustPass(t, s, "ok")
	for _, pk := range []int{601, 602} {
		if u := syncedUser(s, pk); u == nil || u.Disabled == nil || u.Disabled.Reason != "missing from the directory" {
			t.Fatalf("missing %d: %+v", pk, u)
		}
	}
	if res.Counts["missing_new"] != 2 {
		t.Fatalf("counts: %v", res.Counts)
	}
	clk.add(3 * 24 * time.Hour)
	mustPass(t, s, "ok")
	if syncedUser(s, 601) == nil {
		t.Fatal("deleted before delete_after_days")
	}
	// 602 comes back: enabled, its clock cleared.
	fake.set(func(f *fakeAuthentik) { f.users = append(f.users, akUserRec(602, "602fire", pFire, true)) })
	mustPass(t, s, "ok")
	if u := syncedUser(s, 602); u == nil || u.Disabled != nil {
		t.Fatalf("returning user: %+v", u)
	}
	clk.add(5 * 24 * time.Hour)
	res = mustPass(t, s, "ok")
	if syncedUser(s, 601) != nil || s.users[userKey("county-fire", "601fire")] != nil || res.Counts["deleted"] != 1 {
		t.Fatalf("not deleted after 8 days: %v", res.Counts)
	}
	if syncedUser(s, 602) == nil || syncedUser(s, 603) == nil {
		t.Fatal("other accounts deleted")
	}
	if ds := activityDetails(s, "user_deleted"); len(ds) != 1 || !strings.Contains(ds[0], dirSyncActor) {
		t.Fatalf("activity: %v", ds)
	}

	// delete_after_days 0: never deleted.
	zero := 0
	s.config.DirectorySync.DeleteAfterDays = &zero
	fake.set(func(f *fakeAuthentik) { f.remove(603) })
	mustPass(t, s, "ok")
	clk.add(400 * 24 * time.Hour)
	mustPass(t, s, "ok")
	if u := syncedUser(s, 603); u == nil || u.Disabled == nil {
		t.Fatalf("delete_after_days 0: %+v", u)
	}
}

// --- failed reads change nothing --------------------------------------------------------

// A read that fails on any page, reports counts that do not add up, or is
// not Authentik's JSON fails the whole pass: nothing is created, renamed,
// disabled or deleted, even for the pages that were read.
func TestDirSyncPartialReadChangesNothing(t *testing.T) {
	var recs []map[string]interface{}
	for pk := 701; pk <= 706; pk++ {
		recs = append(recs, akUserRec(pk, strconv.Itoa(pk)+"fire", pFire, true))
	}
	s, _, h, fake, _ := dirSyncSetup(t, recs...)
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	before, _ := json.Marshal(s.users)

	// The directory changes (renames, a disable, removals, a new user)...
	fake.set(func(f *fakeAuthentik) {
		f.user(701)["username"] = "701renamed"
		f.user(702)["is_active"] = false
		f.remove(705)
		f.remove(706)
		f.users = append(f.users, akUserRec(707, "707fire", pFire, true))
	})
	// ... but the read is broken in one of these ways.
	for _, broken := range []func(f *fakeAuthentik){
		func(f *fakeAuthentik) { f.failPage = 2 },
		func(f *fakeAuthentik) { f.skewPage = 2 },
		func(f *fakeAuthentik) { f.badPage = 3 },
		func(f *fakeAuthentik) { f.skewPage = 1 },
		func(f *fakeAuthentik) { f.skewPage = -1 }, // consistently one user short
	} {
		fake.set(func(f *fakeAuthentik) { f.failPage, f.skewPage, f.badPage = 0, 0, 0; broken(f) })
		res := mustPass(t, s, "failed")
		if !strings.Contains(res.Error, "reading the directory") {
			t.Fatalf("error: %s", res.Error)
		}
		after, _ := json.Marshal(s.users)
		if string(after) != string(before) {
			t.Fatalf("a failed read changed accounts (%s)", res.Error)
		}
	}
	fake.set(func(f *fakeAuthentik) { f.failPage, f.skewPage, f.badPage = 0, 0, 0 })
	res := mustPass(t, s, "ok")
	if res.Counts["created"] != 1 || res.Counts["renamed"] != 1 || res.Counts["disabled"] != 3 {
		t.Fatalf("after the read works again: %v", res.Counts)
	}
}

// A read with no user in scope while accounts are synced is a failed read,
// not "everyone left".
func TestDirSyncZeroUsersIsAFailedRead(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(801, "801fire", pFire, true), akUserRec(802, "802fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	for _, empty := range [][]map[string]interface{}{
		nil,
		{akUserRec(899, "899x", "", true)}, // only an out-of-scope user
	} {
		fake.set(func(f *fakeAuthentik) { f.users = empty })
		res := mustPass(t, s, "failed")
		if !strings.Contains(res.Error, "no user in scope") {
			t.Fatalf("error: %s", res.Error)
		}
		for _, pk := range []int{801, 802} {
			if u := syncedUser(s, pk); u == nil || u.Disabled != nil {
				t.Fatalf("account %d changed by an empty read: %+v", pk, u)
			}
		}
	}
}

// --- the mass-change guard ---------------------------------------------------------------

// A pass that would disable, delete or move more than the guard allows
// applies none of those, pauses and raises a notice; creations and renames
// still apply. "Apply this once" (typed confirmation, for exactly the
// changes shown) applies them; "Keep paused" keeps them held.
func TestDirSyncMassChangeGuard(t *testing.T) {
	var recs []map[string]interface{}
	for pk := 1001; pk <= 1020; pk++ {
		recs = append(recs, akUserRec(pk, strconv.Itoa(pk)+"fire", pFire, true))
	}
	s, _, h, fake, _ := dirSyncSetup(t, recs...)
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")

	fake.set(func(f *fakeAuthentik) {
		for pk := 1001; pk <= 1010; pk++ {
			f.remove(pk)
		}
		f.user(1011)["username"] = "1011renamed"
		f.users = append(f.users, akUserRec(1021, "1021fire", pFire, true))
	})
	res := mustPass(t, s, "paused") // 10 disables and a rename > max(5, 10% of 20)
	if res.Counts["held"] != 11 || res.Counts["created"] != 1 || res.Counts["renamed"] != 0 || res.Counts["disabled"] != 0 {
		t.Fatalf("paused pass: %v", res.Counts)
	}
	for pk := 1001; pk <= 1010; pk++ {
		if syncedUser(s, pk).Disabled != nil {
			t.Fatalf("held change applied to %d", pk)
		}
	}
	var st struct {
		Paused *dirPaused `json:"paused"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/directory-sync", "super", "").Body.Bytes(), &st)
	if st.Paused == nil || st.Paused.Count != 11 || len(st.Paused.Changes) != 11 || !strings.Contains(strings.Join(st.Paused.Changes, "\n"), "disable 1001fire") ||
		!strings.Contains(strings.Join(st.Paused.Changes, "\n"), "rename 1011fire") {
		t.Fatalf("paused: %+v", st.Paused)
	}
	if !strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), "directory_sync_paused") {
		t.Fatal("no notice")
	}
	// Still held on the next pass; Keep paused records the decision.
	mustPass(t, s, "paused")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/paused/keep", "super", `{}`), 200, "keep")
	mustPass(t, s, "paused")

	mustCode(t, doReq(h, "POST", "/api/directory-sync/paused/apply", "super", `{"confirm":"yes","hash":"`+st.Paused.Hash+`"}`), 400, "no confirmation")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/paused/apply", "super", `{"confirm":"APPLY","hash":"other"}`), 409, "other changes")
	if syncedUser(s, 1001).Disabled != nil {
		t.Fatal("applied without approval")
	}
	// Approved: the route starts a pass; wait for it.
	rec := doReq(h, "POST", "/api/directory-sync/paused/apply", "super", `{"confirm":"APPLY","hash":"`+st.Paused.Hash+`"}`)
	mustCode(t, rec, 202, "apply once: "+rec.Body.String())
	waitDirIdle(t, s)
	for pk := 1001; pk <= 1010; pk++ {
		if d := syncedUser(s, pk).Disabled; d == nil {
			t.Fatalf("approved change not applied to %d", pk)
		}
	}
	if u := syncedUser(s, 1011); u.Username != "1011renamed" {
		t.Fatalf("approved rename not applied: %+v", u)
	}
	// The approved changes are not counted again: the next pass is not
	// paused for them.
	mustPass(t, s, "ok")
	s.dsync.mu.Lock()
	paused, approved := s.dsync.state.Paused, s.dsync.state.ApprovedHash
	s.dsync.mu.Unlock()
	if paused != nil || approved != "" {
		t.Fatal("approval not used up")
	}
	// The approval was for that list only: a new mass change pauses again.
	fake.set(func(f *fakeAuthentik) {
		for pk := 1011; pk <= 1018; pk++ {
			f.user(pk)["is_active"] = false
		}
	})
	mustPass(t, s, "paused")
}

func waitDirIdle(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		s.dsync.mu.Lock()
		running := s.dsync.running
		s.dsync.mu.Unlock()
		if !running && s.dsync.runMu.TryLock() {
			s.dsync.runMu.Unlock()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the pass did not finish")
}

// --- local accounts and names --------------------------------------------------------------

// Accounts without the "authentik" source are never changed by the sync: a
// directory user whose name is a local account's, a former login, a held
// name, a reserved name or not a valid login name is skipped with the
// reason; a rename onto a local account's name is refused the same way.
func TestDirSyncNeverTouchesLocalAccounts(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t,
		akUserRec(1101, "alice", pFire, true),    // a local account's name
		akUserRec(1102, "ALICE2", pFire, true),   // another letter case of one
		akUserRec(1103, "dispatch", pFire, true), // reserved
		akUserRec(1104, "a/b", pFire, true),      // not a login name
		akUserRec(1105, "heldname", pFire, true), // held after an admin was deleted
		akUserRec(1106, "1106fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a1", "alice2", "alice-password-2")
	addUser(s, "a1", "bob", "bob-password-1")
	s.holdLoginName("a1", "heldname", "chief", "deleted")
	local := func() string {
		s.mu.RLock()
		defer s.mu.RUnlock()
		b, _ := json.Marshal([]*UserAccount{s.users["a1:alice"], s.users["a1:alice2"], s.users["a1:bob"]})
		return string(b)
	}
	before := local()

	res := mustPass(t, s, "ok")
	if res.Counts["created"] != 1 || syncedUser(s, 1106) == nil {
		t.Fatalf("counts: %v\n%s", res.Counts, skippedReasons(s))
	}
	why := skippedReasons(s)
	for _, want := range []string{"alice: a local account has this login name", "ALICE2: a local account", "dispatch: \"dispatch\" is reserved",
		"a/b: the directory's username cannot be a login name", "heldname: \"heldname\" is held"} {
		if !strings.Contains(why, want) {
			t.Fatalf("missing reason %q in:\n%s", want, why)
		}
	}
	// A synced user renamed onto a local account's name: refused, listed.
	fake.set(func(f *fakeAuthentik) { f.user(1106)["username"] = "bob" })
	mustPass(t, s, "ok")
	if u := syncedUser(s, 1106); u == nil || u.Username != "1106fire" {
		t.Fatalf("renamed onto a local account: %+v", u)
	}
	if !strings.Contains(skippedReasons(s), "rename to bob [a1] refused") {
		t.Fatalf("rename collision not listed:\n%s", skippedReasons(s))
	}
	// Even when the directory "deletes" users named like local accounts.
	fake.set(func(f *fakeAuthentik) { f.remove(1101); f.remove(1102) })
	mustPass(t, s, "ok")
	if local() != before {
		t.Fatal("a local account was changed by the sync")
	}
}

// The sync never makes or changes a dashboard login and never grants a
// role: what the directory says about admin rights is not read; an account
// an admin promoted here is not renamed, moved, disabled or deleted by it
// (listed, with a notice, for an admin to decide).
func TestDirSyncNeverGrantsRoles(t *testing.T) {
	boss := akUserRec(1201, "1201fire", pFire, true)
	boss["is_superuser"] = true
	boss["attributes"].(map[string]interface{})["role"] = "admin"
	s, _, h, fake, clk := dirSyncSetup(t, boss, akUserRec(1202, "1202fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	admins := len(s.webAdmins)
	mustPass(t, s, "ok")
	if u := syncedUser(s, 1201); u == nil || u.Role != "user" || len(s.webAdmins) != admins {
		t.Fatalf("role or login granted: %+v, %d logins", u, len(s.webAdmins))
	}
	// An admin promotes 1202 here (with a dashboard password).
	mustCode(t, doReq(h, "PUT", "/api/users/1202fire/role?agency=county-fire", "super", `{"role":"admin","password":"Dashboard-pass-123"}`), 200, "promote")
	fake.set(func(f *fakeAuthentik) { f.user(1202)["username"] = "1202renamed" })
	mustPass(t, s, "ok")
	if u := syncedUser(s, 1202); u.Username != "1202fire" || u.Role != "admin" || s.webAdmins[userKey("county-fire", "1202fire")] == nil {
		t.Fatalf("the sync renamed an admin: %+v", u)
	}
	if !strings.Contains(skippedReasons(s), "has the admin role") {
		t.Fatalf("not listed:\n%s", skippedReasons(s))
	}
	fake.set(func(f *fakeAuthentik) { f.user(1202)["is_active"] = false })
	mustPass(t, s, "ok")
	if u := syncedUser(s, 1202); u.Disabled != nil || u.Role != "admin" {
		t.Fatalf("the sync disabled an admin account: %+v", u)
	}
	if !strings.Contains(skippedReasons(s), "the sync does not disable it") ||
		!strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), "directory_sync_role_held") {
		t.Fatalf("not listed or no notice:\n%s", skippedReasons(s))
	}
	// Gone from the directory, long enough to be deleted: still kept.
	fake.set(func(f *fakeAuthentik) { f.remove(1202) })
	clk.add(30 * 24 * time.Hour)
	mustPass(t, s, "ok")
	if u := syncedUser(s, 1202); u == nil || u.Disabled != nil {
		t.Fatalf("the sync disabled or deleted an admin account: %+v", u)
	}
}

// Users without agency_id, mutual-aid and integration users, and service
// accounts are counted by reason and never created.
func TestDirSyncOutOfScopeUsersSkipped(t *testing.T) {
	noAgency := akUserRec(1301, "1301x", "", true)
	ma := akUserRec(1302, "1302fire", pFire, true)
	ma["attributes"].(map[string]interface{})["mutual_aid"] = "true"
	ma2 := akUserRec(1303, "1303fire", pFire, true)
	ma2["attributes"].(map[string]interface{})["mutual_aid"] = true
	integ := akUserRec(1304, "agency-fire-weather", pFire, true)
	integ["attributes"].(map[string]interface{})["integration_type"] = "nodered"
	legacy := akUserRec(1305, "nodered-fire", pFire, true)
	svc := akUserRec(1306, "1306fire", pFire, true)
	svc["type"] = "service_account"
	s, _, h, _, _ := dirSyncSetup(t, noAgency, ma, ma2, integ, legacy, svc, akUserRec(1307, "1307fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	res := mustPass(t, s, "ok")
	want := map[string]int{"no_agency_id": 1, "mutual_aid": 2, "integration": 2, "not_internal": 1}
	for k, n := range want {
		if res.OutOfScope[k] != n {
			t.Fatalf("out of scope %s = %d, want %d (%v)", k, res.OutOfScope[k], n, res.OutOfScope)
		}
	}
	if res.Counts["created"] != 1 || syncedUser(s, 1307) == nil {
		t.Fatalf("counts: %v", res.Counts)
	}
	for _, pk := range []int{1301, 1302, 1303, 1304, 1305, 1306} {
		if syncedUser(s, pk) != nil {
			t.Fatalf("out-of-scope user %d created", pk)
		}
	}
	var page struct {
		Total int       `json:"total"`
		Items []dirSkip `json:"items"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/directory-sync/skipped?kind=out_of_scope", "super", "").Body.Bytes(), &page)
	if page.Total != 6 || len(page.Items) != 6 {
		t.Fatalf("skipped list: %+v", page)
	}
}

// Agency limits are respected: creations past max_users are skipped and
// reported, never forced.
func TestDirSyncRespectsAgencyLimit(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(1401, "1401fire", pFire, true), akUserRec(1402, "1402fire", pFire, true),
		akUserRec(1403, "1403fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/approve", "super", `{"id":"small","max_users":2}`), 200, "approve")
	res := mustPass(t, s, "ok")
	if res.Counts["created"] != 2 || res.Counts["over_limit"] != 1 || !strings.Contains(skippedReasons(s), "user limit") {
		t.Fatalf("counts: %v\n%s", res.Counts, skippedReasons(s))
	}
}

// --- the token ---------------------------------------------------------------------------

// The token is sent to Authentik and nowhere else: not to the log, the
// activity log, any API answer or config.json. Entered on the dashboard
// it is written to a 0600 file in the data folder.
func TestDirSyncTokenNeverExposed(t *testing.T) {
	logs := captureLog(t)
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(1501, "1501fire", pFire, true))
	dir := t.TempDir()
	s.configFile = filepath.Join(dir, "config.json")
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) { f.failPage = 1 })
	mustPass(t, s, "failed")
	fake.set(func(f *fakeAuthentik) { f.failPage = 0 })

	// Entered on the dashboard (the environment's token is not there).
	s.config.DirectorySync.token = ""
	rec := doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"token":"`+testDirToken+`"}`)
	mustCode(t, rec, 200, "set token: "+rec.Body.String())
	fi, err := os.Stat(s.dirSyncDashboardTokenPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v %v", fi, err)
	}
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/test", "super", `{}`), 200, "test connection")
	// A wrong token: Authentik's refusal is reported, the token is not.
	rec = doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"token":"wrong-token-value-1"}`)
	mustCode(t, rec, 200, "wrong token")
	res := mustPass(t, s, "failed")
	if !strings.Contains(res.Error, "HTTP 403") {
		t.Fatalf("error: %s", res.Error)
	}

	var everything []string
	for _, p := range []string{"/api/directory-sync", "/api/config", "/api/activity", "/api/security-notices", "/api/directory-sync/skipped"} {
		everything = append(everything, doReq(h, "GET", p, "super", "").Body.String())
	}
	cfgFile, _ := os.ReadFile(s.configFile)
	everything = append(everything, string(cfgFile), logs.String())
	for _, e := range s.activityLog.GetRecent(1000) {
		everything = append(everything, e.Details)
	}
	for i, text := range everything {
		if strings.Contains(text, testDirToken) || strings.Contains(text, "wrong-token-value-1") {
			t.Fatalf("the token appears in output %d: %.300s", i, text)
		}
	}
	if !strings.Contains(string(cfgFile), `"directory_sync"`) {
		t.Fatalf("config not saved: %s", cfgFile)
	}
	fake.mu.Lock()
	sentRight := 0
	for _, a := range fake.auths {
		if a == "Bearer "+testDirToken {
			sentRight++
		}
	}
	fake.mu.Unlock()
	if sentRight == 0 {
		t.Fatal("the token was never sent to the directory")
	}
}

// Settings: http:// only on loopback, a new address needs the token again,
// limits checked, and the environment's values cannot be changed here.
func TestDirSyncSettingsRules(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t)
	s.config.DirectorySync.token = ""
	for _, c := range []struct {
		body, want string
	}{
		{`{"authentik_url":"http://auth.example.org","token":"abc"}`, "http:// is allowed only"},
		{`{"authentik_url":"https://auth.example.org"}`, "enter the API token again"},
		{`{"authentik_url":"ftp://auth.example.org","token":"abc"}`, "must start with https://"},
		{`{"authentik_url":"https://u:p@auth.example.org","token":"abc"}`, "user name"},
		{`{"interval_s":5}`, "interval_s must be"},
		{`{"mass_change_percent":0}`, "mass_change_percent"},
		{`{"delete_after_days":-1}`, "delete_after_days"},
		{`{"token_file":"/etc/passwd"}`, "token_file and ca_file"},
		{`{"token":"has space"}`, "characters a token cannot have"},
		{`{"user_path":"../x"}`, "user_path"},
	} {
		rec := doReq(h, "PUT", "/api/directory-sync/settings", "super", c.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
			t.Fatalf("%s: %d %s", c.body, rec.Code, rec.Body.String())
		}
	}
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"authentik_url":"https://auth.example.org","token":"tok-1","interval_s":120}`), 200, "ok")
	if c := s.config.DirectorySync; c.AuthentikURL != "https://auth.example.org" || c.IntervalS != 120 {
		t.Fatalf("settings: %+v", c)
	}
	// Set by the environment: refused here.
	s.config.DirectorySync.envFields = map[string]bool{"authentik_url": true}
	rec := doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"authentik_url":"https://other.example.org","token":"tok-2"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "MESHRELAY_DIRECTORY_URL") {
		t.Fatalf("env URL changed: %d %s", rec.Code, rec.Body.String())
	}
	// The address check itself.
	for _, ok := range []string{"https://auth.example.org/sub/", "http://127.0.0.1:9000", "http://[::1]:9000", "http://localhost"} {
		if _, err := validateDirectoryURL(ok); err != nil {
			t.Fatalf("%s refused: %v", ok, err)
		}
	}
}

// TLS verification is always on: an unknown CA is refused, ca_file adds a
// private one.
func TestDirSyncTLSVerification(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(1601, "1601fire", pFire, true))
	fake := &fakeAuthentik{users: []map[string]interface{}{akUserRec(1601, "1601fire", pFire, true)}, pageSize: 2}
	ts := httptest.NewTLSServer(fake)
	t.Cleanup(ts.Close)
	s.config.DirectorySync.AuthentikURL = ts.URL
	res := mustPass(t, s, "failed")
	if !strings.Contains(res.Error, "certificate") {
		t.Fatalf("unknown CA: %s", res.Error)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	cert, _ := x509.ParseCertificate(ts.TLS.Certificates[0].Certificate[0])
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600)
	s.config.DirectorySync.CAFile = ca
	approve(t, s, h, pFire, "county-fire") // its first pass reads over TLS
	if res := mustPass(t, s, "ok"); res.Counts["created"] != 1 {
		t.Fatalf("with ca_file: %v", res.Counts)
	}
}

// --- routes, concurrency, shutdown, off --------------------------------------------------

// Every directory sync route is super admin only, in the role table (by
// omission) and in the handlers.
func TestDirSyncRoutesSuperAdminOnly(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(1701, "1701fire", pFire, true))
	addTestSession(s, "a1dispatch", "desk", "dispatch", "a1")
	n := 0
	walkAPIRoutes(t, s, func(method, tmpl string) {
		if !strings.HasPrefix(tmpl, "/api/directory-sync") {
			return
		}
		n++
		if routeAllowed("agency_admin", method, tmpl) || routeAllowed("dispatch", method, tmpl) || !routeAllowed("super_admin", method, tmpl) {
			t.Errorf("%s %s: not super admin only", method, tmpl)
		}
		path := strings.ReplaceAll(strings.ReplaceAll(tmpl, "{id}", pFire), "{ext}", akUUID(1701))
		for _, tok := range []string{"a1admin", "a1dispatch"} {
			if rec := doReq(h, method, path, tok, `{}`); rec.Code != http.StatusForbidden {
				t.Errorf("%s %s as %s: %d", method, path, tok, rec.Code)
			}
		}
		if rec := doReq(h, method, path, "", `{}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s anonymous: %d", method, path, rec.Code)
		}
	})
	if n != 17 {
		t.Fatalf("%d directory sync routes, want 17", n)
	}
	// An agency admin sees the badge, not the page.
	approve(t, s, h, pFire, "a1x")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/restore", "super", `{}`), 409, "restore a linked agency")
}

// Passes never overlap: concurrent triggers run one pass at a time, the
// others are told one is running; the Users page reads meanwhile (run
// under -race).
func TestDirSyncPassesNeverOverlap(t *testing.T) {
	var recs []map[string]interface{}
	for pk := 1801; pk <= 1830; pk++ {
		recs = append(recs, akUserRec(pk, strconv.Itoa(pk)+"fire", pFire, true))
	}
	s, _, h, fake, _ := dirSyncSetup(t, recs...)
	approve(t, s, h, pFire, "county-fire")
	block := make(chan struct{})
	fake.set(func(f *fakeAuthentik) { f.block = block })
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.runDirectorySync("race")
			results <- err
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			doReq(h, "GET", "/api/users", "super", "")
			doReq(h, "GET", "/api/directory-sync", "super", "")
			s.LookupUserByDirectorySubject(akUID(1801))
		}()
	}
	time.Sleep(100 * time.Millisecond)
	if rec := doReq(h, "POST", "/api/directory-sync/run", "super", `{}`); rec.Code != http.StatusConflict {
		t.Fatalf("Sync now while a pass runs: %d", rec.Code)
	}
	fake.set(func(f *fakeAuthentik) { f.block = nil })
	close(block)
	wg.Wait()
	close(results)
	busy, ran := 0, 0
	for err := range results {
		if err == errDirSyncBusy {
			busy++
		} else if err == nil {
			ran++
		}
	}
	if ran < 1 || ran+busy != 8 {
		t.Fatalf("ran %d, busy %d", ran, busy)
	}
	n := 0
	for _, u := range s.users {
		if u.ExternalSource == dirSyncUserSource {
			n++
		}
	}
	if n != 30 {
		t.Fatalf("%d synced accounts, want 30", n)
	}
	// Sync now from the dashboard.
	mustCode(t, doReq(h, "POST", "/api/directory-sync/run", "super", `{}`), 202, "sync now")
	waitDirIdle(t, s)
}

// A pass stops when the server shuts down, even mid-read.
func TestDirSyncStopsAtShutdown(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(1901, "1901fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	fake.set(func(f *fakeAuthentik) { f.block = make(chan struct{}) })
	done := make(chan *dirPassResult)
	go func() {
		res, _ := s.runDirectorySync("shutdown")
		done <- res
	}()
	time.Sleep(100 * time.Millisecond)
	close(s.shutdown)
	select {
	case res := <-done:
		if res.Result != "failed" || syncedUser(s, 1901) != nil {
			t.Fatalf("after shutdown: %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the pass did not stop at shutdown")
	}
}

// Turning the sync off leaves every account as it is: no pass runs, Sync
// now is refused.
func TestDirSyncOffChangesNothing(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(2001, "2001fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":false}`), 200, "turn off")
	fake.set(func(f *fakeAuthentik) { f.users = nil })
	res := mustPass(t, s, "failed")
	if !strings.Contains(res.Error, "off") || syncedUser(s, 2001) == nil || syncedUser(s, 2001).Disabled != nil {
		t.Fatalf("off: %+v", res)
	}
	mustCode(t, doReq(h, "POST", "/api/directory-sync/run", "super", `{}`), 409, "sync now while off")
	// The pending decisions survive (the state file was not replaced).
	s.dsync.mu.Lock()
	st := s.dsync.state.Agencies[pFire]
	s.dsync.mu.Unlock()
	if st == nil || st.State != "linked" {
		t.Fatalf("state lost: %+v", st)
	}
}

// A save that fails stops the pass and is reported; nothing after it is
// attempted.
func TestDirSyncFailedSaveStopsThePass(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(2101, "2101fire", pFire, true), akUserRec(2102, "2102fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	good := s.config.UsersFile
	// users.json cannot be written (a folder of that name); the sync's own
	// state file next to it can.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "users.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	s.config.UsersFile = filepath.Join(dir, "users.json")
	t.Cleanup(func() { unsavedWrites.Delete(storeKey(s.config.UsersFile)); s.config.UsersFile = good })
	res := mustPass(t, s, "failed")
	if !strings.Contains(res.Error, "the pass stopped here") || len(s.users) != 1 { // chief only
		t.Fatalf("after a failed save: %s; %d accounts", res.Error, len(s.users))
	}
	// And the next pass refuses to change anything until the file saves.
	res = mustPass(t, s, "failed")
	if !strings.Contains(res.Error, "could not be saved") {
		t.Fatalf("second pass: %s", res.Error)
	}
}

// --- review regressions ------------------------------------------------------------------

// The ownership check is in the handlers, on the request as they decode it:
// a body with trailing data (which a separate parse would not see) is
// refused like a clean one, for an agency admin and a super admin.
func TestDirSyncOwnedTrailingDataRefused(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(101, "101fire", pFire, true))
	mustPass(t, s, "ok")
	rec := doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`)
	mustCode(t, rec, 200, "link: "+rec.Body.String())
	mustPass(t, s, "ok")
	if syncedUser(s, 101) == nil {
		t.Fatal("not created")
	}
	for _, c := range []struct{ method, path, tok, body string }{
		{"PUT", "/api/users/101fire", "a1admin", `{"new_username":"evil"}`},
		{"PUT", "/api/users/101fire", "a1admin", `{"new_username":"evil","password":"Str0ng-passw0rd-xyz!"} x`},
		{"PUT", "/api/users/101fire", "a1admin", `{"password":"Str0ng-passw0rd-xyz!"}{}`},
		{"PUT", "/api/users/101fire?agency=a1", "super", `{"new_agency_id":"a2"}{}`},
		{"PUT", "/api/users/101fire/password", "a1admin", `{"password":"Str0ng-passw0rd-xyz!"} x`},
		{"DELETE", "/api/users/101fire", "a1admin", ``},
		{"DELETE", "/api/users/101fire?agency=a1", "super", `x`},
	} {
		rec := doReq(h, c.method, c.path, c.tok, c.body)
		if rec.Code != http.StatusConflict && rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
			t.Errorf("%s %s as %s %s: %d %s", c.method, c.path, c.tok, c.body, rec.Code, rec.Body.String())
		}
	}
	u := syncedUser(s, 101)
	if u == nil || u.Username != "101fire" || u.AgencyID != "a1" || u.Password != nil {
		t.Fatalf("a directory-owned account was changed: %+v", u)
	}
	// The display name is the directory's (an agency admin's edit too);
	// what the directory does not own still goes through.
	mustCode(t, doReq(h, "PUT", "/api/users/101fire", "a1admin", `{"name":"Engine 1"}`), 409, "display name")
	mustCode(t, doReq(h, "POST", "/api/users/101fire/disable", "a1admin", `{}`), 200, "disable")
}

// A state file with a null record is not used (like one that does not
// parse): passes fail, the file is not written over, a notice says why, and
// nothing panics.
func TestDirSyncStateNullRecords(t *testing.T) {
	for _, body := range []string{`{"agencies":{"x":null},"users":{"y":null}}`, `{"agencies":{"x":null}}`, `{"users":{"y":null}}`, `{"moves":{"z":null}}`} {
		s, _, h, _, _ := dirSyncSetup(t, akUserRec(101, "101fire", pFire, true))
		if err := os.WriteFile(s.dirSyncStatePath(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic with %s: %v", body, r)
				}
			}()
			res := mustPass(t, s, "failed")
			if !strings.Contains(res.Error, "has no record") {
				t.Fatalf("%s: %s", body, res.Error)
			}
		}()
		if b, _ := os.ReadFile(s.dirSyncStatePath()); string(b) != body {
			t.Fatalf("state file written over: %s", b)
		}
		if !strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), "directory_sync_state") {
			t.Fatal("no notice")
		}
		mustCode(t, doReq(h, "GET", "/api/directory-sync", "super", ""), 200, "status")
		mustCode(t, doReq(h, "GET", "/api/users", "super", ""), 200, "users page")
	}
}

// A synced account whose directory user goes out of scope is disabled like
// a missing one (and deleted after delete_after_days); is_active=false
// disables it whatever its scope.
func TestDirSyncOutOfScopeSyncedDisabled(t *testing.T) {
	s, _, h, fake, clk := dirSyncSetup(t, akUserRec(101, "101fire", pFire, true), akUserRec(102, "102fire", pFire, true),
		akUserRec(103, "103fire", pFire, true), akUserRec(104, "104fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) {
		u := f.user(101)
		u["is_active"] = false
		u["attributes"].(map[string]interface{})["mutual_aid"] = true
		f.user(102)["attributes"].(map[string]interface{})["integration_type"] = "nodered"
		delete(f.user(103)["attributes"].(map[string]interface{}), "agency_id")
	})
	res := mustPass(t, s, "ok")
	if d := syncedUser(s, 101).Disabled; d == nil || d.Reason != "disabled in the directory" {
		t.Fatalf("inactive and out of scope: %+v (%v)", d, res.Counts)
	}
	for _, pk := range []int{102, 103} {
		if d := syncedUser(s, pk).Disabled; d == nil || !strings.Contains(d.Reason, "out of scope") {
			t.Fatalf("out of scope %d: %+v", pk, d)
		}
	}
	if syncedUser(s, 104).Disabled != nil {
		t.Fatal("in-scope account disabled")
	}
	clk.add(8 * 24 * time.Hour)
	res = mustPass(t, s, "ok")
	if res.Counts["deleted"] != 3 || syncedUser(s, 101) != nil || syncedUser(s, 104) == nil {
		t.Fatalf("after delete_after_days: %v", res.Counts)
	}
}

// The guard counts over a rolling window: the same mass change in slices
// pauses once the window's total passes the limit; deletes likewise.
func TestDirSyncGuardWindow(t *testing.T) {
	var us []map[string]interface{}
	for i := 0; i < 30; i++ {
		us = append(us, akUserRec(100+i, fmt.Sprintf("u%02d", i), pFire, true))
	}
	s, _, h, fake, clk := dirSyncSetup(t, us...)
	fake.set(func(f *fakeAuthentik) { f.pageSize = 100 })
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	// 5 per pass: the first slice passes (5 = the minimum), the next pauses.
	paused := false
	for i := 0; i < 6 && !paused; i++ {
		fake.set(func(f *fakeAuthentik) { f.users = f.users[:len(f.users)-5] })
		clk.add(time.Minute)
		res, _ := s.runDirectorySync("test")
		paused = res.Result == "paused"
	}
	dis := 0
	for _, u := range s.users {
		if u.ExternalSource == dirSyncUserSource && u.Disabled != nil {
			dis++
		}
	}
	if !paused || dis != 5 {
		t.Fatalf("drip: paused %v, %d disabled", paused, dis)
	}
	// A day later the window has room again for the 5 held.
	clk.add(25 * time.Hour)
	if res := mustPass(t, s, "ok"); res.Counts["disabled"] != 5 {
		t.Fatalf("a day later: %v", res.Counts)
	}
	// 15 more at once: over the guard.
	fake.set(func(f *fakeAuthentik) { f.users = f.users[:5] })
	res := mustPass(t, s, "paused")
	if res.Counts["held"] != 15 {
		t.Fatalf("held: %v", res.Counts)
	}
	// Apply once: applied, and the next pass is not paused for the same set.
	var st struct {
		Paused *dirPaused `json:"paused"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/directory-sync", "super", "").Body.Bytes(), &st)
	mustCode(t, doReq(h, "POST", "/api/directory-sync/paused/apply", "super", `{"confirm":"APPLY","hash":"`+st.Paused.Hash+`"}`), 202, "apply")
	waitDirIdle(t, s)
	mustPass(t, s, "ok")
	// Deletes, 7 days on: 25 at once is over the guard.
	clk.add(7 * 24 * time.Hour)
	res, _ = s.runDirectorySync("test")
	if res.Result != "paused" || res.Counts["deleted"] != 0 {
		t.Fatalf("mass delete: %s %v", res.Result, res.Counts)
	}
}

// The base of the percent is the synced accounts before the pass: a pass
// that creates many cannot raise its own limit; and a read whose only
// in-scope users are of an agency nobody approved is a failed read.
func TestDirSyncPendingAgencyUsersAreNotInScope(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(101, "101fire", pFire, true), akUserRec(102, "102fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) { f.users = []map[string]interface{}{akUserRec(301, "301x", pOther, true)} })
	res := mustPass(t, s, "failed")
	if !strings.Contains(res.Error, "no user in scope") || syncedUser(s, 101).Disabled != nil {
		t.Fatalf("a pending agency's user made the read count: %s", res.Error)
	}
}

// New accounts per agency per pass are capped, except in the first day
// after the agency was approved (its first load goes in one pass).
func TestDirSyncCreationCap(t *testing.T) {
	var us []map[string]interface{}
	for i := 0; i < 60; i++ {
		us = append(us, akUserRec(1000+i, fmt.Sprintf("a%03d", i), pFire, true))
	}
	s, _, h, fake, clk := dirSyncSetup(t, us...)
	fake.set(func(f *fakeAuthentik) { f.pageSize = 100 })
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/approve", "super", `{"id":"county-fire","max_users":1000}`), 200, "approve")
	if res := mustPass(t, s, "ok"); res.Counts["created"] != 60 {
		t.Fatalf("first load: %v", res.Counts)
	}
	clk.add(25 * time.Hour)
	fake.set(func(f *fakeAuthentik) {
		for i := 0; i < 70; i++ {
			f.users = append(f.users, akUserRec(2000+i, fmt.Sprintf("b%03d", i), pFire, true))
		}
	})
	res := mustPass(t, s, "ok")
	if res.Counts["created"] != 50 || res.Counts["create_deferred"] != 20 {
		t.Fatalf("capped pass: %v", res.Counts)
	}
	if res = mustPass(t, s, "ok"); res.Counts["created"] != 20 {
		t.Fatalf("next pass: %v", res.Counts)
	}
}

// Directory records: a bad agency_id or an over-long field puts the user
// out of scope (listed); unknown attributes are not kept; a read whose
// pages cannot add up, or that is larger than allowed, fails.
func TestDirSyncReaderLimits(t *testing.T) {
	bad := akUserRec(102, "102fire", pFire, true)
	bad["attributes"].(map[string]interface{})["agency_id"] = "not-a-uuid"
	long := akUserRec(103, "103fire", pFire, true)
	long["attributes"].(map[string]interface{})["agency_name"] = strings.Repeat("x", 5000)
	big := akUserRec(104, "104fire", pFire, true)
	big["attributes"].(map[string]interface{})["notes"] = strings.Repeat("y", 100000)
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(101, "101fire", pFire, true), bad, long, big)
	approve(t, s, h, pFire, "county-fire")
	res := mustPass(t, s, "ok")
	if res.OutOfScope["bad_agency_id"] != 1 || res.OutOfScope["too_long"] != 1 || res.Counts["created"] != 2 {
		t.Fatalf("counts %v, out of scope %v\n%s", res.Counts, res.OutOfScope, skippedReasons(s))
	}
	if !strings.Contains(skippedReasons(s), "bad agency_id") || !strings.Contains(skippedReasons(s), "longer than the sync accepts (agency_name)") {
		t.Fatalf("not listed:\n%s", skippedReasons(s))
	}
	// The byte limit of one read.
	cfg := s.dirSyncConfigCopy()
	rd, err := newDirReader(cfg, testDirToken)
	if err != nil {
		t.Fatal(err)
	}
	rd.maxBytes = 50000
	if _, err := rd.readAll(t.Context()); err == nil || !strings.Contains(err.Error(), "add up to more than") {
		t.Fatalf("byte limit: %v", err)
	}
	// More pages than the users need.
	fake.set(func(f *fakeAuthentik) { f.users = f.users[:1] })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"pagination": map[string]int{"next": 2, "count": 1, "current": 1, "total_pages": 100000},
			"results":    []map[string]interface{}{akUserRec(101, "101fire", pFire, true)},
		})
	}))
	t.Cleanup(srv.Close)
	cfg.AuthentikURL = srv.URL
	rd2, _ := newDirReader(cfg, testDirToken)
	if _, err := rd2.readAll(t.Context()); err == nil || !strings.Contains(err.Error(), "pages for 1 users") {
		t.Fatalf("pages: %v", err)
	}
}

// Agencies waiting for a decision are capped (the rest listed, not
// recorded) and pruned when unseen for 30 days.
func TestDirSyncPendingAgencyCapAndPrune(t *testing.T) {
	var us []map[string]interface{}
	for i := 0; i < dirSyncMaxPendingAgencies+5; i++ {
		u := akUserRec(5000+i, fmt.Sprintf("p%03d", i), pFire, true)
		u["attributes"].(map[string]interface{})["agency_id"] = fmt.Sprintf("0a1b2c3d-0000-4000-8000-%012d", 1000+i)
		us = append(us, u)
	}
	s, _, _, fake, clk := dirSyncSetup(t, us...)
	fake.set(func(f *fakeAuthentik) { f.pageSize = 100 })
	res := mustPass(t, s, "ok")
	s.dsync.mu.Lock()
	n := len(s.dsync.state.Agencies)
	s.dsync.mu.Unlock()
	if n != dirSyncMaxPendingAgencies || res.Counts["agencies_not_recorded"] != 5 {
		t.Fatalf("%d agencies recorded, counts %v", n, res.Counts)
	}
	fake.set(func(f *fakeAuthentik) { f.users = f.users[:1] })
	clk.add(31 * 24 * time.Hour)
	mustPass(t, s, "ok")
	s.dsync.mu.Lock()
	n = len(s.dsync.state.Agencies)
	s.dsync.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d agencies after the prune", n)
	}
}

// A token_file others can read is not used; settings are checked before the
// dashboard's token file is written.
func TestDirSyncTokenFilePermissionsAndSettingsOrder(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(101, "101fire", pFire, true))
	tf := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tf, []byte(testDirToken+"\n"), 0o644)
	os.Chmod(tf, 0o644)
	s.config.DirectorySync.token = ""
	s.config.DirectorySync.TokenFile = tf
	res := mustPass(t, s, "failed")
	if !strings.Contains(res.Error, "can be read by other users") {
		t.Fatalf("group-readable token file used: %s", res.Error)
	}
	os.Chmod(tf, 0o600)
	mustPass(t, s, "ok")

	// Settings refused: no token file written.
	s.config.DirectorySync.TokenFile = ""
	s.config.DirectorySync.Enabled = false
	s.config.DirectorySync.AuthentikURL = ""
	rec := doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":true,"token":"tok-1"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("enabled without an address: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(s.dirSyncDashboardTokenPath()); !os.IsNotExist(err) {
		t.Fatalf("token file written by a refused request: %v", err)
	}
}

// "directory sync" is the sync's own name: no login may have it.
func TestDirSyncActorNameReserved(t *testing.T) {
	_, _, h, _, _ := dirSyncSetup(t)
	for _, name := range []string{"directory sync", "Directory Sync", "DIRECTORY-SYNC", "directory_sync"} {
		rec := doReq(h, "POST", "/api/users", "super", `{"username":"`+name+`","password":"Longer-password-123","agency_id":"a1"}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "reserved") {
			t.Fatalf("%q: %d %s", name, rec.Code, rec.Body.String())
		}
		rec = doReq(h, "POST", "/api/users", "super", `{"username":"`+name+`","password":"Longer-password-123","agency_id":"a1","role":"dispatch"}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("dispatch %q: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// A change planned from the directory is checked again when it is applied:
// an account relinked or changed meanwhile is not touched.
func TestDirSyncApplyRechecks(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(101, "101fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	ctx := t.Context()
	for _, c := range []dirChange{
		{Kind: "delete", Ext: akUUID(999), Agency: "county-fire", Username: "101fire"},
		{Kind: "disable", Ext: akUUID(999), Agency: "county-fire", Username: "101fire", Why: "x"},
		{Kind: "rename", Ext: akUUID(999), Agency: "county-fire", Username: "101fire", NewAgency: "county-fire", NewUsername: "other"},
		{Kind: "relink", Ext: akUUID(999), Agency: "county-fire", Username: "101fire", NewExt: akUUID(998)},
	} {
		done, why, err := s.dirSyncApply(ctx, c)
		if done || err != nil || !strings.Contains(why, "changed since") {
			t.Fatalf("%s: done %v, %q, %v", c.Kind, done, why, err)
		}
	}
	if u := syncedUser(s, 101); u == nil || u.Username != "101fire" || u.Disabled != nil {
		t.Fatalf("account changed: %+v", u)
	}
}

// Authentik answers 403 both to a token it refuses and to an account without
// the view permission: the hint follows its own text.
func TestAkDetailForbiddenHints(t *testing.T) {
	bad := akDetail(403, []byte(`{"detail":"Token invalid/expired"}`))
	if !strings.Contains(bad, "Token invalid/expired") || !strings.Contains(bad, akBadTokenHint) || strings.Contains(bad, akForbiddenHint) {
		t.Fatalf("refused token: %s", bad)
	}
	perm := akDetail(403, []byte(`{"detail":"You do not have permission to perform this action."}`))
	if !strings.Contains(perm, akForbiddenHint) || strings.Contains(perm, akBadTokenHint) {
		t.Fatalf("missing permission: %s", perm)
	}
	if got := akDetail(403, []byte(`not json`)); got != akForbiddenHint {
		t.Fatalf("no detail: %s", got)
	}
}
