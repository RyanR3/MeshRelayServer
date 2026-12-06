// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Set up by an installer (MESHRELAY_DIRECTORY_URL and _TOKEN_FILE, no
// MESHRELAY_DIRECTORY_SYNC), switched on by a super admin's tick.

// dirEnvSetup: the test server with the directory_sync block made from the
// environment the way main.go makes it (config.json with no such block),
// pointed at the fake Authentik through a 0600 token file. sync: the value
// of MESHRELAY_DIRECTORY_SYNC ("" = not set).
func dirEnvSetup(t *testing.T, sync string, mode os.FileMode) (*Server, http.Handler, *fakeAuthentik, string) {
	t.Helper()
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(2101, "2101fire", pFire, true))
	url := s.config.DirectorySync.AuthentikURL
	dir := t.TempDir()
	tf := filepath.Join(dir, "directory_token")
	if err := os.WriteFile(tf, []byte(testDirToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chmod(tf, mode)
	t.Setenv("MESHRELAY_DIRECTORY_URL", url)
	t.Setenv("MESHRELAY_DIRECTORY_TOKEN_FILE", tf)
	t.Setenv("MESHRELAY_DIRECTORY_SYNC", sync)
	t.Setenv("MESHRELAY_DIRECTORY_TOKEN", "")
	t.Setenv("MESHRELAY_DIRECTORY_CA_FILE", "")
	s.configFile = filepath.Join(dir, "config.json")
	if err := os.WriteFile(s.configFile, []byte(`{"pttPort": 5000}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.dirSyncRestart(t)
	return s, h, fake, tf
}

// dirSyncRestart: the directory_sync block as a restart makes it: read from
// config.json, then the environment applied.
func (s *Server) dirSyncRestart(t *testing.T) {
	t.Helper()
	c, err := LoadConfig(s.configFile)
	if err != nil {
		t.Fatal(err)
	}
	applyDirectorySyncEnv(c)
	s.mu.Lock()
	s.config.DirectorySync = c.DirectorySync
	s.mu.Unlock()
}

func dirStatusSettings(t *testing.T, h http.Handler) (map[string]interface{}, string) {
	t.Helper()
	rec := doReq(h, "GET", "/api/directory-sync", "super", "")
	mustCode(t, rec, 200, "status: "+rec.Body.String())
	var out struct {
		Settings map[string]interface{} `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Settings, rec.Body.String()
}

func dirConfigFile(t *testing.T, s *Server) map[string]interface{} {
	t.Helper()
	b, err := os.ReadFile(s.configFile)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		DS map[string]interface{} `json:"directory_sync"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	return raw.DS
}

// Address and token file from the environment, MESHRELAY_DIRECTORY_SYNC not
// set: the sync starts off, the page sees a ready connection set up by the
// installer (never the token), Test connection works while off, and
// {"enabled": true} alone switches it on.
func TestDirSyncInstallerSetUpThenEnabled(t *testing.T) {
	logs := captureLog(t)
	s, h, _, tf := dirEnvSetup(t, "", 0o600)
	if c := s.dirSyncConfigCopy(); c.Enabled {
		t.Fatal("the sync is on without MESHRELAY_DIRECTORY_SYNC or a tick")
	}
	s.dirSyncLogStart()
	if !strings.Contains(logs.String(), "Directory sync: connection set up, not switched on (Directory sync page)") {
		t.Fatalf("start log: %s", logs.String())
	}
	st, body := dirStatusSettings(t, h)
	if st["connection_ready"] != true || st["connection_source"] != "installer" || st["token_set"] != true || st["enabled"] != false {
		t.Fatalf("settings: %v", st)
	}
	if _, ok := st["enabled_env"]; ok {
		t.Fatalf("enabled_env without MESHRELAY_DIRECTORY_SYNC: %v", st)
	}
	if strings.Contains(body, testDirToken) {
		t.Fatal("the token is in the status")
	}
	mustCode(t, doReq(h, "POST", "/api/directory-sync/test", "super", `{}`), 200, "test connection while off")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/run", "super", `{}`), 409, "sync now while off")

	rec := doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":true}`)
	mustCode(t, rec, 200, "enable: "+rec.Body.String())
	if c := s.dirSyncConfigCopy(); !c.Enabled || c.TokenFile != tf {
		t.Fatalf("after the tick: %+v", c)
	}
	waitDirIdle(t, s)
	mustPass(t, s, "ok")

	// config.json holds the tick, not the environment's values.
	ds := dirConfigFile(t, s)
	if ds["enabled"] != true || ds["authentik_url"] != nil || ds["token_file"] != nil {
		t.Fatalf("config.json: %v", ds)
	}
	b, _ := os.ReadFile(s.configFile)
	if strings.Contains(string(b), testDirToken) {
		t.Fatal("the token is in config.json")
	}

	// Restart, the environment unchanged: still on.
	s.dirSyncRestart(t)
	if c := s.dirSyncConfigCopy(); !c.Enabled || c.AuthentikURL == "" || c.TokenFile != tf {
		t.Fatalf("after a restart: %+v", c)
	}
	// Restart with MESHRELAY_DIRECTORY_SYNC=0: off, the page says so and
	// the tick is refused; a save keeps config.json's own value.
	t.Setenv("MESHRELAY_DIRECTORY_SYNC", "0")
	s.dirSyncRestart(t)
	if c := s.dirSyncConfigCopy(); c.Enabled {
		t.Fatal("MESHRELAY_DIRECTORY_SYNC=0 did not keep the sync off")
	}
	st, _ = dirStatusSettings(t, h)
	if st["enabled_env"] != "off" || st["enabled"] != false {
		t.Fatalf("settings with =0: %v", st)
	}
	rec = doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":true}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "MESHRELAY_DIRECTORY_SYNC") {
		t.Fatalf("tick with =0: %d %s", rec.Code, rec.Body.String())
	}
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"interval_s":120}`), 200, "other setting with =0")
	if ds := dirConfigFile(t, s); ds["enabled"] != true || ds["interval_s"] != float64(120) {
		t.Fatalf("config.json after a save with =0: %v", ds)
	}
	// The variable removed: the saved tick applies again.
	t.Setenv("MESHRELAY_DIRECTORY_SYNC", "")
	s.dirSyncRestart(t)
	if c := s.dirSyncConfigCopy(); !c.Enabled {
		t.Fatal("the tick was lost after MESHRELAY_DIRECTORY_SYNC=0 was removed")
	}
}

// MESHRELAY_DIRECTORY_SYNC=1 still turns it on, without writing it to
// config.json; the page cannot change it.
func TestDirSyncEnvForcesOn(t *testing.T) {
	s, h, _, _ := dirEnvSetup(t, "1", 0o600)
	if c := s.dirSyncConfigCopy(); !c.Enabled {
		t.Fatal("MESHRELAY_DIRECTORY_SYNC=1 did not turn it on")
	}
	st, _ := dirStatusSettings(t, h)
	if st["enabled_env"] != "on" {
		t.Fatalf("settings: %v", st)
	}
	rec := doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":false}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("untick with =1: %d %s", rec.Code, rec.Body.String())
	}
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"interval_s":90}`), 200, "save")
	if ds := dirConfigFile(t, s); ds["enabled"] != false {
		t.Fatalf("config.json: %v", ds)
	}
}

// An env token file others can read, or one that is missing: the page shows
// why and the tick is refused with that reason.
func TestDirSyncInstallerTokenProblemRefusesEnable(t *testing.T) {
	logs := captureLog(t)
	s, h, _, tf := dirEnvSetup(t, "", 0o644)
	st, _ := dirStatusSettings(t, h)
	if st["connection_ready"] != false || st["connection_source"] != "installer" ||
		!strings.Contains(st["token_problem"].(string), "can be read by other users") {
		t.Fatalf("settings: %v", st)
	}
	s.dirSyncLogStart()
	if !strings.Contains(logs.String(), "connection set up by the installer, but it cannot be used") {
		t.Fatalf("start log: %s", logs.String())
	}
	rec := doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":true}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "can be read by other users") {
		t.Fatalf("tick with a loose token file: %d %s", rec.Code, rec.Body.String())
	}
	os.Remove(tf)
	rec = doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":true}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "cannot be read") {
		t.Fatalf("tick with a missing token file: %d %s", rec.Code, rec.Body.String())
	}
	if c := s.dirSyncConfigCopy(); c.Enabled {
		t.Fatal("switched on with a bad token file")
	}
}

// Entered on the page: the tick alone switches it on, the same address may
// be sent again, a changed address still needs the token again.
func TestDirSyncEnableOnlyAndChangedAddress(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t)
	url := s.config.DirectorySync.AuthentikURL
	s.config.DirectorySync.token = ""
	s.config.DirectorySync.Enabled = false
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"token":"`+testDirToken+`"}`), 200, "token")
	st, _ := dirStatusSettings(t, h)
	if st["connection_ready"] != true || st["connection_source"] != "dashboard" {
		t.Fatalf("settings: %v", st)
	}
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":true,"authentik_url":"`+url+`/"}`), 200, "same address")
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":false}`), 200, "off")
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":true}`), 200, "tick only")
	rec := doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"authentik_url":"https://other.example.org"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "enter the API token again") {
		t.Fatalf("changed address without the token: %d %s", rec.Code, rec.Body.String())
	}
}

// No address and single sign-on configured: the issuer's scheme and host
// are offered; nothing for an issuer that does not pass the address rules,
// once an address is set, or without single sign-on.
func TestDirSyncSuggestedURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://auth.example.org/application/o/meshrelay/":      "https://auth.example.org",
		"https://auth.example.org:8443/application/o/meshrelay/": "https://auth.example.org:8443",
		"http://127.0.0.1:9000/application/o/x/":                 "http://127.0.0.1:9000",
		"http://auth.example.org/application/o/x/":               "",
		"https://u:p@auth.example.org/application/o/x/":          "",
		"ftp://auth.example.org/":                                "",
		"not a url":                                              "",
		"":                                                       "",
	} {
		if got := dirSuggestedURL(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}

	s, _, h, _, _ := dirSyncSetup(t)
	s.config.DirectorySync = &DirectorySyncConfig{}
	if st, _ := dirStatusSettings(t, h); st["suggested_url"] != nil {
		t.Fatalf("suggested without single sign-on: %v", st)
	}
	s.oidc = &oidcProvider{cfg: &OIDCConfig{Issuer: "https://auth.example.org/application/o/meshrelay/"}}
	st, _ := dirStatusSettings(t, h)
	if st["suggested_url"] != "https://auth.example.org" || st["suggested_url_from"] != "sso" || st["authentik_url"] != "" {
		t.Fatalf("settings: %v", st)
	}
	if c := s.dirSyncConfigCopy(); c.AuthentikURL != "" {
		t.Fatal("the suggestion was saved")
	}
	s.config.DirectorySync = &DirectorySyncConfig{AuthentikURL: "https://dir.example.org"}
	if st, _ := dirStatusSettings(t, h); st["suggested_url"] != nil {
		t.Fatalf("suggested with an address set: %v", st)
	}
	s.oidc.cfg.Issuer = "http://auth.example.org/application/o/meshrelay/"
	s.config.DirectorySync = &DirectorySyncConfig{}
	if st, _ := dirStatusSettings(t, h); st["suggested_url"] != nil {
		t.Fatalf("suggested from an http issuer: %v", st)
	}
}

// An agency admin or dispatcher gets nothing from these routes.
func TestDirSyncSetupFieldsSuperAdminOnly(t *testing.T) {
	s, h, _, _ := dirEnvSetup(t, "", 0o600)
	s.oidc = &oidcProvider{cfg: &OIDCConfig{Issuer: "https://auth.example.org/application/o/meshrelay/"}}
	addTestSession(s, "a1dispatch", "desk", "dispatch", "a1")
	for _, tok := range []string{"a1admin", "a1dispatch"} {
		for _, c := range []struct{ method, path, body string }{
			{"GET", "/api/directory-sync", ""},
			{"PUT", "/api/directory-sync/settings", `{"enabled":true}`},
			{"POST", "/api/directory-sync/test", `{}`},
		} {
			rec := doReq(h, c.method, c.path, tok, c.body)
			if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "connection_") || strings.Contains(rec.Body.String(), "127.0.0.1") {
				t.Errorf("%s %s as %s: %d %s", c.method, c.path, tok, rec.Code, rec.Body.String())
			}
		}
	}
	if c := s.dirSyncConfigCopy(); c.Enabled {
		t.Fatal("switched on by an agency admin or dispatcher")
	}
}
