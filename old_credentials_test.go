// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// R-D2: the credential backups an upgrade leaves are named at every start,
// shown to super admins (only) with a delete button, and deleted by the
// server after the configured number of days once sign-ins have worked.
func TestRD2OldCredentialFilesNoticedAndRemoved(t *testing.T) {
	s := newWebTestServer(t)
	made := time.Now().AddDate(0, 0, -20)
	stamp := made.Format("20060102-150405")
	usersBak := s.config.UsersFile + ".before-verifiers-" + stamp
	adminsBak := s.config.WebAdminsFile + ".before-verifiers-" + stamp
	for _, f := range []string{usersBak, adminsBak} {
		if err := os.WriteFile(f, []byte(`[{"username":"alice","password_hash":"00"}]`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// An unrelated file with a similar name is never touched.
	other := filepath.Join(filepath.Dir(s.config.UsersFile), "users.json.bak")
	os.WriteFile(other, []byte("x"), 0o600)

	// Every start says so, not only the one that made the file.
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	s.warnOldCredentialFiles()
	s.warnOldCredentialFiles()
	log.SetOutput(prev)
	if n := strings.Count(buf.String(), "WARNING: "+usersBak); n != 2 {
		t.Fatalf("start-up warnings for %s: %d\n%s", usersBak, n, buf.String())
	}

	// The dashboard notice: super admins only.
	h := s.webHandler()
	if rec := doReq(h, "GET", "/api/security-notices", "fireadmin", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("agency admin GET notices = %d", rec.Code)
	}
	if rec := doReq(h, "POST", "/api/security-notices/old-credentials/delete", "fireadmin", "{}"); rec.Code != http.StatusForbidden {
		t.Fatalf("agency admin delete = %d", rec.Code)
	}
	if _, err := os.Stat(usersBak); err != nil {
		t.Fatal("an agency admin's request deleted the file")
	}
	rec := doReq(h, "GET", "/api/security-notices", "super", "")
	var got struct{ Notices []securityNotice }
	json.Unmarshal(rec.Body.Bytes(), &got)
	found := false
	for _, n := range got.Notices {
		if n.ID == "old_credentials" && n.Action == "delete_old_credentials" &&
			strings.Contains(n.Text, filepath.Base(usersBak)) && strings.Contains(n.Text, filepath.Base(adminsBak)) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no old-credentials notice: %s", rec.Body.String())
	}

	// Not deleted by itself while no sign-in has happened since (a
	// dashboard login still has its wrapped old hash).
	s.webAdmins["waiting"] = &WebAdmin{Username: "waiting", Role: "super_admin", PasswordHash: wrappedHashPrefix + "$2a$12$x"}
	if gone := s.sweepOldCredentialFiles(time.Now()); len(gone) != 0 {
		t.Fatalf("deleted before any sign-in worked: %v", gone)
	}
	// Nor before the stated number of days, even with sign-ins.
	s.users["fire:alice"] = &UserAccount{Username: "alice", AgencyID: "fire", LastLogin: time.Now().Format(time.RFC3339)}
	days := 30
	s.config.OldCredentialFilesDeleteDays = &days
	if gone := s.sweepOldCredentialFiles(time.Now()); len(gone) != 0 {
		t.Fatalf("deleted before %d days: %v", days, gone)
	}
	zero := 0
	s.config.OldCredentialFilesDeleteDays = &zero
	if gone := s.sweepOldCredentialFiles(time.Now().AddDate(1, 0, 0)); len(gone) != 0 {
		t.Fatalf("deleted with automatic deletion off: %v", gone)
	}
	// Default 14 days, a phone signed in since: both go.
	s.config.OldCredentialFilesDeleteDays = nil
	if gone := s.sweepOldCredentialFiles(time.Now()); len(gone) != 2 {
		t.Fatalf("not deleted after 14 days with working sign-ins: %v", gone)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("an unrelated file was deleted")
	}

	// The dashboard button.
	os.WriteFile(usersBak, []byte("x"), 0o600)
	rec = doReq(h, "POST", "/api/security-notices/old-credentials/delete", "super", "{}")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(usersBak); !os.IsNotExist(err) {
		t.Fatal("the dashboard button did not delete the file")
	}
	rec = doReq(h, "GET", "/api/security-notices", "super", "")
	if strings.Contains(rec.Body.String(), "old_credentials") {
		t.Fatalf("notice still shown after deletion: %s", rec.Body.String())
	}
}

// D-08: a dashboard on plain HTTP with no proxy in front gets a super-admin
// notice with the steps; HTTPS (own or self-signed) or a proxy does not.
func TestD08PlainHTTPDashboardNotice(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	if !strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), `"plain_http"`) {
		t.Fatal("no plain-HTTP notice")
	}
	for _, set := range []func(c *Config){
		func(c *Config) { c.TLSSelfSigned = true },
		func(c *Config) { c.TLSCertFile = "cert.pem" },
		func(c *Config) { c.TrustProxy = true },
	} {
		s.config.TLSSelfSigned, s.config.TLSCertFile, s.config.TrustProxy = false, "", false
		set(s.config)
		if strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), `"plain_http"`) {
			t.Fatalf("plain-HTTP notice with %+v", s.config)
		}
	}
}

// S-D6: copies of the old values under other names are found: import
// backups (listed and deletable), and a .bak, a renamed copy and a copy in a
// sub-folder (named only, never deleted by the server). Files that are not
// account files, or hold no old values, are ignored.
func TestSD6OldCredentialCopiesUnderOtherNames(t *testing.T) {
	s := newWebTestServer(t)
	dir := filepath.Dir(s.config.UsersFile)
	old := `[{"username":"alice","password_hash":"` + hashPassword("pw-alice") + `","devices":[{"id":"d1","hash":"` + hashPassword("k") + `"}]}]`
	verifiersOnly := `[{"username":"alice","password":{"name":"alice","server":"0011223344556677"}}]`
	imp := s.config.UsersFile + ".before-import-20261201-101010"
	impNew := s.config.WebAdminsFile + ".before-import-20261201-101011"
	bak := filepath.Join(dir, "users.json.bak")
	caps := filepath.Join(dir, "Users-COPY.json")
	os.MkdirAll(filepath.Join(dir, "old", "deeper"), 0o700)
	sub := filepath.Join(dir, "old", "deeper", "u.json")
	notAccounts := filepath.Join(dir, "notes.json")
	for p, c := range map[string]string{imp: old, impNew: verifiersOnly, bak: old, caps: old, sub: old, notAccounts: `{"a":1}`} {
		if err := os.WriteFile(p, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := s.oldCredentialFiles()
	if len(files) != 1 || files[0].Path != imp || files[0].Auto {
		t.Fatalf("pattern files: %+v", files)
	}
	s.refreshStrayOldCredentials(false)
	stray := strings.Join(s.strayOldCredentials(), ",")
	for _, want := range []string{bak, caps, sub} {
		if !strings.Contains(stray, want) {
			t.Errorf("%s not found (%s)", want, stray)
		}
	}
	for _, not := range []string{imp, impNew, notAccounts, s.config.UsersFile} {
		if strings.Contains(stray, not+",") || strings.HasSuffix(stray, not) {
			t.Errorf("%s listed as a stray copy", not)
		}
	}
	h := s.webHandler()
	body := doReq(h, "GET", "/api/security-notices", "super", "").Body.String()
	if !strings.Contains(body, "users.json.bak") || !strings.Contains(body, filepath.Base(imp)) || !strings.Contains(body, "delete_old_credentials") {
		t.Fatalf("notice: %s", body)
	}
	// An import backup is never deleted automatically.
	s.users["fire:alice"] = &UserAccount{Username: "alice", AgencyID: "fire", LastLogin: time.Now().Format(time.RFC3339)}
	if gone := s.sweepOldCredentialFiles(time.Now().AddDate(1, 0, 0)); len(gone) != 0 {
		t.Fatalf("auto-deleted: %v", gone)
	}
	// The button deletes the server's own file only.
	if rec := doReq(h, "POST", "/api/security-notices/old-credentials/delete", "super", "{}"); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if _, err := os.Stat(imp); !os.IsNotExist(err) {
		t.Fatal("import backup not deleted by the button")
	}
	for _, p := range []string{bak, caps, sub, impNew} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s deleted by the server", p)
		}
	}
	// With only stray copies left, the notice stays, without the button.
	body = doReq(h, "GET", "/api/security-notices", "super", "").Body.String()
	if !strings.Contains(body, "users.json.bak") || strings.Contains(body, "delete_old_credentials") {
		t.Fatalf("notice with stray copies only: %s", body)
	}
}

// oldCredNotices fetches the notices as a super admin, by ID.
func oldCredNotices(t *testing.T, h http.Handler) map[string]securityNotice {
	t.Helper()
	rec := doReq(h, "GET", "/api/security-notices", "super", "")
	var got struct{ Notices []securityNotice }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("notices: %v %s", err, rec.Body.String())
	}
	out := map[string]securityNotice{}
	for _, n := range got.Notices {
		out[n.ID] = n
	}
	return out
}

// The server's own files (deletable) and other copies (never deleted by the
// server) are two notices: alone, together, and after the Delete button.
func TestOldCredentialNoticesSplit(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	dir := filepath.Dir(s.config.UsersFile)
	old := `[{"username":"alice","password_hash":"` + hashPassword("pw-alice") + `"}]`
	own := s.config.UsersFile + ".before-verifiers-" + time.Now().Format("20060102-150405")
	bak := filepath.Join(dir, "users.json.bak")
	os.MkdirAll(filepath.Join(dir, "backup-1"), 0o700)
	inBackup := filepath.Join(dir, "backup-1", "users.json")

	// Neither.
	s.refreshStrayOldCredentials(false)
	ns := oldCredNotices(t, h)
	if _, ok := ns["old_credentials"]; ok {
		t.Fatal("old_credentials notice with no files")
	}
	if _, ok := ns["old_credential_copies"]; ok {
		t.Fatal("old_credential_copies notice with no files")
	}

	// (A) only.
	os.WriteFile(own, []byte(old), 0o600)
	s.refreshStrayOldCredentials(false)
	ns = oldCredNotices(t, h)
	a, ok := ns["old_credentials"]
	if !ok || a.Title != "Old sign-in values left by the upgrade" || a.Action != "delete_old_credentials" ||
		!strings.Contains(a.Text, filepath.Base(own)) || len(a.Paths) != 0 {
		t.Fatalf("(A) notice: %+v", a)
	}
	if _, ok := ns["old_credential_copies"]; ok {
		t.Fatal("(B) notice with the server's own file only")
	}

	// (B) only.
	os.Remove(own)
	os.WriteFile(bak, []byte(old), 0o600)
	os.WriteFile(inBackup, []byte(old), 0o600)
	s.refreshStrayOldCredentials(false)
	ns = oldCredNotices(t, h)
	if _, ok := ns["old_credentials"]; ok {
		t.Fatal("(A) notice with stray copies only")
	}
	b, ok := ns["old_credential_copies"]
	if !ok || b.Title != "Copies of old sign-in values in your own files" || b.Action != "rescan_old_credentials" {
		t.Fatalf("(B) notice: %+v", b)
	}
	if strings.Join(b.Paths, "\n") != strings.Join([]string{inBackup, bak}, "\n") {
		t.Fatalf("(B) paths: %q", b.Paths)
	}
	for _, want := range []string{"2 files in the data folder hold", "did not make these files and will not delete them",
		"still signs in as its account", "move the backups off this machine", "Check again"} {
		if !strings.Contains(b.Text, want) {
			t.Errorf("(B) text lacks %q: %s", want, b.Text)
		}
	}
	if strings.Contains(b.Text, bak) {
		t.Errorf("(B) paths repeated in the text: %s", b.Text)
	}

	// Both.
	os.WriteFile(own, []byte(old), 0o600)
	s.refreshStrayOldCredentials(false)
	ns = oldCredNotices(t, h)
	if ns["old_credentials"].Action != "delete_old_credentials" || ns["old_credential_copies"].Action != "rescan_old_credentials" {
		t.Fatalf("both: %+v", ns)
	}
	if strings.Contains(ns["old_credentials"].Text, bak) {
		t.Fatalf("(A) names a stray copy: %s", ns["old_credentials"].Text)
	}

	// Delete: (A) goes at once, (B) stays without a delete button, and the
	// answer carries the fresh notices.
	rec := doReq(h, "POST", "/api/security-notices/old-credentials/delete", "super", "{}")
	var del struct {
		Deleted []string
		Notices []securityNotice
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &del) != nil || len(del.Deleted) != 1 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if len(del.Notices) == 0 {
		t.Fatalf("delete answer without notices: %s", rec.Body.String())
	}
	for _, list := range [][]securityNotice{del.Notices, func() []securityNotice {
		var l []securityNotice
		for _, n := range oldCredNotices(t, h) {
			l = append(l, n)
		}
		return l
	}()} {
		seenB := false
		for _, n := range list {
			if n.ID == "old_credentials" || n.Action == "delete_old_credentials" {
				t.Fatalf("(A) still shown after Delete: %+v", n)
			}
			if n.ID == "old_credential_copies" {
				seenB = true
			}
		}
		if !seenB {
			t.Fatal("(B) gone after Delete, though its files remain")
		}
	}
	for _, p := range []string{bak, inBackup} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s deleted by the server", p)
		}
	}
}

// "Check again" rescans now, so (B) clears once the operator removed the
// files; it is rate-limited and logged.
func TestOldCredentialCopiesRescan(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	bak := filepath.Join(filepath.Dir(s.config.UsersFile), "users.json.bak")
	os.WriteFile(bak, []byte(`[{"username":"alice","password_hash":"`+hashPassword("pw")+`"}]`), 0o600)
	s.refreshStrayOldCredentials(false)
	if _, ok := oldCredNotices(t, h)["old_credential_copies"]; !ok {
		t.Fatal("no (B) notice")
	}
	os.Remove(bak)
	// The last scan's result until someone asks.
	if _, ok := oldCredNotices(t, h)["old_credential_copies"]; !ok {
		t.Fatal("(B) cleared without a scan")
	}

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	rec := doReq(h, "POST", "/api/security-notices/old-credentials/rescan", "super", "{}")
	log.SetOutput(prev)
	var got struct {
		Found   int
		Notices []securityNotice
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Found != 0 {
		t.Fatalf("rescan: %d %s", rec.Code, rec.Body.String())
	}
	for _, n := range got.Notices {
		if n.ID == "old_credential_copies" {
			t.Fatalf("(B) in the rescan answer after the file was removed: %+v", n)
		}
	}
	if _, ok := oldCredNotices(t, h)["old_credential_copies"]; ok {
		t.Fatal("(B) still shown after the rescan")
	}
	if !strings.Contains(buf.String(), "Checked the data folder for other files with old-format stored credentials") {
		t.Fatalf("no log line for the rescan: %s", buf.String())
	}

	// Rate limit: a second scan within strayRescanInterval is refused, with
	// a reason and Retry-After, and does not scan.
	os.WriteFile(bak, []byte(`[{"username":"alice","password_hash":"`+hashPassword("pw")+`"}]`), 0o600)
	rec = doReq(h, "POST", "/api/security-notices/old-credentials/rescan", "super", "{}")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "try again") {
		t.Fatalf("second rescan: %d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if len(s.strayOldCredentials()) != 0 {
		t.Fatal("a refused rescan scanned")
	}
	// The Delete button's own rescan respects the same limit (no error).
	if rec := doReq(h, "POST", "/api/security-notices/old-credentials/delete", "super", "{}"); rec.Code != http.StatusOK {
		t.Fatalf("delete within the interval: %d %s", rec.Code, rec.Body.String())
	}
	// Once the interval has passed, it scans again.
	s.oldCredStray.scanMu.Lock()
	s.oldCredStray.lastAsked = time.Now().Add(-strayRescanInterval - time.Second)
	s.oldCredStray.scanMu.Unlock()
	rec = doReq(h, "POST", "/api/security-notices/old-credentials/rescan", "super", "{}")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"found":1`) {
		t.Fatalf("rescan after the interval: %d %s", rec.Code, rec.Body.String())
	}
}

// The rescan route is super admin only (deny-by-default role table) and
// under the same cross-site rules as the delete route.
func TestOldCredentialRescanRoutePolicy(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	const route = "/api/security-notices/old-credentials/rescan"
	registered := false
	walkAPIRoutes(t, s, func(method, tmpl string) {
		if method == "POST" && tmpl == route {
			registered = true
		}
	})
	if !registered {
		t.Fatal("rescan route not registered")
	}
	for _, role := range []string{"agency_admin", "dispatch"} {
		for _, r := range []string{route, "/api/security-notices/old-credentials/delete"} {
			if routeAllowed(role, "POST", r) {
				t.Errorf("%s may call %s", role, r)
			}
		}
	}
	if !routeAllowed("super_admin", "POST", route) {
		t.Fatal("super_admin may not rescan")
	}
	for _, tok := range []string{"fireadmin", "firedispatch"} {
		if rec := doReq(h, "POST", route, tok, "{}"); rec.Code != http.StatusForbidden {
			t.Errorf("%s rescan = %d, want 403", tok, rec.Code)
		}
	}
	if rec := doReq(h, "POST", route, "", "{}"); rec.Code != http.StatusUnauthorized {
		t.Errorf("signed-out rescan = %d, want 401", rec.Code)
	}
	for _, r := range []string{route, "/api/security-notices/old-credentials/delete"} {
		req := httptest.NewRequest("POST", r, strings.NewReader("{}"))
		req.AddCookie(&http.Cookie{Name: "session", Value: "super"})
		req.Header.Set("Origin", "https://attacker.example")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "cross-site") {
			t.Errorf("cross-site %s = %d %s", r, rec.Code, rec.Body.String())
		}
	}
	if !s.oldCredStray.lastAsked.IsZero() {
		t.Fatal("a refused request scanned")
	}
}

// A path with markup in it travels as a JSON string in the paths list (not
// in the text), and notices.js writes each path with textContent.
func TestOldCredentialCopyPathsAreText(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	name := `<img src=x onerror=alert(1)>.json`
	p := filepath.Join(filepath.Dir(s.config.UsersFile), name)
	if err := os.WriteFile(p, []byte(`[{"username":"a","password_hash":"`+hashPassword("pw")+`"}]`), 0o600); err != nil {
		t.Skipf("file system refuses the name: %v", err)
	}
	s.refreshStrayOldCredentials(false)
	rec := doReq(h, "GET", "/api/security-notices", "super", "")
	if strings.Contains(rec.Body.String(), "<img") {
		t.Fatalf("markup not JSON-escaped: %s", rec.Body.String())
	}
	b := oldCredNotices(t, h)["old_credential_copies"]
	if len(b.Paths) != 1 || b.Paths[0] != p || strings.Contains(b.Text, name) {
		t.Fatalf("(B): %+v", b)
	}

	js, err := os.ReadFile(filepath.Join("web", "notices.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	if strings.Contains(src, "innerHTML") || strings.Contains(src, "insertAdjacentHTML") {
		t.Fatal("notices.js writes HTML")
	}
	for _, want := range []string{"line.textContent = p", "n.paths.slice(0, MAX_PATHS)", "const MAX_PATHS = 50", "' more'",
		"'Check again'", "/api/security-notices/old-credentials/rescan", "'Deleted ' + n + ' file(s).'"} {
		if !strings.Contains(src, want) {
			t.Errorf("notices.js lacks %q", want)
		}
	}
}
