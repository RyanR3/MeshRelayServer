// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Identity groundwork (docs/IDENTITY.md): what a later sync from an outside
// directory (Authentik, TAK Portal, ...) builds on, and what the dashboard
// needs anyway.
//
//   - External IDs: an account or agency can say "I am object X in outside
//     system S". Unique per (source, id) among accounts and, separately,
//     among agencies. Super admin only; never sent to phones or TAK.
//   - Former logins: renaming an account (or moving it to another agency)
//     keeps the phones enrolled under the old name working. The old
//     (agency, name) stays with the account as a former login that accepts
//     ONLY the device keys enrolled before the change, never a password or a
//     QR token, and no other account can take that name while one of those
//     phones may still use it. An admin sees them and can release them.
//   - Disabled accounts: no sign-in by any path, live sessions end with a
//     notice, everything else (phones, settings, history) is kept.

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// FormerLogin is a login the account had before a rename or a move. Devices
// lists the device keys (DeviceKey.ID) enrolled under it: only those may sign
// in with it. Never changed in place (an export may still be encoding it):
// replace the slice and the entries instead.
type FormerLogin struct {
	Name      string   `json:"name"`
	AgencyID  string   `json:"agency_id"`
	Devices   []string `json:"devices"`
	ChangedAt string   `json:"changed_at,omitempty"`
	ChangedBy string   `json:"changed_by,omitempty"`
}

// AccountDisabled records who disabled an account, when and why. Replaced,
// never changed in place.
type AccountDisabled struct {
	At       string `json:"at"`
	By       string `json:"by,omitempty"`
	ByAgency string `json:"by_agency,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

const (
	// maxFormerLogins per account: each one reserves a name in its agency.
	maxFormerLogins = 10
	// maxDisableReason is the longest reason kept (bytes).
	maxDisableReason = 300

	// What a phone is told when its session ends because the account was
	// disabled (an AuthResponse with Revoked set, so the app stops retrying).
	disabledNotice = "Your account is disabled — contact your administrator"
)

// --- external IDs ------------------------------------------------------------

var externalSourceRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// normalizeExternalRef trims both parts and lowercases the source.
func normalizeExternalRef(source, id string) (string, string) {
	return strings.ToLower(strings.TrimSpace(source)), strings.TrimSpace(id)
}

// validateExternalRef: both empty (none), or a source of lowercase letters,
// digits, '.', '_' or '-' (at most 32) and an id of 1-256 bytes of printable
// text without markup characters.
func validateExternalRef(source, id string) error {
	if source == "" && id == "" {
		return nil
	}
	if source == "" || id == "" {
		return errors.New("external_source and external_id are set together (both empty clears them)")
	}
	if !externalSourceRe.MatchString(source) {
		return errors.New("external_source must be 1-32 lowercase letters, digits, '.', '_' or '-'")
	}
	if len(id) > 256 || !utf8.ValidString(id) || !validFreeText(id, 256) {
		return errors.New("external_id must be 1-256 characters of plain text")
	}
	return nil
}

// userByExternalIDLocked returns the account linked to (source, id), or nil.
// Caller holds s.mu.
func (s *Server) userByExternalIDLocked(source, id string) *UserAccount {
	if source == "" || id == "" {
		return nil
	}
	for _, u := range s.users {
		if u.ExternalSource == source && u.ExternalID == id {
			return u
		}
	}
	return nil
}

// agencyByExternalIDLocked returns the agency linked to (source, id), or nil.
// Caller holds s.mu.
func (s *Server) agencyByExternalIDLocked(source, id string) *Agency {
	if source == "" || id == "" {
		return nil
	}
	for _, a := range s.agencies {
		if a.ExternalSource == source && a.ExternalID == id {
			return a
		}
	}
	return nil
}

// LookupUserByExternalID is for sync code: the account linked to object id
// in system source.
func (s *Server) LookupUserByExternalID(source, id string) (agencyID, username string, ok bool) {
	source, id = normalizeExternalRef(source, id)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.userByExternalIDLocked(source, id); u != nil {
		return u.AgencyID, u.Username, true
	}
	return "", "", false
}

// LookupAgencyByExternalID is for sync code: the agency linked to object id
// in system source.
func (s *Server) LookupAgencyByExternalID(source, id string) (agencyID string, ok bool) {
	source, id = normalizeExternalRef(source, id)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if a := s.agencyByExternalIDLocked(source, id); a != nil {
		return a.ID, true
	}
	return "", false
}

// SetUserExternalID links (or, with both empty, unlinks) an account. A link
// already used by another account is refused.
func (s *Server) SetUserExternalID(agencyID, username, source, id, by string) error {
	source, id = normalizeExternalRef(source, id)
	if err := validateExternalRef(source, id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[userKey(agencyID, username)]
	if u == nil {
		return errNotFound
	}
	if other := s.userByExternalIDLocked(source, id); other != nil && other != u {
		return fmt.Errorf("%w: %s/%s is already linked to %s [%s]", errConflict, source, id, other.Username, other.AgencyID)
	}
	if u.ExternalSource == source && u.ExternalID == id {
		return nil
	}
	// A new or cleared link ends the directory sync's ownership (the
	// account is managed here from now on), in the same save; it is never
	// given by this route (only the sync, a hand-over or a super admin's
	// import set the mark).
	dispatch := s.dropSSODispatchLocked(u) // bound to the old link (sso_dispatch.go)
	u.ExternalSource, u.ExternalID, u.DirectoryManaged = source, id, false
	if err := s.saveUsers(); err != nil {
		return err
	}
	what := "cleared"
	if id != "" {
		what = "set to " + source + "/" + id
	}
	s.activityLog.Add("user_external_id", u.Username, "External ID "+what+" by "+by, u.AgencyID)
	if dispatch {
		s.activityLog.Add("sso_dispatch_removed", u.Username, "No longer a dispatcher through single sign-on (the external ID changed); open console sessions ended", u.AgencyID)
	}
	return nil
}

// SetAgencyExternalID links (or unlinks) an agency.
func (s *Server) SetAgencyExternalID(agencyID, source, id, by string) error {
	source, id = normalizeExternalRef(source, id)
	if err := validateExternalRef(source, id); err != nil {
		return err
	}
	s.mu.Lock()
	a := s.agencies[agencyID]
	if a == nil {
		s.mu.Unlock()
		return errNotFound
	}
	if other := s.agencyByExternalIDLocked(source, id); other != nil && other != a {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s/%s is already linked to agency %s", errConflict, source, id, other.ID)
	}
	if a.ExternalSource == source && a.ExternalID == id {
		s.mu.Unlock()
		return nil
	}
	a.ExternalSource, a.ExternalID = source, id
	// Saved under the lock: saveAgencies iterates s.agencies.
	err := s.saveAgencies()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	what := "cleared"
	if id != "" {
		what = "set to " + source + "/" + id
	}
	s.activityLog.Add("agency_external_id", by, "Agency "+agencyID+": external ID "+what, agencyID)
	return nil
}

var (
	errNotFound = errors.New("not found")
	errConflict = errors.New("conflict")
)

// --- former logins -------------------------------------------------------------

// formerLoginOwnerLocked returns the account (other than skip) holding a
// former login (agencyID, name), compared without regard to letter case, or
// nil. Caller holds s.mu.
func (s *Server) formerLoginOwnerLocked(agencyID, name string, skip *UserAccount) *UserAccount {
	for _, u := range s.users {
		if u == skip {
			continue
		}
		for _, f := range u.FormerLogins {
			if strings.EqualFold(f.AgencyID, agencyID) && strings.EqualFold(f.Name, name) {
				return u
			}
		}
	}
	return nil
}

// signInCand is an account a sign-in name resolves to. through is non-nil
// when it resolved through former logins: then only the device keys in it
// may sign in (never the password or a QR token).
type signInCand struct {
	user    *UserAccount
	through map[string]bool // device IDs allowed; nil = the current login name
}

// signInCandidatesLocked resolves the login name (and agency, when the phone
// sends one) a sign-in carries. Exact names, as the verifier is salted with
// the name the phone sends. Order: the agency's account of that name; else
// every account named so (all agencies, the pre-4.14 fallback), then every
// account that had that name before (device keys only). Caller holds s.mu.
func (s *Server) signInCandidatesLocked(agencyID, username string) []signInCand {
	if agencyID != "" {
		if u := s.users[userKey(agencyID, username)]; u != nil {
			return []signInCand{{user: u}}
		}
	}
	var out []signInCand
	seen := map[*UserAccount]bool{}
	for _, u := range s.findUsersByUsername(username) {
		out = append(out, signInCand{user: u})
		seen[u] = true
	}
	var former []signInCand
	for _, u := range s.users {
		if seen[u] {
			continue
		}
		var devs map[string]bool
		for _, f := range u.FormerLogins {
			if f.Name != username {
				continue
			}
			if devs == nil {
				devs = map[string]bool{}
			}
			for _, id := range f.Devices {
				devs[id] = true
			}
		}
		if devs != nil {
			former = append(former, signInCand{user: u, through: devs})
		}
	}
	sort.Slice(former, func(i, j int) bool {
		return userKey(former[i].user.AgencyID, former[i].user.Username) < userKey(former[j].user.AgencyID, former[j].user.Username)
	})
	return append(out, former...)
}

// credStillValidLocked re-checks, under the lock, a credential matched with
// the lock released (secure.go): the name still resolves to that account,
// and the credential is still one it accepts through that name. former
// reports whether it now resolves through a former login (an admin may have
// renamed the account in between). Caller holds s.mu.
func (s *Server) credStillValidLocked(agencyID, username string, user *UserAccount, v *Verifier, token, deviceID string) (ok, former bool) {
	for _, c := range s.signInCandidatesLocked(agencyID, username) {
		if c.user != user {
			continue
		}
		former = c.through != nil
		switch {
		case deviceID != "":
			if former && !c.through[deviceID] {
				return false, former
			}
			for _, d := range user.Devices {
				if d.ID == deviceID && d.hasVerifier(v) {
					return true, former
				}
			}
			return false, former
		case token != "":
			if former {
				return false, former
			}
			et := s.enrollmentTokens[token]
			return et != nil && et.Username == user.Username && et.AgencyID == user.AgencyID, false
		default:
			// The password, or the pending setup invite (setup_invites.go).
			return !former && v != nil && (user.Password == v || (user.SetupInvite.holds(v) && user.SetupInvite.pendingAt(time.Now()))), former
		}
	}
	return false, false
}

// loginHint is appended to a successful sign-in reply that came in under a
// former login: "|login=<name>|agency=<id>", the account's login today. Apps
// read the reply's "|key=value" parts by name and ignore the ones they do not
// know, so this changes nothing for them; an app that does read it can store
// the new name (the device key is unchanged) and its former login is then
// released by itself (adoptedCurrentLoginLocked).
//
// A name with '|' or '=' (allowed before v4.14, refused for new names by
// validateNewAccountName) would be misread there: no hint is sent for it.
func loginHint(u *UserAccount) string {
	if strings.ContainsAny(u.Username, "|=") || strings.ContainsAny(u.AgencyID, "|=") {
		return ""
	}
	return "|login=" + u.Username + "|agency=" + u.AgencyID
}

// adoptedCurrentLoginLocked: a device key signed in under the account's
// current name, so it no longer needs any former login. Returns true when
// something was released. Caller holds s.mu for writing.
func adoptedCurrentLoginLocked(u *UserAccount, deviceID string) bool {
	if deviceID == "" || len(u.FormerLogins) == 0 {
		return false
	}
	changed := false
	out := make([]*FormerLogin, 0, len(u.FormerLogins))
	for _, f := range u.FormerLogins {
		if !containsString(f.Devices, deviceID) {
			out = append(out, f)
			continue
		}
		changed = true
		if len(f.Devices) > 1 {
			nf := *f
			nf.Devices = filterStrings(f.Devices, func(id string) bool { return id != deviceID })
			out = append(out, &nf)
		}
	}
	if changed {
		if len(out) == 0 {
			out = nil
		}
		u.FormerLogins = out
	}
	return changed
}

// afterDeviceSignInLocked runs after a successful sign-in with a device key:
// through a former login (or with the account's old agency) the reply gets
// the login hint; under the account's current agency and name, the device
// needs no former login any more. Returns the suffix for the reply. Caller
// holds s.mu for writing.
func (s *Server) afterDeviceSignInLocked(u *UserAccount, sentAgency, deviceID string, former bool) string {
	if deviceID == "" {
		return ""
	}
	if former || (sentAgency != "" && sentAgency != u.AgencyID) {
		// Only a key that can sign in under the current name is told to
		// use it: the server holds verifiers, not the key, so it cannot
		// make one for a name the key never had (credentials.go).
		for _, d := range u.Devices {
			if d.ID == deviceID && d.verifierFor(u.Username, s.identityTag()) != nil {
				return loginHint(u)
			}
		}
		return ""
	}
	if adoptedCurrentLoginLocked(u, deviceID) {
		log.Printf("Device key %s of %q [%s] now signs in with the current login name: its former login is no longer needed",
			deviceID, u.Username, u.AgencyID)
		if err := s.saveUsers(); err != nil {
			log.Printf("Failed to save users: %v", err)
		}
	}
	return ""
}

// pruneFormerLogins drops device IDs the account no longer has, and former
// logins no phone can use any more. Returns true when something changed.
func pruneFormerLogins(u *UserAccount) bool {
	if len(u.FormerLogins) == 0 {
		return false
	}
	have := make(map[string]bool, len(u.Devices))
	for _, d := range u.Devices {
		have[d.ID] = true
	}
	changed := false
	out := make([]*FormerLogin, 0, len(u.FormerLogins))
	for _, f := range u.FormerLogins {
		keep := filterStrings(f.Devices, func(id string) bool { return have[id] })
		if len(keep) == 0 {
			changed = true
			continue
		}
		if len(keep) != len(f.Devices) {
			nf := *f
			nf.Devices = keep
			f = &nf
			changed = true
		}
		out = append(out, f)
	}
	if changed {
		if len(out) == 0 {
			out = nil
		}
		u.FormerLogins = out
	}
	return changed
}

// devicesOnCurrentLogin are the device keys that sign in with the account's
// current name: those not listed under a former login.
func devicesOnCurrentLogin(u *UserAccount) []string {
	inFormer := map[string]bool{}
	for _, f := range u.FormerLogins {
		for _, id := range f.Devices {
			inFormer[id] = true
		}
	}
	var out []string
	for _, d := range u.Devices {
		if !inFormer[d.ID] {
			out = append(out, d.ID)
		}
	}
	return out
}

// renameKeepsPhonesLocked is the part of a rename or move that keeps the
// account's phones: the current (agency, name) becomes a former login for
// the device keys enrolled under it, and a former login equal to the new
// (agency, name) goes back to being the current one. Caller holds s.mu for
// writing; the account is not yet re-keyed.
func renameKeepsPhonesLocked(u *UserAccount, newAgency, newName, by string, now time.Time) {
	var out []*FormerLogin
	for _, f := range u.FormerLogins {
		if f.AgencyID == newAgency && f.Name == newName {
			continue // its phones use the current name again
		}
		out = append(out, f)
	}
	if devs := devicesOnCurrentLogin(u); len(devs) > 0 {
		out = append(out, &FormerLogin{Name: u.Username, AgencyID: u.AgencyID, Devices: devs,
			ChangedAt: now.Format(time.RFC3339), ChangedBy: by})
	}
	u.FormerLogins = out
	pruneFormerLogins(u)
}

// formerLoginCountAfterRename is how many former logins the account would
// hold after renaming to (newAgency, newName).
func formerLoginCountAfterRename(u *UserAccount, newAgency, newName string) int {
	n := 0
	for _, f := range u.FormerLogins {
		if !(f.AgencyID == newAgency && f.Name == newName) {
			n++
		}
	}
	if len(devicesOnCurrentLogin(u)) > 0 {
		n++
	}
	return n
}

// renameRefusedLocked says why an account cannot be renamed or moved ("" =
// it can). Caller holds s.mu.
//   - An LMR bridge's gateway login: the bridge names its account, and the
//     gateway box (or Pi bridge) signs in with it; renaming it here would cut
//     the radio off without saying why. Make a new bridge instead.
//   - Guests (invited from the app, or a guest event's shared login): they
//     sign in with the password their QR carried, which a former login does
//     not accept, and a guest event's QR names its account.
func (s *Server) renameRefusedLocked(u *UserAccount) string {
	if b := s.lmrBridgeByUsername(u.AgencyID, u.Username); b != nil {
		return "this is the gateway login of an LMR bridge; it cannot be renamed or moved (the gateway signs in with this name)"
	}
	if u.GuestExpiresAt != nil {
		return "guest accounts cannot be renamed or moved"
	}
	for _, ev := range s.guestEvents {
		if ev.AgencyID == u.AgencyID && ev.Username == u.Username {
			return "a guest event's login cannot be renamed or moved"
		}
	}
	return ""
}

// hadLoginName: name is one of u's former login names (any agency, any
// letter case).
func hadLoginName(u *UserAccount, name string) bool {
	for _, f := range u.FormerLogins {
		if strings.EqualFold(f.Name, name) {
			return true
		}
	}
	return false
}

// formerLoginSummary is the dashboard's view of an account's former logins.
func formerLoginSummary(u *UserAccount) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(u.FormerLogins))
	for _, f := range u.FormerLogins {
		out = append(out, map[string]interface{}{
			"name": f.Name, "agency_id": f.AgencyID, "phones": len(f.Devices),
			"changed_at": f.ChangedAt, "changed_by": f.ChangedBy,
		})
	}
	return out
}

// ReleaseFormerLogin removes a former login. The phones that still used it
// can never sign in with it again, so their device keys go too and their
// sessions end (they need a new QR code). Returns the number of phone keys
// removed.
func (s *Server) ReleaseFormerLogin(agencyID, username, formerAgency, formerName, by string) (int, error) {
	key := userKey(agencyID, username)
	s.mu.Lock()
	u := s.users[key]
	if u == nil {
		s.mu.Unlock()
		return 0, errNotFound
	}
	var rel *FormerLogin
	var keep []*FormerLogin
	for _, f := range u.FormerLogins {
		if rel == nil && f.Name == formerName && f.AgencyID == formerAgency {
			rel = f
			continue
		}
		keep = append(keep, f)
	}
	if rel == nil {
		s.mu.Unlock()
		return 0, errNotFound
	}
	u.FormerLogins = keep
	gone := map[string]bool{}
	for _, id := range rel.Devices {
		gone[id] = true
	}
	devs := make([]*DeviceKey, 0, len(u.Devices))
	for _, d := range u.Devices {
		if !gone[d.ID] {
			devs = append(devs, d)
		}
	}
	removed := len(u.Devices) - len(devs)
	u.Devices = devs
	pruneFormerLogins(u)
	kicks := s.takeSessionsLocked(key, func(cred string) bool {
		id, ok := strings.CutPrefix(cred, "dev:")
		return ok && gone[id]
	})
	err := s.saveUsers()
	s.mu.Unlock()
	s.finishSessionKicks(kicks, "Your login name was changed — scan a new QR code")
	log.Printf("Former login %q [%s] of %q [%s] released by %q: %d phone key(s) removed, %d session(s) ended",
		formerName, formerAgency, username, agencyID, by, removed, len(kicks))
	s.activityLog.Add("former_login_released", username,
		fmt.Sprintf("Former login %s [%s] released by %s: %d phone(s) need a new QR code", formerName, formerAgency, by, removed), agencyID)
	return removed, err
}

// --- disabled accounts -------------------------------------------------------------

// accountDisabledLocked: the account at key (phone account or dashboard
// login) is disabled, or the dashboard login at key belongs to a disabled
// phone account. Caller holds s.mu.
func (s *Server) accountDisabledLocked(key string) bool {
	if u := s.users[key]; s.userDisabledLocked(u) {
		return true
	}
	a := s.webAdmins[key]
	if a == nil {
		return false
	}
	if a.Disabled != nil {
		return true
	}
	if u := s.linkedUserLocked(a); s.userDisabledLocked(u) {
		return true
	}
	return false
}

// linkedUserLocked returns the phone account a dashboard login belongs to:
// the one its PhoneAccount names (an explicit link: a super admin's login,
// which has no agency, or an SSO login whose phone account or own key
// changed), else the one at the same agency:username key. A super admin
// login with no stored link (saved before it existed, or a single sign-on
// super admin, whose name comes from the provider) falls back to the
// super-admin phone account of that name (the first by key, so the answer
// does not depend on map order). Caller holds s.mu.
func (s *Server) linkedUserLocked(a *WebAdmin) *UserAccount {
	if a.PhoneAccount != "" {
		return s.users[a.PhoneAccount]
	}
	if u := s.users[userKey(a.AgencyID, a.Username)]; u != nil {
		return u
	}
	if a.Role != "super_admin" || a.AgencyID != "" {
		return nil
	}
	var best *UserAccount
	bestKey := ""
	for k, u := range s.users {
		if u.Role == "super_admin" && strings.EqualFold(u.Username, a.Username) && (best == nil || k < bestKey) {
			best, bestKey = u, k
		}
	}
	return best
}

// dashboardLoginLocked returns the dashboard login (webAdmins key and
// record) of a phone account, or "", nil. It is at the account's own
// agency:username key, except a super admin's: that has no agency and, once
// web_admins.json has been reloaded, is keyed ":name". Single sign-on logins
// are not returned (the provider names them; a password, rename or role
// change here does not apply to them). Caller holds s.mu.
func (s *Server) dashboardLoginLocked(u *UserAccount) (string, *WebAdmin) {
	if u == nil {
		return "", nil
	}
	k := userKey(u.AgencyID, u.Username)
	if a := s.webAdmins[k]; a != nil {
		if a.SSO {
			return "", nil
		}
		return k, a
	}
	keys := s.adminKeysForUserLocked(u)
	sort.Strings(keys)
	for _, k := range keys {
		if a := s.webAdmins[k]; a != nil && !a.SSO {
			return k, a
		}
	}
	return "", nil
}

// superAdminLoginTakenLocked: a super admin dashboard login named name
// (they have no agency, so the name is unique among them, any letter case)
// exists and is not u's own. A second one would be keyed ":name" too and
// replace the first when web_admins.json is next loaded. Caller holds s.mu.
func (s *Server) superAdminLoginTakenLocked(name string, u *UserAccount) bool {
	for k, a := range s.webAdmins {
		if !strings.EqualFold(k, userKey("", name)) && !(a.Role == "super_admin" && a.AgencyID == "" && strings.EqualFold(a.Username, name)) {
			continue
		}
		if u == nil || s.linkedUserLocked(a) != u {
			return true
		}
	}
	return false
}

// superPasswordLoginOfOtherLocked: a super admin password login named name
// that is not u's (nil: an account not made yet) as things are now. Asked BEFORE u gets the
// role or the name: linkedUserLocked finds a login with no stored link by
// name among the super admins' accounts, so once u is one of them, somebody
// else's login of that name looks like u's own. Caller holds s.mu.
func (s *Server) superPasswordLoginOfOtherLocked(name string, u *UserAccount) *WebAdmin {
	for _, a := range s.webAdmins {
		if !a.SSO && a.Role == "super_admin" && a.AgencyID == "" && strings.EqualFold(a.Username, name) && (u == nil || s.linkedUserLocked(a) != u) {
			return a
		}
	}
	return nil
}

// errSuperLoginOfOther refuses to give the phone account username the super
// admin role next to such a login.
func errSuperLoginOfOther(username string, a *WebAdmin) error {
	whose := "is not linked to this account"
	if a.PhoneAccount != "" {
		whose = "belongs to the phone account " + a.PhoneAccount
	}
	return &httpRefusal{http.StatusConflict, fmt.Sprintf(
		"a super admin dashboard login named %s already exists and %s, so it may be somebody else's. Nothing was changed. "+
			"Rename the account %s first (Edit, or in the directory when the directory manages it), then make it a super admin.",
		a.Username, whose, username)}
}

// unlinkPhoneAccountLocked drops every dashboard login's stored link to the
// phone account at key (it was deleted): a new account later made under
// that key is someone else. Returns true when a login changed. Caller holds
// s.mu for writing.
func (s *Server) unlinkPhoneAccountLocked(key string) bool {
	changed := false
	for _, a := range s.webAdmins {
		if a.PhoneAccount == key {
			a.PhoneAccount = ""
			changed = true
		}
	}
	return changed
}

// linkSuperAdminLoginsLocked stores the phone-account link of super admin
// dashboard logins saved before it existed (PhoneAccount empty), where one
// super-admin phone account has that name. Run after the stores are loaded;
// the link is written with the next save. Caller holds s.mu (or start-up).
func (s *Server) linkSuperAdminLoginsLocked() {
	for _, a := range s.webAdmins {
		if a.Role != "super_admin" || a.AgencyID != "" || a.SSO || a.PhoneAccount != "" {
			continue
		}
		var found *UserAccount
		n := 0
		for _, u := range s.users {
			if u.Role == "super_admin" && strings.EqualFold(u.Username, a.Username) {
				found = u
				n++
			}
		}
		if n == 1 && found.Username == a.Username {
			a.PhoneAccount = userKey(found.AgencyID, found.Username)
		}
	}
}

// adminKeysForUserLocked: the dashboard logins (webAdmins keys) of a phone
// account. Caller holds s.mu.
func (s *Server) adminKeysForUserLocked(u *UserAccount) []string {
	var out []string
	for k, a := range s.webAdmins {
		if s.linkedUserLocked(a) == u {
			out = append(out, k)
		}
	}
	return out
}

// activeSuperAdminsLocked counts the super admins (dashboard logins with a
// password) that can sign in, other than the account at except. SSO logins
// are not counted: they depend on the identity provider being up. Caller
// holds s.mu.
func (s *Server) activeSuperAdminsLocked(except string, exceptUser *UserAccount) int {
	n := 0
	for k, a := range s.webAdmins {
		if a.Role != "super_admin" || a.SSO || k == except || s.accountDisabledLocked(k) {
			continue
		}
		if exceptUser != nil && s.linkedUserLocked(a) == exceptUser {
			continue
		}
		n++
	}
	return n
}

// disableRequest is who asks to disable or enable an account.
type disableRequest struct {
	agencyID, username string // the target (exact key parts)
	callerKey          string // webAdmins key of the caller
	callerName         string
	callerAgency       string
	callerSuper        bool
	// syncExt: set by the directory sync (directory_sync.go), the external
	// ID the account must still have; syncRec its record there. Without it
	// (an admin's request), an enable is refused while the account is
	// disabled by the sync (the directory decides).
	syncExt string
	syncRec *dirUserRec
}

var (
	errDisableSelf      = errors.New("you cannot disable or enable your own account")
	errDisableForbidden = errors.New("cannot change this user")
	errLastSuperAdmin   = errors.New("this is the last super admin who can sign in; add or enable another first")
)

// checkDisableAllowedLocked applies the rules: an agency admin acts on its own
// agency's accounts that are not super admins, a super admin on anyone; never
// on oneself; never the last active super admin. Returns the phone account
// and/or dashboard login found. Caller holds s.mu.
func (s *Server) checkDisableAllowedLocked(req disableRequest, disabling bool) (*UserAccount, *WebAdmin, error) {
	key := userKey(req.agencyID, req.username)
	u := s.users[key]
	a := s.webAdmins[key]
	if u == nil && (a == nil || a.Role != "dispatch") {
		// Only phone accounts and dispatch-only logins are listed on the
		// Users page; other dashboard logins are managed elsewhere.
		return nil, nil, errNotFound
	}
	if strings.EqualFold(key, req.callerKey) {
		return nil, nil, errDisableSelf
	}
	if u != nil && containsString(s.adminKeysForUserLocked(u), req.callerKey) {
		return nil, nil, errDisableSelf
	}
	role := ""
	if u != nil {
		role = u.Role
	}
	if a != nil && a.Role == "super_admin" {
		role = "super_admin"
	}
	// A disable covers every dashboard login of the account's person,
	// single sign-on ones included (accountDisabledLocked): one of them a
	// super admin's makes this a super admin's account, whatever the phone
	// account's own role (sso_switch.go).
	if u != nil && role != "super_admin" {
		for _, k := range s.adminKeysForUserLocked(u) {
			if s.webAdmins[k].Role == "super_admin" {
				role = "super_admin"
			}
		}
		if s.isSuperAdminAccountLocked(u) {
			role = "super_admin"
		}
	}
	if !req.callerSuper {
		agency := req.agencyID
		if u != nil {
			agency = u.AgencyID
		}
		if req.callerAgency == "" || agency != req.callerAgency || role == "super_admin" {
			return nil, nil, errDisableForbidden
		}
	}
	if disabling && role == "super_admin" && s.activeSuperAdminsLocked(key, u) == 0 {
		return nil, nil, errLastSuperAdmin
	}
	return u, a, nil
}

// disableResult is what SetAccountDisabled did.
type disableResult struct {
	Already bool // the account was in that state already
	// Guests: unexpired guests the account invited from the app that this
	// change cut off (disable) or let back in (enable). Voided: invites not
	// used yet, deleted by the disable.
	Guests, Voided int
	// StillCutOffBy: an enabled guest whose inviter is still disabled (it
	// was also disabled directly; that part is gone, the inviter's remains).
	StillCutOffBy string
}

// SetAccountDisabled disables (reason kept) or enables an account. Disabling
// ends every phone session and dashboard session of the account at once (the
// phones are told why) and spends its unused QR codes; its phones, settings
// and history are kept, and enabling needs no new QR code.
//
// The guests the account invited from the app follow it (see "guests
// invited from the app follow their inviter" below): disabling ends their
// sessions too and deletes the invites nobody has used yet; enabling lets
// back in those that did not expire meanwhile and were not disabled
// directly. Enable on a guest that is cut off only through its inviter is
// refused (errInviterDisabled): it would change nothing.
func (s *Server) SetAccountDisabled(req disableRequest, disable bool, reason string) (disableResult, error) {
	var res disableResult
	reason = strings.TrimSpace(reason)
	if len(reason) > maxDisableReason || !validFreeText(reason, maxDisableReason) {
		return res, fmt.Errorf("reason must be plain text of at most %d characters", maxDisableReason)
	}
	key := userKey(req.agencyID, req.username)
	now := time.Now()
	s.mu.Lock()
	u, a, err := s.checkDisableAllowedLocked(req, disable)
	if err == nil {
		err = s.dirSyncDisableRefusalLocked(req, u, disable)
	}
	if err != nil {
		s.mu.Unlock()
		return res, err
	}
	if !disable && u != nil && u.Disabled == nil {
		if inv := s.disabledInviterLocked(u); inv != nil {
			s.mu.Unlock()
			return res, fmt.Errorf("%w: enable %s [%s], who invited this guest, to let it back in",
				errInviterDisabled, inv.Username, inv.AgencyID)
		}
		if s.guestOrphanedLocked(u) {
			s.mu.Unlock()
			return res, fmt.Errorf("%w: the account that invited this guest no longer exists", errInviterDisabled)
		}
	}
	// The state lives on the phone account when there is one, otherwise on
	// the dispatch login. Enable also clears a record left on a dashboard
	// login of a phone account (an older import or a hand-edited file):
	// nothing else could clear it.
	staleCleared := false
	if !disable && u != nil {
		logins := s.adminKeysForUserLocked(u)
		if a != nil {
			logins = append(logins, key)
		}
		for _, k := range logins {
			if w := s.webAdmins[k]; w != nil && w.Disabled != nil {
				w.Disabled = nil
				staleCleared = true
			}
		}
	}
	was := (u != nil && u.Disabled != nil) || (u == nil && a != nil && a.Disabled != nil)
	if was == disable {
		var err error
		if staleCleared {
			err = s.saveWebAdmins()
			log.Printf("Account %q [%s]: a disabled record left on its dashboard login was cleared by %q", req.username, req.agencyID, req.callerName)
		}
		s.mu.Unlock()
		res.Already = !staleCleared
		return res, err
	}
	var info *AccountDisabled
	if disable {
		info = &AccountDisabled{At: now.Format(time.RFC3339), By: req.callerName, ByAgency: req.callerAgency, Reason: reason}
	}
	// The guests this account invited, and which of them can sign in before
	// the change (a guest disabled directly, or through another disabled
	// account up its chain, is not changed by this one).
	var guests map[string]*UserAccount
	openBefore := map[string]bool{}
	if u != nil {
		guests = s.invitedGuestsLocked(u, now)
		for gk, g := range guests {
			openBefore[gk] = !s.userDisabledLocked(g)
		}
	}
	var kicks, guestKicks []expiredGuestKick
	gateway := ""
	if u != nil {
		u.Disabled = info
		if a != nil && a.Disabled != nil {
			a.Disabled = nil // one place only: the phone account
		}
		if b := s.lmrBridgeByUsername(u.AgencyID, u.Username); b != nil {
			gateway = b.Name
			if gateway == "" {
				gateway = b.ID
			}
		}
	} else {
		a.Disabled = info
	}
	var voided []string
	if disable {
		kicks = s.takeAccountSessionsLocked(key)
		s.revokeWebSessionsLocked(key, "")
		if u != nil {
			for _, k := range s.adminKeysForUserLocked(u) {
				s.revokeWebSessionsLocked(k, "")
			}
		}
		for t, et := range s.enrollmentTokens {
			if !et.IsGuest && et.Username == req.username && et.AgencyID == req.agencyID {
				delete(s.enrollmentTokens, t)
			}
		}
		s.endSetupInviteLocked(u, "setup_invite_cancelled", "the account was disabled by "+req.callerName) // setup_invites.go (nil u: none)
		// Its guests: every session ends now, whatever it joined as; an
		// invite nobody has used yet is void (the QR it showed is deleted
		// with the account and never works again, enabled or not).
		for gk, g := range guests {
			guestKicks = append(guestKicks, s.takeAccountSessionsLocked(gk)...)
			for _, k := range s.adminKeysForUserLocked(g) {
				s.revokeWebSessionsLocked(k, "")
			}
			if guestNeverUsed(g) {
				delete(s.users, gk)
				s.dropLMRTxUserLocked(gk)
				voided = append(voided, g.Username)
			} else if openBefore[gk] {
				res.Guests++
			}
		}
		res.Voided = len(voided)
		sort.Strings(voided)
	} else if u != nil {
		for gk, g := range guests {
			if !openBefore[gk] && !s.userDisabledLocked(g) {
				res.Guests++
			}
		}
		if inv := s.disabledInviterLocked(u); inv != nil {
			res.StillCutOffBy = inv.Username
		}
	}
	var saveErr error
	if u != nil {
		saveErr = s.saveUsers()
	}
	if a != nil || staleCleared {
		if e := s.saveWebAdmins(); e != nil && saveErr == nil {
			saveErr = e
		}
	}
	s.mu.Unlock()
	if disable {
		s.finishSessionKicks(append(kicks, guestKicks...), disabledNotice)
		s.endOrphanEmergencies() // its emergency, and its guests', end
	}

	by := req.callerName
	if req.callerAgency != "" {
		by += " [" + req.callerAgency + "]"
	}
	guestNote := func(verb string) string {
		if res.Guests == 0 {
			return ""
		}
		return fmt.Sprintf("; %d guest(s) it invited %s", res.Guests, verb)
	}
	if disable {
		detail := "Disabled by " + by
		if reason != "" {
			detail += ": " + reason
		}
		if gateway != "" {
			detail += " (gateway login of LMR bridge " + gateway + ": the bridge is stopped)"
		}
		detail += guestNote("cut off too")
		if res.Voided > 0 {
			detail += fmt.Sprintf("; %d unused guest invite(s) cancelled (%s)", res.Voided, strings.Join(voided, ", "))
		}
		log.Printf("Account %q [%s] disabled by %q: %d session(s) ended; %d invited guest(s) cut off (%d guest session(s) ended), %d unused invite(s) cancelled",
			req.username, req.agencyID, by, len(kicks), res.Guests, len(guestKicks), res.Voided)
		s.activityLog.Add("user_disabled", req.username, detail, req.agencyID)
	} else {
		detail := "Enabled by " + by + guestNote("can sign in again")
		if res.StillCutOffBy != "" {
			detail += "; still cut off: the account that invited it (" + res.StillCutOffBy + ") is disabled"
		}
		log.Printf("Account %q [%s] enabled by %q; %d invited guest(s) let back in", req.username, req.agencyID, by, res.Guests)
		s.activityLog.Add("user_enabled", req.username, detail, req.agencyID)
	}
	return res, saveErr
}

// disabledSummary adds the disabled state to a dashboard user entry.
func disabledSummary(m map[string]interface{}, d *AccountDisabled) {
	m["disabled"] = d != nil
	if d != nil {
		m["disabled_at"] = d.At
		m["disabled_by"] = d.By
		m["disabled_reason"] = d.Reason
	}
}

// --- guests invited from the app follow their inviter ---------------------------
//
// "Disabling an account also disables the guests it invited from the app."
// The guest's state is DERIVED when it is checked, never stamped on the
// guest: a guest is cut off while u.Disabled is set (an admin disabled it
// directly) OR while the account that invited it is disabled. So
//   - enabling the inviter restores its guests with nothing to undo, and a
//     direct disable of a guest survives it (the two never share a field);
//   - nothing can drift: users.json, a restart and an export/import carry
//     only the facts (who invited whom, who is disabled) and the rule is
//     applied to them the same way everywhere.
//
// Only guests invited from the app are tied to an inviter (GuestExpiresAt
// and InvitedBy set). A guest event's login (created in the dashboard) has
// neither and is not affected. Guests cannot invite guests
// (createInvitedGuest), so the chain is one step; the walk below still
// follows a longer one (an imported file) and stops on a loop.

// guestInviterKey is the users key of the account that invited u from
// the app ("" when u is not such a guest). The inviter is normally in the
// guest's agency; InvitedByAgency is set once the inviter has moved to
// another agency.
func guestInviterKey(u *UserAccount) string {
	if u == nil || u.GuestExpiresAt == nil || u.InvitedBy == "" {
		return ""
	}
	ag := u.InvitedByAgency
	if ag == "" {
		ag = u.AgencyID
	}
	return userKey(ag, u.InvitedBy)
}

// maxInviteChain bounds the walk up the inviter chain.
const maxInviteChain = 8

// disabledInviterLocked returns the account up u's inviter chain that is
// disabled (directly), or nil. Caller holds s.mu.
func (s *Server) disabledInviterLocked(u *UserAccount) *UserAccount {
	seen := map[*UserAccount]bool{u: true}
	for i := 0; i < maxInviteChain; i++ {
		inv := s.users[guestInviterKey(u)]
		if inv == nil || seen[inv] {
			return nil
		}
		if inv.Disabled != nil {
			return inv
		}
		seen[inv] = true
		u = inv
	}
	return nil
}

// userDisabledLocked: the account may not sign in — disabled directly, or a
// guest whose inviter is disabled or no longer exists. Every sign-in path
// asks this. Caller holds s.mu.
func (s *Server) userDisabledLocked(u *UserAccount) bool {
	return u != nil && (u.Disabled != nil || s.disabledInviterLocked(u) != nil || s.guestOrphanedLocked(u))
}

// guestOrphanedLocked: u is a guest invited from the app whose inviter
// record is gone. Deleting an account deletes its guests
// (removeOrphanGuestsLocked), so this is defence in depth for a guest left by
// an older version or a path that missed it: with nobody responsible for it,
// it may not sign in, and a new account that later takes the inviter's name
// never becomes its inviter (start-up and the expiry sweep delete it).
// Caller holds s.mu.
func (s *Server) guestOrphanedLocked(u *UserAccount) bool {
	k := guestInviterKey(u)
	return k != "" && s.users[k] == nil
}

// removeOrphanGuestsLocked deletes every guest invited from the app whose
// inviter no longer exists (it was just deleted, or a file holds such a
// guest), with its unused QR codes and LMR grants, and takes its live
// sessions off the server. Returns the sessions to finish after unlocking
// and the guests' users keys. The caller saves users.json. Caller holds s.mu
// for writing.
func (s *Server) removeOrphanGuestsLocked() ([]expiredGuestKick, []string) {
	var kicks []expiredGuestKick
	var gone []string
	for k, g := range s.users {
		if !s.guestOrphanedLocked(g) {
			continue
		}
		delete(s.users, k)
		s.dropLMRTxUserLocked(k)
		for t, et := range s.enrollmentTokens {
			if et.Username == g.Username && et.AgencyID == g.AgencyID {
				delete(s.enrollmentTokens, t)
			}
		}
		kicks = append(kicks, s.takeAccountSessionsLocked(k)...)
		gone = append(gone, k)
	}
	sort.Strings(gone)
	return kicks, gone
}

// logDisabledSignInLocked logs a sign-in refused because the account is
// disabled, saying whether directly or through the guest's inviter. Caller
// holds s.mu.
func (s *Server) logDisabledSignInLocked(u *UserAccount, username string, addr *net.UDPAddr, secure bool) {
	acct := userKey(u.AgencyID, u.Username)
	inv := s.disabledInviterLocked(u)
	switch {
	case u.Disabled == nil && inv == nil && s.guestOrphanedLocked(u):
		log.Printf("Auth refused: account %q is a guest invited by %q, which no longer exists — user %q from %s (secure=%v)", acct, guestInviterKey(u), username, addr, secure)
	case u.Disabled == nil && inv != nil && secure:
		log.Printf("Auth refused: account %q is a guest invited by %q, which is disabled — user %q from %s (secure)", acct, userKey(inv.AgencyID, inv.Username), username, addr)
	case u.Disabled == nil && inv != nil:
		log.Printf("Auth refused: account %q is a guest invited by %q, which is disabled — user %q from %s", acct, userKey(inv.AgencyID, inv.Username), username, addr)
	case secure:
		log.Printf("Auth refused: account %q is disabled — user %q from %s (secure)", acct, username, addr)
	default:
		log.Printf("Auth refused: account %q is disabled — user %q from %s", acct, username, addr)
	}
}

// invitedGuestsLocked returns the unexpired guests u invited from the app
// (and, should an imported file hold a longer chain, the guests of those),
// keyed by users key. Caller holds s.mu.
func (s *Server) invitedGuestsLocked(u *UserAccount, now time.Time) map[string]*UserAccount {
	out := map[string]*UserAccount{}
	frontier := map[string]bool{userKey(u.AgencyID, u.Username): true}
	for i := 0; i < maxInviteChain && len(frontier) > 0; i++ {
		next := map[string]bool{}
		for k, g := range s.users {
			if g == u || out[k] != nil || g.GuestExpiresAt == nil || !now.Before(*g.GuestExpiresAt) {
				continue
			}
			if frontier[guestInviterKey(g)] {
				out[k] = g
				next[k] = true
			}
		}
		frontier = next
	}
	return out
}

// guestNeverUsed: the guest's invite QR has not been scanned yet (no
// sign-in, no phone key).
func guestNeverUsed(g *UserAccount) bool {
	return g.LastLogin == "" && len(g.Devices) == 0
}

// errInviterDisabled: Enable on a guest that is cut off only through its
// inviter would change nothing.
var errInviterDisabled = errors.New("this guest is cut off because the account that invited it is disabled")

// guestCascadeSummaryLocked adds, to a dashboard user entry, why a guest is
// cut off through its inviter, and how many unexpired guests an account
// invited (guestsOf: per inviter key, [used, not used yet]). Caller holds
// s.mu.
func (s *Server) guestCascadeSummaryLocked(m map[string]interface{}, u *UserAccount, guestsOf map[string]*[2]int) {
	if inv := s.disabledInviterLocked(u); inv != nil {
		m["disabled"] = true
		m["disabled_by_inviter"] = inv.Username
		m["disabled_by_inviter_agency"] = inv.AgencyID
	} else if s.guestOrphanedLocked(u) {
		m["disabled"] = true
		m["inviter_missing"] = true
	}
	m["disabled_direct"] = u.Disabled != nil
	if c := guestsOf[userKey(u.AgencyID, u.Username)]; c != nil {
		if c[0] > 0 {
			m["invited_guests"] = c[0]
		}
		if c[1] > 0 {
			m["unused_guest_invites"] = c[1]
		}
	}
}
