// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// S-D5: a damaged users.json used to start the server with no users, and the
// next save replaced it with no copy kept. Now a copy is kept (0600), saves
// are refused until a super admin confirms, a restart does not make a second
// copy, and a notice is shown.
func TestSD5DamagedUsersFileKeptAndNotOverwritten(t *testing.T) {
	dir := t.TempDir()
	s := &Server{config: &Config{UsersFile: filepath.Join(dir, "users.json"), AgenciesFile: filepath.Join(dir, "agencies.json")},
		users: map[string]*UserAccount{}, agencies: map[string]*Agency{}}
	defer unblockWrites(s.config.UsersFile)
	defer unblockWrites(s.config.AgenciesFile)
	damaged := `[{"username": "alice", "agency_id": "a1", `
	os.WriteFile(s.config.UsersFile, []byte(damaged), 0o600)
	s.loadUsers()

	m, _ := filepath.Glob(s.config.UsersFile + ".damaged-*")
	if len(m) != 1 {
		t.Fatalf("copies: %v", m)
	}
	if fi, _ := os.Stat(m[0]); fi.Mode().Perm() != 0o600 {
		t.Fatalf("copy mode %v", fi.Mode())
	}
	// A user created in the dashboard: not saved over the damaged file.
	s.users[userKey("a1", "bob")] = &UserAccount{Username: "bob", AgencyID: "a1"}
	if err := s.saveUsers(); err == nil || !strings.Contains(err.Error(), "not written over") {
		t.Fatalf("save over a damaged file: %v", err)
	}
	if b, _ := os.ReadFile(s.config.UsersFile); string(b) != damaged {
		t.Fatal("damaged users.json was overwritten")
	}
	// The notice, with its action.
	n := s.damagedStoreNotices()
	if len(n) != 1 || n[0].Action != "replace_damaged_file" || n[0].File != "users" || !strings.Contains(n[0].Text, m[0]) {
		t.Fatalf("notice: %+v", n)
	}
	// A restart does not make another copy.
	unblockWrites(s.config.UsersFile)
	s.loadUsers()
	if m2, _ := filepath.Glob(s.config.UsersFile + ".damaged-*"); len(m2) != 1 {
		t.Fatalf("copies after restart: %v", m2)
	}
	// Confirmation: typed, then saves work and the copy stays.
	post := func(body string) int {
		w := httptest.NewRecorder()
		s.handleReplaceDamagedFile(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return w.Code
	}
	if c := post(`{"file":"users","confirm":"no"}`); c != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d", c)
	}
	if c := post(`{"file":"users","confirm":"REPLACE"}`); c != http.StatusOK {
		t.Fatalf("confirmed: %d", c)
	}
	if err := s.saveUsers(); err != nil {
		t.Fatalf("save after confirmation: %v", err)
	}
	if _, err := os.Stat(m[0]); err != nil {
		t.Fatal("copy removed")
	}

	// Agencies: damaged file, no "first start" migration over it.
	os.WriteFile(s.config.AgenciesFile, []byte(`{not json`), 0o600)
	s.loadAgencies()
	s.migrateToAgencies()
	if b, _ := os.ReadFile(s.config.AgenciesFile); string(b) != `{not json` {
		t.Fatal("damaged agencies.json was overwritten by the migration")
	}
	if len(s.agencies) != 0 {
		t.Fatal("default agency made although agencies.json could not be read")
	}

	// An empty users.json is an empty list, not damage.
	empty := filepath.Join(dir, "empty.json")
	os.WriteFile(empty, nil, 0o600)
	s2 := &Server{config: &Config{UsersFile: empty}, users: map[string]*UserAccount{}}
	s2.loadUsers()
	if s2.storeLoadFailed(empty) {
		t.Fatal("empty file treated as damaged")
	}
}

// T-D2: an account file with bytes after its content (NULs, white space,
// junk) loaded on v4.15.1 and must load now: the first JSON value is read as
// before, the rest gives a warning, never "damaged". A first value that does
// not parse is still damaged. users.json, web_admins.json, agencies.json.
func TestTD2TrailingBytesAfterAccountFileContent(t *testing.T) {
	contents := map[string]string{
		"users":      `[{"username":"bob","agency_id":"a1","role":"user","created_at":"2026-01-01T00:00:00Z"}]`,
		"web_admins": `[{"username":"root","agency_id":"","role":"super_admin","password_hash":"x"}]`,
		"agencies":   `[{"id":"a1","name":"Agency One"}]`,
	}
	load := func(kind, content string) (*Server, string) {
		dir := t.TempDir()
		s := &Server{config: &Config{UsersFile: filepath.Join(dir, "users.json"), WebAdminsFile: filepath.Join(dir, "web_admins.json"),
			AgenciesFile: filepath.Join(dir, "agencies.json")},
			users: map[string]*UserAccount{}, webAdmins: map[string]*WebAdmin{}, agencies: map[string]*Agency{}}
		path := map[string]string{"users": s.config.UsersFile, "web_admins": s.config.WebAdminsFile, "agencies": s.config.AgenciesFile}[kind]
		os.WriteFile(path, []byte(content), 0o600)
		t.Cleanup(func() { unblockWrites(path) })
		switch kind {
		case "users":
			s.loadUsers()
		case "web_admins":
			s.loadWebAdmins()
		case "agencies":
			s.loadAgencies()
		}
		return s, path
	}
	count := func(s *Server, kind string) int {
		return map[string]int{"users": len(s.users), "web_admins": len(s.webAdmins), "agencies": len(s.agencies)}[kind]
	}
	for kind, good := range contents {
		for name, tail := range map[string]string{"NULs": "\x00\x00\x00\x00", "white space": " \n\t\n", "junk": "]}garbage{"} {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			s, path := load(kind, good+tail)
			log.SetOutput(os.Stderr)
			if warned := strings.Contains(logged.String(), "byte(s) after its content"); warned != (name != "white space") {
				t.Fatalf("%s with trailing %s: warning logged %v: %s", kind, name, warned, logged.String())
			}
			if s.storeLoadFailed(path) {
				t.Fatalf("%s with trailing %s: treated as damaged", kind, name)
			}
			if count(s, kind) != 1 {
				t.Fatalf("%s with trailing %s: %d entries loaded", kind, name, count(s, kind))
			}
		}
		// The first value itself broken: damaged, as before.
		s, path := load(kind, good[:len(good)-3]+"\x00\x00\x00\x00")
		if !s.storeLoadFailed(path) {
			t.Fatalf("%s whose content does not parse: not treated as damaged", kind)
		}
	}
	// The identity check reads the users file the same way.
	if parsed, _ := usersTiedToAKey(writeTemp(t, contents["users"]+"\x00\x00")); !parsed {
		t.Fatal("identity check: users file with trailing bytes not parsed")
	}
	if accountFileHasContent(writeTemp(t, "[]\x00\x00")) {
		t.Fatal("identity check: empty list with trailing bytes counted as account content")
	}
}

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f.json")
	os.WriteFile(p, []byte(content), 0o600)
	return p
}

// T-D7: a password set from the dashboard whose save fails used to work
// until the next restart. Now it is not set (the old one keeps working),
// and any account-file save that fails raises a notice for super admins
// that changes are held in memory only, cleared by the next good save.
func TestTD7FailedSaveNotKeptInMemory(t *testing.T) {
	dir := t.TempDir()
	s := &Server{config: &Config{UsersFile: filepath.Join(dir, "missing", "users.json"),
		WebAdminsFile: filepath.Join(dir, "missing", "web_admins.json"), AgenciesFile: filepath.Join(dir, "agencies.json")},
		users: map[string]*UserAccount{}, webAdmins: map[string]*WebAdmin{}, agencies: map[string]*Agency{}}
	addUser(s, "a1", "unit1", "old-password-1")
	s.webAdmins[userKey("a1", "boss")] = &WebAdmin{Username: "boss", AgencyID: "a1", Role: "admin", PasswordHash: "old-hash"}
	before := *s.users[userKey("a1", "unit1")].Password

	if err := s.UpdatePassword("a1", "unit1", "new-password-1"); err == nil || !strings.Contains(err.Error(), "not set") {
		t.Fatalf("phone password with a failing save: %v", err)
	}
	if got := s.users[userKey("a1", "unit1")]; got.Password == nil || *got.Password != before {
		t.Fatal("the unsaved phone password is in effect")
	}
	if err := s.UpdatePassword("a1", "boss", "new-password-1"); err == nil {
		t.Fatal("dashboard password with a failing save: no error")
	}
	if s.webAdmins[userKey("a1", "boss")].PasswordHash != "old-hash" {
		t.Fatal("the unsaved dashboard password is in effect")
	}
	ids := func() string {
		var out []string
		for _, n := range s.damagedStoreNotices() {
			out = append(out, n.ID)
		}
		return strings.Join(out, ",")
	}
	if got := ids(); got != "unsaved_users,unsaved_web_admins" {
		t.Fatalf("notices after failed saves: %q", got)
	}
	// The folder exists again: the next save writes and the notice goes.
	os.Mkdir(filepath.Join(dir, "missing"), 0o700)
	if err := s.saveUsers(); err != nil {
		t.Fatal(err)
	}
	if got := ids(); got != "unsaved_web_admins" {
		t.Fatalf("notices after a good save: %q", got)
	}
	s.saveWebAdmins()
	if got := ids(); got != "" {
		t.Fatalf("notices after both saved: %q", got)
	}
}
