// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// Regressions of the directory sync recheck: hand links are not the sync's,
// moves to ignored or undecided agencies, roles and passwords of synced
// accounts, enabling while the state does not load, and approved moves.

func recheckJSON(method, path, token, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
	}
	return req
}

func recheckServe(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func recheckNotices(h http.Handler) string {
	return doReq(h, "GET", "/api/security-notices", "super", "").Body.String()
}

// F-1a: with the sync never configured, an account a super admin linked by
// hand (source "authentik", as older self-service instructions said) is an
// ordinary account: admins may set its password, rename and delete it.
func TestRecheckManualAuthentikLinkNotLocked(t *testing.T) {
	s, _, h := identityServer(t)
	if s.config.DirectorySync != nil {
		t.Fatalf("sync configured")
	}
	s.users[userKey("a1", "medic")] = &UserAccount{Username: "medic", AgencyID: "a1", Role: "user", Password: tv("medic", "medic-password-1")}
	mustCode(t, doReq(h, "PUT", "/api/users/medic/external-id?agency=a1", "super", `{"external_source":"authentik","external_id":"hashed-sub-1"}`), 200, "link")
	if owned := s.dirOwnership(s.users[userKey("a1", "medic")]); owned {
		t.Fatal("a hand link is owned by the sync")
	}
	for _, c := range []struct{ m, p, b, tok string }{
		{"PUT", "/api/users/medic/password", `{"password":"Longer-password-123"}`, "a1admin"},
		{"PUT", "/api/users/medic", `{"new_username":"medic2"}`, "a1admin"},
		{"DELETE", "/api/users/medic2", ``, "a1admin"},
	} {
		rec := doReq(h, c.m, c.p, c.tok, c.b)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s as %s: %d %s", c.m, c.p, c.tok, rec.Code, strings.TrimSpace(rec.Body.String()))
		}
	}
	if s.users[userKey("a1", "medic2")] != nil {
		t.Fatal("not deleted")
	}
}

// F-1b: with the sync on, an account linked by hand to a subject the
// directory does not list is never disabled or deleted by it.
func TestRecheckManualLinkNotDisabledBySync(t *testing.T) {
	s, _, h, _, clk := dirSyncSetup(t, akUserRec(201, "201fire", pFire, true), akUserRec(202, "202fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	s.mu.Lock()
	s.users[userKey("a1", "medic")] = &UserAccount{Username: "medic", AgencyID: "a1", Role: "user", Password: tv("medic", "medic-password-1")}
	s.mu.Unlock()
	mustCode(t, doReq(h, "PUT", "/api/users/medic/external-id?agency=a1", "super", `{"external_source":"authentik","external_id":"`+akUID(900)+`"}`), 200, "link")
	res := mustPass(t, s, "ok")
	s.mu.RLock()
	u := s.users[userKey("a1", "medic")]
	dis := u != nil && u.Disabled != nil
	s.mu.RUnlock()
	if u == nil || dis || res.Counts["disabled"] != 0 || res.Counts["missing"] != 0 {
		t.Fatalf("hand link changed by the sync: %+v %v", u, res.Counts)
	}
	clk.add(8 * 24 * time.Hour)
	mustPass(t, s, "ok")
	s.mu.RLock()
	u = s.users[userKey("a1", "medic")]
	s.mu.RUnlock()
	if u == nil || u.Disabled != nil {
		t.Fatalf("hand link disabled or deleted: %+v", u)
	}
	// The synced accounts still are the sync's.
	if rec := doReq(h, "DELETE", "/api/users/201fire", "a1admin", ``); rec.Code != http.StatusConflict {
		t.Fatalf("synced account deletable: %d", rec.Code)
	}
}

// F-1c: a directory user whose identifier an account here carries as a
// hand link (source "sso", or "authentik" without a record) is not adopted:
// it is listed, a notice is raised, and a super admin hands it over
// explicitly. From then on the directory manages it.
func TestRecheckHandLinkNotAdoptedUntilHandedOver(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(201, "201fire", pFire, true), akUserRec(202, "202fire", pFire, true),
		akUserRec(203, "203fire", pFire, true))
	mustPass(t, s, "ok")
	s.mu.Lock()
	s.users[userKey("a1", "medic")] = &UserAccount{Username: "medic", AgencyID: "a1", Role: "user", ExternalSource: "sso", ExternalID: akUID(202)}
	s.users[userKey("a1", "oldlink")] = &UserAccount{Username: "oldlink", AgencyID: "a1", Role: "user", ExternalSource: "authentik", ExternalID: akUUID(203)}
	s.mu.Unlock()
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	res := mustPass(t, s, "ok")
	if res.Counts["created"] != 1 || res.Counts["hand_linked"] != 2 || syncedUser(s, 201) == nil {
		t.Fatalf("counts %v", res.Counts)
	}
	for _, name := range []string{"medic", "oldlink"} {
		s.mu.RLock()
		u := s.users[userKey("a1", name)]
		s.mu.RUnlock()
		if u == nil || u.Username != name || u.Disabled != nil {
			t.Fatalf("hand link %s changed: %+v", name, u)
		}
		if owned := s.dirOwnership(u); owned {
			t.Fatalf("hand link %s adopted", name)
		}
	}
	if !strings.Contains(skippedReasons(s), "already linked by hand to medic [a1]") || !strings.Contains(skippedReasons(s), "already linked by hand to oldlink [a1]") {
		t.Fatalf("not listed: %s", skippedReasons(s))
	}
	if !strings.Contains(recheckNotices(h), "directory_sync_hand_links") {
		t.Fatal("no notice")
	}
	var st struct {
		HandLinks []dirHandLink `json:"hand_links"`
		Synced    int           `json:"synced_accounts"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/directory-sync", "super", "").Body.Bytes(), &st)
	if len(st.HandLinks) != 2 || st.Synced != 1 {
		t.Fatalf("status: %+v", st)
	}
	// The hand-over: super admin only, explicit, for a listed pair only.
	body := `{"ext":"` + akUUID(202) + `","agency":"a1","username":"medic"}`
	mustCode(t, doReq(h, "POST", "/api/directory-sync/hand-links/handover", "a1admin", body), 403, "agency admin")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/hand-links/handover", "super", `{"ext":"`+akUUID(202)+`","agency":"a1","username":"oldlink"}`), 404, "not a listed pair")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/hand-links/handover", "super", body), 200, "hand over")
	s.mu.RLock()
	u := s.users[userKey("a1", "medic")]
	s.mu.RUnlock()
	if owned := s.dirOwnership(u); !owned || u.ExternalSource != dirSyncUserSource || u.ExternalID != akUUID(202) {
		t.Fatalf("not handed over: %+v", u)
	}
	res = mustPass(t, s, "ok")
	if u := syncedUser(s, 202); u == nil || u.Username != "202fire" || res.Counts["renamed"] != 1 {
		t.Fatalf("handed-over account not renamed by the directory: %+v %v", u, res.Counts)
	}
	if rec := doReq(h, "DELETE", "/api/users/202fire", "a1admin", ``); rec.Code != http.StatusConflict {
		t.Fatalf("handed-over account deletable: %d", rec.Code)
	}
	// The other one is still a hand link, and the self-service page still
	// finds it by its subject (older link, no record of the sync).
	if key, how, ok := s.subjectAccountKey(akUUID(203)); !ok || key != userKey("a1", "oldlink") || how != "external ID" {
		t.Fatalf("older hand link not found: %q %q %v", key, how, ok)
	}
}

// F-1d: the self-service page finds a hand link of source "sso"; an
// account with source "authentik" that the sync owns is found only through
// the directory.
func TestRecheckSelfEnrollHandLinkSources(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(201, "201fire", pFire, true), akUserRec(202, "202fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	if selfEnrollExternalSource != "sso" {
		t.Fatalf("hand links use %q", selfEnrollExternalSource)
	}
	s.mu.Lock()
	s.users[userKey("a2", "medic")] = &UserAccount{Username: "medic", AgencyID: "a2", Role: "user", ExternalSource: "sso", ExternalID: "hashed-sub-9"}
	s.mu.Unlock()
	if key, how, ok := s.subjectAccountKey("hashed-sub-9"); !ok || key != userKey("a2", "medic") || how != "external ID" {
		t.Fatalf("sso link: %q %q %v", key, how, ok)
	}
	if key, how, ok := s.subjectAccountKey(akUUID(201)); !ok || key != userKey("a1", "201fire") || how != "directory" {
		t.Fatalf("synced account: %q %q %v", key, how, ok)
	}
}

// F-2: a synced user the directory moves to an agency this server ignores
// is out of scope: disabled, then deleted after the delete period.
func TestRecheckIgnoredAgencyDisables(t *testing.T) {
	s, _, h, fake, clk := dirSyncSetup(t, akUserRec(201, "201fire", pFire, true), akUserRec(202, "202fire", pFire, true), akUserRec(301, "301ems", pEMS, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pEMS+"/ignore", "super", `{}`), 200, "ignore")
	mustPass(t, s, "ok")
	if syncedUser(s, 201) == nil {
		t.Fatalf("201 not synced")
	}
	fake.set(func(f *fakeAuthentik) {
		f.user(201)["attributes"] = akUserRec(201, "201fire", pEMS, true)["attributes"]
	})
	res := mustPass(t, s, "ok")
	u := syncedUser(s, 201)
	if u == nil || u.AgencyID != "a1" || u.Disabled == nil || u.Disabled.By != dirSyncActor || res.Counts["disabled"] != 1 {
		t.Fatalf("not disabled: %+v %v", u, res.Counts)
	}
	if !strings.Contains(u.Disabled.Reason, "moved to an agency this server ignores") {
		t.Fatalf("reason %q", u.Disabled.Reason)
	}
	if !strings.Contains(skippedReasons(s), "moved to an agency this server ignores") {
		t.Fatalf("not listed: %s", skippedReasons(s))
	}
	// Not enabled by the next pass; deleted after the delete period.
	mustPass(t, s, "ok")
	if u := syncedUser(s, 201); u == nil || u.Disabled == nil {
		t.Fatalf("enabled again: %+v", u)
	}
	clk.add(8 * 24 * time.Hour)
	res = mustPass(t, s, "ok")
	if syncedUser(s, 201) != nil || res.Counts["deleted"] != 1 {
		t.Fatalf("not deleted: %v", res.Counts)
	}
}

// F-2: a synced user moved to an agency that waits for a decision stays as
// it is, listed with a correct text and a notice with the count; after 7
// days it is disabled, and enabled again only once the agency is decided.
func TestRecheckPendingAgencyNoticeThenDisable(t *testing.T) {
	s, _, h, fake, clk := dirSyncSetup(t, akUserRec(201, "201fire", pFire, true), akUserRec(202, "202fire", pFire, true), akUserRec(301, "301ems", pEMS, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) {
		f.user(201)["attributes"] = akUserRec(201, "201fire", pEMS, true)["attributes"]
	})
	res := mustPass(t, s, "ok")
	if u := syncedUser(s, 201); u == nil || u.AgencyID != "a1" || u.Disabled != nil || res.Counts["pending_agency"] != 1 {
		t.Fatalf("changed at once: %+v %v", u, res.Counts)
	}
	if r := skippedReasons(s); !strings.Contains(r, "waits for a super admin's decision: the account stays in a1 as it is") {
		t.Fatalf("text: %s", r)
	}
	n := recheckNotices(h)
	if !strings.Contains(n, "directory_sync_pending_agency") || !strings.Contains(n, "puts 1 synced accounts") {
		t.Fatalf("no notice with the count: %s", n)
	}
	clk.add(6 * 24 * time.Hour)
	mustPass(t, s, "ok")
	if u := syncedUser(s, 201); u.Disabled != nil {
		t.Fatal("disabled before 7 days")
	}
	clk.add(2 * 24 * time.Hour)
	res = mustPass(t, s, "ok")
	if u := syncedUser(s, 201); u.Disabled == nil || u.Disabled.By != dirSyncActor || res.Counts["disabled"] != 1 {
		t.Fatalf("not disabled after 7 days: %+v %v", u.Disabled, res.Counts)
	}
	mustPass(t, s, "ok")
	if syncedUser(s, 201).Disabled == nil {
		t.Fatal("enabled again while the agency waits")
	}
	// Decided (linked): enabled, and the move waits for approval.
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pEMS+"/link", "super", `{"agency":"a2"}`), 200, "link ems")
	res = mustPass(t, s, "ok")
	if u := syncedUser(s, 201); u.Disabled != nil || u.AgencyID != "a1" || res.Counts["moves_pending"] != 1 {
		t.Fatalf("after the decision: %+v %v", u, res.Counts)
	}
	if strings.Contains(recheckNotices(h), "directory_sync_pending_agency") {
		t.Fatal("notice left")
	}
}

// F-3: an agency admin cannot give a synced account a role, and the
// account's own password change never gives it a phone password.
func TestRecheckDirectoryAccountGetsNoPassword(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(201, "201fire", pFire, true), akUserRec(202, "202fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	rec := doReq(h, "PUT", "/api/users/201fire/role", "a1admin", `{"role":"admin","password":"Dashboard-pass-123"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "only a super admin") {
		t.Fatalf("promote by agency admin: %d %s", rec.Code, rec.Body.String())
	}
	if syncedUser(s, 201).Role != "user" {
		t.Fatal("role changed")
	}
	// A super admin may; the account's own password change then sets the
	// dashboard password only.
	mustCode(t, doReq(h, "PUT", "/api/users/201fire/role?agency=a1", "super", `{"role":"admin","password":"Dashboard-pass-123"}`), 200, "promote by super")
	addTestSession(s, "tok201", "201fire", "agency_admin", "a1")
	rr := recheckServe(h, recheckJSON("POST", "/api/admin/change-password", "tok201", `{"current_password":"Dashboard-pass-123","new_password":"Another-pass-1234"}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("change-password: %d %s", rr.Code, rr.Body.String())
	}
	if u := syncedUser(s, 201); u.Password != nil || u.PasswordHash != "" {
		t.Fatalf("directory-owned account got a phone password")
	}
	// The password route refuses it for everyone.
	mustCode(t, doReq(h, "PUT", "/api/users/201fire/password?agency=a1", "super", `{"password":"Longer-password-123"}`), 409, "password route")
	if syncedUser(s, 201).Password != nil {
		t.Fatal("password set")
	}
	_ = fake
}

// F-4: while directory_sync.json does not load, an agency admin cannot
// enable an account disabled in the sync's name; a super admin can.
func TestRecheckEnableRefusedWhileStateUnreadable(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(551, "551fire", pFire, true), akUserRec(552, "552fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) { f.user(551)["is_active"] = false })
	mustPass(t, s, "ok")
	if syncedUser(s, 551).Disabled == nil {
		t.Fatalf("not disabled")
	}
	mustCode(t, doReq(h, "POST", "/api/users/551fire/enable", "a1admin", ``), 409, "enable refused normally")
	s.dsync.mu.Lock()
	s.dsync.loaded, s.dsync.loadErr = true, errors.New("directory_sync.json could not be read")
	s.dsync.mu.Unlock()
	rec := doReq(h, "POST", "/api/users/551fire/enable", "a1admin", ``)
	if rec.Code != http.StatusConflict || syncedUser(s, 551).Disabled == nil {
		t.Fatalf("agency admin enabled with unreadable state: %d %s", rec.Code, rec.Body.String())
	}
	// Other edits of an account with the sync's source are refused too.
	mustCode(t, doReq(h, "DELETE", "/api/users/552fire", "a1admin", ``), 409, "delete with unreadable state")
	mustCode(t, doReq(h, "POST", "/api/users/551fire/enable?agency=a1", "super", ``), 200, "super admin enables")
	if syncedUser(s, 551).Disabled != nil {
		t.Fatal("still disabled")
	}
}

// F-4: the sync's disable record is on disk as soon as the disable is made.
func TestRecheckDisabledAtSavedAtOnce(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(561, "561fire", pFire, true), akUserRec(562, "562fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	done, why, err := s.dirSyncApply(context.Background(), dirChange{Kind: "disable", Ext: akUUID(561), Agency: "a1", Username: "561fire", Why: "disabled in the directory"})
	if !done || err != nil {
		t.Fatalf("disable: %v %q %v", done, why, err)
	}
	b, err := os.ReadFile(s.dirSyncStatePath())
	if err != nil {
		t.Fatal(err)
	}
	var st dirSyncState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if r := st.Users[akUUID(561)]; r == nil || r.DisabledAt == "" || r.DisabledAt != syncedUser(s, 561).Disabled.At {
		t.Fatalf("disable record not saved: %+v", r)
	}
}

// F-1 (creations): the record of an account the pass creates is on disk
// before the account is made.
func TestRecheckCreateRecordSavedFirst(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(571, "571fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	u := syncedUser(s, 571)
	if owned := s.dirOwnership(u); !owned {
		t.Fatal("created account not owned")
	}
	// A create that is refused leaves no record behind.
	s.mu.Lock()
	s.users[userKey("a1", "572fire")] = &UserAccount{Username: "572fire", AgencyID: "a1", Role: "user"}
	s.mu.Unlock()
	done, _, err := s.dirSyncCreate(dirChange{Kind: "create", Ext: akUUID(572), Agency: "a1", Username: "572fire", NewAgency: "a1", NewUsername: "572fire",
		du: &dirUser{ExtID: akUUID(572), UUID: akUUID(572), UID: akUID(572), Username: "572fire"}})
	if done || err != nil {
		t.Fatalf("create over a local account: %v %v", done, err)
	}
	if has, _ := s.dirSyncHasRecord(akUUID(572)); has {
		t.Fatal("record left for a refused create")
	}
}

// F-6: an approved move is made only under the directory username shown
// when it was approved; a different one sends it back for approval.
func TestRecheckApprovedMoveUsernameChanged(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(401, "401fire", pFire, true), akUserRec(402, "402fire", pFire, true), akUserRec(499, "499ems", pEMS, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pEMS+"/link", "super", `{"agency":"a2"}`), 200, "link")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) {
		u := f.user(401)
		u["username"] = "401ems"
		u["attributes"].(map[string]interface{})["agency_id"] = pEMS
	})
	mustPass(t, s, "ok")
	// The page showed 401ems; an approval for another name is refused.
	mustCode(t, doReq(h, "POST", "/api/directory-sync/moves/"+akUUID(401)+"/approve", "super", `{"new_username":"someone"}`), 409, "stale page")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/moves/"+akUUID(401)+"/approve", "super", `{"new_username":"401ems"}`), 200, "approve")
	fake.set(func(f *fakeAuthentik) { f.user(401)["username"] = "401other" })
	res := mustPass(t, s, "ok")
	u := syncedUser(s, 401)
	if u.AgencyID != "a1" || res.Counts["moved"] != 0 || res.Counts["moves_pending"] != 1 {
		t.Fatalf("moved under another username: %+v %v", u, res.Counts)
	}
	s.dsync.mu.Lock()
	m := *s.dsync.state.Moves[akUUID(401)]
	s.dsync.mu.Unlock()
	if m.State != "pending" || m.NewUsername != "401other" || m.DecidedBy != "" {
		t.Fatalf("move: %+v", m)
	}
	mustCode(t, doReq(h, "POST", "/api/directory-sync/moves/"+akUUID(401)+"/approve", "super", `{"new_username":"401other"}`), 200, "approve again")
	res = mustPass(t, s, "ok")
	if u := syncedUser(s, 401); u.AgencyID != "a2" || u.Username != "401other" || res.Counts["moved"] != 1 {
		t.Fatalf("approved move: %+v %v", u, res.Counts)
	}
}
