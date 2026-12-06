// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// R-C10: the static server lists no folder, serves no dot-file and follows
// no link out of the web folder; API answers are not stored by the browser;
// recordings are cached privately for minutes only; one session holds a
// bounded number of sockets.
func TestStaticAndCacheHardening(t *testing.T) {
	s := newWebTestServer(t)
	web := t.TempDir()
	outside := t.TempDir()
	os.WriteFile(filepath.Join(web, "index.html"), []byte("<html>dash</html>"), 0o644)
	os.WriteFile(filepath.Join(web, "app.js"), []byte("1"), 0o644)
	os.Mkdir(filepath.Join(web, "vendor"), 0o755)
	os.WriteFile(filepath.Join(web, "vendor", "qr.js"), []byte("2"), 0o644)
	os.WriteFile(filepath.Join(web, ".env"), []byte("SECRET=1"), 0o644)
	os.Mkdir(filepath.Join(web, ".git"), 0o755)
	os.WriteFile(filepath.Join(web, ".git", "config"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside"), 0o644)
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(web, "leak.txt"))
	os.Symlink(outside, filepath.Join(web, "out"))
	s.config.WebDir = web
	h := s.webHandler()

	for path, want := range map[string]int{
		"/":               http.StatusOK,
		"/app.js":         http.StatusOK,
		"/vendor/qr.js":   http.StatusOK,
		"/vendor/":        http.StatusNotFound,
		"/.env":           http.StatusNotFound,
		"/.git/config":    http.StatusNotFound,
		"/leak.txt":       http.StatusNotFound,
		"/out/":           http.StatusNotFound,
		"/out/secret.txt": http.StatusNotFound,
	} {
		if rec := doReq(h, "GET", path, "super", ""); rec.Code != want {
			t.Errorf("%s: %d, want %d (%q)", path, rec.Code, want, rec.Body.String())
		}
	}

	if rec := doReq(h, "GET", "/api/users", "fireadmin", ""); rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("API answer Cache-Control %q", rec.Header().Get("Cache-Control"))
	}
	if rec := loginFrom(h, "198.51.100.90:1", `{"username":"x","password":""}`); rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("sign-in answer Cache-Control %q", rec.Header().Get("Cache-Control"))
	}

	var rels []func()
	for i := 0; i < sessionSocketsMax; i++ {
		rel, ok, _ := openSessionSocket("tok-"+t.Name(), "acct-"+t.Name())
		if !ok {
			t.Fatalf("socket %d refused", i)
		}
		rels = append(rels, rel)
	}
	if _, ok, _ := openSessionSocket("tok-"+t.Name(), "acct-"+t.Name()); ok {
		t.Fatal("a session opened more sockets than its limit")
	}
	rels[0]()
	rels[0]() // a second release does not free two
	if _, ok, _ := openSessionSocket("tok-"+t.Name(), "acct-"+t.Name()); !ok {
		t.Fatal("a closed socket did not free its place")
	}
	if _, ok, _ := openSessionSocket("tok-"+t.Name(), "acct-"+t.Name()); ok {
		t.Fatal("a double release freed two places")
	}
}

// R-C10: the Zello channel lookup builds its address only from a Zello Work
// network name: no address, port or path, and a saved bridge's password is
// not sent for another network.
func TestZelloNetworkNameValidated(t *testing.T) {
	for _, bad := range []string{"127.0.0.1:8443/a?x=", "example.com/x", "a b", "", "-x", "net@evil", "x.evil.example"} {
		if zelloNetworkOK(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, good := range []string{"myorg", "https://myorg.zellowork.com/", "My-Org2"} {
		if !zelloNetworkOK(good) {
			t.Errorf("%q refused", good)
		}
	}
	s := newWebTestServer(t)
	h := s.webHandler()
	rec := doReq(h, "POST", "/api/zello-channels", "super", `{"network":"127.0.0.1:9/a?x=","api_key":"k","username":"u","password":"p"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("loopback network: %d %s", rec.Code, rec.Body.String())
	}
}

// S-C8: sockets are limited per account as well as per session (150
// sessions of one account held 2,400), and one account has at most
// webSessionsPerAccount sessions: one more sign-in ends the least recently
// used, and that browser's sign-in page says why.
func TestSC8SocketsAndSessionsPerAccount(t *testing.T) {
	acct := "acct-" + t.Name()
	var rels []func()
	opened := 0
	for sess := 0; sess < 150; sess++ {
		for i := 0; i < sessionSocketsMax; i++ {
			rel, ok, why := openSessionSocket(fmt.Sprintf("tok-%s-%d", t.Name(), sess), acct)
			if !ok {
				if !strings.Contains(why, "this account") {
					t.Fatalf("refusal reason %q", why)
				}
				continue
			}
			opened++
			rels = append(rels, rel)
		}
	}
	if opened != accountSocketsMax {
		t.Fatalf("one account held %d sockets, want %d", opened, accountSocketsMax)
	}
	if _, ok, _ := openSessionSocket("tok-other", "acct-other-"+t.Name()); !ok {
		t.Fatal("another account was refused")
	}
	for _, r := range rels {
		r()
	}

	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(1000, 100000, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s)
	h := s.webHandler()
	var first *http.Cookie
	for i := 0; i <= webSessionsPerAccount; i++ {
		rec := loginCookie(h, "203.0.113.20:1", realLogin)
		if rec.Code != http.StatusOK {
			t.Fatalf("sign-in %d: %d", i, rec.Code)
		}
		if i == 0 {
			for _, c := range rec.Result().Cookies() {
				if c.Name == "session" {
					first = c
				}
			}
		}
	}
	n := 0
	s.mu.RLock()
	for _, sess := range s.webSessions {
		if sess.adminKey == userKey("fire", "real") {
			n++
		}
	}
	s.mu.RUnlock()
	if n != webSessionsPerAccount {
		t.Fatalf("%d sessions of one account, want %d", n, webSessionsPerAccount)
	}
	req := httptest.NewRequest("GET", "/api/session", nil)
	req.AddCookie(first)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "more than 50 browsers") {
		t.Fatalf("the oldest session's sign-in page: %d %s", rec.Code, rec.Body.String())
	}
}
