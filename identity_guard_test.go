// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// identityFixture: a data folder whose users.json holds a verifier made for
// key k.
func identityFixture(t *testing.T, k *ecdh.PrivateKey) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	s := &Server{config: &Config{UsersFile: filepath.Join(dir, "users.json")}}
	s.identityPath = filepath.Join(dir, identityKeyFile)
	if k != nil {
		writeUsersFor(t, s.config.UsersFile, k)
	}
	return s, dir
}

func writeUsersFor(t *testing.T, path string, k *ecdh.PrivateKey) {
	t.Helper()
	v := &Verifier{Name: "alice", Server: serverKeyTag(k.PublicKey().Bytes()),
		StoredKey: strings.Repeat("11", 32), ServerKey: strings.Repeat("22", 32)}
	b, _ := json.Marshal([]*UserAccount{{Username: "alice", AgencyID: "a1", Role: "user", Password: v}})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeKey(t *testing.T, path string, k *ecdh.PrivateKey) {
	t.Helper()
	if err := os.WriteFile(path, []byte(hex.EncodeToString(k.Bytes())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// startIdentity is what NewServer does: the key, the accounts, the check.
func startIdentity(t *testing.T, cfg *Config, keyPath string) *Server {
	t.Helper()
	s := &Server{config: cfg, identityPath: keyPath, users: map[string]*UserAccount{}}
	s.loadIdentityChecked()
	var users []*UserAccount
	if b, err := os.ReadFile(cfg.UsersFile); err == nil {
		json.Unmarshal(b, &users)
	}
	for _, u := range users {
		s.users[userKey(u.AgencyID, u.Username)] = u
	}
	s.identityCheckAccounts("at start")
	return s
}

func noticeIDs(s *Server) string {
	var ids []string
	for _, n := range s.identityNotices() {
		ids = append(ids, n.ID)
	}
	return strings.Join(ids, ",")
}

// R-D3: a missing key is not replaced silently when stored credentials
// depend on it; a fresh install still creates its key silently.
func TestRD3IdentityKeyNotSilentlyReplaced(t *testing.T) {
	old, _ := ecdh.X25519().GenerateKey(rand.Reader)

	// Fresh install: no users, no key: created, recorded, no notice.
	s, dir := identityFixture(t, nil)
	s = startIdentity(t, s.config, s.identityPath)
	if s.identityKey() == nil || readIdentityRecord(filepath.Join(dir, identityRecordFile)) != s.identityFingerprint() {
		t.Fatal("fresh install: key not created or not recorded")
	}
	if p, _ := s.identityProblem(); p != "" {
		t.Fatalf("fresh install: problem %q", p)
	}

	// Verifiers made for a key, key file missing: nothing created, sign-in
	// off, notice.
	s, _ = identityFixture(t, old)
	s = startIdentity(t, s.config, s.identityPath)
	if _, err := os.Stat(s.identityPath); !os.IsNotExist(err) {
		t.Fatal("a new key was written although credentials depend on the old one")
	}
	if s.identityKey() != nil {
		t.Fatal("phone sign-in is on without the key")
	}
	if p, text := s.identityProblem(); p != idProblemMissing || !strings.Contains(text, absPath(s.identityPath)) {
		t.Fatalf("missing key: %q %q", p, text)
	}
	// The right key restored: no problem.
	writeKey(t, s.identityPath, old)
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != "" || s.identityFingerprint() != fingerprintOf(old.PublicKey().Bytes()) {
		t.Fatalf("restored key: problem %q", p)
	}
}

// S-D1: a server whose stored credentials all belong to another key, and a
// dashboard-only server with a stale or garbage fingerprint record, start
// and keep the key file in use (as v4.15.1 did); the first raises a notice.
func TestSD1IdentityCheckNeverStopsTheServer(t *testing.T) {
	old, _ := ecdh.X25519().GenerateKey(rand.Reader)
	other, _ := ecdh.X25519().GenerateKey(rand.Reader)

	// Imported without the key: credentials for old, key file other, no
	// record (the upgrade case).
	s, dir := identityFixture(t, old)
	writeKey(t, s.identityPath, other)
	s = startIdentity(t, s.config, s.identityPath)
	if s.identityFingerprint() != fingerprintOf(other.PublicKey().Bytes()) {
		t.Fatal("the key file was not used")
	}
	if p, _ := s.identityProblem(); p != idProblemForeign {
		t.Fatalf("problem %q, want foreign", p)
	}
	if n := s.identityNotices(); len(n) != 1 || n[0].Action != "accept_new_identity" || n[0].Confirm != identityAcceptPhrase {
		t.Fatalf("notice: %+v", n)
	}
	// With a record naming another key too: same, never a stop.
	os.WriteFile(filepath.Join(dir, identityRecordFile), []byte(strings.Repeat("ab", 32)+"\n"), 0o600)
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != idProblemForeign || s.identityKey() == nil {
		t.Fatalf("problem %q", p)
	}

	// Dashboard-only server: stale, garbage, empty, a folder.
	for name, damage := range map[string]func(string){
		"stale":   func(p string) { os.WriteFile(p, []byte(strings.Repeat("cd", 32)+"\n"), 0o600) },
		"garbage": func(p string) { os.WriteFile(p, []byte("\x00\xff not hex\n"), 0o600) },
		"empty":   func(p string) { os.WriteFile(p, nil, 0o600) },
		"folder":  func(p string) { os.Mkdir(p, 0o700) },
	} {
		s, dir := identityFixture(t, nil)
		writeKey(t, s.identityPath, other)
		rec := filepath.Join(dir, identityRecordFile)
		damage(rec)
		s = startIdentity(t, s.config, s.identityPath)
		if p, _ := s.identityProblem(); p != "" || s.identityFingerprint() != fingerprintOf(other.PublicKey().Bytes()) {
			t.Fatalf("%s record, dashboard only: problem %q", name, p)
		}
		if name != "folder" && readIdentityRecord(rec) != s.identityFingerprint() {
			t.Fatalf("%s record not rewritten", name)
		}
	}
}

// S-D1: the dashboard action accepts a new identity: typed confirmation,
// a key made when none was in use, the record keeps the acceptance across a
// restart.
func TestSD1AcceptNewIdentityFromDashboard(t *testing.T) {
	old, _ := ecdh.X25519().GenerateKey(rand.Reader)
	s, dir := identityFixture(t, old)
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != idProblemMissing {
		t.Fatalf("problem %q", p)
	}
	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleAcceptIdentity(w, httptest.NewRequest(http.MethodPost, "/api/security-notices/identity/accept", strings.NewReader(body)))
		return w
	}
	if w := post(`{"confirm":"yes"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("wrong confirmation: %d", w.Code)
	}
	if s.identityKey() != nil {
		t.Fatal("key made without confirmation")
	}
	if w := post(`{"confirm":"` + identityAcceptPhrase + `"}`); w.Code != http.StatusOK {
		t.Fatalf("accept: %d %s", w.Code, w.Body)
	}
	if s.identityKey() == nil || noticeIDs(s) != "" {
		t.Fatalf("after accept: key %v notices %q", s.identityKey() != nil, noticeIDs(s))
	}
	if w := post(`{"confirm":"` + identityAcceptPhrase + `"}`); w.Code != http.StatusConflict {
		t.Fatalf("second accept: %d", w.Code)
	}
	// Restart: the stored credentials still belong to the old key, but that
	// was accepted.
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != "" {
		t.Fatalf("restart after accept: %q", p)
	}
	// A users.json of yet another key restored later is reported again.
	third, _ := ecdh.X25519().GenerateKey(rand.Reader)
	writeUsersFor(t, s.config.UsersFile, third)
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != idProblemForeign {
		t.Fatalf("new foreign credentials after accept: %q", p)
	}
	_ = dir
}

// S-D2: the three orders of events that ended in a silent new key.
func TestSD2RestoreOrdersAreReported(t *testing.T) {
	old, _ := ecdh.X25519().GenerateKey(rand.Reader)

	// 1. Fresh install started once, then users.json restored without its
	// key: the key stays, the notice says why nobody signs in.
	s, _ := identityFixture(t, nil)
	s = startIdentity(t, s.config, s.identityPath)
	fp := s.identityFingerprint()
	writeUsersFor(t, s.config.UsersFile, old)
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != idProblemForeign || s.identityFingerprint() != fp {
		t.Fatalf("order 1: problem %q", p)
	}

	// 2. Key missing while users.json is damaged: no key created.
	s, _ = identityFixture(t, nil)
	os.WriteFile(s.config.UsersFile, []byte(`[{"username": "alice", `), 0o600)
	s = startIdentity(t, s.config, s.identityPath)
	if _, err := os.Stat(s.identityPath); !os.IsNotExist(err) {
		t.Fatal("order 2: a key was created while users.json is damaged")
	}
	if p, _ := s.identityProblem(); p != idProblemMissing {
		t.Fatalf("order 2: problem %q", p)
	}

	// 3. A v4.14.0 folder (old-format values, a QR-enrolled phone that
	// pinned the key) without its key: not silent. (Old-format passwords
	// alone: TestTD1UpgradeFromServerWithoutIdentityKey.)
	s, _ = identityFixture(t, nil)
	os.WriteFile(s.config.UsersFile, []byte(`[{"username":"bob","agency_id":"a1","password_hash":"`+hashPassword("x")+
		`","devices":[{"id":"d1","hash":"`+hashPassword("y")+`"}]}]`), 0o600)
	s = startIdentity(t, s.config, s.identityPath)
	if _, err := os.Stat(s.identityPath); !os.IsNotExist(err) {
		t.Fatal("order 3: a key was created silently")
	}
	if p, _ := s.identityProblem(); p != idProblemMissing {
		t.Fatalf("order 3: problem %q", p)
	}

	// Key missing, no accounts, but the record names a key: a new key, said
	// loudly.
	s, dir := identityFixture(t, nil)
	os.WriteFile(filepath.Join(dir, identityRecordFile), []byte(strings.Repeat("ab", 32)+"\n"), 0o600)
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != idProblemReplaced || s.identityKey() == nil {
		t.Fatalf("record without key or accounts: %q", p)
	}

	// An import that brings credentials of another key raises it too, and
	// one that fixes it clears it.
	k, _ := ecdh.X25519().GenerateKey(rand.Reader)
	s, _ = identityFixture(t, nil)
	writeKey(t, s.identityPath, k)
	s = startIdentity(t, s.config, s.identityPath)
	s.users[userKey("a1", "x")] = &UserAccount{Username: "x", AgencyID: "a1",
		Password: &Verifier{Name: "x", Server: serverKeyTag(old.PublicKey().Bytes())}}
	s.identityCheckAccounts("after the user import")
	if p, _ := s.identityProblem(); p != idProblemForeign {
		t.Fatalf("import: %q", p)
	}
	s.setIdentity(old)
	s.identityCheckAccounts("after the user import")
	if p, _ := s.identityProblem(); p != "" {
		t.Fatalf("import with the key: %q", p)
	}
}

// S-D1 / S-D7: a damaged key file stops nothing and is not replaced; the
// override file must be a regular file; one that cannot be deleted is
// reported for as long as it is there.
func TestSD7OverrideFile(t *testing.T) {
	old, _ := ecdh.X25519().GenerateKey(rand.Reader)

	s, dir := identityFixture(t, old)
	os.WriteFile(s.identityPath, []byte("damaged\n"), 0o600)
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != idProblemDamaged || s.identityKey() != nil {
		t.Fatalf("damaged key: %q", p)
	}
	if b, _ := os.ReadFile(s.identityPath); string(b) != "damaged\n" {
		t.Fatal("damaged key file was changed")
	}

	// A folder of the override's name is not an override.
	ov := filepath.Join(dir, identityOverrideFile)
	os.Mkdir(ov, 0o700)
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != idProblemDamaged {
		t.Fatalf("folder as override: %q", p)
	}
	os.Remove(ov)

	// A real override: new key, damaged file kept aside, override deleted.
	os.WriteFile(ov, nil, 0o600)
	s = startIdentity(t, s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != "" || s.identityKey() == nil {
		t.Fatalf("override: %q", p)
	}
	if _, err := os.Stat(ov); !os.IsNotExist(err) {
		t.Fatal("override not deleted")
	}
	if m, _ := filepath.Glob(s.identityPath + ".damaged-*"); len(m) != 1 {
		t.Fatal("damaged key not kept aside")
	}

	// An override that cannot be deleted (read-only folder).
	if os.Geteuid() == 0 {
		t.Skip("root can delete in a read-only folder")
	}
	s, dir = identityFixture(t, old)
	other, _ := ecdh.X25519().GenerateKey(rand.Reader)
	writeKey(t, s.identityPath, other)
	ov = filepath.Join(dir, identityOverrideFile)
	os.WriteFile(ov, nil, 0o600)
	os.Chmod(dir, 0o500)
	defer os.Chmod(dir, 0o700)
	s = startIdentity(t, s.config, s.identityPath)
	if !strings.Contains(noticeIDs(s), "identity_override_left") {
		t.Fatalf("leftover override not reported: %q", noticeIDs(s))
	}
	// It was not used: the foreign key is still reported, not accepted, at
	// this start and the next.
	for i := 0; i < 2; i++ {
		if p, _ := s.identityProblem(); p != idProblemForeign {
			t.Fatalf("undeletable override was used (start %d): %q", i+1, p)
		}
		s = startIdentity(t, s.config, s.identityPath)
	}
}

// The notice is served to super admins with its action.
func TestSD1IdentityNoticeServed(t *testing.T) {
	old, _ := ecdh.X25519().GenerateKey(rand.Reader)
	s, _ := identityFixture(t, old)
	s = startIdentity(t, s.config, s.identityPath)
	w := httptest.NewRecorder()
	s.handleSecurityNotices(w, httptest.NewRequest(http.MethodGet, "/api/security-notices", nil))
	if !bytes.Contains(w.Body.Bytes(), []byte(`"accept_new_identity"`)) {
		t.Fatalf("notices: %s", w.Body)
	}
}

// T-D1: a data folder from a server that never had an identity key (older
// than v4.7.0: accounts with old-format passwords only, no key file, no
// fingerprint record) gets its key at start and its phones sign in, as on
// v4.15.1. Any sign that a key existed (a record, a verifier, a phone key)
// still keeps the server from creating one.
func TestTD1UpgradeFromServerWithoutIdentityKey(t *testing.T) {
	oldUsers := `[{"username":"bob","agency_id":"a1","role":"user","password_hash":"` + hashPassword("bob-password-1") + `"},` +
		`{"username":"carol","agency_id":"a1","role":"admin","password_hash":"` + hashPassword("carol-password-1") + `"}]`
	start := func(cfg *Config, keyPath string) *Server {
		s := &Server{config: cfg, identityPath: keyPath, users: map[string]*UserAccount{}}
		s.loadIdentityChecked()
		s.loadUsers()
		s.identityCheckAccounts("at start")
		return s
	}

	s, dir := identityFixture(t, nil)
	os.WriteFile(s.config.UsersFile, []byte(oldUsers), 0o600)
	s = start(s.config, s.identityPath)
	if s.identityKey() == nil {
		t.Fatal("no identity key created for a folder from a server that never had one: phone sign-in is off")
	}
	// U-D1: said on the dashboard too, without turning sign-in off.
	if p, text := s.identityProblem(); p != idProblemReplaced || !strings.Contains(text, "created at upgrade") {
		t.Fatalf("problem %q: %s", p, text)
	}
	if readIdentityRecord(filepath.Join(dir, identityRecordFile)) != s.identityFingerprint() {
		t.Fatal("new key not recorded")
	}
	for name, pw := range map[string]string{"bob": "bob-password-1", "carol": "carol-password-1"} {
		u := s.users[userKey("a1", name)]
		want := s.passwordVerifier(pw, name)
		if u == nil || u.Password == nil || u.PasswordHash != "" || *u.Password != *want {
			t.Fatalf("%s: password not converted for the new key: %+v", name, u)
		}
	}
	// The next start keeps that key and is quiet.
	fp := s.identityFingerprint()
	s = start(s.config, s.identityPath)
	if p, _ := s.identityProblem(); p != "" || s.identityFingerprint() != fp {
		t.Fatalf("second start: problem %q", p)
	}

	// The other direction: each sign that a key existed keeps it off.
	other, _ := ecdh.X25519().GenerateKey(rand.Reader)
	for name, prepare := range map[string]func(dir, users string){
		"fingerprint record": func(dir, users string) {
			os.WriteFile(users, []byte(oldUsers), 0o600)
			os.WriteFile(filepath.Join(dir, identityRecordFile), []byte(strings.Repeat("ab", 32)+"\n"), 0o600)
		},
		// U-D1: a record file that exists but cannot be used still shows
		// that a key existed.
		"empty fingerprint record": func(dir, users string) {
			os.WriteFile(users, []byte(oldUsers), 0o600)
			os.WriteFile(filepath.Join(dir, identityRecordFile), nil, 0o600)
		},
		"damaged fingerprint record": func(dir, users string) {
			os.WriteFile(users, []byte(oldUsers), 0o600)
			os.WriteFile(filepath.Join(dir, identityRecordFile), []byte("not a fingerprint\n"), 0o600)
		},
		"stored verifier": func(dir, users string) {
			writeUsersFor(t, users, other)
		},
		"verifier beside old values": func(dir, users string) {
			v := &Verifier{Name: "dave", Server: serverKeyTag(other.PublicKey().Bytes()),
				StoredKey: strings.Repeat("11", 32), ServerKey: strings.Repeat("22", 32)}
			b, _ := json.Marshal([]*UserAccount{{Username: "bob", AgencyID: "a1", PasswordHash: hashPassword("x")},
				{Username: "dave", AgencyID: "a1", Devices: []*DeviceKey{{ID: "d1", Verifiers: []*Verifier{v}}}}})
			os.WriteFile(users, b, 0o600)
		},
		"old-format phone key": func(dir, users string) {
			os.WriteFile(users, []byte(`[{"username":"bob","agency_id":"a1","devices":[{"id":"d1","hash":"`+hashPassword("y")+`"}]}]`), 0o600)
		},
		"damaged users file": func(dir, users string) {
			os.WriteFile(users, []byte(`[{"username":"bob",`), 0o600)
		},
	} {
		s, dir := identityFixture(t, nil)
		prepare(dir, s.config.UsersFile)
		s = startIdentity(t, s.config, s.identityPath)
		if _, err := os.Stat(s.identityPath); !os.IsNotExist(err) {
			t.Fatalf("%s: a key was created although one existed before", name)
		}
		if p, _ := s.identityProblem(); p != idProblemMissing || s.identityKey() != nil {
			t.Fatalf("%s: problem %q", name, p)
		}
	}
}

// U-D1: "[]" followed by the real content in users.json reads as no
// accounts; the trailing-content warning is logged before the key is
// decided on.
func TestUD1TrailingContentWarnedBeforeKeyDecision(t *testing.T) {
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })
	s, _ := identityFixture(t, nil)
	os.WriteFile(s.config.UsersFile, []byte(`[]
[{"username":"bob","agency_id":"a1","role":"user"}]`), 0o600)
	s.loadIdentityChecked()
	out := logged.String()
	i := strings.Index(out, "byte(s) after its content")
	if i < 0 {
		t.Fatalf("no trailing-content warning before the key decision: %s", out)
	}
}
