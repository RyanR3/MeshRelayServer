// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Legacy voice groups (GROUP_CREATE 0x05 / GROUP_UPDATE 0x06).
//
// The Android app still sends 0x05 when a user makes a "voice group" from
// Contacts, and every app parses 0x05/0x06 from the server; current ad-hoc
// groups use 0x2A instead (groups_mcx.go). The server used to keep every
// such packet for the life of the process and copy it to every unit of the
// sender's agency, so one phone could fill the server's memory and flood its
// whole agency (a few hundred megabytes in seconds).
//
// Now:
//   - a packet is refused when its id, name or member list is larger than
//     any app makes (legacyGroupMax*);
//   - the stored groups are keyed by agency and group id (one agency can no
//     longer overwrite another's), only the account that made a group may
//     update it, an account keeps at most legacyGroupsPerAccount groups (its
//     oldest goes), the server at most legacyGroupsTotal, and a group not
//     updated for legacyGroupLife is forgotten;
//   - a create or update is sent to the group's members and the sender only
//     (in the sender's agency), not to the whole agency;
//   - an account may send legacyGroupBurst packets at once, then one every
//     legacyGroupEvery: a person making groups by hand never comes near it.

import (
	"log"
	"net"
	"time"
)

const (
	legacyGroupMaxID        = 256
	legacyGroupMaxName      = 128
	legacyGroupMaxMembers   = 100
	legacyGroupMaxMember    = 64
	legacyGroupsPerAccount  = 20
	legacyGroupsTotal       = 2000
	legacyGroupLife         = 24 * time.Hour
	legacyGroupBurst        = 10
	legacyGroupEvery        = 6 * time.Second
	legacyGroupRateAccounts = 10000 // rate buckets kept; idle ones are dropped past this
)

// legacyGroupMeta: who made a stored group and when it was last sent.
type legacyGroupMeta struct {
	account string
	agency  string
	at      time.Time
}

func legacyGroupKey(agency, id string) string { return agency + "\x00" + id }

// legacyGroupProblem: why the packet is refused outright, or "".
func legacyGroupProblem(p *GroupPacket) string {
	if p.GroupID == "" || len(p.GroupID) > legacyGroupMaxID {
		return "group id missing or too long"
	}
	if len(p.GroupName) > legacyGroupMaxName {
		return "group name too long"
	}
	if len(p.Members) > legacyGroupMaxMembers {
		return "too many members"
	}
	for _, m := range p.Members {
		if len(m) > legacyGroupMaxMember {
			return "member name too long"
		}
	}
	return ""
}

// legacyGroupAllowLocked applies the per-account rate. Caller holds s.mu.
func (s *Server) legacyGroupAllowLocked(account string, now time.Time) bool {
	if s.groupRate == nil {
		s.groupRate = map[string]*tokenBucket{}
	}
	b := s.groupRate[account]
	if b == nil {
		if len(s.groupRate) >= legacyGroupRateAccounts {
			for k, v := range s.groupRate {
				if monoNanos(now)-v.last > int64(time.Hour) {
					delete(s.groupRate, k)
				}
			}
		}
		b = &tokenBucket{}
		s.groupRate[account] = b
	}
	return b.take(monoNanos(now), 1/legacyGroupEvery.Seconds(), legacyGroupBurst)
}

// storeLegacyGroupLocked keeps p within the limits above; "" when stored,
// else why not. Caller holds s.mu (write).
func (s *Server) storeLegacyGroupLocked(p *GroupPacket, agency, account string, now time.Time) string {
	if s.groupMeta == nil {
		s.groupMeta = map[string]legacyGroupMeta{}
	}
	// Forget what has expired (and records of an older server's map).
	for k, m := range s.groupMeta {
		if now.Sub(m.at) > legacyGroupLife {
			delete(s.groupMeta, k)
			delete(s.groups, k)
		}
	}
	key := legacyGroupKey(agency, p.GroupID)
	if m, ok := s.groupMeta[key]; ok {
		if m.account != account {
			return "another account's group has this id"
		}
		s.groups[key] = p
		s.groupMeta[key] = legacyGroupMeta{account: account, agency: agency, at: now}
		return ""
	}
	// The account's oldest group makes room; the server as a whole is full.
	var oldest string
	mine := 0
	for k, m := range s.groupMeta {
		if m.account == account {
			mine++
			if oldest == "" || m.at.Before(s.groupMeta[oldest].at) {
				oldest = k
			}
		}
	}
	if mine >= legacyGroupsPerAccount {
		delete(s.groupMeta, oldest)
		delete(s.groups, oldest)
	} else if len(s.groupMeta) >= legacyGroupsTotal {
		return "the server holds the most groups it keeps"
	}
	s.groups[key] = p
	s.groupMeta[key] = legacyGroupMeta{account: account, agency: agency, at: now}
	return ""
}

// relayGroupPacket stores a legacy group create/update and sends it to the
// group's members. The creator must be the client this address is signed in
// as (the agency used to come from a by-name search for packet.Creator).
func (s *Server) relayGroupPacket(packetType byte, packet *GroupPacket, addr *net.UDPAddr) {
	if !s.isAuthenticated(addr) {
		return
	}
	now := time.Now()
	s.mu.Lock()
	creator := s.senderClient(packet.Creator, addr)
	if creator == nil {
		s.mu.Unlock()
		if s.groupNote.noteEvery("nocreator#"+addr.String(), now, time.Minute) {
			log.Printf("Group packet from %s dropped: creator %q is not this session's client", addr, packet.Creator)
		}
		return
	}
	packet.Creator = creator.Username
	agency := creator.AgencyID
	account := s.accountKeyLocked(creator)
	if account == "" {
		account = userKey(agency, creator.Username)
	}
	why := legacyGroupProblem(packet)
	if why == "" && !s.legacyGroupAllowLocked(account, now) {
		why = "more group packets than any app sends"
	}
	if why == "" {
		why = s.storeLegacyGroupLocked(packet, agency, account, now)
	}
	if why != "" {
		s.mu.Unlock()
		if s.groupNote.noteEvery("refused#"+account, now, time.Minute) {
			log.Printf("Group packet 0x%02X from %q [%s] refused: %s (further refusals for this account not logged for a minute)",
				packetType, creator.Username, agency, why)
		}
		return
	}
	relayData, err := CreateGroupPacket(packetType, packet)
	if err != nil {
		s.mu.Unlock()
		return
	}
	// The members (exact callsigns, in the creator's agency) and the
	// sender's own address, which its app expects back.
	addrs := []*net.UDPAddr{creator.Addr}
	sent := map[string]bool{creator.Addr.String(): true}
	for _, m := range packet.Members {
		if c := s.clients[userKey(agency, m)]; c != nil && c.Addr != nil && !sent[c.Addr.String()] {
			sent[c.Addr.String()] = true
			addrs = append(addrs, c.Addr)
		}
	}
	s.mu.Unlock()

	for _, a := range addrs {
		s.sendPacket(relayData, a)
	}
	if s.groupNote.noteEvery("relayed#"+account, now, time.Minute) {
		log.Printf("Relayed group packet 0x%02X %q (creator %q) to %d clients [%s]", packetType, packet.GroupName, packet.Creator, len(addrs), agency)
	}
}
