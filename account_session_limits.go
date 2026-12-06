// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Per-account ceilings on phone sessions and units online.
//
// A login account may be signed in on several devices at once: each phone
// enrolled with its own QR key, the ATAK plugin beside the app on the same
// phone (two sessions), a crew sharing one login with a callsign each, a
// guest-event QR used by every guest at the event. Before, nothing limited
// how many: one account could open hundreds of sessions, JOIN three
// callsigns in each, and fill every max_clients slot of the server so that
// no other unit of any agency could come online.
//
// So, counted per login account (never per address or callsign):
//
//   - sessions: at most max_sessions_per_account signed-in sessions that
//     have JOINed (default 50); a guest-event account, whose one QR is
//     shared by every guest at the event, max_sessions_per_guest_event
//     (default 500);
//   - units: at most max_units_per_account callsign records online
//     (default 75; a guest-event account: max_sessions_per_guest_event).
//   - a guest invited from the app is one person: at most
//     max_sessions_per_guest sessions and as many units (default 3), counted
//     per guest and never against its inviter, so a guest can neither lock
//     its inviter out nor take one of the inviter's places.
//
// At a ceiling nobody live is signed out (a newcomer winning let one holder
// of a shared password, or of a guest-event QR, keep every other phone of
// the login offline by signing in more often). A new session or callsign
// takes the place of an existing one only when that one is
//
//   - the same device coming back: a session signed in with the same device
//     key (at once); or
//   - already stale: it has missed three heartbeats (a phone that went
//     away; sessionReplaceAfter). A phone without a device key back after a
//     network change is refused a new place until then, but its next
//     heartbeat moves its unit to its new sign-in.
//
// Otherwise the NEWCOMER is refused: its phone is told why, and the log
// says so once a minute per account. A refused phone stays signed in and
// its next heartbeat tries again, so a returning phone gets in within a
// few seconds. Sign-ins that never JOIN are ended after
// unjoinedOverCeilingLife when the account has more sessions than its
// ceiling.
//
// A guest event's QR login can be used by anyone holding the QR, and the
// server cannot tell its guests apart by key (they share one credential):
// once the event is nearly full (90% of its ceiling), an address (an IPv4
// address or an IPv6 /64) that holds half of it or more gets no more, so
// the last tenth stays open for guests on other networks; guests behind
// one venue Wi-Fi address can still fill most of the event. An operator
// can set a hard cap per address with max_guest_event_sessions_per_address.

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"time"
)

const (
	defaultMaxSessionsPerAccount    = 50
	defaultMaxUnitsPerAccount       = 75
	defaultMaxSessionsPerGuestEvent = 500
	defaultMaxSessionsPerGuest      = 3
)

// accountLimitsLocked: the session and unit ceilings for account (a
// userKey). Caller holds s.mu.
func (s *Server) accountLimitsLocked(account string) (sessions, units int) {
	if s.guestEventAccountLocked(account) {
		n := s.config.MaxSessionsPerGuestEvent
		if n <= 0 {
			n = defaultMaxSessionsPerGuestEvent
		}
		return n, n
	}
	sessions, units = s.config.MaxSessionsPerAccount, s.config.MaxUnitsPerAccount
	if sessions <= 0 {
		sessions = defaultMaxSessionsPerAccount
	}
	if units <= 0 {
		units = defaultMaxUnitsPerAccount
	}
	if guestInviterKey(s.users[account]) != "" {
		// A guest invited from the app is one person: a small ceiling of
		// its own (never above the account ceilings).
		g := s.config.MaxSessionsPerGuest
		if g <= 0 {
			g = defaultMaxSessionsPerGuest
		}
		sessions, units = min(sessions, g), min(units, g)
	}
	return sessions, units
}

// limitOwnerLocked: the account whose ceilings account counts against:
// itself. A guest invited from the app has its own small ceiling
// (accountLimitsLocked) and is never counted against its inviter, so its
// sessions can neither lock the inviter out of the inviter's own places nor
// take one of them. Caller holds s.mu.
func (s *Server) limitOwnerLocked(account string) string {
	return account
}

// guestEventAccountLocked: is account the shared login of a guest event?
// Caller holds s.mu.
func (s *Server) guestEventAccountLocked(account string) bool {
	for _, ev := range s.guestEvents {
		if ev != nil && userKey(ev.AgencyID, ev.Username) == account {
			return true
		}
	}
	return false
}

// sessionQuietSinceLocked: when the session at addr was last heard from
// (its callsigns' newest heartbeat or audio, else its sign-in), and
// whether one of them is a low-power phone (heartbeats less often).
// Caller holds s.mu.
func (s *Server) sessionQuietSinceLocked(addr string) (time.Time, bool) {
	last := s.authSessions[addr].at
	low := false
	m := matchAddr(addr)
	s.eachClientAtLocked(addr, func(c *Client) {
		if !m.is(c.Addr) {
			return
		}
		if t := s.lastSeenLocked(c); t.After(last) {
			last = t
		}
		low = low || c.LowPower
	})
	return last, low
}

// A session or unit not heard from for silentAfter has missed a heartbeat
// (phones send one every 10 s; a low-power phone answers the server's
// ping, sent after 15 s of silence); after staleAfter it has missed two.
const (
	sessionSilentAfter         = 13 * time.Second
	sessionSilentAfterLowPower = 25 * time.Second
	sessionStaleAfter          = 25 * time.Second
	sessionStaleAfterLowPower  = 50 * time.Second
	// sessionReplaceAfter: at a full login, another device may take the
	// place of a session only once it has missed three heartbeats (a
	// low-power phone: three of the server's pings). One missed heartbeat
	// (a tunnel, a lift) let a holder of a shared login take a live
	// colleague's place and callsign.
	sessionReplaceAfter         = 35 * time.Second
	sessionReplaceAfterLowPower = 65 * time.Second
	// unjoinedOverCeilingLife: a sign-in that has not JOINed for this long
	// is ended when its account has more sessions than its ceiling.
	unjoinedOverCeilingLife = 20 * time.Second
)

func silentFor(low bool, stale bool) time.Duration {
	switch {
	case stale && low:
		return sessionStaleAfterLowPower
	case stale:
		return sessionStaleAfter
	case low:
		return sessionSilentAfterLowPower
	}
	return sessionSilentAfter
}

// guestAddrKey: the "one address" a guest-event session is counted under
// (the IPv4 address, or the IPv6 /64).
func guestAddrKey(addr string) string {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil || ua.IP == nil {
		return addr
	}
	if v4 := ua.IP.To4(); v4 != nil {
		return v4.String()
	}
	return ua.IP.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// guestAddrCappedLocked: may one address (holding same of a guest event's
// sessions or units, the event holding total of eventMax) not add another?
// With max_guest_event_sessions_per_address set, that is a hard cap. By
// default an address is held back only once the event is nearly full
// (90% of its ceiling) and the address holds half of the ceiling or more:
// guests behind one venue Wi-Fi address can fill most of the event, and the
// last tenth stays open for guests on other networks. Caller holds s.mu.
func (s *Server) guestAddrCappedLocked(total, same, eventMax int) bool {
	if n := s.config.MaxGuestEventSessionsPerAddress; n > 0 {
		return same >= n
	}
	return total >= max(1, eventMax*9/10) && same >= max(1, eventMax/2)
}

// replaceableSessionLocked picks, among the sessions others, the one a new
// session at addr (credential cred, JOINing callsign) may take the place
// of: the same device key (at once), else the stalest that has missed
// three heartbeats (sessionReplaceAfter). A phone without a device key
// that changed network gets its unit back sooner by its next heartbeat,
// which moves the unit to its new sign-in. "" = none. Caller holds s.mu.
func (s *Server) replaceableSessionLocked(others []string, addr, cred, callsign string, now time.Time) string {
	if cred != "" && cred != credPassword && cred != credGuest {
		for _, a := range others {
			if s.authSessions[a].cred == cred {
				return a
			}
		}
	}
	pick, pickAt := "", time.Time{}
	for _, a := range others {
		at, low := s.sessionQuietSinceLocked(a)
		after := sessionReplaceAfter
		if low {
			after = sessionReplaceAfterLowPower
		}
		ok := now.Sub(at) > after
		if ok && (pick == "" || at.Before(pickAt)) {
			pick, pickAt = a, at
		}
	}
	return pick
}

// accountSessionEnd is a session ended for the per-account ceiling, to be
// finished with finishAccountSessionEnds after s.mu is released.
type accountSessionEnd struct {
	addr    *net.UDPAddr
	clients []*Client
}

// makeRoomForSessionLocked is called at the first JOIN of the session at
// addr (signed in as account, JOINing callsign). When the account already
// has its ceiling of sessions that have joined, a session of the same
// device coming back, or a stale one, is signed out to make room; else the
// new session is refused and the reason returned (refused != ""). Caller
// holds s.mu (write).
func (s *Server) makeRoomForSessionLocked(account, addr, callsign string, now time.Time) (ends []accountSessionEnd, refused string) {
	if account == "" {
		return nil, ""
	}
	as, ok := s.authSessions[addr]
	if !ok || as.joined {
		return nil, "" // not a new session (or not a phone sign-in)
	}
	// Each account against its own ceilings (a guest: its own small one).
	owner := s.limitOwnerLocked(account)
	max, _ := s.accountLimitsLocked(owner)
	var others []string
	for a, acct := range s.authAccounts {
		if a != addr && s.authSessions[a].joined && (acct == account || (acct != "" && s.limitOwnerLocked(acct) == owner)) {
			others = append(others, a)
		}
	}
	if s.guestEventAccountLocked(account) {
		// One address may hold only part of a guest event's sessions.
		key := guestAddrKey(addr)
		var same []string
		for _, a := range others {
			if guestAddrKey(a) == key {
				same = append(same, a)
			}
		}
		if s.guestAddrCappedLocked(len(others), len(same), max) {
			pick := s.replaceableSessionLocked(same, addr, as.cred, callsign, now)
			if pick == "" {
				s.noteSessionRefusedLocked(account, addr, "guest event nearly full: "+itoa(len(same))+" of its sessions are from one address")
				return nil, "This guest QR is in use by too many phones from your network. Try again later or ask the organiser."
			}
			ends = append(ends, s.endSessionLocked(pick))
			others = removeString(others, pick)
		}
	}
	if len(others) >= max {
		pick := s.replaceableSessionLocked(others, addr, as.cred, callsign, now)
		if pick == "" {
			s.noteSessionRefusedLocked(account, addr, "the account is signed in on "+itoa(len(others))+" devices (max "+itoa(max)+")")
			return ends, "This login is already in use on " + itoa(len(others)) + " devices, the most the server allows at once. " +
				"Sign out on another device, or ask your administrator to raise the limit. A phone that just changed network gets back in within a few seconds."
		}
		ends = append(ends, s.endSessionLocked(pick))
		if s.accountLimitNote.noteEvery("sess#"+account, now, time.Minute) {
			log.Printf("Account %q has %d sessions signed in (max %d per account): a stale session or the same device's old one was signed out",
				account, max, max)
		}
	}
	return ends, ""
}

func (s *Server) noteSessionRefusedLocked(account, addr, why string) {
	if s.accountLimitNote.noteEvery("sessrefuse#"+account, time.Now(), time.Minute) {
		log.Printf("JOIN refused: a new session of account %q from %s — %s; no live session is signed out for it. "+
			"Raise max_sessions_per_account (or max_sessions_per_guest_event) if this account is shared by more devices.",
			account, addr, why)
	}
}

func removeString(list []string, v string) []string {
	out := list[:0]
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// endSessionLocked signs out the session at addr and takes its callsigns
// off the server. Caller holds s.mu (write).
func (s *Server) endSessionLocked(addr string) accountSessionEnd {
	end := accountSessionEnd{}
	end.addr, _ = net.ResolveUDPAddr("udp", addr)
	m := matchAddr(addr)
	var mine []*Client
	s.eachClientAtLocked(addr, func(c *Client) {
		if m.is(c.Addr) {
			mine = append(mine, c)
		}
	})
	for _, c := range mine {
		s.removeClient(c)
		end.clients = append(end.clients, c)
	}
	s.forgetAddrAuthLocked(addr)
	return end
}

// makeRoomForAccountUnitLocked is called before a NEW callsign record is
// made for account from addr. When the account already has its ceiling of
// units online (or, for a guest event, that address has its share), the
// stalest unit that has missed two heartbeats is taken out and returned
// (finish it with clientRemovedCleanup after unlocking); when none is
// stale, the new callsign is refused (refused true). Caller holds s.mu
// (write).
func (s *Server) makeRoomForAccountUnitLocked(agencyID, account, addr string) (evicted *Client, refused bool) {
	if account == "" {
		return nil, false
	}
	owner := s.limitOwnerLocked(account)
	_, max := s.accountLimitsLocked(owner)
	var mine []*Client
	s.eachClientOfLocked(map[string]bool{agencyID: true}, func(c *Client) {
		if c.Account == account || (c.Account != "" && s.limitOwnerLocked(c.Account) == owner) {
			mine = append(mine, c)
		}
	})
	if s.guestEventAccountLocked(account) {
		key := guestAddrKey(addr)
		var same []*Client
		for _, c := range mine {
			if c.Addr != nil && guestAddrKey(c.Addr.String()) == key {
				same = append(same, c)
			}
		}
		if s.guestAddrCappedLocked(len(mine), len(same), max) {
			mine = same
			max = len(same)
		}
	}
	if len(mine) < max {
		return nil, false
	}
	now := time.Now()
	var old *Client
	var oldAt time.Time
	for _, c := range mine {
		at := s.lastSeenLocked(c)
		if now.Sub(at) > silentFor(c.LowPower, true) && (old == nil || at.Before(oldAt)) {
			old, oldAt = c, at
		}
	}
	if old == nil {
		if s.accountLimitNote.noteEvery("unitrefuse#"+account, now, time.Minute) {
			log.Printf("JOIN refused: account %q has %d units online (max %d); no live unit is replaced for a new callsign. "+
				"Raise max_units_per_account if this account is shared by more devices.", account, len(mine), max)
		}
		return nil, true
	}
	ck := userKey(old.AgencyID, old.Username)
	if ch := s.channels[channelKey(old.AgencyID, old.Channel)]; ch != nil {
		ch.mu.Lock()
		delete(ch.Clients, ck)
		ch.mu.Unlock()
	}
	s.dropClientLocked(ck)
	if s.accountLimitNote.noteEvery("unit#"+account, now, time.Minute) {
		log.Printf("Account %q has %d units online (max %d per account): %q, silent for %v, replaced",
			account, len(mine), max, old.Username, now.Sub(oldAt).Round(time.Second))
	}
	return old, false
}

// unitCeilingMessage: what a phone is told when its new callsign is refused
// at its account's ceiling.
const unitCeilingMessage = "This login already has the most units online the server allows at once. " +
	"Sign out a callsign on another device, or ask your administrator to raise the limit."

// endUnjoinedOverCeilingLocked ends sign-ins that have not JOINed within
// unjoinedOverCeilingLife of accounts that have more sessions than their
// ceiling (the oldest first). Returns how many. Caller holds s.mu (write).
func (s *Server) endUnjoinedOverCeilingLocked(now time.Time) int {
	per := map[string][]string{}
	for a, acct := range s.authAccounts {
		if acct != "" {
			per[acct] = append(per[acct], a)
		}
	}
	n := 0
	for acct, addrs := range per {
		max, _ := s.accountLimitsLocked(acct)
		over := len(addrs) - max
		if over <= 0 {
			continue
		}
		ended := 0
		for _, a := range addrs {
			if over <= 0 {
				break
			}
			as := s.authSessions[a]
			if as.joined || now.Sub(as.at) < unjoinedOverCeilingLife || s.addrHasClientLocked(a) {
				continue
			}
			s.forgetAddrAuthLocked(a)
			over--
			ended++
		}
		n += ended
		if ended > 0 && s.accountLimitNote.noteEvery("unjoined#"+acct, now, time.Minute) {
			log.Printf("Account %q: ended sign-ins that never joined a channel (more sessions than its ceiling of %d)", acct, max)
		}
	}
	return n
}

func (s *Server) addrHasClientLocked(addr string) bool {
	found := false
	m := matchAddr(addr)
	s.eachClientAtLocked(addr, func(c *Client) {
		if m.is(c.Addr) {
			found = true
		}
	})
	return found
}

// finishAccountSessionEnds tells each ended session why and finishes the
// removal of its callsigns. Call without s.mu held.
func (s *Server) finishAccountSessionEnds(ends []accountSessionEnd) {
	agencies := map[string]bool{}
	for _, e := range ends {
		for _, c := range e.clients {
			if e.addr != nil {
				s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: c.Username,
					Content:   "Signed out: this account is signed in on more devices than the server allows at once. Sign in again to continue here.",
					Timestamp: time.Now().UnixMilli()}), e.addr)
			}
			s.clientRemovedCleanup(c)
			agencies[c.AgencyID] = true
		}
	}
	for a := range agencies {
		s.broadcastRoster(a)
	}
}

// The ceilings may be changed at run time (POST /api/config, super admin).
func init() {
	configEditable["max_sessions_per_account"] = setNonNegInt(func(c *Config) *int { return &c.MaxSessionsPerAccount }, 100000)
	configEditable["max_units_per_account"] = setNonNegInt(func(c *Config) *int { return &c.MaxUnitsPerAccount }, 100000)
	configEditable["max_sessions_per_guest_event"] = setNonNegInt(func(c *Config) *int { return &c.MaxSessionsPerGuestEvent }, 100000)
	configEditable["max_guest_event_sessions_per_address"] = setNonNegInt(func(c *Config) *int { return &c.MaxGuestEventSessionsPerAddress }, 100000)
	configEditable["max_sessions_per_guest"] = setNonNegInt(func(c *Config) *int { return &c.MaxSessionsPerGuest }, 100000)
}

// Per-agency share of max_clients. Several agencies share one server; one
// of them (or one of its admins, who can make accounts) must not be able to
// take every unit slot. When the server holds at least
// agencyShareNearFull percent of max_clients and has more than one agency,
// an agency that already holds its share gets no new units: its phone is
// told why and the log says so once a minute per agency. The share is
// agency_share_percent of max_clients (default 50), or the agency's own
// number in agency_max_clients (super admin, POST /api/config). Below that
// fill, and on a server where no other agency has a login account or a unit
// online (a single real agency beside an empty default one), nothing
// changes.
const (
	agencyShareNearFull       = 90
	defaultAgencySharePercent = 50
	agencyShareRefusedMessage = "The server is nearly full and your agency already has its share of it online. Contact your administrator."
)

// agencyShareRefusedLocked: may agencyID not add another unit now? Caller
// holds s.mu.
func (s *Server) agencyShareRefusedLocked(agencyID string) bool {
	max := s.config.MaxClients
	if max <= 0 || len(s.agencies) < 2 || len(s.clients)*100 < max*agencyShareNearFull {
		return false
	}
	if !s.anotherRealAgencyLocked(agencyID) {
		return false // nobody else to keep places for: a single real agency gets them all
	}
	share := s.config.AgencyMaxClients[agencyID]
	if share <= 0 {
		pct := s.config.AgencySharePercent
		if pct <= 0 {
			pct = defaultAgencySharePercent
		}
		share = max * pct / 100
	}
	n := len(s.byAgency[agencyID])
	if n < share {
		return false
	}
	if s.accountLimitNote.noteEvery("agencyshare#"+agencyID, time.Now(), time.Minute) {
		log.Printf("JOIN refused: agency %s holds %d units, its share (%d) of a nearly full server (%d of max_clients %d). "+
			"Set agency_max_clients or agency_share_percent, or raise max_clients, if this is expected.",
			agencyID, n, share, len(s.clients), max)
	}
	return true
}

// anotherRealAgencyLocked: is there an agency other than agencyID that has
// a login account or a unit online? An agency with neither (the built-in
// default agency of a single-agency server, one made and never used) has
// nobody to keep places for. Caller holds s.mu.
func (s *Server) anotherRealAgencyLocked(agencyID string) bool {
	for id, m := range s.byAgency {
		if id != agencyID && id != "" && len(m) > 0 && s.agencies[id] != nil {
			return true
		}
	}
	for _, u := range s.users {
		if u.AgencyID != agencyID && s.agencies[u.AgencyID] != nil {
			return true
		}
	}
	return false
}

func init() {
	configEditable["agency_share_percent"] = setNonNegInt(func(c *Config) *int { return &c.AgencySharePercent }, 100)
	configEditable["agency_max_clients"] = func(dst *Config, raw json.RawMessage) error {
		var m map[string]int
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &m); err != nil {
				return fmt.Errorf("must be an object of agency id -> whole number of units")
			}
		}
		for k, v := range m {
			if k == "" || v < 0 || v > 1000000 {
				return fmt.Errorf("must be an object of agency id -> whole number from 0 to 1000000")
			}
		}
		dst.AgencyMaxClients = m
		return nil
	}
}
