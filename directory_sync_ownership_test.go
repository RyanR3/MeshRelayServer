// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Which accounts are the directory sync's is marked on the account itself
// (users.json directory_managed), not only in directory_sync.json: losing
// that file changes no account's owner.

// dirSyncForgetState: directory_sync.json moved away and the server
// restarted (the state is read again).
func dirSyncForgetState(t *testing.T, s *Server) {
	t.Helper()
	if err := os.Rename(s.dirSyncStatePath(), s.dirSyncStatePath()+".bad"); err != nil {
		t.Fatal(err)
	}
	s.dsync.mu.Lock()
	s.dsync.loaded, s.dsync.loadErr, s.dsync.saveGen, s.dsync.savedGen = false, nil, 0, 0
	s.dsync.handLinks = nil
	s.dsync.mu.Unlock()
}

func dirStateOnDisk(t *testing.T, s *Server) dirSyncState {
	t.Helper()
	b, err := os.ReadFile(s.dirSyncStatePath())
	if err != nil {
		t.Fatal(err)
	}
	var st dirSyncState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// G-1: directory_sync.json moved away (the documented remedy for a damaged
// one): every synced account stays the sync's. Admins still cannot enable
// what the directory disabled or give a password; the first pass rebuilds
// the records and the agency links (from the agencies' external IDs), lists
// nothing as "hand linked", and holds every change for a super admin, with a
// notice; once confirmed, leavers are disabled and the sync's own disable
// is still its own.
func TestDirSyncStateMovedAwayKeepsOwnership(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(551, "551fire", pFire, true), akUserRec(552, "552fire", pFire, true), akUserRec(553, "553fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) { f.user(551)["is_active"] = false })
	mustPass(t, s, "ok")
	if syncedUser(s, 551).Disabled == nil {
		t.Fatal("not disabled")
	}
	b, _ := os.ReadFile(s.config.UsersFile)
	if strings.Count(string(b), `"directory_managed": true`) != 3 {
		t.Fatalf("users.json does not mark the three accounts: %s", b)
	}

	dirSyncForgetState(t, s)
	if !s.dirOwnership(syncedUser(s, 551)) {
		t.Fatal("not owned after the state file was moved away")
	}
	mustCode(t, doReq(h, "POST", "/api/users/551fire/enable", "a1admin", ``), 409, "agency admin enables a directory-disabled account")
	mustCode(t, doReq(h, "PUT", "/api/users/551fire/password", "a1admin", `{"password":"Longer-password-123"}`), 409, "agency admin sets a phone password")
	mustCode(t, doReq(h, "DELETE", "/api/users/552fire", "a1admin", ``), 409, "agency admin deletes")
	if u := syncedUser(s, 551); u.Disabled == nil || u.Password != nil {
		t.Fatalf("changed: %+v", u)
	}
	if !strings.Contains(recheckNotices(h), "directory_sync_restarted") {
		t.Fatal("no notice that the sync started again")
	}

	// The directory removes 552 and deactivates 553: the first pass holds it.
	fake.set(func(f *fakeAuthentik) { f.remove(552); f.user(553)["is_active"] = false })
	res := mustPass(t, s, "paused")
	if res.Counts["hand_linked"] != 0 || res.Counts["created"] != 0 || res.Counts["held"] != 2 {
		t.Fatalf("first pass after the restart: %v", res.Counts)
	}
	if syncedUser(s, 552).Disabled != nil || syncedUser(s, 553).Disabled != nil || syncedUser(s, 551).Disabled == nil {
		t.Fatal("the first pass after the restart changed accounts")
	}
	var st struct {
		HandLinks []dirHandLink `json:"hand_links"`
		Synced    int           `json:"synced_accounts"`
		Restarted string        `json:"restarted"`
		Paused    *dirPaused    `json:"paused"`
		Agencies  []struct {
			AgencyID string `json:"agency_id"`
			State    string `json:"state"`
		} `json:"agencies"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/directory-sync", "super", "").Body.Bytes(), &st)
	if st.Synced != 3 || len(st.HandLinks) != 0 || st.Restarted == "" || st.Paused == nil || st.Paused.Reason != "restarted" || st.Paused.Unlinked != 0 {
		t.Fatalf("status: %+v", st)
	}
	if len(st.Agencies) != 1 || st.Agencies[0].AgencyID != pFire || st.Agencies[0].State != "linked" {
		t.Fatalf("agency link not found again: %+v", st.Agencies)
	}
	if !strings.Contains(recheckNotices(h), "agency approvals, ignored agencies and pending moves must be decided again") {
		t.Fatal("notice text")
	}

	// A super admin confirms.
	mustCode(t, doReq(h, "POST", "/api/directory-sync/paused/apply", "super", `{"confirm":"APPLY","hash":"`+st.Paused.Hash+`"}`), 202, "apply")
	waitDirIdle(t, s)
	if syncedUser(s, 552).Disabled == nil || syncedUser(s, 553).Disabled == nil || syncedUser(s, 551).Disabled == nil {
		t.Fatal("not applied after the confirmation")
	}
	if strings.Contains(recheckNotices(h), "directory_sync_restarted") {
		t.Fatal("the notice stays after the confirmation")
	}
	if on := dirStateOnDisk(t, s); on.Restarted != "" || on.Users[akUUID(552)] == nil || on.Users[akUUID(552)].MissingSince == "" {
		t.Fatalf("state after the confirmation: %+v", on)
	}
	// The sync's disable of 551 is still its own: reactivated in the
	// directory, it is enabled again.
	fake.set(func(f *fakeAuthentik) { f.user(551)["is_active"] = true })
	res = mustPass(t, s, "ok")
	if syncedUser(s, 551).Disabled != nil || res.Counts["enabled"] != 1 {
		t.Fatalf("the sync's own disable was not recognised: %v", res.Counts)
	}
}

// G-1: a state file lost while the directory's agency is not linked here
// (its MeshRelay agency was unlinked meanwhile): the managed accounts are not
// disabled; the paused pass says how many wait for a link.
func TestDirSyncStateMovedAwayUnlinkedAgency(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(561, "561fire", pFire, true), akUserRec(562, "562fire", pFire, true), akUserRec(563, "563ems", pEMS, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pEMS+"/link", "super", `{"agency":"a2"}`), 200, "link")
	mustPass(t, s, "ok")
	if err := s.SetAgencyExternalID("a1", "", "", "test"); err != nil {
		t.Fatal(err)
	}
	dirSyncForgetState(t, s)
	res := mustPass(t, s, "paused")
	if res.Counts["pending_agency"] != 2 || res.Counts["held"] != 0 {
		t.Fatalf("counts %v", res.Counts)
	}
	s.dsync.mu.Lock()
	p := *s.dsync.state.Paused
	s.dsync.mu.Unlock()
	if p.Reason != "restarted" || p.Unlinked != 2 {
		t.Fatalf("paused: %+v", p)
	}
	mustCode(t, doReq(h, "POST", "/api/directory-sync/paused/apply", "super", `{"confirm":"APPLY","hash":"`+p.Hash+`"}`), 202, "apply")
	waitDirIdle(t, s)
	mustPass(t, s, "ok")
	if syncedUser(s, 561).Disabled != nil || syncedUser(s, 562).Disabled != nil || !s.dirOwnership(syncedUser(s, 561)) {
		t.Fatal("accounts of an unlinked agency disabled or dropped")
	}
	// With no agency linked at all, the pass fails and says why.
	if err := s.SetAgencyExternalID("a2", "", "", "test"); err != nil {
		t.Fatal(err)
	}
	res, _ = s.runDirectorySync("test")
	if res.Result != "failed" || !strings.Contains(res.Error, "not linked here") || syncedUser(s, 563).Disabled != nil {
		t.Fatalf("no linked agency: %+v", res)
	}
}

// G-1: a new server (no state file, no managed account) is not held.
func TestDirSyncNoStateNoAccountsNotHeld(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(571, "571fire", pFire, true))
	mustPass(t, s, "ok")
	if strings.Contains(recheckNotices(h), "directory_sync_restarted") {
		t.Fatal("restart notice on a new server")
	}
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	if res := mustPass(t, s, "ok"); res.Counts["created"] != 1 {
		t.Fatalf("counts %v", res.Counts)
	}
}

// G-1 migration: an account with the sync's source and a record in an older
// state file gets the mark (once, saved); one without a record stays a hand
// link. A super admin clearing or changing the external ID ends ownership in
// the same save; an import keeps the mark only with the sync's source.
func TestDirSyncOwnershipMarkMigrationAndEnd(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(581, "581fire", pFire, true), akUserRec(582, "582fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	// As an older version left it: no marks, records in the state file.
	s.mu.Lock()
	for _, u := range s.users {
		u.DirectoryManaged = false
	}
	s.users[userKey("a1", "medic")] = &UserAccount{Username: "medic", AgencyID: "a1", Role: "user", ExternalSource: "authentik", ExternalID: "hashed-sub-1"}
	s.saveUsers()
	s.mu.Unlock()
	if err := s.dirSyncUpdate(func(st *dirSyncState) error { st.OwnershipMarked = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.dirSyncMigrateOwnership(); err != nil {
		t.Fatal(err)
	}
	s.mu.RLock()
	medic := s.users[userKey("a1", "medic")]
	s.mu.RUnlock()
	if !s.dirOwnership(syncedUser(s, 581)) || !s.dirOwnership(syncedUser(s, 582)) || s.dirOwnership(medic) {
		t.Fatal("migration")
	}
	b, _ := os.ReadFile(s.config.UsersFile)
	if strings.Count(string(b), `"directory_managed": true`) != 2 || !dirStateOnDisk(t, s).OwnershipMarked {
		t.Fatalf("migration not saved: %s", b)
	}
	// Once only: a mark taken away later is not given back.
	s.mu.Lock()
	s.userByExternalIDLocked(dirSyncUserSource, akUUID(582)).DirectoryManaged = false
	s.mu.Unlock()
	s.dirSyncMigrateOwnership()
	if s.dirOwnership(syncedUser(s, 582)) {
		t.Fatal("marked again")
	}

	// A super admin changes the external ID: no longer the directory's.
	mustCode(t, doReq(h, "PUT", "/api/users/581fire/external-id?agency=a1", "super", `{"external_source":"authentik","external_id":"`+akUID(581)+`"}`), 200, "change")
	s.mu.RLock()
	u := s.users[userKey("a1", "581fire")]
	managed := u.DirectoryManaged
	s.mu.RUnlock()
	if managed {
		t.Fatal("the mark stays with a new external ID")
	}
	mustCode(t, doReq(h, "PUT", "/api/users/581fire/password", "a1admin", `{"password":"Longer-password-123"}`), 200, "password once handed back")

	// Import: the mark only with the sync's source.
	for _, c := range []struct {
		src  string
		want bool
	}{{"authentik", true}, {"sso", false}, {"", false}} {
		in := &UserAccount{Username: "x1", AgencyID: "a1", Role: "user", Password: tv("x1", "x1-password-123"), DirectoryManaged: true, ExternalSource: c.src}
		if c.src != "" {
			in.ExternalID = "id-1"
		}
		out, err := checkImportUser(in)
		if err != nil || out.DirectoryManaged != c.want {
			t.Fatalf("import with source %q: %v %v", c.src, out, err)
		}
	}
}

// G-2: a planned creation leaves no record ahead of the account; the account
// is the sync's from the save that creates it, with or without its record.
func TestDirSyncCreateOwnedWithoutRecord(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(591, "591fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	cfg := s.dirSyncConfigCopy()
	du := []dirUser{{ExtID: akUUID(591), UUID: akUUID(591), UID: akUID(591), PK: "591", Username: "591fire", Active: true, AgencyID: pFire, AgencyName: "Fire"}}
	for i := 0; i < 2; i++ {
		p, err := s.dirSyncPlan(cfg, du)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.changes) != 1 || p.changes[0].Kind != "create" {
			t.Fatalf("plan %d: %+v", i, p.changes)
		}
		if has, _ := s.dirSyncHasRecord(akUUID(591)); has {
			t.Fatalf("plan %d made a record ahead of the account", i)
		}
	}
	p, _ := s.dirSyncPlan(cfg, du)
	if done, why, err := s.dirSyncCreate(p.changes[0]); !done || err != nil {
		t.Fatalf("create: %q %v", why, err)
	}
	// The server stops before the record is written.
	s.dsync.mu.Lock()
	delete(s.dsync.state.Users, akUUID(591))
	s.dsync.mu.Unlock()
	if !s.dirOwnership(syncedUser(s, 591)) {
		t.Fatal("a created account without its record is not the sync's")
	}
	res := mustPass(t, s, "ok")
	if res.Counts["hand_linked"] != 0 || res.Counts["created"] != 0 {
		t.Fatalf("counts %v", res.Counts)
	}
	if has, _ := s.dirSyncHasRecord(akUUID(591)); !has {
		t.Fatal("record not made again")
	}
}

// G-3: a relink keeps the mark, and the record is on disk under the new
// identifier (no point leaves it under neither).
func TestDirSyncRelinkRecordOnDisk(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(601, "601fire", pFire, true), akUserRec(602, "602fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	s.mu.Lock()
	u := s.userByExternalIDLocked(dirSyncUserSource, akUUID(601))
	u.ExternalID = "pk:601"
	s.mu.Unlock()
	if err := s.dirSyncUpdate(func(st *dirSyncState) error {
		st.Users["pk:601"] = st.Users[akUUID(601)]
		delete(st.Users, akUUID(601))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	done, why, err := s.dirSyncRelink(dirChange{Kind: "relink", Ext: "pk:601", Agency: "a1", Username: "601fire", NewExt: akUUID(601)})
	if !done || err != nil {
		t.Fatalf("relink: %q %v", why, err)
	}
	st := dirStateOnDisk(t, s)
	if st.Users[akUUID(601)] == nil || st.Users["pk:601"] != nil {
		t.Fatalf("on disk after the relink: uuid %v, pk %v", st.Users[akUUID(601)] != nil, st.Users["pk:601"] != nil)
	}
	if u := syncedUser(s, 601); u == nil || !s.dirOwnership(u) {
		t.Fatal("not the sync's after the relink")
	}
	// A refused relink leaves no copy behind.
	done, _, _ = s.dirSyncRelink(dirChange{Kind: "relink", Ext: "pk:999", Agency: "a1", Username: "602fire", NewExt: "5e0f0c2a-0000-4000-8000-000000000999"})
	if done {
		t.Fatal("relinked the wrong account")
	}
	if has, _ := s.dirSyncHasRecord("5e0f0c2a-0000-4000-8000-000000000999"); has {
		t.Fatal("copy left")
	}
}

// G-4: a token entered on the page while the environment set the address
// is never sent to another address (the one config.json had, once the
// environment's is removed): the page asks for the token again.
func TestDirSyncDashboardTokenBoundToAddress(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t)
	envURL := s.config.DirectorySync.AuthentikURL
	dir := t.TempDir()
	s.configFile = filepath.Join(dir, "config.json")
	os.WriteFile(s.configFile, []byte(`{"pttPort": 5000, "directory_sync": {"enabled": true, "authentik_url": "https://old.example.org"}}`), 0o600)
	t.Setenv("MESHRELAY_DIRECTORY_URL", envURL)
	t.Setenv("MESHRELAY_DIRECTORY_TOKEN_FILE", "")
	t.Setenv("MESHRELAY_DIRECTORY_SYNC", "")
	t.Setenv("MESHRELAY_DIRECTORY_TOKEN", "")
	t.Setenv("MESHRELAY_DIRECTORY_CA_FILE", "")
	s.dirSyncRestart(t)
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"token":"`+testDirToken+`"}`), 200, "token")
	if tok, src, err := s.dirSyncToken(s.dirSyncConfigCopy()); err != nil || tok != testDirToken || src != "dashboard" {
		t.Fatalf("token for the address it was entered for: %v", err)
	}
	if fi, err := os.Stat(s.dirSyncDashboardTokenPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v", err)
	}
	t.Setenv("MESHRELAY_DIRECTORY_URL", "")
	s.dirSyncRestart(t)
	c := s.dirSyncConfigCopy()
	if c.AuthentikURL != "https://old.example.org" {
		t.Fatalf("url %q", c.AuthentikURL)
	}
	if _, _, err := s.dirSyncToken(c); err == nil || !strings.Contains(err.Error(), "enter the token again for this address") {
		t.Fatalf("token used for another address: %v", err)
	}
	settings, _ := dirStatusSettings(t, h)
	if settings["connection_ready"] != false || !strings.Contains(settings["token_problem"].(string), "enter the token again") {
		t.Fatalf("settings: %v", settings)
	}
	// A token file of an older version (no address) still works.
	os.WriteFile(s.dirSyncDashboardTokenPath(), []byte(testDirToken+"\n"), 0o600)
	if _, _, err := s.dirSyncToken(c); err != nil {
		t.Fatalf("older token file: %v", err)
	}
}

// G-4: an address other than the one the sync last read (in the state
// file) holds the sync, with a notice, until a super admin confirms it.
func TestDirSyncAddressChangeHeld(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(611, "611fire", pFire, true))
	mustPass(t, s, "ok")
	first := s.config.DirectorySync.AuthentikURL
	if dirStateOnDisk(t, s).LastURL != first {
		t.Fatal("address not kept")
	}
	other := &fakeAuthentik{users: fake.users, pageSize: 2}
	ts := httptest.NewServer(other)
	t.Cleanup(ts.Close)
	s.mu.Lock()
	c := s.config.DirectorySync.clone()
	c.AuthentikURL = ts.URL
	s.config.DirectorySync = c
	s.mu.Unlock()
	res := mustPass(t, s, "held")
	if other.requests != 0 || !strings.Contains(res.Note, "confirms the new address") {
		t.Fatalf("read the new address before confirmation: %d %q", other.requests, res.Note)
	}
	if !strings.Contains(recheckNotices(h), "directory_sync_address") {
		t.Fatal("no notice")
	}
	var st struct {
		AddressChanged map[string]string `json:"address_changed"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/directory-sync", "super", "").Body.Bytes(), &st)
	if st.AddressChanged["from"] != first || st.AddressChanged["to"] != ts.URL {
		t.Fatalf("status: %+v", st)
	}
	mustCode(t, doReq(h, "POST", "/api/directory-sync/address/confirm", "a1admin", `{"address":"`+ts.URL+`"}`), 403, "agency admin")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/address/confirm", "super", `{"address":"https://elsewhere.example.org"}`), 409, "stale page")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/address/confirm", "super", `{"address":"`+ts.URL+`"}`), 200, "confirm")
	waitDirIdle(t, s)
	mustPass(t, s, "ok")
	if other.requests == 0 || strings.Contains(recheckNotices(h), "directory_sync_address") {
		t.Fatal("not read after the confirmation")
	}
}

// G-5: an older hand link of the sync's source carrying the directory
// user's uid is handed over; a refused hand-over leaves no record behind.
func TestDirSyncHandOverOlderUIDLink(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(621, "621fire", pFire, true), akUserRec(622, "622fire", pFire, true))
	mustPass(t, s, "ok")
	s.mu.Lock()
	s.users[userKey("a1", "medic")] = &UserAccount{Username: "medic", AgencyID: "a1", Role: "user", ExternalSource: "authentik", ExternalID: akUID(622)}
	s.mu.Unlock()
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")
	// The link changed since the pass listed it: refused, nothing kept.
	s.mu.Lock()
	s.users[userKey("a1", "medic")].ExternalID = "something-else"
	s.mu.Unlock()
	body := `{"ext":"` + akUUID(622) + `","agency":"a1","username":"medic"}`
	mustCode(t, doReq(h, "POST", "/api/directory-sync/hand-links/handover", "super", body), 409, "changed link")
	if has, _ := s.dirSyncHasRecord(akUUID(622)); has || dirStateOnDisk(t, s).Users[akUUID(622)] != nil {
		t.Fatal("record left by a refused hand-over")
	}
	s.mu.Lock()
	s.users[userKey("a1", "medic")].ExternalID = akUID(622)
	s.mu.Unlock()
	mustCode(t, doReq(h, "POST", "/api/directory-sync/hand-links/handover", "super", body), 200, "hand over the uid link")
	u := syncedUser(s, 622)
	if u == nil || u.Username != "medic" || !s.dirOwnership(u) || dirStateOnDisk(t, s).Users[akUUID(622)] == nil {
		t.Fatalf("not handed over: %+v", u)
	}
	if res := mustPass(t, s, "ok"); res.Counts["renamed"] != 1 || res.Counts["hand_linked"] != 0 {
		t.Fatalf("counts %v", res.Counts)
	}
	// Self-service finds it through the directory now, by uid too.
	if key, how, ok := s.subjectAccountKey(akUID(622)); !ok || how != "directory" || key != userKey("a1", "622fire") {
		t.Fatalf("self-service: %q %q %v", key, how, ok)
	}
}
