// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Phone sign-in security: one-time enrollment QR codes, per-phone device
// keys, and ending sessions the moment an account changes.
//
// Enrollment QR (dashboard → Users → QR):
//   - The QR's token works ONCE, for 15 minutes. The first phone to sign in
//     with it gets its own random device key, inside the encrypted sign-in
//     reply, and the token is destroyed. A photo or screenshot of the QR is
//     useless afterwards. The account's password is never touched, so the
//     password an admin set keeps working in the app and on the dashboard.
//   - Keys marked "legacy" were made by older servers for apps too old
//     to take a device key: the token itself was kept as that phone's key.
//     They still sign in (with the encrypted sign-in), and so would a copy of
//     that QR; the dashboard marks them, and "Sign out phones" removes them.
//
// Sessions: every signed-in address records which account and which
// credential (password or a device key) it used. Deleting or renaming an
// account, resetting its password, signing its phones out, or ending a guest
// event takes the matching sessions off the server immediately, whatever
// callsign they joined under.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	enrollTokenLife = 15 * time.Minute
	// A phone whose reply carrying the device key was lost (UDP), or whose
	// app opens two connections at startup, may use the same QR again from
	// the same address for this long and gets the same key. Kept short:
	// during it, someone else holding the QR behind the same public address
	// would get that key too.
	enrollRetryGrace = 10 * time.Second
	// A sign-in that never joins a channel is dropped after this.
	unjoinedAuthLife = 2 * time.Minute

	// MinPasswordLength applies to every password an admin sets.
	MinPasswordLength = 12

	credPassword = "pw"
	credGuest    = "guest"
)

// DeviceKey is one phone's credential for an account, issued by a QR.
type DeviceKey struct {
	ID string `json:"id"`
	// Verifiers: one per login name the key signs in with (credentials.go).
	// Hash: the old form (SHA-256 of the secret), read from files of older
	// servers only and converted at start-up (or on import); never written.
	Verifiers []*Verifier `json:"verifiers,omitempty"`
	Hash      string      `json:"hash,omitempty"`
	Legacy    bool        `json:"legacy,omitempty"`
	CreatedAt string      `json:"created_at"`
	LastUsed  string      `json:"last_used,omitempty"`
	// IP the key was issued to, for the dashboard.
	EnrolledFrom string `json:"enrolled_from,omitempty"`
}

// authSession records how an address signed in.
type authSession struct {
	at   time.Time
	cred string // credPassword, credGuest, or "dev:<id>"
	// client: the client name the secure sign-in carried ("android 4.0.4",
	// "ios", "atak-plugin", ...; "" when the app sent none).
	client string
	// sid numbers sign-ins (one per recordAuthLocked); joined: the session
	// has JOINed once (emergency_sync.go).
	sid    uint64
	joined bool
	// offered: the callsign its sign-in reply carried (phone_callsign.go).
	offered string
	// told: it was asked to sign in again for a new callsign (handset_assign.go).
	told bool
}

func deviceCred(id string) string { return "dev:" + id }

// validateNewPassword: the rule for every password an admin sets.
func validateNewPassword(pw string) error {
	if utf8.RuneCountInString(pw) < MinPasswordLength {
		return fmt.Errorf("password must be at least %d characters", MinPasswordLength)
	}
	if len(pw) > 256 {
		return errors.New("password is too long")
	}
	return nil
}

func randomHexBytes(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// preparedDeviceKey is a new phone key, made before the server lock is
// taken (secure.go) and stored by issueDeviceKeyLocked if the QR sign-in
// goes through.
type preparedDeviceKey struct {
	secret   []byte    // 32 random bytes; the phone's credential is their hex
	verifier *Verifier // its verifier for the login name it was made for
}

// newPreparedDeviceKey makes a device key and its verifier for login name
// (the slow part: call it without s.mu).
func (s *Server) newPreparedDeviceKey(name string) (*preparedDeviceKey, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	v := s.passwordVerifier(hex.EncodeToString(secret), name)
	if v == nil {
		return nil, errors.New("no server identity key")
	}
	return &preparedDeviceKey{secret: secret, verifier: v}, nil
}

// issueDeviceKeyLocked finishes a QR sign-in: destroys the token's
// usefulness, stores the phone's credential (from nk) and returns the
// "|devkey=<hex>" reply suffix. The reply travels inside the secure
// handshake's encryption, so the key is sent as it is. Caller holds s.mu.
func (s *Server) issueDeviceKeyLocked(user *UserAccount, et *EnrollmentToken, nk *preparedDeviceKey, addr *net.UDPAddr) (cred, suffix string, err error) {
	now := time.Now()
	// A retry within the grace window (lost reply, or the app opening two
	// connections at once) gets the SAME key again, so every connection of
	// that phone ends up holding the one key the server keeps.
	if et.DeviceID != "" {
		for _, d := range user.Devices {
			if d.ID == et.DeviceID && et.pendingSecret != nil {
				return deviceCred(d.ID), "|devkey=" + hex.EncodeToString(et.pendingSecret), nil
			}
		}
		// The first key is gone (signed out meanwhile): replace it.
		removeDeviceKey(user, et.DeviceID)
	}
	if nk == nil {
		return "", "", errors.New("no device key prepared")
	}
	id, err := randomHexBytes(8)
	if err != nil {
		return "", "", err
	}
	secretHex := hex.EncodeToString(nk.secret)
	dk := &DeviceKey{ID: id, CreatedAt: now.Format(time.RFC3339), EnrolledFrom: addr.IP.String(),
		Verifiers: []*Verifier{nk.verifier}}
	et.pendingSecret = nk.secret
	user.Devices = append(user.Devices, dk)
	if et.UsedAt.IsZero() {
		et.UsedAt = now
		et.UsedFrom = addr.IP.String()
		et.UsedFromAddr = addr.String()
	}
	et.DeviceID = id
	return deviceCred(id), "|devkey=" + secretHex, nil
}

func removeDeviceKey(user *UserAccount, id string) {
	out := user.Devices[:0]
	for _, d := range user.Devices {
		if d.ID != id {
			out = append(out, d)
		}
	}
	user.Devices = out
}

// enrollTokenUsable: unused and unexpired, or within the retry grace from
// the address and port that used it.
//
// The encrypted sign-in's own retry (the phone repeats its step 3 when the
// reply is lost) is answered from the session table without coming here, and
// a phone that starts its handshake again does so from the same socket: so
// the retry must come from the same address AND port. Anyone else behind the
// same public address (a carrier NAT) who also holds the QR does not get the
// phone's new key.
func enrollTokenUsable(et *EnrollmentToken, addr *net.UDPAddr, now time.Time) bool {
	if et.IsGuest {
		return now.Before(et.ExpiresAt)
	}
	if et.UsedAt.IsZero() {
		return now.Before(et.ExpiresAt)
	}
	if now.Sub(et.UsedAt) >= enrollRetryGrace || addr == nil {
		return false
	}
	return addr.String() == et.UsedFromAddr
}

// recordAuthLocked marks addr as signed in to account key with cred.
func (s *Server) recordAuthLocked(addr string, agencyID, key, cred string) {
	if s.authenticatedAddrs == nil {
		s.authenticatedAddrs = make(map[string]string)
	}
	s.authenticatedAddrs[addr] = agencyID
	if s.authAccounts == nil {
		s.authAccounts = make(map[string]string)
	}
	s.authAccounts[addr] = key
	if s.authSessions == nil {
		s.authSessions = make(map[string]authSession)
	}
	s.authSeq++
	s.authSessions[addr] = authSession{at: time.Now(), cred: cred, sid: s.authSeq}
	s.authMirror.Store(addr, struct{}{})
}

// forgetAddrAuthLocked removes every sign-in record for addr.
func (s *Server) forgetAddrAuthLocked(addr string) {
	// A handset's body cam goes with its sign-in: a killed app or a Log Out
	// never reports the camera off (handset_viewer.go).
	s.eachClientAtLocked(addr, func(c *Client) {
		if c.Addr != nil && c.Addr.String() == addr {
			s.bodycamGoneLocked(c)
		}
	})
	s.secCloseAddr(addr) // its secure session ends with the sign-in
	s.authMirror.Delete(addr)
	delete(s.authenticatedAddrs, addr)
	delete(s.authAccounts, addr)
	delete(s.authSessions, addr)
}

// dropAddrAuthLocked forgets addr's sign-in unless another client (not
// except) is still using that address. Caller holds s.mu.
func (s *Server) dropAddrAuthLocked(addr string, except *Client) {
	m := matchAddr(addr)
	found := false
	s.eachClientAtLocked(addr, func(c *Client) {
		if c != except && m.is(c.Addr) {
			found = true
		}
	})
	if found {
		return
	}
	s.forgetAddrAuthLocked(addr)
}

// takeSessionsLocked ends, under s.mu, the sessions signed in with account
// key whose credential passes match (nil = every credential) — whatever
// callsign they joined under — and addresses that signed in but never
// joined. Finish the returned kicks with finishSessionKicks AFTER unlocking.
func (s *Server) takeSessionsLocked(key string, match func(cred string) bool) []expiredGuestKick {
	ok := func(addr string) bool {
		if s.authAccounts[addr] != key {
			return false
		}
		return match == nil || match(s.authSessions[addr].cred)
	}
	var kicks []expiredGuestKick
	for ck, c := range s.clients {
		if c.Addr == nil {
			continue
		}
		a := c.Addr.String()
		if ok(a) || (match == nil && s.authAccounts[a] == "" && c.Account == "" && ck == key) {
			s.removeClient(c)
			s.forgetAddrAuthLocked(a)
			kicks = append(kicks, expiredGuestKick{client: c, addr: c.Addr})
		}
	}
	for a := range s.authAccounts {
		if !ok(a) {
			continue
		}
		s.forgetAddrAuthLocked(a)
		if ua, err := net.ResolveUDPAddr("udp", a); err == nil {
			kicks = append(kicks, expiredGuestKick{addr: ua})
		}
	}
	return kicks
}

// takeAccountSessionsLocked ends every session of the account.
func (s *Server) takeAccountSessionsLocked(key string) []expiredGuestKick {
	return s.takeSessionsLocked(key, nil)
}

// pruneAuthLocked drops sign-ins that never joined a channel, and session
// records whose address is no longer signed in. Caller holds s.mu.
func (s *Server) pruneAuthLocked(now time.Time) {
	inUse := make(map[string]bool, len(s.clients))
	for _, c := range s.clients {
		if c.Addr != nil {
			inUse[c.Addr.String()] = true
		}
	}
	for a := range s.authenticatedAddrs {
		if inUse[a] {
			continue
		}
		sess, ok := s.authSessions[a]
		if !ok || now.Sub(sess.at) > unjoinedAuthLife {
			s.forgetAddrAuthLocked(a)
		}
	}
	for a := range s.authSessions {
		if _, ok := s.authenticatedAddrs[a]; !ok {
			delete(s.authSessions, a)
		}
	}
	// Used enrollment tokens past their retry grace are gone for good.
	for t, et := range s.enrollmentTokens {
		if !et.IsGuest && !et.UsedAt.IsZero() && now.Sub(et.UsedAt) >= enrollRetryGrace {
			for i := range et.pendingSecret {
				et.pendingSecret[i] = 0
			}
			delete(s.enrollmentTokens, t)
		}
	}
}

// SignOutDevices removes every phone key of an account and ends all of its
// phone sessions. The account's password still works.
func (s *Server) SignOutDevices(agencyID, username string) (int, error) {
	key := userKey(agencyID, username)
	s.mu.Lock()
	user, ok := s.users[key]
	if !ok {
		s.mu.Unlock()
		return 0, fmt.Errorf("user %s not found", username)
	}
	n := len(user.Devices)
	user.Devices = nil
	user.FormerLogins = nil // no phone is left to use them (identity.go)
	for t, et := range s.enrollmentTokens {
		if !et.IsGuest && et.Username == user.Username && et.AgencyID == user.AgencyID {
			delete(s.enrollmentTokens, t)
		}
	}
	s.endSetupInviteLocked(user, "setup_invite_cancelled", "the account's phones were signed out") // setup_invites.go
	kicks := s.takeAccountSessionsLocked(key)
	err := s.saveUsers()
	s.mu.Unlock()
	s.finishSessionKicks(kicks, "Signed out by an administrator")
	log.Printf("Signed out phones for %q [%s]: %d device key(s) removed, %d session(s) ended", username, agencyID, n, len(kicks))
	s.activityLog.Add("devices_signed_out", username, fmt.Sprintf("%d phone key(s) removed, %d session(s) ended", n, len(kicks)), agencyID)
	return n, err
}

// deviceSummary is the dashboard's view of an account's phones.
func deviceSummary(u *UserAccount) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(u.Devices))
	for _, d := range u.Devices {
		out = append(out, map[string]interface{}{
			"id": d.ID, "legacy": d.Legacy, "created_at": d.CreatedAt,
			"last_used": d.LastUsed, "enrolled_from": d.EnrolledFrom,
		})
	}
	return out
}

// devkeySuffixFromMessage is used by tests.
func devkeySuffixFromMessage(msg string) string {
	for _, part := range strings.Split(msg, "|") {
		if strings.HasPrefix(part, "devkey=") {
			return strings.TrimPrefix(part, "devkey=")
		}
	}
	return ""
}

// validCallsign: what a phone may JOIN as. The callsign is shown on every
// phone, the dashboard and the console, so markup and control characters are
// refused at the door (the pages escape it as well).
func validCallsign(name string) bool {
	if name == "" || len(name) > 64 || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '<' || r == '>' || r == '"' || r == '`' || r == '\\' {
			return false
		}
	}
	return true
}

// callsignOwnerLocked returns the account key that owns callsign in agencyID
// ("" when it is nobody's account name): a PTT account with that username
// (case-insensitive), which includes every LMR bridge gateway account, or
// with that assigned phone callsign (phone_callsign.go, any letter case).
// Caller holds s.mu.
func (s *Server) callsignOwnerLocked(agencyID, callsign string) string {
	if u := s.users[userKey(agencyID, callsign)]; u != nil {
		return userKey(agencyID, u.Username)
	}
	for _, u := range s.users {
		if u.AgencyID == agencyID && strings.EqualFold(u.Username, callsign) {
			return userKey(agencyID, u.Username)
		}
	}
	// A callsign the server offers an account's phones is that account's,
	// as its login is.
	if owner := s.assignedCallsignOwnerLocked(agencyID, callsign); owner != "" {
		return owner
	}
	// A login name an account had before a rename stays that account's
	// while its phones may still use it (identity.go): those phones keep
	// joining under it, and nobody else may take it over.
	if u := s.formerLoginOwnerLocked(agencyID, callsign, nil); u != nil {
		return userKey(u.AgencyID, u.Username)
	}
	return ""
}
