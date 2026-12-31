// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// A handset's change of callsign, seen from the server (docs/HANDSETS.md,
// "Assigning a person"). An assignment changes the callsign of a handset at
// its next sign-in (handset_assign.go); everything the server and its pages
// know by callsign has to follow at that JOIN, whatever else gets lost:
//
//   - the LEAVE of the old session (its unit would stay on the consoles, the
//     roster and the channel until its heartbeats time out): the handset's
//     record under its old callsign goes when it JOINs under the new one;
//   - the handset's report (the Handsets page would show the old callsign,
//     and the handset would not be told of the next change): the page's entry
//     follows the JOIN;
//   - the app's own memory. An app may keep the callsign it had in some of
//     its parts: a packet of the handset that names one of its other
//     callsigns is taken as from the unit it is signed in as, never as a
//     second unit, and a handset that JOINs under a name an assignment gave
//     it, with nobody assigned any more, is offered its own name again.
//
// The names an assignment gave are kept with the account (HandsetNames), so
// this works after a restart too.

import (
	"log"
	"net"
	"strings"
	"time"
)

// handsetNamesMax: the assigned callsigns kept per handset, the newest.
const handsetNamesMax = 8

func hasString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// givenNames: u has, or had, a callsign an admin gave it: through a person
// assigned, or a custom one (custom_callsign.go).
func givenNames(u *UserAccount) bool {
	return u != nil && (u.HandsetUser != "" || u.CustomCallsign != "" || u.HandsetUserPast || len(u.HandsetNames) > 0)
}

// handsetOwnNameLocked: name is one of the callsigns handset account u (key)
// has had from the server or could get. False for an account that never had
// a person assigned or a custom callsign. Caller holds s.mu.
func (s *Server) handsetOwnNameLocked(u *UserAccount, key, name string) bool {
	if !givenNames(u) {
		return false
	}
	if hasString(u.HandsetNames, name) || name == u.Username || name == handsetLoginCallsign(u.Username) {
		return true
	}
	v := s.phoneCSLocked()
	return v != nil && (hasString(v.handsetOwn[key], name) || v.byAccount[key] == name)
}

// handsetOldNameLocked: the unit a packet from addr is from when it names
// another callsign of the handset signed in there; nil for anything else.
// Caller holds s.mu.
func (s *Server) handsetOldNameLocked(agency, claimed string, addr *net.UDPAddr) *Client {
	acct := s.authAccounts[addr.String()]
	u := s.users[acct]
	if !givenNames(u) ||
		s.clientNamedLocked(agency, claimed) != nil || !s.handsetOwnNameLocked(u, acct, claimed) {
		return nil
	}
	if c, _ := s.findClientByAddr(addr); c != nil && c.Account == acct && s.handsetOwnNameLocked(u, acct, c.Username) {
		return c
	}
	return nil
}

// handsetHereLocked: c is the handset itself, not another phone on its
// login: it reported, or it is where the handset was last known to be, or it
// is on a name only an assignment gives. Caller holds s.mu.
func (s *Server) handsetHereLocked(c *Client) bool {
	if c.HandsetReported {
		return true
	}
	u := s.users[c.Account]
	if u == nil {
		return false
	}
	if hasString(u.HandsetNames, c.Username) {
		return true
	}
	e, ok := s.handsets.get(c.AgencyID, u.Username)
	return ok && e.Callsign == c.Username && c.Addr != nil && e.addr == c.Addr.String()
}

// handsetJoinedLocked: c JOINed. Makes
// what is known of a handset by callsign follow (the header). Returns the
// records removed, for clientRemovedCleanup after unlocking. Caller holds
// s.mu for writing.
func (s *Server) handsetJoinedLocked(c *Client, now time.Time) []*Client {
	u := s.users[c.Account]
	if u == nil || c.Addr == nil || u.AgencyID != c.AgencyID || !givenNames(u) {
		return nil
	}
	if c.direct == nil && !isConsoleAddr(c.Addr) {
		c.direct = &handsetTalk{} // handsetCallsignTick waits for its calls
	}
	if !s.handsetOwnNameLocked(u, c.Account, c.Username) {
		return nil
	}
	v := s.phoneCSLocked()
	offer := v.of(c.Account)
	given := hasString(u.HandsetNames, c.Username)
	login := strings.EqualFold(c.Username, u.Username) || c.Username == handsetLoginCallsign(u.Username)
	switch {
	case !given && !login && v != nil && (u.HandsetUser != "" && v.handsetCS[c.Account] == c.Username ||
		u.CustomCallsign == c.Username && offer == c.Username):
		names := append(append([]string(nil), u.HandsetNames...), c.Username)
		if len(names) > handsetNamesMax {
			names = names[len(names)-handsetNamesMax:]
		}
		old := u.HandsetNames
		u.HandsetNames = names
		if err := s.saveUsers(); err != nil {
			u.HandsetNames = old
			log.Printf("Handset %q [%s]: could not save its callsign: %v", u.Username, u.AgencyID, err)
		}
	case u.HandsetUser == "" && u.CustomCallsign == "" && !u.HandsetUserPast && given && !login && c.Username != offer:
		// Back under a name nobody gives it any more.
		u.HandsetUserPast = true
		s.phoneCallsignsChanged()
		if err := s.saveUsers(); err != nil {
			log.Printf("Handset %q [%s]: could not save that it is to get its login name back: %v", u.Username, u.AgencyID, err)
		}
		log.Printf("Handset %q [%s] is on as %q, which it no longer has: it is offered its own name again", u.Username, u.AgencyID, c.Username)
		offer = s.phoneCSLocked().of(c.Account)
	}

	// Its unit under an old callsign, once it is on the current one.
	var gone []*Client
	if c.Username == offer || offer == "" && !given {
		s.eachClientOfLocked(map[string]bool{c.AgencyID: true}, func(o *Client) {
			if o != c && o.Account == c.Account && o.Addr != nil && !isConsoleAddr(o.Addr) &&
				s.handsetOwnNameLocked(u, c.Account, o.Username) && s.sameHandsetLocked(o, c) &&
				!s.heardLocked(o, now) && !s.emergencyActiveFor(o.AgencyID, o.Username) {
				gone = append(gone, o)
			}
		})
		for _, o := range gone {
			log.Printf("Handset %q [%s] is now %q: its unit %q at %s is removed", u.Username, u.AgencyID, c.Username, o.Username, o.Addr)
			if sameUDPAddr(o.Addr, c.Addr) {
				s.dropRecordLocked(o) // the session goes on
			} else {
				s.removeClient(o)
			}
		}
	}

	// The Handsets page's entry, unless another session of the handset's
	// login is what it stands for.
	if e, ok := s.handsets.get(c.AgencyID, u.Username); ok && (e.Callsign != c.Username || e.addr != c.Addr.String()) {
		o := s.clients[userKey(c.AgencyID, e.Callsign)]
		if o == nil || o == c || o.Account != c.Account || o.Addr == nil || o.Addr.String() != e.addr {
			s.handsets.moved(c.AgencyID, u.Username, c.Username, c.Addr.String())
		}
	}
	if !s.handsets.has(c.AgencyID, u.Username, now) {
		s.handsetReportedAsLocked(u, c.Username) // an ordinary phone sends no report
	}
	return gone
}

// sameHandsetLocked: the sessions of o and c (one login) are one phone's:
// they are one session, have the same phone key, or, signed in with the
// password, o's was asked to sign in again. Caller holds s.mu.
func (s *Server) sameHandsetLocked(o, c *Client) bool {
	if sameUDPAddr(o.Addr, c.Addr) {
		return true
	}
	a, ok := s.authSessions[o.Addr.String()]
	b := s.authSessions[c.Addr.String()]
	return !ok || a.cred == b.cred && (a.cred != credPassword || a.told)
}

// dropRecordLocked takes a unit's record away and leaves its address signed
// in. Caller holds s.mu for writing.
func (s *Server) dropRecordLocked(c *Client) {
	ck := userKey(c.AgencyID, c.Username)
	if ch := s.channels[channelKey(c.AgencyID, c.Channel)]; ch != nil {
		ch.mu.Lock()
		delete(ch.Clients, ck)
		ch.mu.Unlock()
	}
	s.dropClientLocked(ck)
	s.activityLog.Add("client_disconnect", c.Username, "Left: the handset has another callsign now", c.AgencyID)
}
