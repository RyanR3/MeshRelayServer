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
// can read, never to the log; the file is removed at admin's first sign-in.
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
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("password file left after the first sign-in")
	}
}

// A damaged web_admins.json stops the server; it is not replaced by a new
// single admin.
func TestDamagedWebAdminsStopsTheServer(t *testing.T) {
	s := newWebTestServer(t)
	s.config.WebAdminsFile = filepath.Join(t.TempDir(), "web_admins.json")
	os.WriteFile(s.config.WebAdminsFile, []byte(`[{"username":"admin","password_hash":`), 0o600)
	var stopped string
	prev := fatalf
	fatalf = func(f string, a ...interface{}) { stopped = fmt.Sprintf(f, a...) }
	defer func() { fatalf = prev }()
	s.webAdmins = map[string]*WebAdmin{}
	s.loadWebAdmins()
	if stopped == "" || !strings.Contains(stopped, "damaged") {
		t.Fatalf("not stopped: %q", stopped)
	}
	if b, _ := os.ReadFile(s.config.WebAdminsFile); string(b) != `[{"username":"admin","password_hash":` {
		t.Fatal("the damaged file was replaced")
	}
	if len(s.webAdmins) != 0 {
		t.Fatal("a new admin was made")
	}
}
