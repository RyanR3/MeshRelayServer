// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The directory's radio callsign as a person's second name in TAK.
//
// The server pairs a MeshRelay unit with "the same person's" TAK unit by
// name (callsignKey: any case, no outer spaces) in three places:
//
//   - the no-duplicates rule of "Send MeshRelay positions to TAK"
//     (tak_positions.go): no relayed dot for a unit whose own ATAK reports;
//   - the console's lists: a TAK unit that is a signed-in MeshRelay unit is
//     not listed again (takUnitsFor), its uid and position go to the
//     MeshRelay entry instead (GetClients);
//   - takUnitOfNames: a MeshRelay unit's TAK position when it has none of its
//     own (unitPosition, for emergencies) and the TAK unit a console
//     message to an ATAK plugin user goes to (dispatch_ops.go).
//
// Today's name is the unit's MeshRelay callsign. A directory-managed account
// (dirManaged: created or handed over to the directory sync) may also have a
// radio callsign in the directory (TAK Portal's radio_callsign), which is
// what that person's ATAK is usually called. That callsign is a second name
// of the account's units in all three places, under these rules:
//
//   - only the directory's value, as the last pass read it
//     (dirUserRec.Callsign), for an account the directory manages. Nothing
//     the person or an agency admin can edit (the MeshRelay callsign
//     chosen in the app, the display name, an external ID set by hand) is
//     ever a second name;
//   - only within the account's own agency, as the username rule is scoped;
//   - only a plain text: at most dirSyncMaxCallsign bytes (the sync's own
//     limit), no control characters and none of < > " ` \ (validFreeText);
//     anything else is not used;
//   - only when it names nobody else in that agency: no other account has
//     it as its username or as its directory callsign, and no other
//     account's signed-in unit uses it as its callsign (callsignKey).
//     Otherwise it is not used for anyone, and those units are matched by
//     their MeshRelay callsign only, as before. So one TAK unit never
//     stands for two different people through a directory callsign: a dot
//     may then show twice, never be hidden for the wrong person;
//   - the MeshRelay callsign keeps matching as before.
//
// The relay (tak_positions.go) also names a unit's dot with its directory
// callsign when the agency asks for it (TakPositions.DirCallsign), under the
// same rules; the dot's uid does not change.

import "strings"

// takDirNames: signed-in units with a usable directory callsign, keyed by
// takPosKey(agency, unit callsign), with the callsign as the directory has
// it (trimmed).
type takDirNames map[string]string

// of: the directory callsign of agency's unit called callsign, or "".
func (n takDirNames) of(agency, callsign string) string {
	if n == nil {
		return ""
	}
	return n[takPosKey(agency, callsign)]
}

// names: the names a unit is matched by in TAK (callsignKey form): its
// callsign, then its directory callsign when it has a usable one.
func (n takDirNames) names(agency, callsign string) []string {
	out := []string{callsignKey(callsign)}
	if dc := callsignKey(n.of(agency, callsign)); dc != "" && dc != out[0] {
		out = append(out, dc)
	}
	return out
}

// dirCallsignOf: the radio callsign the directory holds for u, trimmed,
// when the directory manages u and the text is one the sync accepts; ""
// otherwise. users is the sync's loaded state (d.state.Users, under d.mu).
func dirCallsignOf(users map[string]*dirUserRec, u *UserAccount) string {
	if !dirManaged(u) {
		return ""
	}
	r := users[u.ExternalID]
	if r == nil {
		return ""
	}
	cs := strings.TrimSpace(r.Callsign)
	if cs == "" || !validFreeText(cs, dirSyncMaxCallsign) {
		return ""
	}
	return cs
}

// takDirNamesLocked works out takDirNames for the signed-in units of the
// agencies want accepts (nil: every agency). One walk over the accounts
// (under d.mu, a leaf lock) and the units. Caller holds s.mu (read).
func (s *Server) takDirNamesLocked(want func(agency string) bool) takDirNames {
	const many = "\x00many"
	// owner: agency+name -> the one account (or unit) holding that name.
	owner := map[string]string{}
	claim := func(agency, name, who string) {
		k := takPosKey(agency, name)
		if callsignKey(name) == "" {
			return
		}
		if prev, ok := owner[k]; ok && prev != who {
			owner[k] = many
			return
		}
		owner[k] = who
	}
	dirCS := map[string]string{} // account key -> directory callsign
	s.dirSyncLocked(func(d *directorySync) {
		if s.dirSyncLoadLocked() != nil || len(d.state.Users) == 0 {
			return
		}
		for key, u := range s.users {
			if want == nil || want(u.AgencyID) {
				if cs := dirCallsignOf(d.state.Users, u); cs != "" {
					dirCS[key] = cs
				}
			}
		}
	})
	if len(dirCS) == 0 {
		return nil
	}
	for key, u := range s.users {
		if want != nil && !want(u.AgencyID) {
			continue
		}
		claim(u.AgencyID, u.Username, key)
		if cs := dirCS[key]; cs != "" {
			claim(u.AgencyID, cs, key)
		}
	}
	out := takDirNames{}
	for _, c := range s.clients {
		if want != nil && !want(c.AgencyID) {
			continue
		}
		who := c.Account
		if who == "" && c.Addr != nil {
			who = s.authAccounts[c.Addr.String()]
		}
		if who == "" {
			who = "unit\x00" + userKey(c.AgencyID, c.Username) // a unit with no account: its own owner
		}
		claim(c.AgencyID, c.Username, who)
	}
	for _, c := range s.clients {
		if want != nil && !want(c.AgencyID) {
			continue
		}
		acct := c.Account
		if acct == "" && c.Addr != nil {
			acct = s.authAccounts[c.Addr.String()]
		}
		cs := dirCS[acct]
		if cs == "" || s.users[acct] == nil || s.users[acct].AgencyID != c.AgencyID {
			continue
		}
		if owner[takPosKey(c.AgencyID, cs)] != acct {
			continue // the name is someone else's too
		}
		out[takPosKey(c.AgencyID, c.Username)] = cs
	}
	return out
}

// takUnitNames: the names agency's unit callsign is matched by in TAK (see
// the rules above). Takes s.mu for reading.
func (s *Server) takUnitNames(agency, callsign string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.takDirNamesLocked(func(a string) bool { return a == agency }).names(agency, callsign)
}
