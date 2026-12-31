// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// An emergency from a signed-in phone that has no unit online.
//
// A phone can be signed in and still have no unit record: its JOIN was
// refused because its login already has its ceiling of sessions or units
// online, because its agency has its share of a nearly full server, or the
// server is full; or the unit was taken off while the phone was out of
// coverage. Before, its emergency packet was dropped: nobody was alerted
// and the phone was told nothing.
//
// The ceilings protect the service, and an emergency is the service. So an
// emergency from such a session is raised anyway: the session gets a unit
// record for it (outside every ceiling), under the callsign the phone sent,
// or, when that one cannot be used (it belongs to another account, or it
// is not an allowed callsign), under the session's login name. The record
// is on the channel the alert names so the phone hears its channel, and it
// lives like any unit (heartbeats keep it). It does not count as the
// session having JOINed: once the emergency is cleared the record is taken
// off again unless the session has got an ordinary place meanwhile, and the
// phone is told. Only when neither name can be used is the emergency not
// raised, and then the phone is told so in so many words and the log says
// why.
//
// Such records are bounded per login: at most emergencyOnlyPerAccount (3)
// at a time, emergencyOnlyPerGuest (1) for a guest invited from the app.
// A further session of that login without a unit that raises an emergency
// is never refused: it is attached to the login's emergency-only record
// with the fewest sessions, the emergency is raised or alerted again under
// that record, and the phone gets its confirmation and a text naming the
// record. So the records stay outside max_clients and the login's
// ceilings (a refused phone can always raise), yet one login can take the
// server past those limits by at most 3 records. A record still goes with
// the session that made it; an attached phone that sends again afterwards
// gets a record of its own or is attached again.

import (
	"log"
	"net"
	"strings"
	"time"
)

const (
	emergencyOnlyPerAccount = 3
	emergencyOnlyPerGuest   = 1
)

// emergencyUnitForSession makes the unit record for an emergency from the
// signed-in session at addr that has none (see above). Returns a copy of
// the record, whether the account is a supervisor, and whether the session
// was attached to a record of another session of its login (it then needs
// its own confirmation); nil when no record could be made (the phone has
// been told why). Caller must not hold s.mu.
func (s *Server) emergencyUnitForSession(alert *EmergencyAlert, addr *net.UDPAddr) (*Client, bool, bool) {
	if addr == nil || isConsoleAddr(addr) {
		return nil, false, false
	}
	now := time.Now()
	s.mu.Lock()
	a := addr.String()
	agencyID, account := s.authenticatedAddrs[a], s.authAccounts[a]
	if agencyID == "" || account == "" {
		s.mu.Unlock()
		return nil, false, false
	}
	// A session that has a unit at its address is raised under that unit
	// (the most recently heard one): at most one record per session is
	// ever made here. The login's emergency-only records are counted in
	// the same walk.
	var own, attachedTo *Client
	var recs []*Client
	m := matchAddr(a)
	s.eachClientAtLocked(a, func(c *Client) {
		if c.Account != account {
			return
		}
		if m.is(c.Addr) && (own == nil || s.lastSeenLocked(c).After(s.lastSeenLocked(own))) {
			own = c
		}
		if c.EmergencyOnly {
			recs = append(recs, c)
			if c.emergAttached[a] {
				attachedTo = c
			}
		}
	})
	if own != nil {
		cp := *own
		acct := s.accountFor(own)
		s.mu.Unlock()
		if cp.Username != alert.User {
			s.tellEmergency("addr:"+a, cp.Username, addr, "Your emergency is raised under the name \""+cp.Username+
				"\", the callsign this phone is online as.")
		}
		return &cp, acct != nil && (acct.Role == "admin" || acct.Role == "super_admin"), false
	}
	maxRecs := emergencyOnlyPerAccount
	if guestInviterKey(s.users[account]) != "" {
		maxRecs = emergencyOnlyPerGuest
	}
	if attachedTo == nil && len(recs) >= maxRecs {
		// The login has its most emergency-only records: attach this
		// session to the one with the fewest live sessions.
		best := -1
		for _, c := range recs {
			n := 1
			for x := range c.emergAttached {
				if s.authAccounts[x] == account {
					n++
				} else {
					delete(c.emergAttached, x) // signed out
				}
			}
			if best < 0 || n < best {
				best, attachedTo = n, c
			}
		}
		if attachedTo.emergAttached == nil {
			attachedTo.emergAttached = map[string]bool{}
		}
		attachedTo.emergAttached[a] = true
		if s.accountLimitNote.noteEvery("emergonly#"+account, now, time.Minute) {
			log.Printf("EMERGENCY from %q [%s] at %s: login %q already has %d units online only for emergencies (the most it may have); "+
				"raised under %q", alert.User, agencyID, addr, account, len(recs), attachedTo.Username)
		}
	}
	if attachedTo != nil {
		cp := *attachedTo
		acct := s.accountFor(attachedTo)
		s.mu.Unlock()
		s.tellEmergency("addr:"+a, alert.User, addr, "Your emergency went out under the name \""+cp.Username+
			"\": this phone has no unit online and its login already has the most units online for emergencies only. "+
			"Dispatch sees it under that name.")
		return &cp, acct != nil && (acct.Role == "admin" || acct.Role == "super_admin"), true
	}
	names := []string{alert.User}
	if bare := stripRosterLabel(alert.User); bare != alert.User {
		names = append(names, bare)
	}
	if u := s.users[account]; u != nil {
		names = append(names, u.Username)
	}
	name := ""
	for _, n := range names {
		if !validCallsign(n) {
			continue
		}
		if owner := s.callsignOwnerLocked(agencyID, n); owner != "" && owner != account {
			continue
		}
		if s.clientNamedLocked(agencyID, n) != nil {
			continue // in use by another session (of another account, or a colleague's)
		}
		if s.callsignRefusalLocked(agencyID, n, account) != "" {
			continue
		}
		name = n
		break
	}
	if name == "" {
		s.mu.Unlock()
		if s.lmrTxNote.noteEvery("emergnounit#"+a, now, time.Minute) {
			log.Printf("EMERGENCY from %q [%s] at %s NOT raised: the session has no unit online and neither that callsign "+
				"nor its login name can be used for one", alert.User, agencyID, addr)
		}
		s.tellEmergency("addr:"+a, alert.User, addr, "Your emergency could NOT be raised: this phone has no unit online "+
			"and its callsign is in use elsewhere. Call dispatch by other means.")
		return nil, false, false
	}
	why := s.sessionPlaceRefusedLocked(agencyID, account, a)
	c := &Client{
		Username:      name,
		AgencyID:      agencyID,
		Account:       account,
		Addr:          addr,
		Channel:       alert.Channel,
		LastHeartbeat: now,
		ConnectedAt:   now,
		EmergencyOnly: true,
	}
	ck := userKey(agencyID, name)
	s.putClientLocked(ck, c)
	s.noteClientCountLocked()
	if ch := s.channels[channelKey(agencyID, alert.Channel)]; ch != nil && !s.adhocClosedToLocked(c) {
		ch.mu.Lock()
		ch.Clients[ck] = c
		ch.mu.Unlock()
	}
	s.emergencyMembersChanged()
	acct := s.accountFor(c)
	isSupervisor := acct != nil && (acct.Role == "admin" || acct.Role == "super_admin")
	cp := *c
	s.mu.Unlock()
	log.Printf("EMERGENCY from %q [%s] at %s: the session had no unit online (%s); a unit record %q was made for the emergency",
		alert.User, agencyID, addr, why, name)
	if s.activityLog != nil {
		s.activityLog.Add("emergency", name, "Emergency from a phone without a place online ("+why+"): raised anyway", agencyID)
	}
	if name != alert.User {
		s.tellEmergency("addr:"+a, name, addr, "Your emergency is raised under the name \""+name+
			"\": the callsign \""+alert.User+"\" is in use elsewhere.")
	}
	s.broadcastRoster(agencyID)
	return &cp, isSupervisor, false
}

// sessionPlaceRefusedLocked: a short reason for the log why the session at
// addr has no unit. Caller holds s.mu.
func (s *Server) sessionPlaceRefusedLocked(agencyID, account, addr string) string {
	if !s.authSessions[addr].joined {
		max, _ := s.accountLimitsLocked(s.limitOwnerLocked(account))
		n := 0
		for x, acct := range s.authAccounts {
			if x != addr && acct == account && s.authSessions[x].joined {
				n++
			}
		}
		if n >= max {
			return "its login is at its ceiling of " + itoa(max) + " sessions"
		}
		return "it has not joined a channel"
	}
	return "its unit was taken off"
}

// endEmergencyOnlyUnit: user's emergency was cleared; a unit record made
// only for it (above) is taken off again unless its session has an
// ordinary place by now. The phone is told. Caller must not hold s.mu.
func (s *Server) endEmergencyOnlyUnit(agencyID, user string) {
	s.mu.Lock()
	ck := userKey(agencyID, user)
	c := s.clients[ck]
	if c == nil || !c.EmergencyOnly {
		s.mu.Unlock()
		return
	}
	if c.Addr != nil && s.authSessions[c.Addr.String()].joined {
		c.EmergencyOnly = false
		s.mu.Unlock()
		return
	}
	if ch := s.channels[channelKey(c.AgencyID, c.Channel)]; ch != nil {
		ch.mu.Lock()
		delete(ch.Clients, ck)
		ch.mu.Unlock()
	}
	s.dropClientLocked(ck)
	addr := c.Addr
	s.mu.Unlock()
	s.clientRemovedCleanup(c)
	log.Printf("Unit %q [%s], online only for its emergency, taken off after the clear (its login has no place for it)", user, agencyID)
	if addr != nil {
		s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: user,
			Content: "Your emergency is cleared. This phone was online only for it: its login is still in use on " +
				"the most devices the server allows. Sign out on another device to get back on a channel.",
			Timestamp: time.Now().UnixMilli()}), addr)
	}
	s.broadcastRoster(agencyID)
}

// emergencyClearWithoutUnit: a clear from a signed-in session that has no
// unit record. It clears the emergency of that name only if this session
// raised it; with none active the phone is sent the clear it waits for.
// Caller must not hold s.mu.
func (s *Server) emergencyClearWithoutUnit(alert *EmergencyAlert, addr *net.UDPAddr) {
	s.mu.RLock()
	agencyID := s.authenticatedAddrs[addr.String()]
	s.mu.RUnlock()
	if agencyID == "" {
		return
	}
	_, sid := s.emergencySessionKey(addr)
	user := alert.User
	e := s.emergencyFor(agencyID, user)
	if e == nil && strings.Contains(user, rosterAgencySuffix) {
		user = stripRosterLabel(user)
		e = s.emergencyFor(agencyID, user)
	}
	if e == nil {
		// A phone attached to another session's record: that emergency
		// may be another person's, so only dispatch clears it.
		rec := ""
		s.mu.RLock()
		s.eachClientAtLocked(addr.String(), func(c *Client) {
			if c.EmergencyOnly && c.emergAttached[addr.String()] {
				rec = c.Username
			}
		})
		s.mu.RUnlock()
		if rec != "" && s.emergencyActiveFor(agencyID, rec) {
			s.tellEmergency("addr:"+addr.String(), alert.User, addr, "Your emergency went out under the name \""+rec+
				"\" with another phone's: only dispatch can clear it.")
		}
		s.sendPacket(buildEmergencyAlert(alert.Channel, alert.User, false), addr)
		return
	}
	if sid != 0 && e.SessionID == sid {
		s.clearEmergency(agencyID, user, user)
		return
	}
	s.tellEmergency("addr:"+addr.String(), alert.User, addr, "This emergency was raised from another phone: "+
		"only that phone or dispatch can clear it.")
}
