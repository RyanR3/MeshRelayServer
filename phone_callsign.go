// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Phone callsigns assigned by the server to accounts the directory manages
// (docs/DIRECTORY_SYNC.md, "Phone callsigns").
//
// An account the directory sync created has the directory username as its
// login (jsmithacfd), and a phone uses its login as its callsign unless the
// person changes it. With the directory sync setting "phone_callsigns":
// "agency_name" the server offers such an account a callsign made of its
// agency's abbreviation in the directory and its login, in capitals
// (ACFD-JSMITH), at every successful phone sign-in: the reply ends with
// "|callsign=ACFD-JSMITH". An app that knows the field takes it as its
// callsign before it JOINs; an older app ignores it and keeps its own. The
// login name does not change.
//
// Derivation (phoneCallsignFor):
//   - the abbreviation: the one the directory holds for the TAK Portal
//     agency the account's MeshRelay agency is linked to, upper-cased, only
//     A-Z and 0-9 kept. Nothing left: no assigned callsign;
//   - the name: the login upper-cased, only A-Z and 0-9 kept. When it ends
//     with the abbreviation and is longer, that end is removed; otherwise
//     when it starts with it and is longer, that start is removed;
//     otherwise it is used whole. Nothing left: no assigned callsign;
//   - ABBR-NAME, the name cut so that the whole is at most
//     phoneCallsignMaxLen characters (an abbreviation leaving no room for a
//     name gives none).
//
// Only accounts the directory manages (dirManaged), in an agency with a
// known abbreviation; never an LMR bridge's gateway login, a guest or a
// guest event's login. An account gets none, and keeps today's behaviour,
// when its callsign would be the same (any letter case) as another
// account's assigned callsign, the same as or look like another account's
// login in its agency or a mutual-aid partner, be a former login of another
// account in its agency, be a reserved name, or be refused by the rules for
// new callsigns. All accounts of a collision get none: nobody wins by order.
//
// An assigned callsign belongs to its account exactly as its login does
// (callsignOwnerLocked, lookalikeOfLocked): another account JOINing with it,
// in any letter case, is refused, and so is a look-alike. The account itself
// may JOIN with it, with its login, or with anything it could before. With
// the setting off, or once the account has none, the reservation is gone.
//
// The assignments are worked out from the accounts, the agencies' links and
// mutual-aid links, and the abbreviations of the directory sync's state, and
// kept (phoneCallsigns.view) until one of those changes (saveUsers,
// saveAgencies, saveMutualAid, the settings and the sync state's saves call
// phoneCallsignsChanged) or for phoneCallsignMaxAge, whichever comes first.
// JOIN and sign-in read the kept copy under s.mu.
//
// Locking: phoneCallsigns.mu is taken under s.mu (read or write) to read or
// rebuild the copy, and under the sync's d.mu to hand over the
// abbreviations. Nothing else is locked while it is held: the rebuild reads
// the abbreviations handed over, never the sync's state itself.

import (
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// The values of DirectorySyncConfig.PhoneCallsigns. "" is phoneCSLogin.
	phoneCSLogin      = "login"
	phoneCSAgencyName = "agency_name"

	// phoneCallsignMaxLen: the longest callsign the phones' callsign field
	// takes.
	phoneCallsignMaxLen = 32
	// phoneCallsignMaxAge: the kept assignments are worked out again at
	// least this often, whatever is told of changes.
	phoneCallsignMaxAge = time.Minute
	// phoneSignInReplyMax: the longest sign-in reply message the field is
	// added to (the length the server itself accepts for a str field of
	// the secure protocol, secReadStr).
	phoneSignInReplyMax = 512

	// The reasons an account has no assigned callsign (the Users page).
	phoneCSWhyNoAbbr    = "no abbreviation"
	phoneCSWhyNoName    = "no name"
	phoneCSWhySame      = "same as another account"
	phoneCSWhyLooksLike = "same as another account's login"
	phoneCSWhyReserved  = "reserved name"
)

// phoneCallsignMode: the setting's value, phoneCSLogin when unset.
func (c *DirectorySyncConfig) phoneCallsignMode() string {
	if c == nil || c.PhoneCallsigns == "" {
		return phoneCSLogin
	}
	return c.PhoneCallsigns
}

// upperAlnum: s in capitals with only A-Z and 0-9 kept.
func upperAlnum(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteByte(c)
		}
	}
	return b.String()
}

// derivePhoneCallsign: the callsign for login in an agency abbreviated
// abbr, or "" when there is none (rules above).
func derivePhoneCallsign(abbr, login string) string {
	a := upperAlnum(abbr)
	if a == "" || len(a)+2 > phoneCallsignMaxLen {
		return ""
	}
	n := upperAlnum(login)
	switch {
	case len(n) > len(a) && strings.HasSuffix(n, a):
		n = n[:len(n)-len(a)]
	case len(n) > len(a) && strings.HasPrefix(n, a):
		n = n[len(a):]
	}
	if n == "" {
		return ""
	}
	out := a + "-" + n
	if len(out) > phoneCallsignMaxLen {
		out = out[:phoneCallsignMaxLen]
	}
	return out
}

// validAssignedCallsign: what an assigned callsign is by construction:
// ABBR-NAME, A-Z and 0-9 on both sides of one '-', at most
// phoneCallsignMaxLen characters. Checked again before one is sent.
func validAssignedCallsign(cs string) bool {
	if len(cs) < 3 || len(cs) > phoneCallsignMaxLen {
		return false
	}
	dash := strings.IndexByte(cs, '-')
	if dash <= 0 || dash == len(cs)-1 {
		return false
	}
	for i := 0; i < len(cs); i++ {
		c := cs[i]
		if i == dash {
			continue
		}
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// phoneCSEntry is one assigned callsign.
type phoneCSEntry struct {
	agency, account, callsign string
	skel                      string // trimmed look-alike skeleton
}

// phoneCSView is one working-out of the assignments. Never changed once
// made (a new one replaces it), so it may be read after phoneCallsigns.mu is
// released.
type phoneCSView struct {
	byAccount map[string]string // account key -> assigned callsign
	why       map[string]string // account key -> why it has none (managed accounts only)
	owner     map[string]string // agency + "\x00" + upper-case callsign -> account key
	entries   []phoneCSEntry
}

// phoneCallsigns is the kept working-out (Server.phoneCS).
type phoneCallsigns struct {
	gen atomic.Uint64 // bumped by every change that may matter

	mu      sync.Mutex
	view    *phoneCSView
	built   uint64 // gen the view was made at
	builtAt time.Time
	abbrs   map[string]string // TAK Portal agency_id -> abbreviation, from the sync's state
}

// phoneCallsignsChanged: something the assignments are made from changed
// (accounts, agencies, links, the setting); they are worked out again when
// next needed. Any lock (or none) may be held.
func (s *Server) phoneCallsignsChanged() {
	s.phoneCS.gen.Add(1)
}

// phoneCallsignAbbrsLocked hands the sync state's agency abbreviations to
// the assignments. Caller holds d.mu, with the state loaded.
func (s *Server) phoneCallsignAbbrsLocked(st *dirSyncState) {
	abbrs := make(map[string]string, len(st.Agencies))
	for id, a := range st.Agencies {
		if a != nil && a.Abbr != "" {
			abbrs[id] = a.Abbr
		}
	}
	p := &s.phoneCS
	p.mu.Lock()
	changed := len(abbrs) != len(p.abbrs)
	for id, ab := range abbrs {
		if p.abbrs[id] != ab {
			changed = true
			break
		}
	}
	p.abbrs = abbrs
	p.mu.Unlock()
	if changed {
		s.phoneCallsignsChanged()
	}
}

// phoneCallsignsOnLocked: is the setting on? Caller holds s.mu.
func (s *Server) phoneCallsignsOnLocked() bool {
	return s.config != nil && s.config.DirectorySync.phoneCallsignMode() == phoneCSAgencyName
}

// phoneCSLocked: the current assignments, nil while the setting is off.
// Caller holds s.mu (read or write).
func (s *Server) phoneCSLocked() *phoneCSView {
	if !s.phoneCallsignsOnLocked() {
		return nil
	}
	p := &s.phoneCS
	p.mu.Lock()
	defer p.mu.Unlock()
	gen := p.gen.Load()
	now := time.Now()
	if p.view != nil && p.built == gen && now.Sub(p.builtAt) < phoneCallsignMaxAge {
		return p.view
	}
	p.view = s.buildPhoneCSLocked(p.abbrs)
	p.built, p.builtAt = gen, now
	return p.view
}

// buildPhoneCSLocked works the assignments out (rules in the header).
// Caller holds s.mu and phoneCallsigns.mu.
func (s *Server) buildPhoneCSLocked(abbrs map[string]string) *phoneCSView {
	v := &phoneCSView{byAccount: map[string]string{}, why: map[string]string{}, owner: map[string]string{}}
	if len(s.users) == 0 {
		return v
	}
	// The accounts that are no candidates whatever their mark says.
	gateways := s.gatewayKeysLocked()
	guestEvents := map[string]bool{}
	for _, ev := range s.guestEvents {
		if ev != nil {
			guestEvents[userKey(ev.AgencyID, ev.Username)] = true
		}
	}
	// Agency -> its directory abbreviation, through the agency's link.
	agencyAbbr := map[string]string{}
	for id, a := range s.agencies {
		if a != nil && a.ExternalSource == dirSyncAgencySource && a.ExternalID != "" {
			agencyAbbr[id] = abbrs[a.ExternalID]
		}
	}
	type cand struct{ agency, account, cs string }
	var cands []cand
	for key, u := range s.users {
		if u == nil || !dirManaged(u) || gateways[key] || guestEvents[key] || u.GuestExpiresAt != nil || u.InvitedBy != "" {
			continue
		}
		if upperAlnum(agencyAbbr[u.AgencyID]) == "" {
			v.why[key] = phoneCSWhyNoAbbr
			continue
		}
		cs := derivePhoneCallsign(agencyAbbr[u.AgencyID], u.Username)
		if cs == "" {
			v.why[key] = phoneCSWhyNoName
			continue
		}
		cands = append(cands, cand{u.AgencyID, key, cs})
	}
	if len(cands) == 0 {
		return v
	}

	// What a callsign may not be: logins (look-alike skeletons) by agency,
	// former logins by agency, and the other candidates.
	loginSkel := map[string]map[string][]string{} // agency -> skeleton -> account keys
	former := map[string]map[string][]string{}    // agency -> upper-case name -> account keys
	for key, u := range s.users {
		if u == nil {
			continue
		}
		sk := strings.TrimRight(callsignSkeleton(u.Username), ". ")
		if loginSkel[u.AgencyID] == nil {
			loginSkel[u.AgencyID] = map[string][]string{}
		}
		loginSkel[u.AgencyID][sk] = append(loginSkel[u.AgencyID][sk], key)
		for _, f := range u.FormerLogins {
			if f == nil {
				continue
			}
			fa := strings.ToLower(f.AgencyID)
			if former[fa] == nil {
				former[fa] = map[string][]string{}
			}
			up := strings.ToUpper(f.Name)
			former[fa][up] = append(former[fa][up], key)
		}
	}
	partners := map[string]map[string]bool{}
	partnersOf := func(agency string) map[string]bool {
		if p, ok := partners[agency]; ok {
			return p
		}
		p := s.mutualAidAgenciesLocked(agency)
		partners[agency] = p
		return p
	}
	byName := map[string][]cand{} // agency + "\x00" + callsign -> candidates
	for _, c := range cands {
		k := c.agency + "\x00" + c.cs
		byName[k] = append(byName[k], c)
	}
	othersThan := func(keys []string, account string) bool {
		for _, k := range keys {
			if k != account {
				return true
			}
		}
		return false
	}
	for _, c := range cands {
		why := ""
		skel := strings.TrimRight(callsignSkeleton(c.cs), ". ")
		agencies := partnersOf(c.agency)
		for a := range agencies {
			if len(byName[a+"\x00"+c.cs]) > 0 && (a != c.agency || len(byName[a+"\x00"+c.cs]) > 1) {
				why = phoneCSWhySame
				break
			}
		}
		if why == "" {
			for a := range agencies {
				if othersThan(loginSkel[a][skel], c.account) {
					why = phoneCSWhyLooksLike
					break
				}
			}
		}
		if why == "" && othersThan(former[strings.ToLower(c.agency)][c.cs], c.account) {
			why = phoneCSWhyLooksLike
		}
		if why == "" && (reservedName(c.cs) || dirSyncActorName(c.cs) || s.newCallsignProblemLocked(c.cs) != "") {
			why = phoneCSWhyReserved
		}
		if why != "" {
			v.why[c.account] = why
			continue
		}
		v.byAccount[c.account] = c.cs
		v.owner[c.agency+"\x00"+c.cs] = c.account
		v.entries = append(v.entries, phoneCSEntry{agency: c.agency, account: c.account, callsign: c.cs, skel: skel})
	}
	return v
}

// of: account's assigned callsign, or "".
func (v *phoneCSView) of(account string) string {
	if v == nil {
		return ""
	}
	return v.byAccount[account]
}

// ownerOf: the account whose assigned callsign name is in agency (any
// letter case), or "".
func (v *phoneCSView) ownerOf(agency, name string) string {
	if v == nil || len(name) > phoneCallsignMaxLen {
		return ""
	}
	// ASCII letter case only: a name with other characters is no
	// assigned callsign (a look-alike of one is refused as such).
	for i := 0; i < len(name); i++ {
		if name[i] >= 0x80 {
			return ""
		}
	}
	return v.owner[agency+"\x00"+strings.ToUpper(name)]
}

// assignedCallsignOwnerLocked: the account whose assigned callsign name is
// in agencyID, or "". Caller holds s.mu.
func (s *Server) assignedCallsignOwnerLocked(agencyID, name string) string {
	return s.phoneCSLocked().ownerOf(agencyID, name)
}

// ownAssignedCallsignLocked: is name (any letter case) account's own
// assigned callsign in agencyID? Caller holds s.mu.
func (s *Server) ownAssignedCallsignLocked(agencyID, name, account string) bool {
	return account != "" && s.assignedCallsignOwnerLocked(agencyID, name) == account
}

// assignedLookalikeLocked: an assigned callsign of another account than
// account in agencies that name looks like (same skeleton as compared with
// logins, different text), or "". Caller holds s.mu.
func (s *Server) assignedLookalikeLocked(agencies map[string]bool, name, account string, logins []string) string {
	v := s.phoneCSLocked()
	if v == nil {
		return ""
	}
	for _, e := range v.entries {
		if !agencies[e.agency] || e.account == account || e.callsign == name {
			continue
		}
		for _, sk := range logins {
			if sk != "" && sk == e.skel {
				return e.callsign
			}
		}
	}
	return ""
}

// phoneCallsignFieldLocked: the "|callsign=..." field for a sign-in reply
// msg of u, or "" (the setting is off, the account has none, or the reply
// would be too long). Caller holds s.mu.
func (s *Server) phoneCallsignFieldLocked(u *UserAccount, msg string) string {
	if u == nil {
		return ""
	}
	cs := s.phoneCSLocked().of(userKey(u.AgencyID, u.Username))
	if cs == "" {
		return ""
	}
	if !validAssignedCallsign(cs) {
		// Never by construction; nothing unchecked goes into the reply.
		log.Printf("Phone callsign for %q [%s] not sent: %q is not of the form ABBR-NAME", u.Username, u.AgencyID, cs)
		return ""
	}
	field := "|callsign=" + cs
	if len(msg)+len(field) > phoneSignInReplyMax {
		return ""
	}
	return field
}

// phoneCallsignSummaryLocked adds to a Users page entry the callsign the
// server offers the account's phones, or why it has none, while the
// setting is on and the directory manages the account. Caller holds s.mu.
func (s *Server) phoneCallsignSummaryLocked(m map[string]interface{}, u *UserAccount) {
	v := s.phoneCSLocked()
	if v == nil || u == nil || !dirManaged(u) {
		return
	}
	key := userKey(u.AgencyID, u.Username)
	if cs := v.byAccount[key]; cs != "" {
		m["phone_callsign"] = cs
	} else if why := v.why[key]; why != "" { // "": a gateway or guest, nothing shown
		m["phone_callsign_none"] = why
	}
}
