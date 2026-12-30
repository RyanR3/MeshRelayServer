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
// A second source, whatever that setting is: a handset an admin assigned a
// person to (handset_assign.go) is offered HANDSET-LASTNAME, before its
// ABBR-NAME callsign; and its own login name for a while once the assignment
// is gone. The collision rules, the reservation and the sign-in field are
// the same ones.
//
// Before both comes the callsign an admin chose for the account
// (custom_callsign.go), under the same rules. While it is in effect the
// account's automatic callsigns take part in no collision; while it can't be
// used, the account is offered its automatic callsign.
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

// loginNamePart: the name part of login for an agency whose abbreviation is
// a (upperAlnum already; "" none), rules above.
func loginNamePart(a, login string) string {
	n := upperAlnum(login)
	switch {
	case a == "":
	case len(n) > len(a) && strings.HasSuffix(n, a):
		n = n[:len(n)-len(a)]
	case len(n) > len(a) && strings.HasPrefix(n, a):
		n = n[len(a):]
	}
	return n
}

// derivePhoneCallsign: the callsign for login in an agency abbreviated
// abbr, or "" when there is none (rules above).
func derivePhoneCallsign(abbr, login string) string {
	a := upperAlnum(abbr)
	if a == "" || len(a)+2 > phoneCallsignMaxLen {
		return ""
	}
	n := loginNamePart(a, login)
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
	// handset: the accounts with a person assigned or a callsign of an
	// admin's choice (custom_callsign.go), or that had one
	// (handset_assign.go); handsetCS: the callsign the assignment makes;
	// handsetWhy: why it is not the one offered.
	handset    map[string]bool
	handsetCS  map[string]string
	handsetWhy map[string]string
	// handsetOwn: every callsign those accounts could be offered.
	handsetOwn map[string][]string
	// customWhy: why an account's custom callsign is not the one offered;
	// auto: what an account whose custom callsign is offered would get
	// without it.
	customWhy map[string]string
	auto      map[string]string
	owner     map[string]string // agency + "\x00" + upper-case callsign -> account key
	entries   []phoneCSEntry
}

// phoneCallsigns is the kept working-out (Server.phoneCS).
type phoneCallsigns struct {
	gen atomic.Uint64 // bumped by every change that may matter

	mu      sync.Mutex
	view    *phoneCSView
	built   uint64 // gen the view was made at
	builtOn bool   // the setting it was made under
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

// phoneCSLocked: the current assignments, nil while the setting is off, no
// handset has a person assigned and no account a custom callsign.
// Caller holds s.mu (read or write).
func (s *Server) phoneCSLocked() *phoneCSView {
	on := s.phoneCallsignsOnLocked()
	p := &s.phoneCS
	p.mu.Lock()
	defer p.mu.Unlock()
	gen := p.gen.Load()
	now := time.Now()
	if p.view == nil || p.built != gen || p.builtOn != on || now.Sub(p.builtAt) >= phoneCallsignMaxAge {
		p.view = s.buildPhoneCSLocked(p.abbrs)
		p.built, p.builtOn, p.builtAt = gen, on, now
	}
	if !on && len(p.view.handset) == 0 {
		return nil
	}
	return p.view
}

// buildPhoneCSLocked works the assignments out (rules in the header).
// Caller holds s.mu and phoneCallsigns.mu.
func (s *Server) buildPhoneCSLocked(abbrs map[string]string) *phoneCSView {
	v := &phoneCSView{byAccount: map[string]string{}, why: map[string]string{}, owner: map[string]string{},
		handset: map[string]bool{}, handsetCS: map[string]string{}, handsetWhy: map[string]string{}, handsetOwn: map[string][]string{},
		customWhy: map[string]string{}, auto: map[string]string{}}
	on := s.phoneCallsignsOnLocked()
	needed := on && len(s.users) > 0
	for _, u := range s.users {
		if needed = needed || u != nil && (u.HandsetUser != "" || u.HandsetUserPast || u.CustomCallsign != ""); needed {
			break
		}
	}
	if !needed {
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
	// why: where the reason goes when the candidate is refused (nil: nowhere).
	type cand struct {
		agency, account, cs string
		why                 map[string]string
	}
	var cands []cand  // an account's candidates in order of preference, next to each other
	var custom []cand // the custom callsigns
	for key, u := range s.users {
		if u == nil || gateways[key] || guestEvents[key] || u.GuestExpiresAt != nil || u.InvitedBy != "" {
			continue
		}
		if u.CustomCallsign != "" {
			custom = append(custom, cand{u.AgencyID, key, u.CustomCallsign, v.customWhy})
		}
		if u.HandsetUser != "" || u.HandsetUserPast || u.CustomCallsign != "" {
			v.handset[key] = true
			if u.HandsetUser != "" {
				if cs, why := s.handsetCallsignLocked(u, agencyAbbr); cs != "" {
					v.handsetCS[key] = cs
					cands = append(cands, cand{u.AgencyID, key, cs, v.handsetWhy})
				} else {
					v.handsetWhy[key] = why
				}
			}
		}
		if !on || !dirManaged(u) {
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
		cands = append(cands, cand{u.AgencyID, key, cs, v.why})
	}
	// The last choice of a handset that has, or had, a person assigned, or of
	// an account with a custom callsign: its login name, so that it does not
	// stay on a callsign it no longer has.
	for key := range v.handset {
		if cs := handsetLoginCallsign(s.users[key].Username); cs != "" {
			cands = append(cands, cand{s.users[key].AgencyID, key, cs, nil})
		}
	}
	if len(cands)+len(custom) == 0 {
		return v
	}
	for _, list := range [][]cand{custom, cands} {
		for _, c := range list {
			if v.handset[c.account] {
				v.handsetOwn[c.account] = append(v.handsetOwn[c.account], c.cs)
			}
		}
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
	byName := map[string][]string{} // agency + "\x00" + callsign -> account keys
	counts := func(c cand) {
		k := c.agency + "\x00" + c.cs
		byName[k] = append(byName[k], c.account)
	}
	othersThan := func(keys []string, account string) bool {
		for _, k := range keys {
			if k != account {
				return true
			}
		}
		return false
	}
	refused := func(c cand) string {
		why := ""
		skel := strings.TrimRight(callsignSkeleton(c.cs), ". ")
		agencies := partnersOf(c.agency)
		for a := range agencies {
			if othersThan(byName[a+"\x00"+c.cs], c.account) {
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
		return why
	}
	// take: c is its account's callsign, unless it is refused; own: an
	// account's own login name is its own already.
	take := func(c cand, own bool) {
		if own && strings.EqualFold(c.cs, s.users[c.account].Username) {
			v.byAccount[c.account] = c.cs
			v.owner[c.agency+"\x00"+c.cs] = c.account
			return
		}
		if why := refused(c); why != "" {
			if c.why != nil {
				c.why[c.account] = why
			}
			return
		}
		v.byAccount[c.account] = c.cs
		v.owner[c.agency+"\x00"+c.cs] = c.account
		v.entries = append(v.entries, phoneCSEntry{agency: c.agency, account: c.account, callsign: c.cs,
			skel: strings.TrimRight(callsignSkeleton(c.cs), ". ")})
	}
	// The custom callsigns first, against each other and the automatic ones
	// of the accounts without one.
	for _, c := range custom {
		counts(c)
	}
	for _, c := range cands {
		if s.users[c.account].CustomCallsign == "" {
			counts(c)
		}
	}
	for _, c := range custom {
		take(c, true)
	}
	customOK := map[string]bool{}
	for _, c := range custom {
		customOK[c.account] = v.byAccount[c.account] != ""
	}
	for _, c := range cands {
		if s.users[c.account].CustomCallsign != "" && !customOK[c.account] {
			counts(c)
		}
	}
	for _, c := range cands {
		switch {
		case customOK[c.account]: // only what it would be
			if v.auto[c.account] != "" {
				continue
			}
			if c.why == nil && strings.EqualFold(c.cs, s.users[c.account].Username) {
				v.auto[c.account] = c.cs
			} else if why := refused(c); why == "" {
				v.auto[c.account] = c.cs
			} else if c.why != nil {
				c.why[c.account] = why
			}
		case v.byAccount[c.account] == "": // else it has a better one
			take(c, c.why == nil)
		}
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

// automatic: what account, which has a custom callsign, is offered without
// it, or "".
func (v *phoneCSView) automatic(account string) string {
	if v == nil {
		return ""
	}
	if a := v.auto[account]; a != "" || v.customWhy[account] == "" {
		return a
	}
	return v.byAccount[account] // the custom one can't be used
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
	v, key := s.phoneCSLocked(), userKey(u.AgencyID, u.Username)
	cs := v.of(key)
	if cs == "" {
		return ""
	}
	if !validAssignedCallsign(cs) && !(v.handset[key] && validHandsetCallsign(cs)) {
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
// setting is on and the directory manages the account, a person is assigned
// to it as a handset, or it has a custom callsign; and that one, with what it
// would be without it. Caller holds s.mu.
func (s *Server) phoneCallsignSummaryLocked(m map[string]interface{}, u *UserAccount) {
	v := s.phoneCSLocked()
	if v == nil || u == nil {
		return
	}
	key := userKey(u.AgencyID, u.Username)
	if u.CustomCallsign != "" {
		m["custom_callsign"] = u.CustomCallsign
		m["callsign_automatic"] = v.automatic(key)
		if why := v.customWhy[key]; why != "" {
			m["custom_callsign_why"] = handsetWhyText(u.CustomCallsign, why)
		}
	}
	if !v.handset[key] && !(s.phoneCallsignsOnLocked() && dirManaged(u)) {
		return
	}
	if cs := v.byAccount[key]; cs != "" {
		m["phone_callsign"] = cs
	} else if why := v.why[key]; why != "" { // "": a gateway or guest, nothing shown
		m["phone_callsign_none"] = why
	}
}
