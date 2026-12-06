// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const deskLogin = `{"agency_id":"fire","username":"desk","password":"desk-password"}`

func addDeskDispatcher(s *Server) {
	cheap, _ := bcrypt.GenerateFromPassword([]byte("desk-password"), bcrypt.MinCost)
	s.webAdmins[userKey("fire", "desk")] = &WebAdmin{Username: "desk", Role: "dispatch", AgencyID: "fire",
		PasswordHash: string(cheap)}
}

// holdSharedSlots fills every shared password-check slot and the normal
// queue with strangers whose checks block until the returned func is called.
func holdSharedSlots(t *testing.T, h http.Handler) func() {
	t.Helper()
	release := make(chan struct{})
	prev := checkDashboardPassword
	checkDashboardPassword = func(pw, hash string) bool {
		if pw == "flood" {
			<-release
		}
		return checkPassword(pw, hash)
	}
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			loginCookie(h, fmt.Sprintf("[2001:db8:%x::1]:7000", i+1), `{"username":"nosuch","password":"flood"}`)
		}(i)
	}
	time.Sleep(150 * time.Millisecond)
	return func() {
		close(release)
		wg.Wait()
		checkDashboardPassword = prev
	}
}

// S-C1: a valid known-device cookie of ANOTHER account (a dispatcher's) used
// against the admin's account from many addresses does not take the reserved
// password-check slots: the admin, known by cookie or address, still signs in.
func TestSC1OtherAccountsCookieCannotFillReservedSlots(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(1000, 100000, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s)
	addDeskDispatcher(s)
	h := s.webHandler()
	adminFirst := loginCookie(h, "203.0.113.20:6000", realLogin)
	adminCookie := deviceCookie(t, adminFirst)
	deskCookie := deviceCookie(t, loginCookie(h, "198.51.100.9:1", deskLogin))

	done := holdSharedSlots(t, h)
	// The dispatcher's cookie, aimed at the admin's account, from many /64s
	// of one /48 (the round-2 reproduction) and from other /48s.
	var wg sync.WaitGroup
	codes := make(chan int, 120)
	for i := 0; i < 120; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			addr := fmt.Sprintf("[2001:db8:77:%x::1]:1", i)
			if i%2 == 1 {
				addr = fmt.Sprintf("[2001:db8:%x:1::1]:1", 0x1000+i)
			}
			codes <- loginCookie(h, addr, `{"agency_id":"fire","username":"real","password":"flood"}`, deskCookie).Code
		}(i)
	}
	time.Sleep(150 * time.Millisecond)
	byAddr := loginCookie(h, "203.0.113.20:6001", realLogin)
	byCookie := loginCookie(h, "192.0.2.200:1", realLogin, adminCookie)
	done()
	wg.Wait()
	if byAddr.Code != http.StatusOK {
		t.Fatalf("admin from its known address during the attack: %d %s", byAddr.Code, byAddr.Body.String())
	}
	if byCookie.Code != http.StatusOK {
		t.Fatalf("admin with its known cookie during the attack: %d %s", byCookie.Code, byCookie.Body.String())
	}

	// The dispatcher's cookie on its OWN account from many addresses holds
	// one check at a time (per cookie), not a slot per address.
	g := webPasswordGate
	rel, ok := g.reserveFor("192.0.2.1", "abc", true)
	if !ok {
		t.Fatal("first check of a cookie refused")
	}
	if _, ok := g.reserveFor("192.0.2.2", "abc", true); ok {
		t.Fatal("a second check of the same cookie from another address was let in")
	}
	rel()
}

// S-C1: each account's reserved share is its own: one account holding its
// share and queue does not take another's, and a full share falls back to
// the normal queue rather than failing.
func TestSC1ReservedShareIsPerAccount(t *testing.T) {
	g := newLoginGate(1, 4, 300*time.Millisecond)
	shared, _ := g.slot() // the only shared slot
	held, ok := g.slot("fire:desk")
	if !ok {
		t.Fatal("desk's reserved check refused")
	}
	// desk's queue (2) fills; a third desk request waits in the normal queue.
	results := make(chan bool, 3)
	for i := 0; i < 3; i++ {
		go func() { _, ok := g.slot("fire:desk"); results <- ok }()
	}
	time.Sleep(50 * time.Millisecond)
	other, ok := g.slot("fire:real")
	if !ok {
		t.Fatal("another account's reserved check was taken by desk's requests")
	}
	other()
	for i := 0; i < 3; i++ {
		if <-results {
			t.Fatal("desk got a second check while its share and the shared slot were held")
		}
	}
	held()
	shared()
}

// S-C2: the known-device cookie stops working when the account's password
// is changed or reset, when it is disabled (and stays dead after enable),
// deleted and re-created, its role changes, or the browser signs out.
func TestSC2KnownCookieDiesWithCredentialGeneration(t *testing.T) {
	type step struct {
		name   string
		change func(s *Server, h http.Handler, c, sess *http.Cookie)
	}
	steps := []step{
		{"password reset", func(s *Server, h http.Handler, c, sess *http.Cookie) {
			s.mu.Lock()
			hash, _ := bcrypt.GenerateFromPassword([]byte("right-password"), bcrypt.MinCost) // same password, new hash
			s.webAdmins[userKey("fire", "real")].PasswordHash = string(hash)
			s.revokeWebSessionsLocked(userKey("fire", "real"), "")
			s.mu.Unlock()
		}},
		{"disable and enable", func(s *Server, h http.Handler, c, sess *http.Cookie) {
			s.mu.Lock()
			a := s.webAdmins[userKey("fire", "real")]
			a.Disabled = &AccountDisabled{At: time.Now().Format(time.RFC3339)}
			s.revokeWebSessionsLocked(userKey("fire", "real"), "")
			a.Disabled = nil
			s.mu.Unlock()
		}},
		{"delete and re-create", func(s *Server, h http.Handler, c, sess *http.Cookie) {
			s.mu.Lock()
			delete(s.webAdmins, userKey("fire", "real"))
			s.revokeWebSessionsLocked(userKey("fire", "real"), "")
			s.mu.Unlock()
			addRealAdmin(s)
		}},
		{"role change", func(s *Server, h http.Handler, c, sess *http.Cookie) {
			s.mu.Lock()
			s.webAdmins[userKey("fire", "real")].Role = "dispatch"
			s.mu.Unlock()
		}},
		{"sign-out", func(s *Server, h http.Handler, c, sess *http.Cookie) {
			req := httptest.NewRequest("POST", "/api/logout", nil)
			req.AddCookie(c)
			req.AddCookie(sess)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			cleared := false
			for _, rc := range rec.Result().Cookies() {
				if rc.Name == knownDeviceCookie && rc.MaxAge < 0 {
					cleared = true
				}
			}
			if !cleared {
				t.Fatal("sign-out did not clear the known-device cookie")
			}
		}},
	}
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			s := newWebTestServer(t)
			s.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
			freshGate(t, newLoginGate(4, 64, 2*time.Second))
			addRealAdmin(s)
			h := s.webHandler()
			first := loginCookie(h, "203.0.113.20:1", realLogin)
			c := deviceCookie(t, first)
			var sess *http.Cookie
			for _, rc := range first.Result().Cookies() {
				if rc.Name == "session" {
					sess = rc
				}
			}
			req := httptest.NewRequest("POST", "/api/login", nil)
			req.AddCookie(c)
			s.mu.RLock()
			snap := *s.webAdmins[userKey("fire", "real")]
			s.mu.RUnlock()
			if kb := s.knownFor(req, "192.0.2.9", userKey("fire", "real"), &snap); kb.device == "" {
				t.Fatal("fresh cookie not known")
			}
			st.change(s, h, c, sess)
			s.mu.RLock()
			snap = *s.webAdmins[userKey("fire", "real")]
			s.mu.RUnlock()
			if kb := s.knownFor(req, "192.0.2.9", userKey("fire", "real"), &snap); kb.device != "" {
				t.Fatalf("cookie still known after %s", st.name)
			}
		})
	}
}

// S-C2: with the account under guard, a valid cookie never gives a guesser
// more tries: after one wrong password the cookie is a stranger's for a
// while (the round-2 run checked 120 of 120 guesses).
func TestSC2KnownCookieAddsNoGuesses(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s)
	h := s.webHandler()
	c := deviceCookie(t, loginCookie(h, "203.0.113.20:1", realLogin))
	for i := 0; i < 50; i++ { // the account goes under guard
		loginCookie(h, fmt.Sprintf("198.51.100.%d:1", 1+i/9), `{"agency_id":"fire","username":"real","password":"wrong"}`)
	}
	checked := 0
	for i := 0; i < 120; i++ {
		rec := loginCookie(h, fmt.Sprintf("192.0.2.%d:1", 10+i), `{"agency_id":"fire","username":"real","password":"wrong"}`, c)
		if rec.Code == http.StatusUnauthorized {
			checked++
		}
	}
	if checked > 1 {
		t.Fatalf("%d of 120 guesses with the cookie were checked under the guard, want at most 1", checked)
	}
}

// S-C6: one account signing in from thousands of addresses only pushes out
// its own known addresses; the admin's stays known.
func TestSC6KnownAddressesArePerAccount(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(1000, 100000, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s)
	addDeskDispatcher(s)
	h := s.webHandler()
	if rec := loginCookie(h, "203.0.113.20:1", realLogin); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	for i := 0; i < 2050; i++ {
		loginCookie(h, fmt.Sprintf("[2001:db8:a:%x::1]:1", i), deskLogin)
	}
	s.mu.RLock()
	snap := *s.webAdmins[userKey("fire", "real")]
	s.mu.RUnlock()
	req := httptest.NewRequest("POST", "/api/login", nil)
	if kb := s.knownFor(req, "203.0.113.20", userKey("fire", "real"), &snap); !kb.addr {
		t.Fatal("the admin's address was pushed out by another account's sign-ins")
	}
	s.loginLimit.mu.Lock()
	n := len(s.loginLimit.good[foldKey(userKey("fire", "desk"))])
	s.loginLimit.mu.Unlock()
	if n > goodAddrsKept {
		t.Fatalf("one account keeps %d addresses", n)
	}
	// An address is known only for the account it signed in to.
	if kb := s.knownFor(req, "2001:db8:a:5::1", userKey("fire", "real"), &snap); kb.known() {
		t.Fatal("the dispatcher's address counts as known for the admin")
	}
}

// S-C9: ten wrong passwords from a shared address lock it, but a browser
// there with a valid cookie for the account it signs in to still gets in;
// without the cookie, or after a wrong guess with it, it is refused.
func TestSC9KnownCookiePassesSharedAddressLock(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s)
	h := s.webHandler()
	c := deviceCookie(t, loginCookie(h, "192.0.2.80:1", realLogin))
	for i := 0; i < 10; i++ {
		loginCookie(h, "203.0.113.50:1", `{"agency_id":"fire","username":"other","password":"wrong"}`)
	}
	if rec := loginCookie(h, "203.0.113.50:2", realLogin); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("locked shared address without a cookie: %d", rec.Code)
	}
	rec := loginCookie(h, "203.0.113.50:3", realLogin, c)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner with its cookie at the locked shared address: %d %s", rec.Code, rec.Body.String())
	}
	c = deviceCookie(t, rec)
	if rec := loginCookie(h, "203.0.113.50:4", `{"agency_id":"fire","username":"real","password":"wrong"}`, c); rec.Code != http.StatusUnauthorized {
		t.Fatalf("one wrong guess with the cookie: %d", rec.Code)
	}
	if rec := loginCookie(h, "203.0.113.50:5", realLogin, c); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after a wrong guess the cookie still passed the address lock: %d", rec.Code)
	}
}

// S-C9: a brand-new device of the real owner is refused while the account
// is under guard; a super admin can clear the guard (an agency admin
// cannot), and the device then signs in.
func TestSC9SuperAdminClearsSignInGuard(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s)
	s.users[userKey("fire", "real")] = &UserAccount{Username: "real", AgencyID: "fire", Role: "admin"}
	h := s.webHandler()
	for i := 0; i < 50; i++ {
		loginCookie(h, fmt.Sprintf("198.51.100.%d:1", 1+i/9), `{"agency_id":"fire","username":"real","password":"wrong"}`)
	}
	if rec := loginCookie(h, "192.0.2.60:1", realLogin); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("new device under guard: %d", rec.Code)
	}
	users := doReq(h, "GET", "/api/users?agency=fire", "super", "")
	if !strings.Contains(users.Body.String(), `"signin_guarded":true`) {
		t.Fatalf("users list does not show the lock: %s", users.Body.String())
	}
	if rec := doReq(h, "POST", "/api/users/real/clear-signin-lock?agency=fire", "fireadmin", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("agency admin cleared the lock: %d", rec.Code)
	}
	if rec := doReq(h, "POST", "/api/users/real/clear-signin-lock?agency=fire", "super", ""); rec.Code != http.StatusOK {
		t.Fatalf("super admin clear: %d %s", rec.Code, rec.Body.String())
	}
	if rec := loginCookie(h, "192.0.2.60:2", realLogin); rec.Code != http.StatusOK {
		t.Fatalf("new device after the clear: %d %s", rec.Code, rec.Body.String())
	}
}

// S-C2: a deleted login's known addresses do not carry over to a new account
// made later under the same name; a password reset keeps them (the owner's
// usual address still passes a guard with the new password).
func TestSC2KnownAddressesOnResetAndDelete(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	addRealAdmin(s)
	h := s.webHandler()
	loginCookie(h, "203.0.113.20:1", realLogin)
	key := userKey("fire", "real")
	known := func() bool {
		s.mu.RLock()
		snap := *s.webAdmins[key]
		s.mu.RUnlock()
		return s.knownFor(httptest.NewRequest("POST", "/api/login", nil), "203.0.113.20", key, &snap).addr
	}
	s.mu.Lock()
	s.revokeWebSessionsLocked(key, "") // a reset by an admin
	s.mu.Unlock()
	if !known() {
		t.Fatal("a password reset forgot the owner's usual address")
	}
	s.mu.Lock()
	delete(s.webAdmins, key)
	s.revokeWebSessionsLocked(key, "")
	s.mu.Unlock()
	addRealAdmin(s)
	if known() {
		t.Fatal("a re-created account inherited the deleted one's known address")
	}
}
