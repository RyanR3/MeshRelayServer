// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Setup invites (docs/SETUP_INVITES.md): a one-time phone enrolment for a
// person who is not in front of the admin, sent as a short code or a link.
//
//   - An invite is one more one-time credential of the account's login name,
//     exactly like a QR token: the phone signs in with the code as its
//     password (the encrypted sign-in does not change), and the first phone
//     that does gets its own device key (issueDeviceKeyLocked, with the same
//     retry grace). The invite is then spent.
//   - Code: setupInviteCodeLen characters from crypto/rand over an alphabet
//     without look-alikes (no 0/o, 1/l/i), shown as "xxxxx-xxxxx". The phone
//     may be given it with or without the dash: the server keeps one
//     verifier for each form (credentials.go), never the code, and returns
//     the code once, when the invite is made.
//   - One pending invite per account (a new one replaces it). It lives on
//     the account (UserAccount.SetupInvite), so it survives a restart and
//     its use is saved in the same write as the device key it issues; export
//     and import leave it out (migration.go).
//   - Life: chosen by the admin in hours (default setupInviteDefaultHours),
//     at most the server's setup_invite_max_hours (default 72).
//   - It ends early when an admin cancels it, the account is disabled,
//     deleted, renamed or moved, its password is reset, its phones are
//     signed out, or setupInviteMaxWrongTries sign-ins for its login name
//     fail while it is pending (the count is in memory: a restart starts
//     it again). The address lockout of the encrypted sign-in applies to it
//     as to a QR token or device key (secure.go).
//   - Who may make one: whoever may show the account's QR code
//     (accountControlRefusal with controlEnroll); never for a disabled
//     account, a guest, a guest event's login or a radio gateway's login.
//   - The link is built by the dashboard, not here: /setup#v1.<payload>,
//     where the fragment never reaches the server. /setup itself is a static
//     public page with no secrets (registerSetupRoutes).

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

const (
	setupInviteDefaultHours    = 24
	setupInviteDefaultMaxHours = 72
	setupInviteMaxHoursCeiling = 720
	// setupInviteMaxWrongTries failed sign-ins for the login name end a
	// pending invite.
	setupInviteMaxWrongTries = 20
	setupInviteCodeLen       = 10
	// No 0/o, 1/l/i: 31 characters, about 49.5 bits for 10 of them.
	setupInviteAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"
)

// SetupInvite is an account's pending setup invite (setup_invites.go).
type SetupInvite struct {
	// Verifiers of the code for the login name: as typed with the dash and
	// without it.
	Verifiers       []*Verifier `json:"verifiers"`
	CreatedBy       string      `json:"created_by"`
	CreatedByAgency string      `json:"created_by_agency,omitempty"`
	CreatedAt       time.Time   `json:"created_at"`
	ExpiresAt       time.Time   `json:"expires_at"`
	// wrongTries: failed sign-ins for the login name while pending. In
	// memory only, under s.mu (written).
	wrongTries int
}

// pendingAt: the invite exists and has not expired.
func (inv *SetupInvite) pendingAt(now time.Time) bool {
	return inv != nil && now.Before(inv.ExpiresAt)
}

// holds: v is one of the invite's verifiers.
func (inv *SetupInvite) holds(v *Verifier) bool {
	if inv == nil || v == nil {
		return false
	}
	for _, x := range inv.Verifiers {
		if x == v {
			return true
		}
	}
	return false
}

// newSetupInviteCode draws a code, unbiased: a byte is used only below the
// largest multiple of the alphabet's size.
func newSetupInviteCode() (string, error) {
	n := len(setupInviteAlphabet)
	limit := 256 - 256%n
	out := make([]byte, 0, setupInviteCodeLen)
	buf := make([]byte, 32)
	for len(out) < setupInviteCodeLen {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) < limit && len(out) < setupInviteCodeLen {
				out = append(out, setupInviteAlphabet[int(b)%n])
			}
		}
	}
	return string(out), nil
}

// formatSetupInviteCode: the form shown to people, "xxxxx-xxxxx".
func formatSetupInviteCode(code string) string {
	h := len(code) / 2
	return code[:h] + "-" + code[h:]
}

// setupInviteMaxHoursLocked: the longest life an invite may have. Caller
// holds s.mu (read at least): the setting can change from the dashboard.
func (s *Server) setupInviteMaxHoursLocked() int {
	n := s.config.SetupInviteMaxHours
	if n <= 0 {
		return setupInviteDefaultMaxHours
	}
	if n > setupInviteMaxHoursCeiling {
		return setupInviteMaxHoursCeiling
	}
	return n
}

// setupInviteRefusalLocked: "" when account u may be given an invite, else
// why not. Caller holds s.mu.
func (s *Server) setupInviteRefusalLocked(u *UserAccount) string {
	if s.userDisabledLocked(u) {
		return "this account is disabled; enable it first"
	}
	if u.GuestExpiresAt != nil || strings.HasPrefix(u.AgencyID, "event-") {
		return "setup invites are not for guest accounts"
	}
	for _, ev := range s.guestEvents {
		if ev.Username == u.Username && ev.AgencyID == u.AgencyID {
			return "setup invites are not for guest event logins"
		}
	}
	if s.lmrBridgeByUsername(u.AgencyID, u.Username) != nil {
		return "setup invites are not for radio gateway logins: use its QR code"
	}
	return ""
}

// endSetupInviteLocked removes u's pending invite (if any), logs why and
// writes an activity entry of kind ("setup_invite_cancelled", ...). The
// caller saves users.json. Returns whether there was one. Caller holds s.mu
// for writing.
func (s *Server) endSetupInviteLocked(u *UserAccount, kind, why string) bool {
	if u == nil || u.SetupInvite == nil {
		return false
	}
	u.SetupInvite = nil
	log.Printf("Setup invite for %q [%s] ended: %s", u.Username, u.AgencyID, why)
	s.activityLog.Add(kind, u.Username, "Setup invite ended: "+why, u.AgencyID)
	return true
}

// expireSetupInvitesLocked drops the invites whose time is up (the cleanup
// pass, like expired QR tokens). Caller holds s.mu for writing.
func (s *Server) expireSetupInvitesLocked(now time.Time) {
	n := 0
	for _, u := range s.users {
		if u.SetupInvite != nil && !u.SetupInvite.pendingAt(now) {
			s.endSetupInviteLocked(u, "setup_invite_expired", "expired unused")
			n++
		}
	}
	if n > 0 {
		if err := s.saveUsers(); err != nil {
			log.Printf("Failed to save users after %d setup invite(s) expired: %v", n, err)
		}
	}
}

// useSetupInviteLocked turns u's pending invite into a one-time record in
// s.enrollmentTokens for completeSignInLocked (server.go), which issues the
// device key and saves the account without the invite (or puts it back if
// that save fails). Returns the record's key, "" on failure. Caller holds
// s.mu for writing.
func (s *Server) useSetupInviteLocked(u *UserAccount) string {
	id, err := randomHexBytes(16)
	if err != nil || u.SetupInvite == nil {
		return ""
	}
	key := "invite:" + id // never a hex QR token
	s.enrollmentTokens[key] = &EnrollmentToken{Username: u.Username, AgencyID: u.AgencyID,
		ExpiresAt: u.SetupInvite.ExpiresAt, invite: u.SetupInvite}
	u.SetupInvite = nil
	return key
}

// setupInviteTry is a pending invite a failed sign-in could have used.
type setupInviteTry struct {
	user   *UserAccount
	invite *SetupInvite
}

// setupInviteWrongTries counts a failed sign-in against the pending invites
// of the accounts its name resolved to; at setupInviteMaxWrongTries the
// invite ends. Takes s.mu (only when there is one).
func (s *Server) setupInviteWrongTries(tries []setupInviteTry, username string, addr *net.UDPAddr) {
	if len(tries) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ended := false
	for _, t := range tries {
		inv := t.user.SetupInvite
		if inv != t.invite || s.users[userKey(t.user.AgencyID, t.user.Username)] != t.user {
			continue // replaced, used or ended meanwhile
		}
		inv.wrongTries++
		if inv.wrongTries >= setupInviteMaxWrongTries {
			ended = s.endSetupInviteLocked(t.user, "setup_invite_wrong_tries",
				fmt.Sprintf("%d failed sign-ins for %q while it was pending (the last from %s)", inv.wrongTries, username, addr.IP)) || ended
		}
	}
	if ended {
		if err := s.saveUsers(); err != nil {
			log.Printf("Failed to save users after a setup invite ended: %v", err)
		}
	}
}

// setupInviteSummary: what the dashboard's user list shows of a pending
// invite (never the code, nor its verifiers).
func setupInviteSummary(u *UserAccount, now time.Time) map[string]interface{} {
	inv := u.SetupInvite
	if !inv.pendingAt(now) {
		return nil
	}
	return map[string]interface{}{
		"expires_at":        inv.ExpiresAt.UTC().Format(time.RFC3339),
		"created_at":        inv.CreatedAt.UTC().Format(time.RFC3339),
		"created_by":        inv.CreatedBy,
		"created_by_agency": inv.CreatedByAgency,
	}
}

// setupInviteUsedLocked: an invite signed a phone in for u, which had
// hadDevices enrolled phones before. A phone added to an account that had
// one goes on the dashboard notice (self_enroll.go). Caller holds s.mu.
func (s *Server) setupInviteUsedLocked(u *UserAccount, addr *net.UDPAddr, hadDevices int) {
	if hadDevices == 0 {
		return
	}
	s.addEnrollNotice(selfEnrollNotice{at: time.Now(), agency: u.AgencyID, user: u.Username,
		from: addr.IP.String(), devices: hadDevices, via: noticeViaInvite})
	log.Printf("Setup invite: another phone set up for %q [%s] from %s (it had %d enrolled)", u.Username, u.AgencyID, addr.IP, hadDevices)
}

func init() {
	// The longest invite an admin may make (config_api.go).
	configEditable["setup_invite_max_hours"] = setNonNegInt(func(c *Config) *int { return &c.SetupInviteMaxHours }, setupInviteMaxHoursCeiling)
}

// --- API ------------------------------------------------------------------------

// setupInviteTarget resolves the account a request names, with the QR
// button's scope rules (handleGenerateEnrollToken): a super admin names
// the agency, anyone else gets their own; another agency's account, or a
// super admin's, is "not found". Writes the error and returns nil when
// there is none. Takes s.mu for reading.
func (s *Server) setupInviteTarget(w http.ResponseWriter, r *http.Request, session *WebSession) *UserAccount {
	username := mux.Vars(r)["username"]
	agencyID := r.URL.Query().Get("agency")
	if !isSuperAdmin(session) {
		agencyID = session.AgencyID
	}
	if agencyID == "" {
		agencyID = "default"
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	user, exists := s.users[userKey(agencyID, username)]
	if exists && !isSuperAdmin(session) && (user.AgencyID != session.AgencyID || s.isSuperAdminAccountLocked(user)) {
		exists = false
	}
	if !exists {
		writeJSONError(w, http.StatusNotFound, "user not found")
		return nil
	}
	return user
}

// POST /api/users/{username}/invite?agency=  {"hours": N}
// -> {"code", "expires_at", "username", "agency_id", "hours"}. The code is
// in this reply only.
func (s *Server) handleCreateSetupInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	session := s.getSession(r)
	var req struct {
		Hours *int `json:"hours"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	user := s.setupInviteTarget(w, r, session)
	if user == nil {
		return
	}
	s.mu.RLock()
	name, agency := user.Username, user.AgencyID
	refusal := s.setupInviteRefusalLocked(user)
	maxHours := s.setupInviteMaxHoursLocked()
	s.mu.RUnlock()
	if refusal != "" {
		writeJSONError(w, http.StatusConflict, refusal)
		return
	}
	hours := setupInviteDefaultHours
	if req.Hours != nil {
		hours = *req.Hours
	}
	if hours < 1 || hours > maxHours {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("hours must be a whole number from 1 to %d (this server's longest invite)", maxHours))
		return
	}
	// An invite signs a phone in as the account: the QR code's rule.
	if why := s.accountControlRefusal(session, agency, name, controlEnroll); why != "" {
		writeJSONError(w, http.StatusForbidden, strings.Replace(why, "a QR code", "a QR code or setup invite", 1))
		return
	}

	// The code and its two verifiers (slow, PBKDF2) before the lock.
	code, err := newSetupInviteCode()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not make a code")
		return
	}
	shown := formatSetupInviteCode(code)
	v1, v2 := s.passwordVerifier(shown, name), s.passwordVerifier(code, name)
	if v1 == nil || v2 == nil {
		writeJSONError(w, http.StatusInternalServerError, errNoIdentity.Error())
		return
	}
	now := time.Now()
	inv := &SetupInvite{Verifiers: []*Verifier{v1, v2}, CreatedBy: session.Username, CreatedByAgency: session.AgencyID,
		CreatedAt: now.UTC(), ExpiresAt: now.Add(time.Duration(hours) * time.Hour).UTC()}

	s.mu.Lock()
	if s.users[userKey(agency, name)] != user || user.Username != name || user.AgencyID != agency {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "the account was changed meanwhile; try again")
		return
	}
	if why := s.setupInviteRefusalLocked(user); why != "" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, why)
		return
	}
	prev := user.SetupInvite
	user.SetupInvite = inv
	if err := s.saveUsers(); err != nil {
		user.SetupInvite = prev
		s.mu.Unlock()
		log.Printf("Setup invite for %q [%s] NOT made: users could not be saved (%v)", name, agency, err)
		writeJSONError(w, http.StatusInternalServerError, "the invite could not be saved")
		return
	}
	s.mu.Unlock()

	replaced := ""
	if prev.pendingAt(now) {
		replaced = "; it replaces the one that was pending"
	}
	log.Printf("Setup invite created for %q [%s] by %q: one use, expires in %d h (%s UTC)%s",
		name, agency, session.Username, hours, inv.ExpiresAt.Format("2006-01-02 15:04"), replaced)
	s.activityLog.Add("setup_invite_created", name, fmt.Sprintf("Setup invite made by %s, one use, expires %s UTC (%d h)%s",
		session.Username, inv.ExpiresAt.Format("2006-01-02 15:04"), hours, replaced), agency)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"code":       shown,
		"expires_at": inv.ExpiresAt.Format(time.RFC3339),
		"username":   name,
		"agency_id":  agency,
		"hours":      hours,
	})
}

// DELETE /api/users/{username}/invite?agency=  cancels the pending invite.
func (s *Server) handleCancelSetupInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	user := s.setupInviteTarget(w, r, session)
	if user == nil {
		return
	}
	s.mu.Lock()
	prev := user.SetupInvite
	if !prev.pendingAt(time.Now()) || s.users[userKey(user.AgencyID, user.Username)] != user {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "no setup invite is pending for this account")
		return
	}
	user.SetupInvite = nil
	if err := s.saveUsers(); err != nil {
		user.SetupInvite = prev
		s.mu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "the invite could not be cancelled (users could not be saved)")
		return
	}
	user.SetupInvite = prev // logged and recorded by the one helper
	s.endSetupInviteLocked(user, "setup_invite_cancelled", "cancelled by "+session.Username)
	s.mu.Unlock()
	w.Write([]byte(`{"status":"ok"}`))
}

// --- the /setup page --------------------------------------------------------------

// setupPublicPath: served without a dashboard session (authMiddleware).
func setupPublicPath(p string) bool {
	return p == "/setup" || strings.HasPrefix(p, "/setup/")
}

// setupCSP: the page runs only its own script and style files.
const setupCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// setupHeaders: nothing on the page is stored, framed or sent on as a
// referrer (its address may carry a code in the fragment).
func setupHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Pragma", "no-cache")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", setupCSP)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// registerSetupRoutes: the static setup page and its files. Nothing here
// reads a session or changes anything.
func (s *Server) registerSetupRoutes(r *mux.Router) {
	file := func(rel string) http.Handler {
		return setupHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeFile(w, r, filepath.Join(s.config.webDir(), filepath.FromSlash(rel)))
		}))
	}
	r.Handle("/setup", file("setup.html")).Methods("GET", "HEAD")
	r.Handle("/setup/setup.js", file("setup.js")).Methods("GET", "HEAD")
	r.Handle("/setup/setup.css", file("setup.css")).Methods("GET", "HEAD")
	r.Handle("/setup/qrcode.js", file("vendor/qrcodejs/qrcode.min.js")).Methods("GET", "HEAD")
	r.Handle("/setup/logo.png", file("logo.png")).Methods("GET", "HEAD")
	r.PathPrefix("/setup").Handler(setupHeaders(http.NotFoundHandler()))
}
