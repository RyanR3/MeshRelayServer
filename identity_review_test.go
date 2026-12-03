// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Tests for the review of the identity groundwork (docs/IDENTITY.md): each
// one reproduces a finding before its fix.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// The agency store is saved while s.mu is held (read): saving iterates
// s.agencies, so a save after the unlock raced every agency create/delete
// ("concurrent map iteration and map write", which ends the process). Run
// with -race.
func TestAgencySavesHoldTheLock(t *testing.T) {
	s, _, h := identityServer(t)
	var wg sync.WaitGroup
	const n = 40
	wg.Add(5)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			s.SetAgencyExternalID("a1", "directory", fmt.Sprintf("g-%d", i), "root")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("tmp%d", i)
			doReq(h, "POST", "/api/agencies", "super", `{"id":"`+id+`","name":"Temp"}`)
			doReq(h, "DELETE", "/api/agencies/"+id, "super", "")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			doReq(h, "PUT", "/api/agencies/a2", "super", fmt.Sprintf(`{"name":"Renamed %d"}`, i))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			doReq(h, "PUT", "/api/my-agency/guest-invites", "super", fmt.Sprintf(`{"agency_id":"a1","enabled":%v}`, i%2 == 0))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			s.setFloorControl("a2", i%2 == 0, false)
		}
	}()
	wg.Wait()
	if s.agencies["a1"].ExternalID != fmt.Sprintf("g-%d", n-1) {
		t.Fatalf("external ID = %q", s.agencies["a1"].ExternalID)
	}
}

// An Edit that sets a password together with a rename that is refused
// changes nothing: before, the password was replaced in memory (never saved)
// and the password sessions ended, then the rename returned 409.
func TestRefusedRenameChangesNothing(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a1", "bob", "bob-password-11")
	pw := udp(8001)
	mustLogin(t, s, sink, pw, "alice", "a1", "alice-password-1")
	join(s, pw, "alice", 0)
	for _, body := range []string{
		`{"password":"brand-new-password-1","name":"Alice X","new_username":"bob"}`,
		`{"password":"brand-new-password-1","name":"Alice X","new_agency_id":"nowhere"}`,
	} {
		rec := doReq(h, "PUT", "/api/users/alice?agency=a1", "super", body)
		if rec.Code == 200 {
			t.Fatalf("%s: accepted", body)
		}
		u := s.users["a1:alice"]
		if u == nil || !pwIs(s, u, "alice-password-1") || u.Name == "Alice X" {
			t.Fatalf("%s: refused edit changed the account: %+v", body, u)
		}
		if !s.isAuthenticated(pw) {
			t.Fatalf("%s: refused edit ended the password session", body)
		}
	}
	mustCode(t, doReq(h, "PUT", "/api/users/bob?agency=a1", "super", `{"new_username":"bobby"}`), 200, "control: rename works")
}

// reloadWebAdmins saves and reloads web_admins.json, as a restart does: a
// super admin's dashboard login comes back keyed ":name" (no agency).
func reloadWebAdmins(t *testing.T, s *Server) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.saveWebAdmins(); err != nil {
		t.Fatal(err)
	}
	s.webAdmins = map[string]*WebAdmin{}
	s.loadWebAdmins()
	s.linkSuperAdminLoginsLocked()
}

// dashLogin tries a dashboard password sign-in.
func dashLogin(h http.Handler, user, agency, pw string) int {
	return doReq(h, "POST", "/api/login", "", `{"username":"`+user+`","password":"`+pw+`","agency_id":"`+agency+`"}`).Code
}

// A super admin's phone account renamed after a restart: its dashboard login
// (stored as ":boss") was not found under "a1:boss", so it kept the old name
// and was no longer linked to the account: Disable of the renamed account
// left that dashboard login working.
func TestSuperAdminRenameAfterRestartKeepsDashboardLink(t *testing.T) {
	s, _, h := identityServer(t)
	if _, err := s.AddUser("boss", "", "boss-password-1", "a1", "super_admin"); err != nil {
		t.Fatal(err)
	}
	reloadWebAdmins(t, s)
	if s.webAdmins[":boss"] == nil || s.webAdmins["a1:boss"] != nil {
		t.Fatalf("after the restart: %v", s.webAdmins)
	}
	if c := dashLogin(h, "boss", "", "boss-password-1"); c != 200 {
		t.Fatalf("control: dashboard login %d", c)
	}
	mustCode(t, doReq(h, "PUT", "/api/users/boss?agency=a1", "super", `{"new_username":"boss2"}`), 200, "rename")
	for k, a := range s.webAdmins {
		if strings.EqualFold(a.Username, "boss") {
			t.Fatalf("dashboard login %q kept the old name", k)
		}
	}
	if c := dashLogin(h, "boss2", "", "boss-password-1"); c != 200 {
		t.Fatalf("renamed super admin cannot sign in to the dashboard: %d", c)
	}
	mustCode(t, doReq(h, "POST", "/api/users/boss2/disable?agency=a1", "super", ""), 200, "disable")
	for _, name := range []string{"boss", "boss2"} {
		if c := dashLogin(h, name, "", "boss-password-1"); c == 200 {
			t.Fatalf("dashboard login %q of a disabled super admin still works", name)
		}
	}
	// The last-super-admin rule and the self check see the same link.
	mustCode(t, doReq(h, "POST", "/api/users/boss2/enable?agency=a1", "super", ""), 200, "enable")
	addTestSession(s, "bosssess", "boss2", "super_admin", "")
	mustCode(t, doReq(h, "POST", "/api/users/boss2/disable?agency=a1", "bosssess", ""), http.StatusForbidden, "super admin disables itself")
	s.webAdmins[":root"].SSO = true
	mustCode(t, doReq(h, "POST", "/api/users/boss2/disable?agency=a1", "super", ""), http.StatusConflict, "last super admin")
	s.webAdmins[":root"].SSO = false

	// Survives another restart (the link is stored).
	reloadWebAdmins(t, s)
	if a := s.webAdmins[":boss2"]; a == nil || a.PhoneAccount != "a1:boss2" {
		t.Fatalf("link not stored: %+v", a)
	}
}

// The same after a restart for a role change and a delete: the dashboard
// login ":boss" was missed, so a super admin demoted to "user" (or whose
// phone account was deleted) kept super admin access to the dashboard.
func TestSuperAdminDemoteAndDeleteAfterRestart(t *testing.T) {
	s, _, h := identityServer(t)
	for _, n := range []string{"boss", "boss2"} {
		if _, err := s.AddUser(n, "", n+"-password-1", "a1", "super_admin"); err != nil {
			t.Fatal(err)
		}
	}
	reloadWebAdmins(t, s)
	mustCode(t, doReq(h, "PUT", "/api/users/boss/role?agency=a1", "super", `{"role":"user"}`), 200, "demote")
	if c := dashLogin(h, "boss", "", "boss-password-1"); c == 200 {
		t.Fatal("demoted super admin still signs in to the dashboard")
	}
	mustCode(t, doReq(h, "DELETE", "/api/users/boss2?agency=a1", "super", ""), 200, "delete")
	if c := dashLogin(h, "boss2", "", "boss2-password-1"); c == 200 {
		t.Fatal("deleted super admin still signs in to the dashboard")
	}
}

// Deleting an account deletes the unexpired guests it invited from the app
// (and cancels its unused invites), ending their sessions. Before, a guest's
// cut-off was derived from an inviter record that a delete removed: after
// Disable then Delete of alice, her guests signed in again with their QR
// password, and a new account later named alice became their inviter.
func TestDeletingInviterDeletesItsGuests(t *testing.T) {
	s, sink, h, _, gina, ginaPw := guestSetup(t, 8101)
	addUser(s, "a1", "bob", "bob-password-11")
	exp := s.users["a1:guest-gina"].GuestExpiresAt
	s.users["a1:guest-bobs"] = &UserAccount{Username: "guest-bobs", AgencyID: "a1", Role: "user",
		Password: tv("guest-bobs", "bobs-guest-pw"), InvitedBy: "bob", GuestExpiresAt: exp, LastLogin: "x"}

	// The Delete dialog says how many guests go with it.
	var list []map[string]interface{}
	json.Unmarshal(doReq(h, "GET", "/api/users", "a1admin", "").Body.Bytes(), &list)
	for _, u := range list {
		if u["username"] == "alice" && (u["invited_guests"] != float64(1) || u["unused_guest_invites"] != float64(1)) {
			t.Fatalf("alice: %v", u)
		}
	}
	mustCode(t, doReq(h, "POST", "/api/users/alice/disable?agency=a1", "a1admin", ""), 200, "disable")
	rec := doReq(h, "DELETE", "/api/users/alice?agency=a1", "a1admin", "")
	mustCode(t, rec, 200, "delete")
	if login(t, s, sink, udp(8110), "guest-gina", "a1", ginaPw) {
		t.Fatal("a guest of a deleted (disabled) account signed in again")
	}
	if s.users["a1:guest-gina"] != nil || s.users["a1:guest-una"] != nil {
		t.Fatal("guests of a deleted account kept")
	}
	if s.users["a1:guest-bobs"] == nil {
		t.Fatal("another account's guest was deleted")
	}
	var out map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out["guests_removed"] != float64(1) { // guest-una was cancelled by the disable
		t.Fatalf("delete result: %s", rec.Body)
	}
	if d := activityDetails(s, "user_deleted"); len(d) != 1 || !strings.Contains(d[0], "1 guest(s) it invited removed (a1:guest-gina)") {
		t.Fatalf("activity: %q", d)
	}

	// Enabled guests go too, with their sessions.
	s2, sink2, h2, _, gina2, _ := guestSetup(t, 8201)
	rec = doReq(h2, "DELETE", "/api/users/alice?agency=a1", "a1admin", "")
	mustCode(t, rec, 200, "delete enabled inviter")
	if !strings.Contains(rec.Body.String(), `"guests_removed":2`) {
		t.Fatalf("delete result: %s", rec.Body)
	}
	if s2.isAuthenticated(gina2) || s2.users["a1:guest-gina"] != nil || s2.users["a1:guest-una"] != nil {
		t.Fatal("guest session or account survived its inviter's delete")
	}
	if msg := revokedNotice(t, sink2, gina2, nil); msg == "" {
		t.Fatal("guest not told its session ended")
	}
	_ = gina
}

// A new account that later takes an inviter's name never inherits guests:
// an orphaned guest (its inviter missing, e.g. left by an older version or
// an import) is cut off, and removed at start-up and by the expiry sweep.
func TestOrphanedGuestIsCutOffAndRemoved(t *testing.T) {
	s, sink, h := identityServer(t)
	exp := time.Now().Add(time.Hour)
	s.users["a1:guest-orph"] = &UserAccount{Username: "guest-orph", AgencyID: "a1", Role: "user",
		Password: tv("guest-orph", "orphan-pw-1"), InvitedBy: "gone", GuestExpiresAt: &exp, LastLogin: "x"}
	if login(t, s, sink, udp(8301), "guest-orph", "a1", "orphan-pw-1") {
		t.Fatal("a guest whose inviter no longer exists signed in")
	}
	var list []map[string]interface{}
	json.Unmarshal(doReq(h, "GET", "/api/users", "a1admin", "").Body.Bytes(), &list)
	for _, u := range list {
		if u["username"] == "guest-orph" && u["disabled"] != true {
			t.Fatalf("orphan shown as enabled: %v", u)
		}
	}
	// Start-up removes it before anyone can take the inviter's name.
	s.mu.Lock()
	s.saveUsers()
	s.users = map[string]*UserAccount{}
	s.loadUsers()
	s.mu.Unlock()
	if s.users["a1:guest-orph"] != nil {
		t.Fatal("orphaned guest kept at start-up")
	}
	addUser(s, "a1", "gone", "gone-password-1")
	if n := len(s.invitedGuestsLocked(s.users["a1:gone"], time.Now())); n != 0 {
		t.Fatalf("a new account inherited %d guest(s)", n)
	}
	// The periodic sweep too.
	s.users["a1:guest-orph2"] = &UserAccount{Username: "guest-orph2", AgencyID: "a1", Role: "user",
		Password: tv("guest-orph2", "orphan-pw-2"), InvitedBy: "nobody", GuestExpiresAt: &exp}
	s.mu.Lock()
	s.removeExpiredInvitedGuests()
	s.mu.Unlock()
	if s.users["a1:guest-orph2"] != nil {
		t.Fatal("orphaned guest kept by the sweep")
	}
}

// An import brings a guest only together with its inviter.
func TestImportSkipsGuestWithoutInviter(t *testing.T) {
	src, sink, _, _, _, _ := guestSetup(t, 8401)
	_ = sink
	file := exportFile(t, src, "", false)
	// The inviter is skipped on the new server (its name is a former login
	// of another account there), so its guest has nobody to follow.
	dst, _ := migDest(t)
	dst.agencies["a1"] = &Agency{ID: "a1", Name: "A1", MaxUsers: 100}
	dev := &DeviceKey{ID: "d1", Hash: hashPassword("k")}
	dst.users["a1:other"] = &UserAccount{Username: "other", AgencyID: "a1", Password: verifierOn(dst, "other", "x"),
		Devices: []*DeviceKey{dev}, FormerLogins: []*FormerLogin{{Name: "alice", AgencyID: "a1", Devices: []string{"d1"}}}}
	p, _, err := openExport(file, migPass)
	if err != nil {
		t.Fatal(err)
	}
	dst.mu.Lock()
	plan, err := dst.planImportLocked(p, migrationOptions{CreateAgencies: true, IncludeGuests: true}, "", time.Now())
	dst.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range plan.Items {
		if it.Kind == "user" && it.Name == "guest-gina" && (it.Action != "skip" || !strings.Contains(it.Reason, "invited this guest")) {
			t.Fatalf("guest-gina: %+v", it)
		}
	}
	res := importFile(t, dst, file, migrationOptions{CreateAgencies: true, IncludeGuests: true}, "")
	_ = res
	if dst.users["a1:guest-gina"] != nil {
		t.Fatal("guest imported without its inviter")
	}
}

// serverTexts returns the text messages the server sent to addr (plain).
func serverTexts(sink *secSink, addr *net.UDPAddr) []string {
	var out []string
	for _, p := range sink.take(addr) {
		if len(p) > 1 && p[0] == PacketTypeText {
			if m, err := ParseTextPacket(p[1:]); err == nil && m.Sender == "Server" {
				out = append(out, m.Content)
			}
		}
	}
	return out
}

// A move to another agency with a rename: the phone signs in with its device
// key through the former login, but the callsign it joins as (its old name)
// can belong to another account in the new agency. The JOIN is refused (a
// phone never takes another account's identity) and the phone is told the
// name to use; the dashboard is warned at move time.
func TestMovedPhoneJoinRefusalNamesTheNewLogin(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "unit1", "unit1-password-1")
	addUser(s, "a2", "unit1", "other-password-11")
	_, key := enrollSecure(t, s, sink, 8501, "unit1", "a1")
	rec := doReq(h, "PUT", "/api/users/unit1?agency=a1", "super", `{"new_username":"unit1-a","new_agency_id":"a2"}`)
	mustCode(t, rec, 200, "move with rename")
	if !strings.Contains(rec.Body.String(), `"warning"`) || !strings.Contains(rec.Body.String(), "unit1-a") {
		t.Fatalf("no move-time warning: %s", rec.Body)
	}
	phone := udp(8502)
	ok, msg := loginWith(t, s, sink, phone, "unit1", "a1", key)
	// (No "|login=" hint: the key has no verifier for the new name.)
	if !ok || strings.Contains(msg, "login=") {
		t.Fatalf("former login sign-in: %v %q", ok, msg)
	}
	sink.take(phone)
	join(s, phone, "unit1", 0)
	if c := s.clients["a2:unit1"]; c != nil && c.Account == "a2:unit1-a" {
		t.Fatal("the moved phone took another account's callsign")
	}
	texts := serverTexts(sink, phone)
	if len(texts) != 1 || !strings.Contains(texts[0], `"unit1-a"`) {
		t.Fatalf("refusal does not name the account's login: %q", texts)
	}
	// Under the account's current name it joins.
	join(s, phone, "unit1-a", 0)
	if c := s.clients["a2:unit1-a"]; c == nil || c.Account != "a2:unit1-a" {
		t.Fatal("moved phone cannot join under its current name")
	}
	// No callsign warning when the old name is free in the new agency
	// (only the one about the password, made for the old name).
	addUser(s, "a1", "unit2", "unit2-password-1")
	rec = doReq(h, "PUT", "/api/users/unit2?agency=a1", "super", `{"new_username":"unit2-a","new_agency_id":"a2"}`)
	mustCode(t, rec, 200, "move, old name free")
	if strings.Contains(rec.Body.String(), "another account") || !strings.Contains(rec.Body.String(), "set a new password") {
		t.Fatalf("warnings: %s", rec.Body)
	}
}

// planFor runs the import preview on dst for file.
func planFor(t *testing.T, dst *Server, file []byte, opt migrationOptions, importer string) (*migrationPlan, error) {
	t.Helper()
	p, _, err := openExport(file, migPass)
	if err != nil {
		t.Fatal(err)
	}
	dst.mu.RLock()
	defer dst.mu.RUnlock()
	return dst.planImportLocked(p, opt, importer, time.Now())
}

// An import with Replace never disables the importer's own account, and never
// leaves no super admin who can sign in with a password. Before, the "your
// own account" skip compared the phone account's key ("a1:root") with the
// importer's dashboard key (":root"), and nothing counted the super admins.
func TestImportCannotLockOutTheImporter(t *testing.T) {
	// The source: root's phone account there is disabled.
	src, _, _ := identityServer(t)
	src.users["a1:root"] = &UserAccount{Username: "root", AgencyID: "a1", Role: "super_admin", Password: tv("root", "x"),
		Disabled: &AccountDisabled{At: time.Now().UTC().Format(time.RFC3339), By: "someone"}}
	file := exportFile(t, src, "", false)

	// The importer is root on the destination, with a phone account in a1.
	dst, _ := migDest(t)
	dst.agencies["a1"] = &Agency{ID: "a1", Name: "A1", MaxUsers: 100}
	dst.users["a1:root"] = &UserAccount{Username: "root", AgencyID: "a1", Role: "super_admin", Password: verifierOn(dst, "root", "root-pw")}
	dst.webAdmins[":root"] = &WebAdmin{Username: "root", Role: "super_admin", PasswordHash: hashPassword("root-dash-pw"), PhoneAccount: "a1:root"}
	opt := migrationOptions{CreateAgencies: true, Replace: true}
	plan, err := planFor(t, dst, file, opt, ":root")
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range plan.Items {
		if it.Kind == "user" && it.Name == "root" && (it.Action != "skip" || !strings.Contains(it.Reason, "your own account")) {
			t.Fatalf("own phone account: %+v", it)
		}
	}
	importFile(t, dst, file, opt, ":root")
	dst.mu.RLock()
	locked := dst.accountDisabledLocked(":root")
	dst.mu.RUnlock()
	if locked || dst.users["a1:root"].Disabled != nil {
		t.Fatal("the import disabled the importer's own account")
	}

	// The last super admin who signs in with a password (boss) would be
	// disabled by the file, while the importer signs in through SSO.
	src.users["a1:boss"] = &UserAccount{Username: "boss", AgencyID: "a1", Role: "super_admin", Password: tv("boss", "x"),
		Disabled: &AccountDisabled{At: time.Now().UTC().Format(time.RFC3339)}}
	file = exportFile(t, src, "", false)
	dst2, _ := migDest(t)
	delete(dst2.webAdmins, ":admin")
	dst2.agencies["a1"] = &Agency{ID: "a1", Name: "A1", MaxUsers: 100}
	dst2.users["a1:boss"] = &UserAccount{Username: "boss", AgencyID: "a1", Role: "super_admin", Password: verifierOn(dst2, "boss", "boss-pw")}
	dst2.webAdmins[":boss"] = &WebAdmin{Username: "boss", Role: "super_admin", PasswordHash: hashPassword("boss-dash-pw"), PhoneAccount: "a1:boss"}
	dst2.webAdmins[":sso"] = &WebAdmin{Username: "sso", Role: "super_admin", SSO: true, Subject: "s-1", PasswordHash: "sso:x"}
	if _, err := planFor(t, dst2, file, opt, ":sso"); err == nil || !strings.Contains(err.Error(), "super admin") {
		t.Fatalf("plan that leaves no super admin: %v", err)
	}
	p, _, _ := openExport(file, migPass)
	if _, _, err := dst2.applyImport(p, opt, ":sso", "sso"); err == nil {
		t.Fatal("import that leaves no super admin was applied")
	}
	if dst2.users["a1:boss"].Disabled != nil {
		t.Fatal("boss disabled")
	}
	// Without Replace nothing changes and the import goes through.
	if _, err := planFor(t, dst2, file, migrationOptions{CreateAgencies: true}, ":sso"); err != nil {
		t.Fatalf("plain import refused: %v", err)
	}
}

// A dashboard login keeps a disabled record only where it can be managed (a
// dispatch-only login), and Enable clears one left on a login whose state
// belongs on its phone account.
func TestDisabledDashboardRecordIsManageable(t *testing.T) {
	stamp := &AccountDisabled{At: time.Now().UTC().Format(time.RFC3339), By: "x"}
	for _, role := range []string{"agency_admin", "super_admin"} {
		w, err := checkImportWebAdmin(&WebAdmin{Username: "a", Role: role, AgencyID: map[bool]string{true: "a1"}[role == "agency_admin"],
			PasswordHash: hashPassword("x"), Disabled: stamp})
		if err != nil || w.Disabled != nil {
			t.Fatalf("%s: imported with a disabled record nobody can clear: %+v %v", role, w, err)
		}
	}
	w, err := checkImportWebAdmin(&WebAdmin{Username: "d", Role: "dispatch", AgencyID: "a1", PasswordHash: hashPassword("x"), Disabled: stamp})
	if err != nil || w.Disabled == nil {
		t.Fatalf("dispatch: %+v %v", w, err)
	}
	if _, err := checkImportWebAdmin(&WebAdmin{Username: "d", Role: "dispatch", AgencyID: "a1", PasswordHash: hashPassword("x"),
		Disabled: &AccountDisabled{At: "yesterday"}}); err == nil {
		t.Fatal("an invalid disabled record was accepted")
	}

	// A stale record on a login whose phone account is enabled: Enable
	// clears it (before, Enable answered "already enabled" and the login
	// stayed refused).
	s, _, h := identityServer(t)
	addUser(s, "a1", "ann", "ann-password-11")
	s.users["a1:ann"].Role = "admin"
	s.webAdmins["a1:ann"] = &WebAdmin{Username: "ann", Role: "agency_admin", AgencyID: "a1", PasswordHash: hashPassword("ann-dash-pw-1"), Disabled: stamp}
	if c := dashLogin(h, "ann", "a1", "ann-dash-pw-1"); c == 200 {
		t.Fatal("control: the stale record refuses the login")
	}
	rec := doReq(h, "POST", "/api/users/ann/enable?agency=a1", "super", "")
	mustCode(t, rec, 200, "enable")
	if s.webAdmins["a1:ann"].Disabled != nil {
		t.Fatalf("stale disabled record kept: %s", rec.Body)
	}
	if c := dashLogin(h, "ann", "a1", "ann-dash-pw-1"); c != 200 {
		t.Fatalf("dashboard login after Enable: %d", c)
	}
}

// Single sign-on cannot bring a disabled person back by any re-keying. The
// provider decides the login's agency and name (its groups and username):
// when they change, the old SSO login is dropped and a new one made. Before,
// only WebAdmin.Disabled of the old logins was read, while the state of an
// SSO login that shares its key with a phone account lives on that account,
// so a group change let a disabled person straight back in.
func TestOIDCDisabledSurvivesRekey(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	s.webAdmins[":root"] = &WebAdmin{Username: "root", Role: "super_admin", PasswordHash: hashPassword("root-password-1")}
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "admin", Password: tv("jdoe", "x")}
	if sessionCookie(ssoLogin(t, s, f, "meshrelay-fire-admins")) == "" || s.webAdmins["fire:jdoe"] == nil || !s.webAdmins["fire:jdoe"].SSO {
		t.Fatal("control: first SSO sign-in")
	}
	root := disableRequest{agencyID: "fire", username: "jdoe", callerKey: ":root", callerName: "root", callerSuper: true}
	if _, err := s.SetAccountDisabled(root, true, "left"); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"meshrelay-fire-admins", "meshrelay-ems-admins", "meshrelay-ems-dispatch", "meshrelay-super-admins"} {
		if sessionCookie(ssoLogin(t, s, f, g)) != "" {
			t.Fatalf("disabled person signed in through SSO with group %s", g)
		}
	}
	if s.webAdmins["fire:jdoe"] == nil {
		t.Fatal("the disabled SSO login was dropped by a refused sign-in")
	}
	// Enabled again: the group change works as before (one SSO login).
	root2 := root
	if _, err := s.SetAccountDisabled(root2, false, ""); err != nil {
		t.Fatal(err)
	}
	if sessionCookie(ssoLogin(t, s, f, "meshrelay-ems-admins")) == "" || s.webAdmins["fire:jdoe"] != nil || s.webAdmins["ems:jdoe"] == nil {
		t.Fatal("group change after enable")
	}
}

// The variant: an SSO super admin (stored ":name") is the person whose
// super-admin phone account has that name; disabling that phone account
// ends the SSO dashboard sessions and refuses its sign-in.
func TestOIDCSuperAdminFollowsPhoneAccount(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	s.webAdmins[":root"] = &WebAdmin{Username: "root", Role: "super_admin", PasswordHash: hashPassword("root-password-1")}
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "super_admin", Password: tv("jdoe", "x")}
	rec := ssoLogin(t, s, f, "meshrelay-super-admins")
	tok := sessionCookie(rec)
	if tok == "" || s.webAdmins[":jdoe"] == nil {
		t.Fatal("control: SSO super admin sign-in")
	}
	req := disableRequest{agencyID: "fire", username: "jdoe", callerKey: ":root", callerName: "root", callerSuper: true}
	if _, err := s.SetAccountDisabled(req, true, ""); err != nil {
		t.Fatal(err)
	}
	if s.sessionFor(tok) != nil {
		t.Fatal("SSO super admin session survived the disable of its phone account")
	}
	if sessionCookie(ssoLogin(t, s, f, "meshrelay-super-admins")) != "" {
		t.Fatal("SSO super admin signed in while its phone account is disabled")
	}
	// It cannot disable its own phone account from that SSO session either.
	if _, err := s.SetAccountDisabled(req, false, ""); err != nil {
		t.Fatal(err)
	}
	tok = sessionCookie(ssoLogin(t, s, f, "meshrelay-super-admins"))
	self := disableRequest{agencyID: "fire", username: "jdoe", callerKey: ":jdoe", callerName: "jdoe", callerSuper: true}
	if _, err := s.SetAccountDisabled(self, true, ""); err != errDisableSelf {
		t.Fatalf("SSO super admin disabling its own phone account: %v", err)
	}
	_ = tok
}

// The Users list says which entry is the caller's own account ("self"): the
// dashboard compared the username only, so a super admin got no
// Disable/Enable button for anyone sharing its username in any agency.
func TestUsersListMarksSelf(t *testing.T) {
	s, _, h := identityServer(t)
	addUser(s, "a2", "root", "other-root-pw-1") // another person, same name
	if _, err := s.AddUser("boss", "", "boss-password-1", "a1", "super_admin"); err != nil {
		t.Fatal(err)
	}
	reloadWebAdmins(t, s)                           // boss's dashboard login is now ":boss"
	s.webAdmins[":boss"].MustChangePassword = false // as after boss's first sign-in
	addTestSession(s, "bosssess", "boss", "super_admin", "")
	self := func(token string) map[string]bool {
		var list []map[string]interface{}
		json.Unmarshal(doReq(h, "GET", "/api/users", token, "").Body.Bytes(), &list)
		out := map[string]bool{}
		for _, u := range list {
			out[u["agency_id"].(string)+":"+u["username"].(string)] = u["self"] == true
		}
		return out
	}
	if m := self("super"); m["a2:root"] || m["a1:boss"] || m["a1:chief"] {
		t.Fatalf("root: %v", m)
	}
	if m := self("bosssess"); !m["a1:boss"] || m["a2:root"] {
		t.Fatalf("boss: %v", m)
	}
	if m := self("a1admin"); !m["a1:chief"] {
		t.Fatalf("chief: %v", m)
	}
}

// The sign-in hint "|login=<name>|agency=<id>" is split on '|' and '=' by
// the apps. New and renamed login names may not contain them; an existing
// account that already does keeps working, and gets no hint.
func TestLoginNamesKeepTheReplyFormat(t *testing.T) {
	s, sink, h := identityServer(t)
	for _, name := range []string{"a|b", "a=b"} {
		mustCode(t, doReq(h, "POST", "/api/users", "super", `{"username":"`+name+`","password":"another-password-1","agency_id":"a1"}`), http.StatusBadRequest, "create "+name)
		mustCode(t, doReq(h, "POST", "/api/users", "super", `{"username":"`+name+`","password":"another-password-1","agency_id":"a1","role":"dispatch"}`), http.StatusBadRequest, "dispatch "+name)
	}
	addUser(s, "a1", "carl", "carl-password-11")
	mustCode(t, doReq(h, "PUT", "/api/users/carl?agency=a1", "super", `{"new_username":"c|arl"}`), http.StatusBadRequest, "rename to c|arl")

	// An existing account named "x|y" (made by an older version) that was
	// renamed from "x": its phone signs in through the former login, with
	// no hint that could be misread.
	s.users["a1:x|y"] = &UserAccount{Username: "x|y", AgencyID: "a1", Role: "user", Password: tv("x|y", "xy-password-11"),
		Devices:      []*DeviceKey{{ID: "d1", Verifiers: []*Verifier{tv("x", "devkey-secret-1")}}},
		FormerLogins: []*FormerLogin{{Name: "x", AgencyID: "a1", Devices: []string{"d1"}}}}
	ok, msg := loginWith(t, s, sink, udp(8601), "x", "a1", "devkey-secret-1")
	if !ok || strings.Contains(msg, "login=") {
		t.Fatalf("former login of a name with '|': %v %q", ok, msg)
	}
	if !login(t, s, sink, udp(8602), "x|y", "a1", "xy-password-11") {
		t.Fatal("an existing account whose name has '|' stopped signing in")
	}
	// Editing such an account without renaming it still works.
	mustCode(t, doReq(h, "PUT", "/api/users/x%7Cy?agency=a1", "super", `{"name":"X Y"}`), 200, "edit x|y")
}

// More of the same class (a super admin's dashboard login keyed "agency:name"
// in memory but ":name" from the file): a password reset after a restart
// missed the dashboard login, and two super admins of the same name in two
// agencies were two logins until a restart, when one replaced the other.
func TestSuperAdminLoginKeyIsTheSameBeforeAndAfterRestart(t *testing.T) {
	s, _, h := identityServer(t)
	if _, err := s.AddUser("boss", "", "boss-password-1", "a1", "super_admin"); err != nil {
		t.Fatal(err)
	}
	if s.webAdmins[":boss"] == nil || s.webAdmins["a1:boss"] != nil {
		t.Fatalf("super admin login key: %v", s.webAdmins)
	}
	if _, err := s.AddUser("boss", "", "boss-password-2", "a2", "super_admin"); err == nil {
		t.Fatal("a second super admin with the same name: its dashboard login would replace the first at the next restart")
	}
	addUser(s, "a2", "boss", "plain-boss-pw-1")
	if code := doReq(h, "PUT", "/api/users/boss/role?agency=a2", "super", `{"role":"super_admin","password":"dash-password-22"}`).Code; code != http.StatusConflict {
		t.Fatalf("promoted a second super admin of the same name: %d", code)
	}
	reloadWebAdmins(t, s)
	mustCode(t, doReq(h, "PUT", "/api/users/boss/password?agency=a1", "super", `{"password":"reset-password-1"}`), 200, "reset")
	if c := dashLogin(h, "boss", "", "reset-password-1"); c != 200 {
		t.Fatalf("dashboard password not reset after a restart: %d", c)
	}
	// Typing the phone account's agency at the login page works too (it
	// did before a restart, when the login was keyed "a1:boss").
	if c := dashLogin(h, "boss", "a1", "reset-password-1"); c != 200 {
		t.Fatalf("super admin login with its phone account's agency: %d", c)
	}
	if c := dashLogin(h, "boss", "a2", "reset-password-1"); c == 200 {
		t.Fatal("super admin login through another agency's account of the same name")
	}
}

// An import that replaces an inviter under another letter case ("Alice"
// here, "alice" in the file) re-keys it: its guests on this server follow
// (before, they were left pointing at the old key, with nobody responsible).
func TestImportCaseRekeyKeepsGuests(t *testing.T) {
	src, _, _ := identityServer(t)
	addUser(src, "a1", "alice", "alice-password-1")
	file := exportFile(t, src, "", false)

	dst, dsink := migDest(t)
	dst.agencies["a1"] = &Agency{ID: "a1", Name: "A1", MaxUsers: 100}
	dst.users["a1:Alice"] = &UserAccount{Username: "Alice", AgencyID: "a1", Role: "user", Password: verifierOn(dst, "Alice", "x")}
	exp := time.Now().Add(time.Hour)
	dst.users["a1:guest-g"] = &UserAccount{Username: "guest-g", AgencyID: "a1", Role: "user", Password: verifierOn(dst, "guest-g", "guest-pw-11"),
		InvitedBy: "Alice", GuestExpiresAt: &exp, LastLogin: "x"}
	importFile(t, dst, file, migrationOptions{CreateAgencies: true, Replace: true}, "")
	if dst.users["a1:alice"] == nil || dst.users["a1:Alice"] != nil {
		t.Fatal("control: replaced under the file's spelling")
	}
	if g := dst.users["a1:guest-g"]; g == nil || g.InvitedBy != "alice" {
		t.Fatalf("guest after the re-key: %+v", g)
	}
	if !login(t, dst, dsink, udp(8701), "guest-g", "a1", "guest-pw-11") {
		t.Fatal("guest of a re-keyed inviter cut off")
	}
}

// An SSO login is linked to the phone account at its own key. A rename (or
// move) of that phone account here, or a change of the person's groups at
// the provider, re-keys one side: the link must survive, or a disabled
// person signs in through SSO again.
func TestOIDCLinkSurvivesRenameAndGroupChange(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	h := s.webHandler()
	s.webAdmins[":root"] = &WebAdmin{Username: "root", Role: "super_admin", PasswordHash: hashPassword("root-password-1")}
	addTestSession(s, "rootsess", "root", "super_admin", "")
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "admin", Password: tv("jdoe", "x")}
	if sessionCookie(ssoLogin(t, s, f, "meshrelay-fire-admins")) == "" {
		t.Fatal("control: first SSO sign-in")
	}
	// Renamed here; the provider still says "jdoe".
	mustCode(t, doReq(h, "PUT", "/api/users/jdoe?agency=fire", "rootsess", `{"new_username":"jdoe2"}`), 200, "rename")
	root := disableRequest{agencyID: "fire", username: "jdoe2", callerKey: ":root", callerName: "root", callerSuper: true}
	if _, err := s.SetAccountDisabled(root, true, ""); err != nil {
		t.Fatal(err)
	}
	if sessionCookie(ssoLogin(t, s, f, "meshrelay-fire-admins")) != "" {
		t.Fatal("a renamed, disabled account signed in through SSO under its old name")
	}
	// Enabled; the person signs in (now under the provider's group ems),
	// then is disabled again: the link was carried to the new SSO login.
	if _, err := s.SetAccountDisabled(root, false, ""); err != nil {
		t.Fatal(err)
	}
	tok := sessionCookie(ssoLogin(t, s, f, "meshrelay-ems-admins"))
	if tok == "" {
		t.Fatal("enabled person refused")
	}
	if _, err := s.SetAccountDisabled(root, true, ""); err != nil {
		t.Fatal(err)
	}
	if s.sessionFor(tok) != nil {
		t.Fatal("SSO session survived the disable after a group change")
	}
	if sessionCookie(ssoLogin(t, s, f, "meshrelay-ems-admins")) != "" || sessionCookie(ssoLogin(t, s, f, "meshrelay-fire-admins")) != "" {
		t.Fatal("disabled person signed in through SSO after the link was carried")
	}
}

// A stored link to a deleted phone account does not attach to a new account
// later created under the same key.
func TestDeletedPhoneAccountLinkIsDropped(t *testing.T) {
	s, _, h := identityServer(t)
	addUser(s, "a1", "jdoe2", "jdoe-password-11")
	s.webAdmins["a1:jdoe"] = &WebAdmin{Username: "jdoe", Role: "agency_admin", AgencyID: "a1", SSO: true, Subject: "u-1",
		PasswordHash: "sso:x", PhoneAccount: "a1:jdoe2"}
	mustCode(t, doReq(h, "DELETE", "/api/users/jdoe2?agency=a1", "super", ""), 200, "delete")
	if s.webAdmins["a1:jdoe"].PhoneAccount != "" {
		t.Fatal("link to a deleted account kept")
	}
	addUser(s, "a1", "jdoe2", "someone-else-pw-1")
	mustCode(t, doReq(h, "POST", "/api/users/jdoe2/disable?agency=a1", "super", ""), 200, "disable the newcomer")
	s.mu.RLock()
	cut := s.accountDisabledLocked("a1:jdoe")
	s.mu.RUnlock()
	if cut {
		t.Fatal("the SSO login was cut off by an unrelated new account")
	}
}
