// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// oldUsersFile is a users.json as servers up to v4.14.0 wrote it: each
// password and phone key as its unsalted SHA-256 ("password_hash", "hash"),
// which is also the credential input P of the sign-in.
type oldFixture struct {
	dir, usersFile string
	devSecret      string // bob2's phone key, enrolled when the account was "bob"
	legacyToken    string // carol's QR token, kept as an older app's key
	ps             []string
}

func writeOldUsers(t *testing.T) *oldFixture {
	t.Helper()
	f := &oldFixture{dir: t.TempDir(), devSecret: strings.Repeat("c4", 32), legacyToken: "0123456789abcdef0123456789abcdef"}
	f.usersFile = filepath.Join(f.dir, "users.json")
	exp := time.Now().Add(24 * time.Hour).Format(time.RFC3339)
	pa, pd, pg, pc, pl := hashPassword("alice-password-1"), hashPassword(f.devSecret), hashPassword("guest-password-1"),
		hashPassword("carol-password-1"), hashPassword(f.legacyToken)
	f.ps = []string{pa, pd, pg, pc, pl}
	doc := `[
  {"username":"alice","password_hash":"` + pa + `","agency_id":"a1","role":"admin","created_at":"2026-01-01T00:00:00Z"},
  {"username":"bob2","agency_id":"a1","role":"user","created_at":"2026-01-01T00:00:00Z",
   "devices":[{"id":"00aa11bb22cc33dd","hash":"` + pd + `","created_at":"2026-01-01T00:00:00Z"}],
   "former_logins":[{"name":"bob","agency_id":"a1","devices":["00aa11bb22cc33dd"]}]},
  {"username":"guest-x","password_hash":"` + pg + `","agency_id":"a1","role":"user","invited_by":"alice","guest_expires_at":"` + exp + `"},
  {"username":"carol","password_hash":"` + pc + `","agency_id":"a2","role":"user",
   "devices":[{"id":"44ee55ff66007788","hash":"` + pl + `","legacy":true}]},
  {"username":"sso1","password_hash":"sso:not-a-password","agency_id":"a2","role":"user"}
]
`
	if err := os.WriteFile(f.usersFile, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// credServer is a test server on f's data directory, with the test identity
// key stored there (a restart reads the same key).
func credServer(t *testing.T, f *oldFixture) (*Server, *secSink) {
	t.Helper()
	s, sink := newSecTestServer(t)
	s.config.UsersFile = f.usersFile
	s.identityPath = filepath.Join(f.dir, "server_identity.key")
	s.users = map[string]*UserAccount{}
	return s, sink
}

func backups(t *testing.T, dir string) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, "users.json.before-verifiers-*"))
	return m
}

var hex64Any = regexp.MustCompile(`[0-9a-f]{64}`)

func TestStartupConvertsStoredCredentialsToVerifiers(t *testing.T) {
	f := writeOldUsers(t)
	s, sink := credServer(t, f)
	var logBuf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logBuf)
	s.loadUsers()
	log.SetOutput(prev)

	// The file holds no old value, and nothing else that is one.
	data, _ := os.ReadFile(f.usersFile)
	if strings.Contains(string(data), `"password_hash"`) || strings.Contains(string(data), `"hash"`) {
		t.Fatalf("old fields still written:\n%s", data)
	}
	for _, p := range f.ps {
		if strings.Contains(string(data), p) {
			t.Fatal("an old credential value is still in users.json")
		}
	}
	if strings.Contains(string(data), "sso:") {
		t.Fatal("the single sign-on placeholder was kept as a password")
	}
	// One backup, owner-only, holding the old file; the log says to delete it.
	b := backups(t, f.dir)
	if len(b) != 1 {
		t.Fatalf("%d backups", len(b))
	}
	if fi, _ := os.Stat(b[0]); fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode %v", fi.Mode().Perm())
	}
	if old, _ := os.ReadFile(b[0]); !strings.Contains(string(old), f.ps[0]) {
		t.Fatal("the backup does not hold the old file")
	}
	if !strings.Contains(logBuf.String(), b[0]) || !strings.Contains(logBuf.String(), "delete it") {
		t.Fatalf("the log does not name the backup: %s", logBuf.String())
	}

	signInAll := func(s *Server, sink *secSink, base int, former bool) {
		t.Helper()
		cases := []struct{ user, agency, cred, what string }{
			{"alice", "a1", "alice-password-1", "password"},
			{"guest-x", "a1", "guest-password-1", "invited guest"},
			{"carol", "a2", "carol-password-1", "password (another agency)"},
			{"carol", "a2", f.legacyToken, "an older app's QR token kept as its key"},
			// Last: a sign-in under the current name releases the former login.
			{"bob2", "a1", f.devSecret, "device key under the current name"},
		}
		if former {
			cases = append([]struct{ user, agency, cred, what string }{
				{"bob", "a1", f.devSecret, "device key under its former login"}}, cases...)
		}
		for i, c := range cases {
			if !login(t, s, sink, udp(base+i), c.user, c.agency, c.cred) {
				t.Fatalf("%s: %s [%s] refused", c.what, c.user, c.agency)
			}
		}
	}
	signInAll(s, sink, 9900, true)

	// Restart: the same file and key; everybody still signs in, nothing is
	// converted again (no second backup), the file is unchanged.
	s2, sink2 := credServer(t, f)
	s2.loadUsers()
	signInAll(s2, sink2, 9920, false)
	if len(backups(t, f.dir)) != 1 {
		t.Fatal("a restart converted (and backed up) again")
	}
	again, _ := os.ReadFile(f.usersFile)
	var a, b2 []map[string]interface{}
	json.Unmarshal(data, &a)
	json.Unmarshal(again, &b2)
	for _, m := range append(a, b2...) {
		delete(m, "last_login") // the sign-ins above
		delete(m, "former_logins")
		if ds, ok := m["devices"].([]interface{}); ok {
			for _, d := range ds {
				delete(d.(map[string]interface{}), "last_used")
			}
		}
	}
	byName := func(l []map[string]interface{}) {
		sort.Slice(l, func(i, j int) bool { return l[i]["username"].(string) < l[j]["username"].(string) })
	}
	byName(a)
	byName(b2)
	if x, y := mustJSON(a), mustJSON(b2); x != y {
		t.Fatalf("a restart changed the converted credentials:\n%s\n%s", x, y)
	}
}

func mustJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// The users.json values do not sign in (D-01, "pass-the-hash"): every
// 64-hex value in the converted file, tried as the credential input P or as
// the credential itself, for every name, is refused. The old P still signs
// in (control): it is the credential, and only the backup holds it.
func TestStoredValuesDoNotSignIn(t *testing.T) {
	f := writeOldUsers(t)
	s, sink := credServer(t, f)
	s.loadUsers()
	data, _ := os.ReadFile(f.usersFile)
	values := hex64Any.FindAllString(string(data), -1)
	if len(values) < 10 {
		t.Fatalf("only %d values in the file", len(values))
	}
	port := 9300
	for _, v := range values {
		for _, user := range []string{"alice", "bob", "bob2", "guest-x", "carol"} {
			port++
			p := &secPhone{t: t, s: s, sink: sink, addr: udp(port)}
			if p.signInP(user, "", v) == 1 {
				t.Fatalf("a value from users.json signed in as %s (as P)", user)
			}
			port++
			if login(t, s, sink, udp(port), user, "", v) {
				t.Fatalf("a value from users.json signed in as %s (as the password)", user)
			}
		}
	}
	p := &secPhone{t: t, s: s, sink: sink, addr: udp(port + 1)}
	if p.signInP("alice", "a1", f.ps[0]) != 1 {
		t.Fatal("control: the old value (from the backup) should still be alice's credential")
	}
}

// A crash before the converted file is in place: the old file is still
// there (atomic replace), and the next start converts it.
func TestConversionSurvivesAFailedWrite(t *testing.T) {
	f := writeOldUsers(t)
	// users.json is a link into a directory the server cannot write: the
	// backup (next to the link) is made, the replace fails.
	locked := filepath.Join(t.TempDir(), "locked")
	os.Mkdir(locked, 0o700)
	target := filepath.Join(locked, "users.json")
	data, _ := os.ReadFile(f.usersFile)
	os.WriteFile(target, data, 0o600)
	os.Remove(f.usersFile)
	if err := os.Symlink(target, f.usersFile); err != nil {
		t.Skip("no symlinks here")
	}
	os.Chmod(locked, 0o500)
	defer os.Chmod(locked, 0o700)
	// A stray temp file of an earlier crashed write changes nothing.
	os.WriteFile(filepath.Join(f.dir, ".users.json.tmp-123"), []byte("[{"), 0o600)

	s, _ := credServer(t, f)
	s.loadUsers()
	if now, _ := os.ReadFile(target); !bytes.Equal(now, data) {
		t.Fatal("the file changed although the write failed")
	}
	os.Chmod(locked, 0o700)
	s2, sink2 := credServer(t, f)
	s2.loadUsers()
	if now, _ := os.ReadFile(target); bytes.Contains(now, []byte(f.ps[0])) {
		t.Fatal("the next start did not convert")
	}
	if !login(t, s2, sink2, udp(9401), "alice", "a1", "alice-password-1") {
		t.Fatal("sign-in after the retried conversion")
	}
}

// An export holds verifiers, never a password hash; a file of the old
// format (version 1, with the hashes) is converted on import and signs in.
func TestExportsCarryVerifiersAndOldExportsImport(t *testing.T) {
	src := migSource(t)
	p, err := src.s.buildExport("", false, "root")
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(p.Users)
	if p.FormatVersion != 2 || strings.Contains(string(plain), `"password_hash"`) || strings.Contains(string(plain), `"hash"`) ||
		!strings.Contains(string(plain), `"stored_key"`) {
		t.Fatalf("export version %d users: %s", p.FormatVersion, plain)
	}

	// The same accounts as a v4.14 server exported them.
	old := &exportPayload{FormatVersion: 1, ServerVersion: "v4.14.0", ExportedAt: time.Now().UTC().Format(time.RFC3339),
		ExportedBy: "root", Agencies: p.Agencies}
	for _, u := range p.Users {
		cp := *u
		cp.Password = nil
		switch u.Username {
		case "medic":
			cp.PasswordHash = hashPassword("medic-password-1")
		case "engine7":
			cp.PasswordHash = hashPassword("engine-password-7")
			cp.Devices = []*DeviceKey{{ID: u.Devices[0].ID, Hash: hashPassword(src.devSecret)}}
		case "chief":
			cp.PasswordHash = hashPassword("chief-ptt-password")
		default:
			continue
		}
		old.Users = append(old.Users, &cp)
	}
	file, err := sealExport(old, migPass)
	if err != nil {
		t.Fatal(err)
	}
	dst, sink := migDest(t) // another identity key
	res := importFile(t, dst, file, allOn, userKey("", "admin"))
	if res.Users != 3 {
		t.Fatalf("import: %+v", res)
	}
	for _, u := range dst.users {
		if legacyCredCount(u) != 0 {
			t.Fatalf("%s kept an old-format value", u.Username)
		}
	}
	if !login(t, dst, sink, udp(9501), "medic", "a1", "medic-password-1") ||
		!login(t, dst, sink, udp(9502), "engine7", "a1", src.devSecret) ||
		!login(t, dst, sink, udp(9503), "chief", "a2", "chief-ptt-password") {
		t.Fatal("an account of an old export does not sign in")
	}
	saved, _ := os.ReadFile(dst.config.UsersFile)
	if strings.Contains(string(saved), hashPassword("medic-password-1")) {
		t.Fatal("the import wrote an old value to users.json")
	}
}

// An old unsalted dashboard hash in web_admins.json is the phone sign-in's
// P as well: it is wrapped in bcrypt at load (backup kept), still accepts
// the password, and the file no longer holds it.
func TestOldDashboardHashIsWrapped(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "web_admins.json")
	p := hashPassword("chief-dashboard-1")
	os.WriteFile(file, []byte(`[{"username":"chief","password_hash":"`+p+`","role":"agency_admin","agency_id":"a1"}]`), 0o600)
	s := &Server{config: &Config{WebAdminsFile: file}, webAdmins: map[string]*WebAdmin{}}
	s.loadWebAdmins()
	data, _ := os.ReadFile(file)
	if strings.Contains(string(data), p) || !strings.Contains(string(data), wrappedHashPrefix+"$2") {
		t.Fatalf("web_admins.json: %s", data)
	}
	if !checkPassword("chief-dashboard-1", s.webAdmins["a1:chief"].PasswordHash) || checkPassword("wrong", s.webAdmins["a1:chief"].PasswordHash) {
		t.Fatal("the wrapped hash does not check the password")
	}
	if m, _ := filepath.Glob(file + ".before-verifiers-*"); len(m) != 1 {
		t.Fatal("no backup of web_admins.json")
	}
}

// Users and passwords set at run time store verifiers only: a new account,
// a password reset, a guest invite, a guest event, a QR enrollment.
func TestRunTimeWritesStoreOnlyVerifiers(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.UsersFile = filepath.Join(t.TempDir(), "users.json")
	if _, err := s.AddUser("dana", "", "dana-password-1", "a1", "user"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdatePassword("a1", "dana", "dana-password-2"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	tok := s.GenerateEnrollmentToken("dana", "a1")
	s.mu.Unlock()
	ok, msg := loginWith(t, s, sink, udp(9601), "dana", "a1", tok)
	if !ok {
		t.Fatal("QR sign-in")
	}
	key := unwrapDeviceKey(t, msg)
	if !login(t, s, sink, udp(9602), "dana", "a1", key) || !login(t, s, sink, udp(9603), "dana", "a1", "dana-password-2") {
		t.Fatal("device key or new password refused")
	}
	if login(t, s, sink, udp(9604), "dana", "a1", "dana-password-1") {
		t.Fatal("the old password still signs in")
	}
	data, _ := os.ReadFile(s.config.UsersFile)
	for _, v := range []string{hashPassword("dana-password-1"), hashPassword("dana-password-2"), hashPassword(key), hashPassword(tok), key} {
		if strings.Contains(string(data), v) {
			t.Fatalf("users.json holds a credential value: %s", data)
		}
	}
	if strings.Contains(string(data), `"password_hash"`) || strings.Contains(string(data), `"hash"`) {
		t.Fatalf("old fields written: %s", data)
	}
}

// A rename back to a former name makes the old password work again (its
// verifier was salted with that name).
func TestRenameBackRestoresPassword(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "erin", "erin-password-1")
	mustCode(t, doReq(h, "PUT", "/api/users/erin?agency=a1", "super", `{"new_username":"erin2"}`), 200, "rename")
	if got := s.passwordState(s.users["a1:erin2"]); got != "reset needed" {
		t.Fatalf("after the rename: %q", got)
	}
	mustCode(t, doReq(h, "PUT", "/api/users/erin2?agency=a1", "super", `{"new_username":"erin"}`), 200, "rename back")
	if !login(t, s, sink, udp(9701), "erin", "a1", "erin-password-1") {
		t.Fatal("the password did not come back with the name")
	}
}
