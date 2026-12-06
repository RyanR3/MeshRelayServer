// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The generated first admin password goes to a file only the service user
// can read, never to the log. The file stays through the first sign-in
// (which must change the password: a browser closed then would otherwise
// leave a password no file holds) and is removed once it is changed.
func TestInitialAdminPasswordInFileNotLog(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
	s.webAdmins = map[string]*WebAdmin{}
	s.createDefaultAdmin()
	path := s.initialPasswordFile()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("no password file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("password file mode %v", fi.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || lines[0] != "admin" || len(lines[1]) < 16 {
		t.Fatalf("file content: %q", data)
	}
	pw := lines[1]
	if strings.Contains(buf.String(), pw) {
		t.Fatal("the initial password was written to the log")
	}
	if !strings.Contains(buf.String(), path) {
		t.Fatal("the log does not say where the password is")
	}
	rec := loginFrom(s.webHandler(), "192.0.2.9:1", fmt.Sprintf(`{"username":"admin","password":%q}`, pw))
	if rec.Code != http.StatusOK {
		t.Fatalf("first sign-in: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("password file removed at the first sign-in, before the password was changed")
	}
	// A restart before the change keeps it (the account still has that
	// password and must change it).
	s.loadWebAdmins()
	if _, err := os.Stat(path); err != nil {
		t.Fatal("password file removed at start while the change is pending")
	}
	addTestSession(s, "first", "admin", "super_admin", "")
	if rec := doReq(s.webHandler(), "POST", "/api/admin/change-password", "first", `{"new_password":"a long new passphrase 1"}`); rec.Code != http.StatusOK {
		t.Fatalf("change-password: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("password file left after the password was changed")
	}
}

// InitialAdmin: at start, a first admin password file that no longer serves
// is deleted (the change is not pending, or the account has another
// password); one whose password the account must still change is kept. The
// file keeps its two lines (user name, password) for installers that read
// it.
func TestInitialAdminPasswordFileAtStart(t *testing.T) {
	s := newWebTestServer(t)
	s.webAdmins = map[string]*WebAdmin{}
	s.createDefaultAdmin()
	path := s.initialPasswordFile()
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || lines[0] != "admin" {
		t.Fatalf("file format: %q", data)
	}
	if err := s.saveWebAdmins(); err != nil {
		t.Fatal(err)
	}
	reload := func() {
		s.webAdmins = map[string]*WebAdmin{}
		s.loadWebAdmins()
	}
	reload()
	if _, err := os.Stat(path); err != nil {
		t.Fatal("removed while the change is pending")
	}
	// Another super admin set a new password (the change is pending again):
	// the file's password no longer signs in.
	bh, _ := hashPasswordSecure("someone else's choice 1")
	s.webAdmins[userKey("", "admin")].PasswordHash = bh
	s.saveWebAdmins()
	reload()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("kept although the account has another password")
	}
	// No change pending.
	os.WriteFile(path, data, 0o600)
	a := s.webAdmins[userKey("", "admin")]
	a.PasswordHash, _ = hashPasswordSecure(lines[1])
	a.MustChangePassword = false
	s.saveWebAdmins()
	reload()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("kept although no change is pending")
	}
}

// A damaged web_admins.json is not replaced by a new single admin; the
// server runs on (S-D5), keeps a copy and does not write over it.
func TestSD5DamagedWebAdminsKeptNotReplaced(t *testing.T) {
	s := newWebTestServer(t)
	s.config.WebAdminsFile = filepath.Join(t.TempDir(), "web_admins.json")
	defer unblockWrites(s.config.WebAdminsFile)
	os.WriteFile(s.config.WebAdminsFile, []byte(`[{"username":"admin","password_hash":`), 0o600)
	var stopped string
	prev := fatalf
	fatalf = func(f string, a ...interface{}) { stopped = fmt.Sprintf(f, a...) }
	defer func() { fatalf = prev }()
	s.webAdmins = map[string]*WebAdmin{}
	s.loadWebAdmins()
	if stopped != "" {
		t.Fatalf("stopped: %q", stopped)
	}
	if len(s.webAdmins) != 0 {
		t.Fatal("a new admin was made")
	}
	if err := s.saveWebAdmins(); err == nil {
		t.Fatal("the damaged file could be written over")
	}
	if b, _ := os.ReadFile(s.config.WebAdminsFile); string(b) != `[{"username":"admin","password_hash":` {
		t.Fatal("the damaged file was replaced")
	}
	if m, _ := filepath.Glob(s.config.WebAdminsFile + ".damaged-*"); len(m) != 1 {
		t.Fatalf("copies kept: %v", m)
	}
}
