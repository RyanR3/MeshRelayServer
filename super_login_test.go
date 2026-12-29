// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A super admin password login with no phone account, and a phone account
// that happens to have its name: two people until something links them
// (identity.go, superPasswordLoginOfOtherLocked).

const bossOldPw = "boss-old-password-1"

// bossServer: the login ":boss" (not linked), signed in with session "bs",
// and the phone account a1:boss with role user.
func bossServer(t *testing.T) *Server {
	t.Helper()
	s, _, _ := identityServer(t)
	bh, err := hashPasswordSecure(bossOldPw)
	if err != nil {
		t.Fatal(err)
	}
	s.webAdmins[":boss"] = &WebAdmin{Username: "boss", Role: "super_admin", PasswordHash: bh}
	addTestSession(s, "bs", "boss", "super_admin", "")
	addUser(s, "a1", "boss", "boss-phone-pw-1")
	return s
}

// wantBossKept: the login, its session and its password are as they were.
func wantBossKept(t *testing.T, what string, s *Server, before WebAdmin) {
	t.Helper()
	a := s.webAdmins[":boss"]
	if a == nil || a.PasswordHash != before.PasswordHash || a.Role != "super_admin" || a.PhoneAccount != before.PhoneAccount ||
		a.AgencyID != "" || a.MustChangePassword != before.MustChangePassword {
		t.Fatalf("%s: the login changed: %+v", what, a)
	}
	if s.webSessions["bs"] == nil {
		t.Fatalf("%s: the login's session ended", what)
	}
	if c := dashLogin(s.webHandler(), "boss", "", bossOldPw); c != 200 {
		t.Fatalf("%s: the old password no longer signs in: %d", what, c)
	}
}

func TestRaiseNextToAnothersSuperLogin(t *testing.T) {
	const newPw = "chosen-password-22"
	body := `{"role":"super_admin","password":"` + newPw + `"}`
	raise := func(s *Server, name, body string) (int, string) {
		rec := doReq(s.webHandler(), "PUT", "/api/users/"+name+"/role?agency=a1", "super", body)
		return rec.Code, rec.Body.String()
	}
	refused := func(t *testing.T, s *Server, name, body, wantRole string) string {
		t.Helper()
		before := *s.webAdmins[":boss"]
		own := s.webAdmins["a1:"+name]
		code, msg := raise(s, name, body)
		if code != 409 || !strings.Contains(msg, "already exists") || !strings.Contains(msg, "Rename the account") {
			t.Fatalf("raise: %d %s", code, msg)
		}
		u := s.users["a1:"+name]
		if u.Role != wantRole || s.webAdmins["a1:"+name] != own || u.Password == nil {
			t.Fatalf("the phone account changed: %+v", u)
		}
		wantBossKept(t, "raise", s, before)
		if c := dashLogin(s.webHandler(), "boss", "", newPw); c == 200 {
			t.Fatal("the new password opens the other login")
		}
		reloadWebAdmins(t, s)
		if a := s.webAdmins[":boss"]; a == nil || a.PhoneAccount != before.PhoneAccount || a.PasswordHash != before.PasswordHash {
			t.Fatalf("after a restart: %+v", a)
		}
		return msg
	}
	t.Run("user", func(t *testing.T) {
		s := bossServer(t)
		refused(t, s, "boss", body, "user")
		refused(t, s, "boss", `{"role":"super_admin"}`, "user") // before a password is asked for
	})
	t.Run("another letter case", func(t *testing.T) {
		s := bossServer(t)
		addUser(s, "a1", "BOSS", "boss-phone-pw-2")
		refused(t, s, "BOSS", body, "user")
	})
	t.Run("an admin with a password login", func(t *testing.T) {
		s := bossServer(t)
		if code, msg := raise(s, "boss", `{"role":"admin","password":"agency-admin-pw-1"}`); code != 200 {
			t.Fatalf("raise to Admin: %d %s", code, msg)
		}
		wantBossKept(t, "raise to Admin", s, WebAdmin{PasswordHash: s.webAdmins[":boss"].PasswordHash})
		refused(t, s, "boss", `{"role":"super_admin"}`, "admin")
		if c := dashLogin(s.webHandler(), "boss", "a1", "agency-admin-pw-1"); c != 200 {
			t.Fatalf("the account's own admin login: %d", c)
		}
	})
	t.Run("a login of another account", func(t *testing.T) {
		s := bossServer(t)
		addUser(s, "a2", "boss", "boss-phone-pw-3")
		s.users["a2:boss"].Role = "super_admin"
		s.webAdmins[":boss"].PhoneAccount = "a2:boss"
		if msg := refused(t, s, "boss", body, "user"); !strings.Contains(msg, "a2:boss") {
			t.Fatalf("does not say whose: %s", msg)
		}
	})
	t.Run("after a rename", func(t *testing.T) {
		s := bossServer(t)
		mustCode(t, doReq(s.webHandler(), "PUT", "/api/users/boss?agency=a1", "super", `{"new_username":"boss2"}`), 200, "rename")
		if code, msg := raise(s, "boss2", body); code != 200 {
			t.Fatalf("raise: %d %s", code, msg)
		}
		if a := s.webAdmins[":boss2"]; a == nil || a.PhoneAccount != "a1:boss2" {
			t.Fatalf("own login: %+v", a)
		}
		wantBossKept(t, "raise of another name", s, *s.webAdmins[":boss"])
	})
}

// A login that is the account's own goes on as before: linked, and saved
// before links existed (the only super admin account of that name).
func TestRaiseOwnSuperLoginAsBefore(t *testing.T) {
	for _, link := range []string{"a1:boss", ""} {
		s := bossServer(t)
		s.users["a1:boss"].Role = "super_admin"
		s.webAdmins[":boss"].PhoneAccount = link
		h := s.webHandler()
		mustCode(t, doReq(h, "PUT", "/api/users/boss/role?agency=a1", "super", `{"role":"super_admin"}`), 200, "same role again")
		if a := s.webAdmins[":boss"]; a == nil || a.PhoneAccount != "a1:boss" {
			t.Fatalf("link %q: %+v", link, a)
		}
		if c := dashLogin(h, "boss", "", bossOldPw); c != 200 {
			t.Fatalf("link %q: password: %d", link, c)
		}
		mustCode(t, doReq(h, "PUT", "/api/users/boss/role?agency=a1", "super", `{"role":"user"}`), 200, "back to user")
		if s.webAdmins[":boss"] != nil {
			t.Fatalf("link %q: login kept after the demotion", link)
		}
	}
}

func TestAddUserNextToAnothersLogin(t *testing.T) {
	s := bossServer(t)
	h := s.webHandler()
	before := *s.webAdmins[":boss"]
	add := func(agency, name, role string) int {
		return doReq(h, "POST", "/api/users", "super",
			`{"username":"`+name+`","password":"added-password-1","agency_id":"`+agency+`","role":"`+role+`"}`).Code
	}
	if c := add("a2", "boss", "super_admin"); c != 409 || s.users["a2:boss"] != nil {
		t.Fatalf("add a super admin: %d", c)
	}
	if c := add("a2", "boss", "admin"); c != 200 {
		t.Fatalf("add an agency admin (a login of its own): %d", c)
	}
	wantBossKept(t, "add", s, before)

	// An agency's login is not written over by a new admin of its name,
	// also when it was made after the page's own check.
	mustCode(t, doReq(h, "POST", "/api/users", "super", `{"username":"desk","password":"desk-password-11","agency_id":"a2","role":"dispatch"}`), 200, "dispatch login")
	desk := *s.webAdmins["a2:desk"]
	if c := add("a2", "desk", "admin"); c != 409 {
		t.Fatalf("add over a dispatch login: %d", c)
	}
	for _, name := range []string{"desk", "Desk"} {
		if _, err := s.AddUser(name, "", "added-password-1", "a2", "admin"); err == nil || s.users["a2:"+name] != nil {
			t.Fatalf("AddUser %s wrote over a dispatch login: %v", name, err)
		}
	}
	if a := s.webAdmins["a2:desk"]; a.PasswordHash != desk.PasswordHash || a.Role != "dispatch" {
		t.Fatalf("dispatch login changed: %+v", a)
	}
}

func TestRenameOntoAnothersSuperLogin(t *testing.T) {
	s := bossServer(t)
	h := s.webHandler()
	delete(s.users, "a1:boss")
	before := *s.webAdmins[":boss"]
	rename := func(name, to string, agency string) int {
		return doReq(h, "PUT", "/api/users/"+name+"?agency=a1", "super", `{"new_username":"`+to+`","new_agency_id":"`+agency+`"}`).Code
	}
	// A super admin without a password login of its own (single sign-on, or
	// none), and one with.
	addUser(s, "a1", "ann", "ann-password-11")
	s.users["a1:ann"].Role = "super_admin"
	if _, err := s.AddUser("bea", "", "bea-password-11", "a1", "super_admin"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ann", "bea"} {
		for _, to := range []string{"boss", "Boss"} {
			if c := rename(name, to, "a1"); c != 409 || s.users["a1:"+name] == nil || s.users["a1:"+to] != nil {
				t.Fatalf("rename %s to %s: %d", name, to, c)
			}
		}
	}
	wantBossKept(t, "rename", s, before)
	// Another name is free, and a plain user may have the name: the login
	// is not theirs, and raising them is refused.
	if c := rename("ann", "ann2", "a1"); c != 200 {
		t.Fatalf("rename to a free name: %d", c)
	}
	addUser(s, "a1", "carl", "carl-password-11")
	if c := rename("carl", "boss", "a1"); c != 200 {
		t.Fatalf("a plain user: %d", c)
	}
	mustCode(t, doReq(h, "PUT", "/api/users/boss/role?agency=a1", "super", `{"role":"super_admin","password":"chosen-password-22"}`), 409, "raise after the rename")
	wantBossKept(t, "a plain user renamed", s, before)
}

func TestImportNextToAnothersSuperLogin(t *testing.T) {
	src := migSource(t)
	if _, err := src.s.AddUser("admin", "", "source-admin-pw-1", "a1", "super_admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := src.s.AddUser("boss", "", "source-boss-pw-1", "a1", "super_admin"); err != nil {
		t.Fatal(err)
	}
	file := exportFile(t, src.s, "", false)
	dest := func() (*Server, string) {
		dst, _ := migDest(t)
		bh, _ := hashPasswordSecure(bossOldPw)
		dst.webAdmins[":boss"] = &WebAdmin{Username: "boss", Role: "super_admin", PasswordHash: bh}
		return dst, bh
	}

	// Phones only, and without "replace": the logins here stay, and the
	// file's accounts of their names do not become theirs.
	for _, opt := range []migrationOptions{{CreateAgencies: true}, allOn} {
		dst, bh := dest()
		plan := previewOf(t, dst, file, opt)
		importFile(t, dst, file, opt, ":admin")
		for _, n := range []string{"boss", "admin"} {
			if dst.users["a1:"+n] != nil {
				t.Fatalf("%s imported next to somebody else's login", n)
			}
		}
		if dst.users["a1:medic"] == nil {
			t.Fatal("the others were not imported")
		}
		if a := dst.webAdmins[":boss"]; a.PasswordHash != bh || a.PhoneAccount != "" {
			t.Fatalf("login changed: %+v", a)
		}
		if !strings.Contains(plan, "not linked to this account") {
			t.Fatalf("the preview does not say why: %s", plan)
		}
	}

	// "Replace" brings the login too: both are the file's, linked.
	dst, bh := dest()
	opt := allOn
	opt.Replace = true
	importFile(t, dst, file, opt, ":admin")
	if a := dst.webAdmins[":boss"]; dst.users["a1:boss"] == nil || a.PasswordHash == bh || a.PhoneAccount != "a1:boss" {
		t.Fatalf("replace: %+v", a)
	}
	if dst.users["a1:admin"] != nil {
		t.Fatal("the importer's own login is never replaced, so its name's account stays out")
	}

	// A login linked to the account it replaces is no conflict.
	dst, _ = dest()
	importFile(t, dst, exportFile(t, src.s, "", false), migrationOptions{CreateAgencies: true}, ":admin")
	addUser(dst, "a1", "boss", "boss-phone-pw-1")
	own := dst.users["a1:boss"].Password
	dst.users["a1:boss"].Role = "super_admin"
	dst.webAdmins[":boss"].PhoneAccount = "a1:boss"
	importFile(t, dst, file, migrationOptions{Replace: true}, ":admin")
	if u := dst.users["a1:boss"]; u == nil || sameVerifier(u.Password, own) {
		t.Fatal("the account's own replacement was skipped")
	}
}

func previewOf(t *testing.T, s *Server, file []byte, opt migrationOptions) string {
	t.Helper()
	p, _, err := openExport(file, migPass)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	plan, err := s.planImportLocked(p, opt, ":admin", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(plan.Items)
	return string(b)
}
