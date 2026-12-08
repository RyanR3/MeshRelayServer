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
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const realLogin = `{"agency_id":"fire","username":"real","password":"right-password"}`

func addRealAdmin(s *Server) {
	cheap, _ := bcrypt.GenerateFromPassword([]byte("right-password"), bcrypt.MinCost)
	s.webAdmins[userKey("fire", "real")] = &WebAdmin{Username: "real", Role: "agency_admin", AgencyID: "fire",
		PasswordHash: string(cheap)}
}

func loginCookie(h http.Handler, addr, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = addr
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func deviceCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == knownDeviceCookie {
			if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
				t.Fatalf("known-device cookie flags: %+v", c)
			}
			if strings.Contains(c.Value, "real") {
				t.Fatalf("known-device cookie names the account: %q", c.Value)
			}
			return c
		}
	}
	t.Fatal("no known-device cookie after a sign-in")
	return nil
}

// R-C4: strangers sending from many addresses (a new IPv6 /48 for each try)
// keep every shared password-check slot and the whole queue busy. A browser
// that has signed in before, by its address or its known-device cookie,
// still signs in at once.
func TestLoginFloodSparesKnownBrowsers(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(1000, 100000, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s)
	h := s.webHandler()

	first := loginCookie(h, "203.0.113.20:6000", realLogin)
	if first.Code != http.StatusOK {
		t.Fatalf("first sign-in: %d %s", first.Code, first.Body.String())
	}
	cookie := deviceCookie(t, first)

	release := make(chan struct{})
	prev := checkDashboardPassword
	checkDashboardPassword = func(pw, hash string) bool {
		if pw != "right-password" {
			<-release
		}
		return checkPassword(pw, hash)
	}
	t.Cleanup(func() { checkDashboardPassword = prev })

	var wg sync.WaitGroup
	for i := 0; i < 300; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			loginCookie(h, fmt.Sprintf("[2001:db8:%x::1]:7000", i+1), `{"username":"nosuch","password":"guess"}`)
		}(i)
	}
	time.Sleep(150 * time.Millisecond) // let the flood take every shared slot

	stranger := loginCookie(h, "198.51.100.77:1", realLogin)
	sameAddr := loginCookie(h, "203.0.113.20:6001", realLogin)
	newAddrCookie := loginCookie(h, "192.0.2.200:1", realLogin, cookie)
	close(release)
	wg.Wait()
	if stranger.Code != http.StatusServiceUnavailable {
		t.Logf("a stranger during the flood got %d (expected 503 while the shared slots are full)", stranger.Code)
	}
	if sameAddr.Code != http.StatusOK {
		t.Fatalf("known address during the flood: %d %s", sameAddr.Code, sameAddr.Body.String())
	}
	if newAddrCookie.Code != http.StatusOK {
		t.Fatalf("known browser (cookie) from a new address during the flood: %d %s", newAddrCookie.Code, newAddrCookie.Body.String())
	}
}

// R-C4: an IPv6 /48 counts as one place for wrong passwords and for checks in
// progress, however many /64s it sends from.
func TestIPv6Slash48SharesOneLimit(t *testing.T) {
	g := newLoginGate(4, 64, time.Second)
	for i := 0; i < net48InFlight; i++ {
		if _, ok := g.reserve(fmt.Sprintf("2001:db8:5:%x::1", i)); !ok {
			t.Fatalf("reservation %d refused", i)
		}
	}
	if _, ok := g.reserve("2001:db8:5:ffff::1"); ok {
		t.Fatal("a /48 held more checks at once than its share")
	}
	if _, ok := g.reserve("2001:db8:5:ffff::1", true); !ok {
		t.Fatal("a known browser in that /48 was refused")
	}

	prev := checkDashboardPassword // a wrong guess answers at once
	checkDashboardPassword = func(pw, hash string) bool { return pw != "guess" && checkPassword(pw, hash) }
	t.Cleanup(func() { checkDashboardPassword = prev })
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(10, 100000, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s)
	h := s.webHandler()
	for i := 0; i < net48FailMax; i++ {
		loginCookie(h, fmt.Sprintf("[2001:db8:6:%x::1]:1", i), `{"username":"nosuch","password":"guess"}`)
	}
	if rec := loginCookie(h, "[2001:db8:6:ffff::1]:1", realLogin); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a new /64 of a /48 that guessed %d times: %d", net48FailMax, rec.Code)
	}
	if rec := loginCookie(h, "[2001:db8:7::1]:1", realLogin); rec.Code != http.StatusOK {
		t.Fatalf("another /48: %d %s", rec.Code, rec.Body.String())
	}
}

// R-C5: the addresses that signed in, and the known-device key, survive a
// restart (a 0600 file next to web_admins.json). With the account under
// guard after wrong passwords from many addresses, its owner still gets in
// from a known address or a known browser; a new address does not.
func TestKnownSignInsSurviveRestart(t *testing.T) {
	s1 := newWebTestServer(t)
	s1.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s1)
	first := loginCookie(s1.webHandler(), "203.0.113.20:6000", realLogin)
	if first.Code != http.StatusOK {
		t.Fatalf("first sign-in: %d", first.Code)
	}
	cookie := deviceCookie(t, first)
	path := filepath.Join(filepath.Dir(s1.config.WebAdminsFile), webKnownFileName)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%s: %v %v", webKnownFileName, fi, err)
	}

	// "Restart": a new server on the same data folder.
	s2 := newWebTestServer(t)
	s2.config = s1.config
	s2.webAdmins = s1.webAdmins
	s2.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
	h := s2.webHandler()
	for i := 0; i < 50; i++ { // the account goes under guard
		loginCookie(h, fmt.Sprintf("198.51.100.%d:1", 1+i/9), `{"agency_id":"fire","username":"real","password":"wrong-guess-1"}`)
	}
	if rec := loginCookie(h, "192.0.2.50:1", realLogin); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a new address while the account is under guard: %d", rec.Code)
	}
	if rec := loginCookie(h, "203.0.113.20:6002", realLogin); rec.Code != http.StatusOK {
		t.Fatalf("the owner's address after a restart: %d %s", rec.Code, rec.Body.String())
	}
	if rec := loginCookie(h, "192.0.2.51:1", realLogin, cookie); rec.Code != http.StatusOK {
		t.Fatalf("the owner's browser from a new address after a restart: %d %s", rec.Code, rec.Body.String())
	}
	forged := *cookie
	// Changed for certain: now and then the value already ends in "AA", and
	// the "forgery" was the owner's own cookie.
	tail := "AA"
	if strings.HasSuffix(cookie.Value, tail) {
		tail = "BB"
	}
	forged.Value = cookie.Value[:len(cookie.Value)-2] + tail
	if rec := loginCookie(h, "192.0.2.52:1", realLogin, &forged); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a forged known-device cookie passed the guard: %d", rec.Code)
	}
}

// R-C4: a flood of refused sign-ins from locked addresses writes a few log
// lines a second, not one per try; the next line says how many were left out.
func TestLockedSignInRefusalsLogBounded(t *testing.T) {
	now := time.Unix(1900000000, 0)
	written := 0
	for i := 0; i < 1000; i++ {
		if _, ok := lockedLoginLogAllowed(now); ok {
			written++
		}
	}
	if written != 5 {
		t.Fatalf("%d lines in one second, want 5", written)
	}
	note, ok := lockedLoginLogAllowed(now.Add(time.Second))
	if !ok || !strings.Contains(note, "995 more") {
		t.Fatalf("next line: %v %q", ok, note)
	}
}
