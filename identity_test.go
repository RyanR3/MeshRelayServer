// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- helpers -------------------------------------------------------------------

// identityServer: two agencies (a1, a2), a super admin session "super"
// (root) and an agency admin session "a1admin" (chief, agency a1).
func identityServer(t *testing.T) (*Server, *secSink, http.Handler) {
	t.Helper()
	s, sink := newSecServer(t)
	s.webSessions = map[string]*WebSession{}
	s.agencies["default"] = &Agency{ID: "default", Name: "Watchtower", MaxUsers: 100}
	addTestSession(s, "super", "root", "super_admin", "")
	addTestSession(s, "a1admin", "chief", "agency_admin", "a1")
	s.users[userKey("a1", "chief")] = &UserAccount{Username: "chief", AgencyID: "a1", Role: "admin", Password: tv("chief", "chief-password-1")}
	return s, sink, s.webHandler()
}

// enrollSecure: a phone scans a one-time QR for user and signs in with the
// secure protocol. Returns the phone and its device key.
func enrollSecure(t *testing.T, s *Server, sink *secSink, port int, user, agency string) (*secPhone, string) {
	t.Helper()
	s.mu.Lock()
	tok := s.GenerateEnrollmentToken(user, agency)
	s.mu.Unlock()
	p := &secPhone{t: t, s: s, sink: sink, addr: udp(port)}
	if st := p.signIn(user, agency, tok); st != 1 {
		t.Fatalf("QR sign-in of %s: %d %q", user, st, p.msg)
	}
	key := devkeySuffixFromMessage(p.msg)
	if len(key) != 64 {
		t.Fatalf("no device key in %q", p.msg)
	}
	// The QR's retry grace is over (all test phones share one IP).
	s.mu.Lock()
	for t2, et := range s.enrollmentTokens {
		if et.Token == tok {
			delete(s.enrollmentTokens, t2)
		}
	}
	s.mu.Unlock()
	return p, key
}

// secTry signs in from a fresh address with the secure protocol.
func secTry(t *testing.T, s *Server, sink *secSink, port int, user, agency, cred string) (byte, string) {
	t.Helper()
	p := &secPhone{t: t, s: s, sink: sink, addr: udp(port)}
	st := p.signIn(user, agency, cred)
	return st, p.msg
}

// revokedNotice returns the message of the "session ended" notice sent to a
// phone (plain, or inside its secure session when phone is given).
func revokedNotice(t *testing.T, sink *secSink, addr *net.UDPAddr, phone *secPhone) string {
	t.Helper()
	var pkts [][]byte
	if phone != nil {
		pkts, _ = phone.recv(addr)
	} else {
		pkts = sink.take(addr)
	}
	for _, p := range pkts {
		if len(p) >= 4 && p[0] == PacketTypeAuthResponse && p[1] == AuthStatusRevoked {
			n := int(binary.BigEndian.Uint16(p[2:4]))
			return string(p[4 : 4+n])
		}
	}
	return ""
}

func mustCode(t *testing.T, rec interface {
	Result() *http.Response
}, want int, what string) {
	t.Helper()
	if got := rec.Result().StatusCode; got != want {
		t.Fatalf("%s: HTTP %d, want %d", what, got, want)
	}
}

// --- rename ----------------------------------------------------------------------

// A rename keeps the phones enrolled under the old name signing in, with
// their device keys only, without an app update or a new QR code. Before
// v4.14 the rename deleted every device key (user.Devices = nil), so the
// phone failed with "Invalid username or password" under either name.
func TestRenameKeepsEnrolledPhones(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	dev, key := enrollSecure(t, s, sink, 5001, "alice", "a1")
	join(s, dev.addr, "Medic1", 0)
	pw := udp(5002) // a phone signed in with the password
	mustLogin(t, s, sink, pw, "alice", "a1", "alice-password-1")
	join(s, pw, "Medic2", 0)
	devID := s.users["a1:alice"].Devices[0].ID

	rec := doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2"}`)
	mustCode(t, rec, 200, "rename")
	u := s.users["a1:alice2"]
	if u == nil || s.users["a1:alice"] != nil || len(u.Devices) != 1 {
		t.Fatalf("after rename: %+v", u)
	}
	if len(u.FormerLogins) != 1 || u.FormerLogins[0].Name != "alice" || u.FormerLogins[0].AgencyID != "a1" ||
		strings.Join(u.FormerLogins[0].Devices, ",") != devID || u.FormerLogins[0].ChangedBy != "root" {
		t.Fatalf("former logins: %+v", u.FormerLogins)
	}

	// Live sessions: the device-key phone stays connected, now under the new
	// account key; the password phone is told to sign in with the new name.
	if !s.isAuthenticated(dev.addr) || s.authAccounts[dev.addr.String()] != "a1:alice2" || s.clients["a1:Medic1"].Account != "a1:alice2" {
		t.Fatalf("device session not kept: auth=%v acct=%q", s.isAuthenticated(dev.addr), s.authAccounts[dev.addr.String()])
	}
	if s.isAuthenticated(pw) || s.clients["a1:Medic2"] != nil {
		t.Fatal("password session survived the rename")
	}
	if msg := revokedNotice(t, sink, pw, nil); !strings.Contains(msg, "alice2") {
		t.Fatalf("password phone notice = %q", msg)
	}

	// The phone signs in again exactly as it did before: old name + its key.
	// It is not told to use the new name: the server holds only verifiers
	// (credentials.go), so it has none of this key for the new name.
	st, msg := secTry(t, s, sink, 5003, "alice", "a1", key)
	if st != 1 || strings.Contains(msg, "login=") {
		t.Fatalf("secure, old name + device key: %d %q", st, msg)
	}
	if st, _ := secTry(t, s, sink, 5004, "alice", "", key); st != 1 {
		t.Fatal("secure, old name without agency + device key refused")
	}
	if st, _ := secTry(t, s, sink, 5005, "alice2", "a1", key); st == 1 {
		t.Fatal("the device key signed in under a name it has no verifier for")
	}

	// Never the password or a QR code through the old name.
	if st, _ := secTry(t, s, sink, 5007, "alice", "a1", "alice-password-1"); st == 1 {
		t.Fatal("password accepted through a former login")
	}
	s.mu.Lock()
	tok := s.GenerateEnrollmentToken("alice2", "a1")
	s.mu.Unlock()
	if st, _ := secTry(t, s, sink, 5008, "alice", "a1", tok); st == 1 {
		t.Fatal("QR token accepted through a former login")
	}
	// The password's verifier is salted with the old name: it does not sign
	// in under the new one until an admin sets a new password (the rename
	// said so).
	if login(t, s, sink, udp(5010), "alice2", "a1", "alice-password-1") {
		t.Fatal("the old password's verifier signed in under the new name")
	}
	if !strings.Contains(rec.Body.String(), "set a new password") {
		t.Fatalf("rename did not warn about the password: %s", rec.Body)
	}
	mustCode(t, doReq(h, "PUT", "/api/users/alice2?agency=a1", "super", `{"password":"alice-new-password-2"}`), 200, "new password")
	if !login(t, s, sink, udp(5013), "alice2", "a1", "alice-new-password-2") {
		t.Fatal("the new password under the new name refused")
	}
	if len(s.users["a1:alice2"].FormerLogins) != 1 {
		t.Fatal("the former login was released while its phone still needs it")
	}
	if st, _ := secTry(t, s, sink, 5012, "alice", "a1", key); st != 1 {
		t.Fatal("the enrolled phone stopped signing in")
	}
}

// Nobody else can take a former login name while a phone may still use it:
// not as a new account (any letter case), not by renaming another account,
// not as a JOIN callsign. Other agencies are not affected.
func TestFormerLoginIsReserved(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a1", "bob", "bob-password-11")
	dev, _ := enrollSecure(t, s, sink, 5101, "alice", "a1")
	join(s, dev.addr, "alice", 0)
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2"}`), 200, "rename")

	for _, name := range []string{"alice", "ALICE"} {
		rec := doReq(h, "POST", "/api/users", "super", `{"username":"`+name+`","password":"another-password-1","agency_id":"a1"}`)
		mustCode(t, rec, http.StatusConflict, "create "+name+" in a1")
		rec = doReq(h, "POST", "/api/users", "a1admin", `{"username":"`+name+`","password":"another-password-1"}`)
		mustCode(t, rec, http.StatusConflict, "agency admin creates "+name)
	}
	if _, err := s.AddUser("Alice", "", "another-password-1", "a1", "user"); err == nil {
		t.Fatal("AddUser took a former login name")
	}
	mustCode(t, doReq(h, "PUT", "/api/users/bob?agency=a1", "super", `{"new_username":"Alice"}`), http.StatusConflict, "rename bob to Alice")
	mustCode(t, doReq(h, "POST", "/api/users", "super", `{"username":"alice","password":"another-password-1","agency_id":"a2"}`), 200, "alice in a2")

	// JOIN: the renamed account's phone keeps its callsign; bob cannot take it.
	bobAddr := udp(5102)
	mustLogin(t, s, sink, bobAddr, "bob", "a1", "bob-password-11")
	for _, cs := range []string{"alice", "Alice"} {
		join(s, bobAddr, cs, 0)
		if c := s.clients[userKey("a1", cs)]; c != nil && c.Account == "a1:bob" {
			t.Fatalf("bob joined as %q, a former login of another account", cs)
		}
	}
	join(s, dev.addr, "alice", 1)
	if c := s.clients["a1:alice"]; c == nil || c.Channel != 1 || c.Account != "a1:alice2" {
		t.Fatalf("renamed phone could not re-join under its callsign: %+v", c)
	}
	// Another account's credential under the former name does nothing.
	if login(t, s, sink, udp(5103), "alice", "a1", "bob-password-11") {
		t.Fatal("bob's password accepted under alice's former login")
	}
}

// Rename and move to another agency in the same edit: every session ends
// (the agency is part of a session), the phone connects again with its key
// and its old agency and name, and the old name stays reserved in the old
// agency.
func TestRenameAndMoveKeepsPhones(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	s.users["a1:alice"].ExternalSource, s.users["a1:alice"].ExternalID = "directory", "u-100"
	dev, key := enrollSecure(t, s, sink, 5201, "alice", "a1")
	join(s, dev.addr, "alice", 0)
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"al","new_agency_id":"a2"}`), 200, "rename+move")
	if s.isAuthenticated(dev.addr) {
		t.Fatal("session survived a move")
	}
	if msg := revokedNotice(t, sink, dev.addr, dev); !strings.Contains(msg, "moved") {
		t.Fatalf("notice = %q", msg)
	}
	u := s.users["a2:al"]
	if u == nil || u.ExternalID != "u-100" || u.ExternalSource != "directory" {
		t.Fatalf("external ID did not stay with the moved account: %+v", u)
	}
	// No "|login=" hint: the key has no verifier for the new name.
	st, msg := secTry(t, s, sink, 5202, "alice", "a1", key)
	if st != 1 || strings.Contains(msg, "login=") {
		t.Fatalf("old agency + old name + key: %d %q", st, msg)
	}
	if s.authAccounts[udp(5202).String()] != "a2:al" {
		t.Fatal("signed in to the wrong account")
	}
	mustCode(t, doReq(h, "POST", "/api/users", "super", `{"username":"alice","password":"another-password-1","agency_id":"a1"}`), http.StatusConflict, "old name in old agency")
	if id, name, ok := s.LookupUserByExternalID("Directory", "u-100"); !ok || id != "a2" || name != "al" {
		t.Fatalf("lookup by external ID after the move: %v %q %q", ok, id, name)
	}
}

// A move without a rename: the phone still sends its old agency. That worked
// before through the name-only fallback for passwords; now the device key
// works too, and the old agency keeps the name reserved.
func TestMoveOnlyKeepsPhones(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	_, key := enrollSecure(t, s, sink, 5301, "alice", "a1")
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_agency_id":"a2"}`), 200, "move")
	if st, msg := secTry(t, s, sink, 5302, "alice", "a1", key); st != 1 || !strings.HasSuffix(msg, "|agency=a2") {
		t.Fatalf("moved phone: %d %q", st, msg)
	}
	if !login(t, s, sink, udp(5303), "alice", "a1", "alice-password-1") {
		t.Fatal("password with the old agency stopped working (worked before v4.14)")
	}
	// Signing in with the stale agency does not release the former login.
	if len(s.users["a2:alice"].FormerLogins) != 1 {
		t.Fatal("former login released by a sign-in that still sends the old agency")
	}
	mustCode(t, doReq(h, "POST", "/api/users", "super", `{"username":"alice","password":"another-password-1","agency_id":"a1"}`), http.StatusConflict, "old agency name")
}

// Renaming back gives the phones their name again; a case-only rename keeps
// the exact old spelling working (the verifier is salted with it).
func TestRenameBackAndCaseOnly(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	_, key := enrollSecure(t, s, sink, 5401, "alice", "a1")
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"Alice"}`), 200, "case rename")
	if st, _ := secTry(t, s, sink, 5402, "alice", "a1", key); st != 1 {
		t.Fatal("exact old spelling refused after a case-only rename")
	}
	mustCode(t, doReq(h, "PUT", "/api/users/Alice?agency=a1", "super", `{"new_username":"alice"}`), 200, "rename back")
	if u := s.users["a1:alice"]; u == nil || len(u.FormerLogins) != 0 {
		t.Fatalf("former login left after renaming back: %+v", u)
	}
	if st, msg := secTry(t, s, sink, 5403, "alice", "a1", key); st != 1 || strings.Contains(msg, "login=") {
		t.Fatalf("after renaming back: %d %q", st, msg)
	}
}

// Releasing a former login signs out the phones that used it; the name is
// free again. Signing out phones clears former logins too.
func TestReleaseFormerLogin(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a2", "zed", "zed-password-11")
	dev, key := enrollSecure(t, s, sink, 5501, "alice", "a1")
	join(s, dev.addr, "Medic1", 0)
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2"}`), 200, "rename")

	// Agency admins: own agency only (the ?agency= of another is ignored).
	mustCode(t, doReq(h, "POST", "/api/users/zed/former-logins/release?agency=a2", "a1admin", `{"name":"zed","agency_id":"a2"}`), http.StatusForbidden, "other agency")
	mustCode(t, doReq(h, "POST", "/api/users/alice2/former-logins/release?agency=a1", "a1admin", `{"name":"nobody"}`), http.StatusNotFound, "unknown former login")
	rec := doReq(h, "POST", "/api/users/alice2/former-logins/release?agency=a1", "a1admin", `{"name":"alice","agency_id":"a1"}`)
	mustCode(t, rec, 200, "release")
	if !strings.Contains(rec.Body.String(), `"phones_removed":1`) {
		t.Fatalf("release = %s", rec.Body)
	}
	if s.isAuthenticated(dev.addr) {
		t.Fatal("the released phone stayed connected")
	}
	if msg := revokedNotice(t, sink, dev.addr, dev); !strings.Contains(msg, "QR") {
		t.Fatalf("notice = %q", msg)
	}
	if st, _ := secTry(t, s, sink, 5502, "alice", "a1", key); st == 1 {
		t.Fatal("released former login still signs in")
	}
	mustCode(t, doReq(h, "POST", "/api/users", "super", `{"username":"alice","password":"another-password-1","agency_id":"a1"}`), 200, "name free again")

	// Sign out phones: nothing is left to use a former login.
	addUser(s, "a1", "carl", "carl-password-11")
	enrollSecure(t, s, sink, 5503, "carl", "a1")
	mustCode(t, doReq(h, "PUT", "/api/users/carl?agency=a1", "super", `{"new_username":"carl2"}`), 200, "rename carl")
	if _, err := s.SignOutDevices("a1", "carl2"); err != nil {
		t.Fatal(err)
	}
	if len(s.users["a1:carl2"].FormerLogins) != 0 {
		t.Fatal("former logins kept with no phone left")
	}
}

// An LMR bridge's gateway login and guests cannot be renamed or moved.
func TestRenameRefusedForGatewayAndGuests(t *testing.T) {
	s, _, h := identityServer(t)
	addUser(s, "a1", "gw", "gateway-password")
	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Name: "Radio", Username: "gw", OwnerAgencyID: "a1", Agencies: []string{"a1"}, Channel: 100, Enabled: true}
	rec := doReq(h, "PUT", "/api/users/gw?agency=a1", "super", `{"new_username":"gw2"}`)
	mustCode(t, rec, http.StatusConflict, "rename gateway")
	if !strings.Contains(rec.Body.String(), "gateway") || s.users["a1:gw"] == nil {
		t.Fatalf("gateway rename: %s", rec.Body)
	}
	mustCode(t, doReq(h, "PUT", "/api/users/gw?agency=a1", "super", `{"new_agency_id":"a2"}`), http.StatusConflict, "move gateway")
	exp := time.Now().Add(time.Hour)
	s.users["a1:guest-1"] = &UserAccount{Username: "guest-1", AgencyID: "a1", Role: "user", Password: tv("guest-1", "x"), GuestExpiresAt: &exp}
	mustCode(t, doReq(h, "PUT", "/api/users/guest-1?agency=a1", "super", `{"new_username":"g2"}`), http.StatusConflict, "rename guest")
	// Name and password edits still work.
	mustCode(t, doReq(h, "PUT", "/api/users/gw?agency=a1", "super", `{"name":"Gateway"}`), 200, "edit gateway name")
}

func TestFormerLoginLimitsAndPrune(t *testing.T) {
	u := &UserAccount{Username: "x", AgencyID: "a1", Devices: []*DeviceKey{{ID: "d1"}, {ID: "d2"}}}
	renameKeepsPhonesLocked(u, "a1", "y", "root", time.Now())
	if formerLoginCountAfterRename(u, "a1", "z") != 1 {
		t.Fatal("a rename with no phone on the current name adds no former login")
	}
	u.Username = "y"
	u.Devices = append(u.Devices, &DeviceKey{ID: "d3"})
	if formerLoginCountAfterRename(u, "a1", "z") != 2 || formerLoginCountAfterRename(u, "a1", "x") != 1 {
		t.Fatal("count after rename")
	}
	u.Devices = u.Devices[2:] // d1, d2 signed out
	if !pruneFormerLogins(u) || len(u.FormerLogins) != 0 {
		t.Fatalf("prune: %+v", u.FormerLogins)
	}
}

// --- disabled accounts --------------------------------------------------------------

// A disabled account cannot sign in by any path; the caller gets the answer
// a wrong password gets; live sessions end with a notice; enabling needs no
// new QR code.
func TestDisabledCannotSignInAnyPath(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	dev, key := enrollSecure(t, s, sink, 5601, "alice", "a1")
	join(s, dev.addr, "Medic1", 0)
	// alice also has a dashboard login (an agency admin).
	s.users["a1:alice"].Role = "admin"
	addTestSession(s, "alicedash", "alice", "agency_admin", "a1")
	s.webAdmins["a1:alice"].PasswordHash = hashPassword("alice-dashboard-pw")
	s.mu.Lock()
	tok := s.GenerateEnrollmentToken("alice", "a1")
	s.mu.Unlock()

	rec := doReq(h, "POST", "/api/users/alice/disable?agency=a1", "super", `{"reason":"left the agency"}`)
	mustCode(t, rec, 200, "disable")
	u := s.users["a1:alice"]
	if u.Disabled == nil || u.Disabled.By != "root" || u.Disabled.Reason != "left the agency" || u.Disabled.At == "" {
		t.Fatalf("disabled record: %+v", u.Disabled)
	}
	if len(u.Devices) != 1 || u.Password == nil {
		t.Fatal("disabling removed phones or the password")
	}
	// Live phone session ended, told why; dashboard session ended.
	if s.isAuthenticated(dev.addr) || len(s.clients) != 0 {
		t.Fatal("phone session survived the disable")
	}
	if msg := revokedNotice(t, sink, dev.addr, dev); msg != disabledNotice {
		t.Fatalf("notice = %q", msg)
	}
	if s.sessionFor("alicedash") != nil {
		t.Fatal("dashboard session survived the disable")
	}
	// The unused QR was spent; a new one is refused.
	if s.enrollmentTokens[tok] != nil {
		t.Fatal("unused QR kept for a disabled account")
	}
	mustCode(t, doReq(h, "POST", "/api/users/alice/enroll?agency=a1", "super", ""), http.StatusConflict, "QR for a disabled account")

	wrong := func(st byte, msg string) bool { return st == 0 && msg == "Invalid username or password" }
	if st, msg := secTry(t, s, sink, 5602, "alice", "a1", key); !wrong(st, msg) {
		t.Fatalf("secure device key: %d %q", st, msg)
	}
	if st, msg := secTry(t, s, sink, 5603, "alice", "a1", "alice-password-1"); !wrong(st, msg) {
		t.Fatalf("secure password: %d %q", st, msg)
	}
	ok, msg := loginWith(t, s, sink, udp(5604), "alice", "a1", "alice-password-1")
	if ok || msg != "Invalid username or password" {
		t.Fatalf("legacy password: %v %q", ok, msg)
	}
	if login(t, s, sink, udp(5605), "alice", "a1", key) {
		t.Fatal("legacy device key")
	}
	// A QR token issued before the disable (re-inserted) does not work either.
	s.mu.Lock()
	s.enrollmentTokens["t1"] = &EnrollmentToken{Token: "t1", Username: "alice", AgencyID: "a1", ExpiresAt: time.Now().Add(time.Minute)}
	s.mu.Unlock()
	if st, _ := secTry(t, s, sink, 5606, "alice", "a1", "t1"); st == 1 || login(t, s, sink, udp(5607), "alice", "a1", "t1") {
		t.Fatal("QR token for a disabled account")
	}
	if len(s.users["a1:alice"].Devices) != 1 {
		t.Fatal("a refused QR sign-in issued a device key")
	}
	// Dashboard: the right password gets the wrong-password answer.
	rec = doReq(h, "POST", "/api/login", "", `{"username":"alice","password":"alice-dashboard-pw","agency_id":"a1"}`)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "invalid username or password") {
		t.Fatalf("dashboard login: %d %s", rec.Code, rec.Body)
	}
	// After a rename the former login is refused the same way.
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2"}`), 200, "rename disabled")
	if st, _ := secTry(t, s, sink, 5608, "alice", "a1", key); st == 1 {
		t.Fatal("disabled account through a former login")
	}

	// Enabled again: the same phone key works, no new QR.
	mustCode(t, doReq(h, "POST", "/api/users/alice2/enable?agency=a1", "super", ""), 200, "enable")
	if st, _ := secTry(t, s, sink, 5609, "alice", "a1", key); st != 1 {
		t.Fatal("phone key refused after enable")
	}
	if rec := doReq(h, "POST", "/api/login", "", `{"username":"alice2","password":"alice-dashboard-pw","agency_id":"a1"}`); rec.Code != 200 {
		t.Fatalf("dashboard login after enable: %d %s", rec.Code, rec.Body)
	}
	// The activity log has both.
	var types []string
	for _, e := range s.activityLog.GetRecent(50) {
		types = append(types, e.Type)
	}
	all := strings.Join(types, ",")
	if !strings.Contains(all, "user_disabled") || !strings.Contains(all, "user_enabled") {
		t.Fatalf("activity log: %s", all)
	}
}

// A disabled phone that keeps retrying with the right key must not lock out
// the other phones behind the same address; wrong passwords still do.
func TestDisabledRetriesDoNotLockTheAddress(t *testing.T) {
	s, sink, h := identityServer(t)
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute)
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a1", "bob", "bob-password-11")
	mustCode(t, doReq(h, "POST", "/api/users/alice/disable?agency=a1", "super", ""), 200, "disable")
	for i := 0; i < 15; i++ {
		if login(t, s, sink, udp(5700+i), "alice", "a1", "alice-password-1") {
			t.Fatal("disabled account signed in")
		}
	}
	if !login(t, s, sink, udp(5720), "bob", "a1", "bob-password-11") {
		t.Fatal("another user behind the same address was locked out by a disabled phone's retries")
	}
	if locked, _, _ := s.pttAuthLimit.blocked(udp(0).IP.String()); locked {
		t.Fatal("address locked by a disabled phone's retries")
	}
	for i := 0; i < 10; i++ {
		login(t, s, sink, udp(5730+i), "alice", "a1", "not-the-password")
	}
	if locked, _, _ := s.pttAuthLimit.blocked(udp(0).IP.String()); !locked {
		t.Fatal("wrong passwords no longer lock the address (control)")
	}
}

func TestDisableRules(t *testing.T) {
	s, _, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a2", "zed", "zed-password-11")
	s.users["a1:boss"] = &UserAccount{Username: "boss", AgencyID: "a1", Role: "super_admin", Password: tv("boss", "boss-password-1")}
	s.webAdmins["a1:boss"] = &WebAdmin{Username: "boss", Role: "super_admin", PasswordHash: hashPassword("boss-password-1")}
	s.webAdmins["a1:desk"] = &WebAdmin{Username: "desk", AgencyID: "a1", Role: "dispatch", PasswordHash: hashPassword("desk-password-1")}

	// Agency admin: own agency's users and dispatch logins only.
	mustCode(t, doReq(h, "POST", "/api/users/alice/disable?agency=a1", "a1admin", `{"reason":"x"}`), 200, "agency admin, own user")
	mustCode(t, doReq(h, "POST", "/api/users/zed/disable?agency=a2", "a1admin", ""), http.StatusNotFound, "agency admin, other agency")
	if s.users["a2:zed"].Disabled != nil {
		t.Fatal("agency admin disabled another agency's user")
	}
	mustCode(t, doReq(h, "POST", "/api/users/boss/disable?agency=a1", "a1admin", ""), http.StatusForbidden, "agency admin, super admin")
	mustCode(t, doReq(h, "POST", "/api/users/chief/disable?agency=a1", "a1admin", ""), http.StatusForbidden, "agency admin, itself")
	mustCode(t, doReq(h, "POST", "/api/users/desk/disable?agency=a1", "a1admin", ""), 200, "agency admin, dispatch login")
	if s.webAdmins["a1:desk"].Disabled == nil {
		t.Fatal("dispatch login not disabled")
	}
	rec := doReq(h, "POST", "/api/login", "", `{"username":"desk","password":"desk-password-1","agency_id":"a1"}`)
	mustCode(t, rec, http.StatusUnauthorized, "disabled dispatch login")
	mustCode(t, doReq(h, "POST", "/api/users/desk/enable?agency=a1", "a1admin", ""), 200, "enable dispatch")
	mustCode(t, doReq(h, "POST", "/api/users/alice/disable?agency=a1", "a1admin", ""), 200, "again: no change")
	mustCode(t, doReq(h, "PUT", "/api/users/alice/external-id?agency=a1", "a1admin", `{"external_source":"x","external_id":"1"}`), http.StatusForbidden, "agency admin external id")

	// Super admins: anyone but themselves and the last one who can sign in.
	mustCode(t, doReq(h, "POST", "/api/users/zed/disable?agency=a2", "super", ""), 200, "super, other agency")
	addTestSession(s, "bosssess", "boss", "super_admin", "a1") // boss's own session (key a1:boss)
	mustCode(t, doReq(h, "POST", "/api/users/boss/disable?agency=a1", "bosssess", ""), http.StatusForbidden, "super admin disables itself")
	mustCode(t, doReq(h, "POST", "/api/users/boss/disable?agency=a1", "super", ""), 200, "one of two super admins")
	mustCode(t, doReq(h, "POST", "/api/users/boss/enable?agency=a1", "super", ""), 200, "enable boss")
	s.webAdmins[":root"].SSO = true // root now counts only through its provider
	rec = doReq(h, "POST", "/api/users/boss/disable?agency=a1", "super", "")
	mustCode(t, rec, http.StatusConflict, "last super admin")
	if !strings.Contains(rec.Body.String(), "last super admin") {
		t.Fatal(rec.Body.String())
	}
	s.webAdmins[":root"].SSO = false

	// Reason: plain text, bounded.
	mustCode(t, doReq(h, "POST", "/api/users/chief/disable?agency=a1", "super", `{"reason":"<script>"}`), http.StatusBadRequest, "markup in reason")
	mustCode(t, doReq(h, "POST", "/api/users/chief/disable?agency=a1", "super", `{"reason":"`+strings.Repeat("x", 301)+`"}`), http.StatusBadRequest, "long reason")

	// The Users list shows the state; agency admins see their agency only.
	var list []map[string]interface{}
	json.Unmarshal(doReq(h, "GET", "/api/users", "a1admin", "").Body.Bytes(), &list)
	seen := map[string]bool{}
	for _, u := range list {
		seen[u["username"].(string)] = u["disabled"] == true
		if u["agency_id"] != "a1" {
			t.Fatalf("agency admin sees %v", u)
		}
	}
	if !seen["alice"] || seen["chief"] {
		t.Fatalf("disabled flags: %v", seen)
	}
}

// An in-flight sign-in re-checks the account after the slow proof check: a
// disable, a password reset or a rename in between is honoured.
func TestSignInRaceWithAdminChanges(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	_, key := enrollSecure(t, s, sink, 5801, "alice", "a1")

	s.testSecAfterVerify = func() {
		s.testSecAfterVerify = nil
		doReq(h, "POST", "/api/users/alice/disable?agency=a1", "super", "")
	}
	if st, _ := secTry(t, s, sink, 5802, "alice", "a1", key); st == 1 {
		t.Fatal("sign-in completed for an account disabled in flight")
	}
	doReq(h, "POST", "/api/users/alice/enable?agency=a1", "super", "")

	s.testSecAfterVerify = func() {
		s.testSecAfterVerify = nil
		doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2"}`)
	}
	if st, _ := secTry(t, s, sink, 5803, "alice", "a1", "alice-password-1"); st == 1 {
		t.Fatal("password through a name renamed in flight")
	}
	// The key has no verifier for alice2 (never its name): refused before
	// any proof check.
	if st, msg := secTry(t, s, sink, 5804, "alice2", "a1", key); st == 1 {
		t.Fatalf("alice2 was never this device's name, yet it signed in: %q", msg)
	}
	// A device key in flight across a rename still signs in, through the
	// former login (and does not release it).
	s.testSecAfterVerify = func() {
		s.testSecAfterVerify = nil
		doReq(h, "PUT", "/api/users/alice2?agency=a1", "super", `{"new_username":"alice4"}`)
	}
	st, msg := secTry(t, s, sink, 5805, "alice", "a1", key)
	if st != 1 || strings.Contains(msg, "login=") || len(s.users["a1:alice4"].FormerLogins) == 0 {
		t.Fatalf("device key across a rename in flight: %d %q", st, msg)
	}
}

// A disabled LMR gateway login stops its bridge, and the dashboard says why.
func TestDisabledGatewayStopsBridge(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "gw", "gateway-password")
	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Name: "Radio", Username: "gw", OwnerAgencyID: "a1", Agencies: []string{"a1"}, Channel: 100, Enabled: true}
	gw := udp(5901)
	mustLogin(t, s, sink, gw, "gw", "a1", "gateway-password")
	join(s, gw, "gw", 100)
	mustCode(t, doReq(h, "POST", "/api/users/gw/disable?agency=a1", "a1admin", ""), 200, "disable gateway")
	if s.isAuthenticated(gw) || s.clients["a1:gw"] != nil {
		t.Fatal("gateway still connected")
	}
	if msg := revokedNotice(t, sink, gw, nil); msg != disabledNotice {
		t.Fatalf("gateway notice = %q", msg)
	}
	if !strings.Contains(doReq(h, "GET", "/api/lmr-bridges", "super", "").Body.String(), `"gateway_disabled":true`) {
		t.Fatal("bridge list does not say the gateway is disabled")
	}
	if !strings.Contains(doReq(h, "GET", "/api/my-agency/lmr-bridges", "a1admin", "").Body.String(), `"gateway_disabled":true`) {
		t.Fatal("agency bridge list does not say the gateway is disabled")
	}
	found := false
	for _, e := range s.activityLog.GetRecent(20) {
		found = found || (e.Type == "user_disabled" && strings.Contains(e.Details, "LMR bridge"))
	}
	if !found {
		t.Fatal("activity log does not say the bridge stopped")
	}
}

// A disabled account is not let in through single sign-on either.
func TestOIDCRefusesDisabledAccount(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	s.users[userKey("fire", "jdoe")] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "admin", Password: tv("jdoe", "x"),
		Disabled: &AccountDisabled{At: time.Now().Format(time.RFC3339), By: "root"}}
	if rec := ssoLogin(t, s, f, "meshrelay-fire-admins"); sessionCookie(rec) != "" {
		t.Fatal("SSO signed in a disabled account")
	}
	// The SSO login itself disabled (its groups then move it elsewhere).
	delete(s.users, userKey("fire", "jdoe"))
	rec := ssoLogin(t, s, f, "meshrelay-fire-admins")
	if sessionCookie(rec) == "" {
		t.Fatalf("SSO refused an enabled account: %d", rec.Code)
	}
	s.webAdmins[userKey("fire", "jdoe")].Disabled = &AccountDisabled{At: time.Now().Format(time.RFC3339)}
	if s.sessionFor(sessionCookie(rec)) != nil {
		t.Fatal("session of a disabled SSO login still valid")
	}
	if rec := ssoLogin(t, s, f, "meshrelay-ems-admins"); sessionCookie(rec) != "" {
		t.Fatal("a disabled SSO login came back under another group")
	}
}

// --- external IDs ---------------------------------------------------------------

func TestExternalIDs(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a2", "bob", "bob-password-11")

	mustCode(t, doReq(h, "PUT", "/api/users/alice/external-id?agency=a1", "super", `{"external_source":"Directory","external_id":"u-1"}`), 200, "set")
	if u := s.users["a1:alice"]; u.ExternalSource != "directory" || u.ExternalID != "u-1" {
		t.Fatalf("stored: %q %q", u.ExternalSource, u.ExternalID)
	}
	rec := doReq(h, "PUT", "/api/users/bob/external-id?agency=a2", "super", `{"external_source":"directory","external_id":"u-1"}`)
	mustCode(t, rec, http.StatusConflict, "duplicate")
	mustCode(t, doReq(h, "PUT", "/api/users/bob/external-id?agency=a2", "super", `{"external_source":"other","external_id":"u-1"}`), 200, "same id, other source")
	mustCode(t, doReq(h, "PUT", "/api/users/bob/external-id?agency=a2", "super", `{"external_source":"bad source!","external_id":"1"}`), http.StatusBadRequest, "bad source")
	mustCode(t, doReq(h, "PUT", "/api/users/bob/external-id?agency=a2", "super", `{"external_source":"x","external_id":""}`), http.StatusBadRequest, "half")
	mustCode(t, doReq(h, "PUT", "/api/users/bob/external-id?agency=a2", "super", `{"external_source":"x","external_id":"<b>"}`), http.StatusBadRequest, "markup")
	mustCode(t, doReq(h, "PUT", "/api/users/nobody/external-id?agency=a2", "super", `{"external_source":"x","external_id":"1"}`), http.StatusNotFound, "no user")
	mustCode(t, doReq(h, "PUT", "/api/users/alice/external-id?agency=a1", "a1admin", `{"external_source":"x","external_id":"9"}`), http.StatusForbidden, "agency admin")
	mustCode(t, doReq(h, "PUT", "/api/users/bob/external-id?agency=a2", "super", `{"external_source":"","external_id":""}`), 200, "clear")
	if s.users["a2:bob"].ExternalID != "" {
		t.Fatal("not cleared")
	}
	if a, n, ok := s.LookupUserByExternalID("directory", "u-1"); !ok || a != "a1" || n != "alice" {
		t.Fatal("lookup")
	}
	// Agencies.
	mustCode(t, doReq(h, "PUT", "/api/agencies/a1/external-id", "super", `{"external_source":"directory","external_id":"g-1"}`), 200, "agency set")
	mustCode(t, doReq(h, "PUT", "/api/agencies/a2/external-id", "super", `{"external_source":"directory","external_id":"g-1"}`), http.StatusConflict, "agency duplicate")
	mustCode(t, doReq(h, "PUT", "/api/agencies/a2/external-id", "a1admin", `{"external_source":"directory","external_id":"g-2"}`), http.StatusForbidden, "agency admin")
	if id, ok := s.LookupAgencyByExternalID("directory", "g-1"); !ok || id != "a1" {
		t.Fatal("agency lookup")
	}
	// An agency rename keeps it.
	mustCode(t, doReq(h, "PUT", "/api/agencies/a1", "super", `{"name":"Renamed"}`), 200, "agency rename")
	if id, ok := s.LookupAgencyByExternalID("directory", "g-1"); !ok || id != "a1" {
		t.Fatal("agency lookup after rename")
	}
	if !strings.Contains(doReq(h, "GET", "/api/agencies", "super", "").Body.String(), `"external_id":"g-1"`) {
		t.Fatal("agency list does not show it")
	}
	// Shown on the Users list (read-only for the agency admin of a1).
	if !strings.Contains(doReq(h, "GET", "/api/users", "a1admin", "").Body.String(), `"external_id":"u-1"`) {
		t.Fatal("users list does not show it")
	}
	// A rename keeps it.
	// (With a new password: the old one's verifier is salted with the old
	// name, credentials.go.)
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2","password":"alice-password-2"}`), 200, "rename")
	if a, n, ok := s.LookupUserByExternalID("directory", "u-1"); !ok || a != "a1" || n != "alice2" {
		t.Fatal("lookup after rename")
	}
	// Never sent to a phone.
	phone := udp(6001)
	sink.take(phone)
	mustLogin(t, s, sink, phone, "alice2", "a1", "alice-password-2")
	join(s, phone, "alice2", 0)
	for _, p := range sink.take(phone) {
		if strings.Contains(string(p), "u-1") || strings.Contains(string(p), "directory") {
			t.Fatalf("external ID sent to a phone: %q", p)
		}
	}
}

// New fields are written only when used: a file stays readable by v4.13.
func TestIdentityFieldsOmittedWhenUnused(t *testing.T) {
	b, _ := json.Marshal(&UserAccount{Username: "a", AgencyID: "x", PasswordHash: "h"})
	a, _ := json.Marshal(&Agency{ID: "x", Name: "X"})
	w, _ := json.Marshal(&WebAdmin{Username: "a", Role: "dispatch"})
	for _, js := range []string{string(b), string(a), string(w)} {
		for _, k := range []string{"external_id", "external_source", "former_logins", "disabled"} {
			if strings.Contains(js, `"`+k+`"`) {
				t.Fatalf("%s written when unused: %s", k, js)
			}
		}
	}
}

// --- export / import ---------------------------------------------------------------

func TestMigrationCarriesIdentity(t *testing.T) {
	src, sink, h := identityServer(t)
	addUser(src, "a1", "alice", "alice-password-1")
	addUser(src, "a1", "dora", "dora-password-11")
	_, key := enrollSecure(t, src, sink, 6101, "alice", "a1")
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2"}`), 200, "rename")
	src.users["a1:alice2"].ExternalSource, src.users["a1:alice2"].ExternalID = "directory", "u-1"
	src.users["a1:dora"].Disabled = &AccountDisabled{At: time.Now().UTC().Format(time.RFC3339), By: "root", Reason: "on leave"}
	src.agencies["a1"].ExternalSource, src.agencies["a1"].ExternalID = "directory", "g-1"
	file := exportFile(t, src, "", true)

	dst, dsink := migDest(t)
	dst.users["a1:taken"] = &UserAccount{Username: "taken", AgencyID: "a1", Password: verifierOn(dst, "taken", "x"), ExternalSource: "directory", ExternalID: "u-9"}
	res := importFile(t, dst, file, migrationOptions{CreateAgencies: true, UseIdentityKey: true}, "")
	if res.Users < 2 {
		t.Fatalf("import result %+v", res)
	}
	u := dst.users["a1:alice2"]
	if u == nil || len(u.FormerLogins) != 1 || u.ExternalID != "u-1" {
		t.Fatalf("imported: %+v", u)
	}
	if d := dst.users["a1:dora"]; d == nil || d.Disabled == nil || d.Disabled.Reason != "on leave" {
		t.Fatal("disabled state not carried")
	}
	// The renamed phone signs in on the new server with its old name.
	p := &secPhone{t: t, s: dst, sink: dsink, addr: udp(6102)}
	if st := p.signIn("alice", "a1", key); st != 1 {
		t.Fatalf("renamed phone on the new server: %q", p.msg)
	}
	if login(t, dst, dsink, udp(6103), "dora", "a1", "dora-password-11") {
		t.Fatal("disabled account signed in after import")
	}
}

func TestMigrationIdentityConflicts(t *testing.T) {
	src, sink, h := identityServer(t)
	addUser(src, "a1", "alice", "alice-password-1")
	addUser(src, "a1", "erin", "erin-password-11")
	enrollSecure(t, src, sink, 6201, "alice", "a1")
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2"}`), 200, "rename")
	src.users["a1:erin"].ExternalSource, src.users["a1:erin"].ExternalID = "directory", "u-9"
	file := exportFile(t, src, "a1", false)

	dst, _ := migDest(t)
	dst.users["a1:alice"] = &UserAccount{Username: "alice", AgencyID: "a1", Password: verifierOn(dst, "alice", "x")}
	dst.users["a1:other"] = &UserAccount{Username: "other", AgencyID: "a1", Password: verifierOn(dst, "other", "x"), ExternalSource: "directory", ExternalID: "u-9"}
	p, _, err := openExport(file, migPass)
	if err != nil {
		t.Fatal(err)
	}
	dst.mu.Lock()
	plan, err := dst.planImportLocked(p, migrationOptions{CreateAgencies: true}, "", time.Now())
	dst.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var aliceItem, erinItem *planItem
	for _, it := range plan.Items {
		if it.Kind == "user" && it.Name == "alice2" {
			aliceItem = it
		}
		if it.Kind == "user" && it.Name == "erin" {
			erinItem = it
		}
	}
	if aliceItem == nil || aliceItem.Action != "new" || !strings.Contains(aliceItem.Reason, "former login") || len(aliceItem.user.FormerLogins) != 0 {
		t.Fatalf("alice2: %+v", aliceItem)
	}
	if erinItem == nil || erinItem.Action != "skip" || !strings.Contains(erinItem.Reason, "external ID") {
		t.Fatalf("erin: %+v", erinItem)
	}
}

// --- guests invited from the app follow their inviter -----------------------------

// lockedBuf is a log sink safe to read while other goroutines may log.
type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(t *testing.T) *lockedBuf {
	t.Helper()
	lb := &lockedBuf{}
	prev := log.Writer()
	log.SetOutput(lb)
	t.Cleanup(func() { log.SetOutput(prev) })
	return lb
}

// inviteGuest: the phone at addr (signed in and joined) asks for a guest
// invite from the app; returns the server's answer.
func inviteGuest(t *testing.T, s *Server, sink *secSink, addr *net.UDPAddr, name string) *GuestInviteResponse {
	t.Helper()
	sink.take(addr)
	s.handleGuestInviteRequest(inviteRequest(8, name), addr)
	for _, p := range sink.take(addr) {
		if p[0] == PacketTypeGuestInviteResponse {
			return decodeInviteResponse(t, p)
		}
	}
	return nil
}

// guestSetup: alice (a1) is signed in and joined; she invited guest-gina
// (who signed in and joined) and guest-una (whose QR nobody scanned yet).
func guestSetup(t *testing.T, port int) (s *Server, sink *secSink, h http.Handler, alice, gina *net.UDPAddr, ginaPw string) {
	t.Helper()
	s, sink, h = identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	alice = udp(port)
	mustLogin(t, s, sink, alice, "alice", "a1", "alice-password-1")
	join(s, alice, "alice", 0)
	g := inviteGuest(t, s, sink, alice, "Gina")
	if g == nil || !g.OK || g.Username != "guest-gina" {
		t.Fatalf("invite: %+v", g)
	}
	if u := inviteGuest(t, s, sink, alice, "Una"); u == nil || !u.OK || u.Username != "guest-una" {
		t.Fatalf("second invite: %+v", u)
	}
	gina = udp(port + 1)
	mustLogin(t, s, sink, gina, "guest-gina", "a1", g.Password)
	join(s, gina, "guest-gina", 0)
	return s, sink, h, alice, gina, g.Password
}

func activityDetails(s *Server, typ string) []string {
	var out []string
	for _, e := range s.activityLog.GetRecent(100) {
		if e.Type == typ {
			out = append(out, e.Details)
		}
	}
	return out
}

// Disabling an account cuts off the guests it invited from the app: their
// sessions end with the disabled notice, every sign-in gets the wrong
// password answer (logged as a guest of a disabled account), invites nobody
// has used are void, and enabling the inviter lets the guests back in.
func TestInviterDisableCutsOffInvitedGuests(t *testing.T) {
	s, sink, h, _, gina, ginaPw := guestSetup(t, 7001)
	logs := captureLog(t)

	// The Users list counts alice's guests (for the Disable dialog).
	var list []map[string]interface{}
	json.Unmarshal(doReq(h, "GET", "/api/users", "a1admin", "").Body.Bytes(), &list)
	for _, u := range list {
		if u["username"] == "alice" && (u["invited_guests"] != float64(1) || u["unused_guest_invites"] != float64(1)) {
			t.Fatalf("invited guests: %v", u)
		}
	}

	rec := doReq(h, "POST", "/api/users/alice/disable?agency=a1", "a1admin", `{"reason":"left"}`)
	mustCode(t, rec, 200, "disable inviter")
	var out map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out["guests"] != float64(1) || out["invites_cancelled"] != float64(1) {
		t.Fatalf("disable result: %s", rec.Body)
	}
	g := s.users["a1:guest-gina"]
	if g == nil || g.Disabled != nil {
		t.Fatal("the guest was deleted or stamped: its state must be derived from the inviter")
	}
	// The live session ended at once, with the same notice as a direct disable.
	if s.isAuthenticated(gina) || s.clients["a1:guest-gina"] != nil {
		t.Fatal("guest session survived the inviter's disable")
	}
	if msg := revokedNotice(t, sink, gina, nil); msg != disabledNotice {
		t.Fatalf("guest notice = %q", msg)
	}
	// The unused invite is void: its account is gone.
	if s.users["a1:guest-una"] != nil {
		t.Fatal("an unused invite of a disabled account is still valid")
	}
	// Every sign-in path: the wrong-password answer.
	if ok, msg := loginWith(t, s, sink, udp(7010), "guest-gina", "a1", ginaPw); ok || msg != "Invalid username or password" {
		t.Fatalf("legacy: %v %q", ok, msg)
	}
	if st, msg := secTry(t, s, sink, 7011, "guest-gina", "a1", ginaPw); st == 1 || msg != "Invalid username or password" {
		t.Fatalf("secure: %d %q", st, msg)
	}
	if ok, _ := loginWith(t, s, sink, udp(7012), "guest-gina", "", ginaPw); ok {
		t.Fatal("legacy without an agency (name-only fallback)")
	}
	// ... logged distinctly.
	if l := logs.String(); !strings.Contains(l, `"a1:guest-gina" is a guest invited by "a1:alice", which is disabled`) {
		t.Fatalf("log does not say why: %s", l)
	}
	// No QR for it either.
	mustCode(t, doReq(h, "POST", "/api/users/guest-gina/enroll?agency=a1", "a1admin", ""), http.StatusConflict, "QR for a cut-off guest")
	// Activity log notes the cascade.
	if d := activityDetails(s, "user_disabled"); len(d) != 1 || !strings.Contains(d[0], "1 guest(s) it invited cut off too") ||
		!strings.Contains(d[0], "1 unused guest invite(s) cancelled (guest-una)") {
		t.Fatalf("activity: %q", d)
	}
	// The Users list: Disabled, through the inviter.
	list = nil
	json.Unmarshal(doReq(h, "GET", "/api/users", "a1admin", "").Body.Bytes(), &list)
	found := false
	for _, u := range list {
		if u["username"] == "guest-gina" {
			found = true
			if u["disabled"] != true || u["disabled_by_inviter"] != "alice" || u["disabled_direct"] != false {
				t.Fatalf("guest entry: %v", u)
			}
		}
	}
	if !found {
		t.Fatal("guest not listed")
	}

	// Enable the inviter: the guest signs in again with its QR password.
	rec = doReq(h, "POST", "/api/users/alice/enable?agency=a1", "a1admin", "")
	mustCode(t, rec, 200, "enable inviter")
	if !strings.Contains(rec.Body.String(), `"guests":1`) {
		t.Fatalf("enable result: %s", rec.Body)
	}
	if !login(t, s, sink, udp(7013), "guest-gina", "a1", ginaPw) {
		t.Fatal("guest refused after its inviter was enabled")
	}
	if d := activityDetails(s, "user_enabled"); len(d) != 1 || !strings.Contains(d[0], "1 guest(s) it invited can sign in again") {
		t.Fatalf("activity: %q", d)
	}
	if s.users["a1:guest-una"] != nil {
		t.Fatal("a cancelled invite came back")
	}
}

// The lockout rule of a direct disable: a cut-off guest retrying with the
// right password does not lock out the other phones behind its address.
func TestCutOffGuestRetriesDoNotLockTheAddress(t *testing.T) {
	s, sink, h, _, _, ginaPw := guestSetup(t, 7101)
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute)
	addUser(s, "a1", "bob", "bob-password-11")
	mustCode(t, doReq(h, "POST", "/api/users/alice/disable?agency=a1", "a1admin", ""), 200, "disable inviter")
	for i := 0; i < 6; i++ { // 12 > the 10 wrong passwords that lock
		if login(t, s, sink, udp(7110+i), "guest-gina", "a1", ginaPw) {
			t.Fatal("cut-off guest signed in")
		}
		if st, _ := secTry(t, s, sink, 7130+i, "guest-gina", "a1", ginaPw); st == 1 {
			t.Fatal("cut-off guest signed in (secure)")
		}
	}
	if locked, _, _ := s.pttAuthLimit.blocked(udp(0).IP.String()); locked {
		t.Fatal("address locked by a cut-off guest's retries")
	}
	if !login(t, s, sink, udp(7150), "bob", "a1", "bob-password-11") {
		t.Fatal("another user behind the same address was locked out")
	}
}

// A guest an admin disabled directly stays disabled when its inviter is
// enabled again; Enable on a guest cut off only through its inviter is
// refused with the reason (it would do nothing).
func TestGuestDirectDisableSurvivesInviterEnable(t *testing.T) {
	s, sink, h, _, _, ginaPw := guestSetup(t, 7201)
	mustCode(t, doReq(h, "POST", "/api/users/guest-gina/disable?agency=a1", "a1admin", `{"reason":"misuse"}`), 200, "disable guest")
	rec := doReq(h, "POST", "/api/users/alice/disable?agency=a1", "a1admin", "")
	mustCode(t, rec, 200, "disable inviter")
	if !strings.Contains(rec.Body.String(), `"guests":0`) {
		t.Fatalf("a guest already disabled is not counted as cut off: %s", rec.Body)
	}
	mustCode(t, doReq(h, "POST", "/api/users/alice/enable?agency=a1", "a1admin", ""), 200, "enable inviter")
	if login(t, s, sink, udp(7210), "guest-gina", "a1", ginaPw) {
		t.Fatal("a direct disable was undone by enabling the inviter")
	}
	if g := s.users["a1:guest-gina"]; g.Disabled == nil || g.Disabled.Reason != "misuse" {
		t.Fatalf("direct disable record: %+v", g.Disabled)
	}

	// Both at once: Enable on the guest clears the direct disable, and says
	// the inviter's still holds it.
	mustCode(t, doReq(h, "POST", "/api/users/alice/disable?agency=a1", "a1admin", ""), 200, "disable inviter again")
	rec = doReq(h, "POST", "/api/users/guest-gina/enable?agency=a1", "a1admin", "")
	mustCode(t, rec, 200, "enable guest (direct part)")
	if !strings.Contains(rec.Body.String(), `"still_disabled_by_inviter":"alice"`) {
		t.Fatalf("enable result: %s", rec.Body)
	}
	if login(t, s, sink, udp(7211), "guest-gina", "a1", ginaPw) {
		t.Fatal("guest signed in while its inviter is disabled")
	}
	// Now only the inviter holds it: Enable on the guest is refused, saying who.
	rec = doReq(h, "POST", "/api/users/guest-gina/enable?agency=a1", "a1admin", "")
	mustCode(t, rec, http.StatusConflict, "enable guest cut off through its inviter")
	if !strings.Contains(rec.Body.String(), "enable alice [a1]") {
		t.Fatalf("refusal: %s", rec.Body)
	}
	mustCode(t, doReq(h, "POST", "/api/users/alice/enable?agency=a1", "a1admin", ""), 200, "enable inviter")
	if !login(t, s, sink, udp(7212), "guest-gina", "a1", ginaPw) {
		t.Fatal("guest refused with neither disable left")
	}
}

// A disabled inviter cannot invite: a request queued behind the disable gets
// nothing (its session is gone), and one already past the session check is
// refused under the lock.
func TestDisabledInviterCannotInvite(t *testing.T) {
	s, sink, h, alice, _, _ := guestSetup(t, 7301)
	before := len(s.users)
	mustCode(t, doReq(h, "POST", "/api/users/alice/disable?agency=a1", "a1admin", ""), 200, "disable inviter")
	before-- // guest-una was cancelled
	if r := inviteGuest(t, s, sink, alice, "Late"); r != nil && r.OK {
		t.Fatalf("queued invite after the disable: %+v", r)
	}
	if len(s.users) != before {
		t.Fatal("a guest account was created for a disabled inviter")
	}
	// In flight: the session is still there (the request passed the session
	// check before the disable took it away).
	mustCode(t, doReq(h, "POST", "/api/users/alice/enable?agency=a1", "a1admin", ""), 200, "enable")
	mustLogin(t, s, sink, alice, "alice", "a1", "alice-password-1")
	join(s, alice, "alice", 0)
	s.mu.Lock()
	s.users["a1:alice"].Disabled = &AccountDisabled{At: time.Now().Format(time.RFC3339), By: "root"}
	s.mu.Unlock()
	r := s.createInvitedGuest(inviteRequest(8, "Racer"), alice)
	if r.OK || !strings.Contains(r.Message, "disabled") || s.users["a1:guest-racer"] != nil {
		t.Fatalf("in-flight invite of a disabled account: %+v", r)
	}
}

// Guests cannot invite guests, so the chain is one step. A longer chain (an
// imported file) is still followed, and a loop does not hang or disable.
func TestGuestsCannotInviteGuestsAndChains(t *testing.T) {
	s, sink, _, _, gina, _ := guestSetup(t, 7401)
	r := inviteGuest(t, s, sink, gina, "Second")
	if r == nil || r.OK || !strings.Contains(r.Message, "Guests can't invite other guests") {
		t.Fatalf("a guest invited a guest: %+v", r)
	}
	exp := time.Now().Add(time.Hour)
	s.mu.Lock()
	s.users["a1:guest-deep"] = &UserAccount{Username: "guest-deep", AgencyID: "a1", Role: "user", Password: tv("guest-deep", "deep-pw"),
		InvitedBy: "guest-gina", GuestExpiresAt: &exp}
	s.users["a1:loop-x"] = &UserAccount{Username: "loop-x", AgencyID: "a1", Role: "user", Password: tv("loop-x", "x-pw"), InvitedBy: "loop-y", GuestExpiresAt: &exp}
	s.users["a1:loop-y"] = &UserAccount{Username: "loop-y", AgencyID: "a1", Role: "user", Password: tv("loop-y", "y-pw"), InvitedBy: "loop-x", GuestExpiresAt: &exp}
	s.users["a1:alice"].Disabled = &AccountDisabled{At: time.Now().Format(time.RFC3339)}
	deep := s.userDisabledLocked(s.users["a1:guest-deep"])
	loop := s.userDisabledLocked(s.users["a1:loop-x"])
	n := len(s.invitedGuestsLocked(s.users["a1:loop-x"], time.Now()))
	s.mu.Unlock()
	if !deep {
		t.Fatal("a guest of a guest of a disabled account is not cut off")
	}
	if loop || n != 1 {
		t.Fatalf("loop: disabled=%v guests=%d", loop, n)
	}
}

// Guest EVENT logins (made by an admin in the dashboard) are not tied to an
// inviter: disabling the admin who created the event changes nothing.
func TestGuestEventLoginNotCutOffByCreator(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	s.agencies["event-1"] = &Agency{ID: "event-1", Name: "Event", MaxUsers: 100}
	addUser(s, "event-1", "guest-event", "event-password-1")
	s.guestEvents["ev1"] = &GuestEvent{ID: "ev1", AgencyID: "event-1", Username: "guest-event", CreatedBy: "alice", OwnerAgencyID: "a1"}
	mustCode(t, doReq(h, "POST", "/api/users/alice/disable?agency=a1", "super", ""), 200, "disable creator")
	if !login(t, s, sink, udp(7501), "guest-event", "event-1", "event-password-1") {
		t.Fatal("a guest event login was cut off by its creator's disable")
	}
}

// The link survives a rename and a move of the inviter, a restart and an
// export/import.
func TestGuestCascadeAfterRenameMoveRestartImport(t *testing.T) {
	s, sink, h, _, _, ginaPw := guestSetup(t, 7601)
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2"}`), 200, "rename inviter")
	if g := s.users["a1:guest-gina"]; g.InvitedBy != "alice2" || g.InvitedByAgency != "" {
		t.Fatalf("after rename: %+v", g)
	}
	mustCode(t, doReq(h, "POST", "/api/users/alice2/disable?agency=a1", "super", ""), 200, "disable renamed inviter")
	if login(t, s, sink, udp(7610), "guest-gina", "a1", ginaPw) {
		t.Fatal("cascade lost after a rename")
	}
	mustCode(t, doReq(h, "POST", "/api/users/alice2/enable?agency=a1", "super", ""), 200, "enable")

	// A move: the guest stays in a1 and names the inviter's new agency.
	mustCode(t, doReq(h, "PUT", "/api/users/alice2?agency=a1", "super", `{"new_agency_id":"a2"}`), 200, "move inviter")
	if g := s.users["a1:guest-gina"]; g == nil || g.InvitedBy != "alice2" || g.InvitedByAgency != "a2" {
		t.Fatalf("after move: %+v", g)
	}
	// A new account taking the old name in a1 is not the inviter.
	addUser(s, "a1", "alice2", "new-alice-password")
	mustCode(t, doReq(h, "POST", "/api/users/alice2/disable?agency=a1", "super", ""), 200, "disable the newcomer")
	if !login(t, s, sink, udp(7611), "guest-gina", "a1", ginaPw) {
		t.Fatal("guest cut off by an unrelated account with its inviter's old name")
	}
	mustCode(t, doReq(h, "POST", "/api/users/alice2/disable?agency=a2", "super", ""), 200, "disable moved inviter")
	if login(t, s, sink, udp(7612), "guest-gina", "a1", ginaPw) {
		t.Fatal("cascade lost after a move")
	}

	// Restart: users.json carries the facts, the rule is applied again.
	s.mu.Lock()
	s.users = map[string]*UserAccount{}
	s.loadUsers()
	s.mu.Unlock()
	if login(t, s, sink, udp(7613), "guest-gina", "a1", ginaPw) {
		t.Fatal("cascade lost after a restart")
	}

	// Export / import (guests included) to a new server: still cut off, and
	// enabling the inviter there lets the guest in.
	// (With the identity key: the credentials are verifiers salted with it.)
	file := exportFile(t, s, "", true)
	dst, dsink := migDest(t)
	dst.webSessions = map[string]*WebSession{}
	addTestSession(dst, "dsuper", "root2", "super_admin", "")
	res := importFile(t, dst, file, migrationOptions{CreateAgencies: true, IncludeGuests: true, UseIdentityKey: true}, "")
	if res.Users < 2 {
		t.Fatalf("import: %+v", res)
	}
	if g := dst.users["a1:guest-gina"]; g == nil || g.InvitedByAgency != "a2" || g.Disabled != nil {
		t.Fatalf("imported guest: %+v", g)
	}
	if login(t, dst, dsink, udp(7614), "guest-gina", "a1", ginaPw) {
		t.Fatal("cascade lost after an import")
	}
	mustCode(t, doReq(dst.webHandler(), "POST", "/api/users/alice2/enable?agency=a2", "dsuper", ""), 200, "enable on the new server")
	if !login(t, dst, dsink, udp(7615), "guest-gina", "a1", ginaPw) {
		t.Fatal("guest refused on the new server after its inviter was enabled")
	}
}

// A guest sign-in already past the slow proof check when its inviter is
// disabled is refused under the lock.
func TestGuestSignInRaceWithInviterDisable(t *testing.T) {
	s, sink, h, _, _, ginaPw := guestSetup(t, 7701)
	s.testSecAfterVerify = func() {
		s.testSecAfterVerify = nil
		doReq(h, "POST", "/api/users/alice/disable?agency=a1", "super", "")
	}
	if st, _ := secTry(t, s, sink, 7710, "guest-gina", "a1", ginaPw); st == 1 {
		t.Fatal("guest sign-in completed although its inviter was disabled in flight")
	}
}
