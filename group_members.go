// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The members of an ad-hoc group, from the phone that made it
// (docs/GROUP_MEMBERS.md is the wire specification; the vectors are in
// testdata/group_members_vectors.json).
//
//	GROUP_MEMBERS_REQUEST (0x4D, phone -> server): LIST the group's units,
//	    INVITE more, or REMOVE some, by the names the roster shows.
//	GROUP_MEMBERS         (0x4E, server -> phone): what became of each name,
//	    and who is in the group now, waiting invites included.
//
// INVITE and REMOVE do what the dashboard's "Add members" and "Remove" do
// (adhoc_members.go) and are for the group's maker only. Any member may LIST;
// that is also how an app learns whether its phone is the maker. The waiting
// invites are shown to the maker only.
//
// Unlike CHANNEL_MEMBERS (who hears the group now), the list has the members
// that are elsewhere and do not listen, and those that are offline.
//
// A request can be lost after it was carried out, or its answer: a phone
// repeats it under the same id, and gets the same results without anything
// being done twice.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"sort"
	"time"
)

const (
	PacketTypeGroupMembersRequest byte = 0x4D // phone -> server
	PacketTypeGroupMembers        byte = 0x4E // server -> phone

	groupMembersVersion byte = 1

	groupOpList   byte = 0
	groupOpInvite byte = 1
	groupOpRemove byte = 2

	groupStatusOK          byte = 0
	groupStatusUnavailable byte = 1 // no live group there that the phone is in
	groupStatusNotMaker    byte = 2 // INVITE and REMOVE are the maker's

	groupResultDone     byte = 0 // invited, or taken out
	groupResultMember   byte = 1 // INVITE: a member already
	groupResultWaiting  byte = 2 // INVITE: asked a moment ago
	groupResultNotThere byte = 3 // INVITE: no such unit signed in; REMOVE: not in the group
	groupResultIsMaker  byte = 4 // REMOVE: the maker cannot be taken out

	groupFlagMaker byte = 0x01 // answer: this phone made the group

	groupUnitMaker   byte = 0x01
	groupUnitWaiting byte = 0x02 // invited, has not accepted
	groupUnitOnline  byte = 0x04
	groupUnitSelf    byte = 0x08

	groupReqBody    = 9  // ver, u16 id, op, i32 channel, nNames
	groupReqNames   = 50 // the most names in one request
	groupReqMaxBody = 4096
	groupHead       = 16 // the fixed fields of an answer, up to nResults

	// A phone's requests: groupReqBurst at once, then one every
	// groupReqEvery. One over that is dropped; the phone asks again.
	groupReqBurst = 6
	groupReqEvery = 2 * time.Second
	// groupReqRepeat: how long a request's results are kept for a repeat.
	groupReqRepeat = time.Minute
	// groupInviteAgain: a unit that has not answered is not sent the same
	// maker's invite again sooner than this.
	groupInviteAgain = 30 * time.Second
)

// GroupMembersRequest is a parsed 0x4D.
type GroupMembersRequest struct {
	Version byte
	ID      uint16
	Op      byte
	Channel int
	Names   []string
	raw     []byte // the body, to know a repeat
}

type groupReqState struct {
	tokens  float64 // spent so far (0 = none), refilled over time
	at      time.Time
	last    []byte // the last INVITE or REMOVE carried out, and its results
	lastAt  time.Time
	results []byte
}

// ParseGroupMembersRequest parses the body of a 0x4D. Another version parses
// (its body is not looked at) and is ignored by the handler; bytes after the
// names are ignored.
func ParseGroupMembersRequest(body []byte) (*GroupMembersRequest, error) {
	bad := errors.New("malformed group members request")
	if len(body) < 1 {
		return nil, bad
	}
	r := &GroupMembersRequest{Version: body[0]}
	if r.Version != groupMembersVersion {
		return r, nil
	}
	if len(body) < groupReqBody || len(body) > groupReqMaxBody || body[8] > groupReqNames {
		return nil, bad
	}
	r.ID = binary.BigEndian.Uint16(body[1:3])
	r.Op = body[3]
	r.Channel = int(int32(binary.BigEndian.Uint32(body[4:8])))
	rest := body[groupReqBody:]
	for i := 0; i < int(body[8]); i++ {
		if len(rest) < 2 {
			return nil, bad
		}
		n := int(binary.BigEndian.Uint16(rest))
		if rest = rest[2:]; n > len(rest) {
			return nil, bad
		}
		r.Names = append(r.Names, string(rest[:n]))
		rest = rest[n:]
	}
	r.raw = bytes.Clone(body)
	return r, nil
}

// SerializeGroupMembersRequest builds a 0x4D (the phone's side; tests).
func SerializeGroupMembersRequest(id uint16, op byte, ch int, names ...string) []byte {
	b := []byte{PacketTypeGroupMembersRequest, groupMembersVersion}
	b = binary.BigEndian.AppendUint16(b, id)
	b = append(b, op)
	b = binary.BigEndian.AppendUint32(b, uint32(int32(ch)))
	b = append(b, byte(len(names)))
	for _, n := range names {
		b = appendRosterName(b, n)
	}
	return b
}

type groupUnit struct {
	flags byte
	name  string
}

// groupMembers is one answer, before it is split into pages.
type groupMembers struct {
	status  byte
	flags   byte
	results []byte // one per name of the request, in its order
	units   []groupUnit
}

// buildGroupMembers serializes an answer as its pages. Results are on every
// page; the units run on from page to page and stop after membersMaxPages.
func buildGroupMembers(id uint16, op byte, ch int, m groupMembers) [][]byte {
	head := groupHead + len(m.results) + 2
	pages := [][]groupUnit{nil}
	size := head
	for _, u := range m.units {
		n := 1 + 2 + len(u.name)
		if head+n > membersMaxPacket {
			continue // callsigns and agency names are far shorter
		}
		if size+n > membersMaxPacket {
			if len(pages) == membersMaxPages {
				break
			}
			pages, size = append(pages, nil), head
		}
		pages[len(pages)-1] = append(pages[len(pages)-1], u)
		size += n
	}
	out := make([][]byte, len(pages))
	for i, units := range pages {
		b := []byte{PacketTypeGroupMembers, groupMembersVersion}
		b = binary.BigEndian.AppendUint16(b, id)
		b = append(b, op)
		b = binary.BigEndian.AppendUint32(b, uint32(int32(ch)))
		b = append(b, m.status, m.flags)
		b = binary.BigEndian.AppendUint16(b, uint16(min(len(m.units), 0xFFFF)))
		b = append(b, byte(i), byte(len(pages)), byte(len(m.results)))
		b = append(b, m.results...)
		b = binary.BigEndian.AppendUint16(b, uint16(len(units)))
		for _, u := range units {
			b = appendRosterName(append(b, u.flags), u.name)
		}
		out[i] = b
	}
	return out
}

// GroupMembersPacket is one parsed page, as a client reads it (tests,
// vectors).
type GroupMembersPacket struct {
	ID        uint16
	Op        byte
	Channel   int
	Status    byte
	Flags     byte
	Total     int
	PageIndex int
	PageCount int
	Results   []byte
	Units     []groupUnit
}

var errGroupMembersIgnore = errors.New("group members: ignore")

// ParseGroupMembers parses a whole 0x4E the way the spec tells a client to:
// another version and anything malformed or truncated is
// errGroupMembersIgnore, never a panic.
func ParseGroupMembers(pkt []byte) (*GroupMembersPacket, error) {
	if len(pkt) < groupHead || pkt[0] != PacketTypeGroupMembers || pkt[1] != groupMembersVersion {
		return nil, errGroupMembersIgnore
	}
	p := &GroupMembersPacket{
		ID: binary.BigEndian.Uint16(pkt[2:]), Op: pkt[4], Channel: int(int32(binary.BigEndian.Uint32(pkt[5:]))),
		Status: pkt[9], Flags: pkt[10], Total: int(binary.BigEndian.Uint16(pkt[11:])),
		PageIndex: int(pkt[13]), PageCount: int(pkt[14]),
	}
	n, r := int(pkt[15]), pkt[groupHead:]
	if p.PageCount < 1 || p.PageIndex >= p.PageCount || len(r) < n+2 {
		return nil, errGroupMembersIgnore
	}
	p.Results = r[:n]
	units := int(binary.BigEndian.Uint16(r[n:]))
	if r = r[n+2:]; units > len(r)/3 { // every unit takes at least 3 bytes
		return nil, errGroupMembersIgnore
	}
	for i := 0; i < units; i++ {
		if len(r) < 3 || 3+int(binary.BigEndian.Uint16(r[1:])) > len(r) {
			return nil, errGroupMembersIgnore
		}
		end := 3 + int(binary.BigEndian.Uint16(r[1:]))
		p.Units = append(p.Units, groupUnit{r[0], string(r[3:end])})
		r = r[end:]
	}
	return p, nil
}

// allow takes one request from the phone's allowance.
func (g *groupReqState) allow(now time.Time) bool {
	g.tokens = max(0, g.tokens-float64(now.Sub(g.at))/float64(groupReqEvery))
	g.at = now
	if g.tokens+1 > groupReqBurst {
		return false
	}
	g.tokens++
	return true
}

// handleGroupMembersRequest answers a 0x4D. Every request of a signed-in
// phone that parses and is within its allowance is answered.
func (s *Server) handleGroupMembersRequest(req *GroupMembersRequest, addr *net.UDPAddr) {
	if req == nil || req.Version != groupMembersVersion || isConsoleAddr(addr) || !s.isAuthenticated(addr) {
		return
	}
	now := time.Now()
	s.mu.Lock()
	rec, _ := s.findClientByAddr(addr)
	if rec == nil || rec.AgencyID == "" {
		s.mu.Unlock()
		return
	}
	account := membersAccount(rec)
	if !rec.groupReq.allow(now) || s.largeReplies.wait(addr.String(), account, now) > 0 {
		s.mu.Unlock()
		s.logEvery("grpmem#"+account, "Group members request from %q [%s] at %s dropped: too many", rec.Username, rec.AgencyID, addr)
		return
	}
	c := *rec
	var repeat []byte
	if rec.groupReq.last != nil && now.Sub(rec.groupReq.lastAt) < groupReqRepeat && bytes.Equal(rec.groupReq.last, req.raw) {
		repeat = rec.groupReq.results
	}
	key := ""
	if s.adhocInvitableLocked(rec) {
		key = s.adhocKeyOnLocked(c.AgencyID, req.Channel)
	}
	s.mu.Unlock()

	m := s.groupMembers(&c, key, req, repeat, now)
	if m.status == groupStatusOK && req.Op != groupOpList && repeat == nil {
		s.mu.Lock()
		rec.groupReq.last, rec.groupReq.lastAt, rec.groupReq.results = req.raw, now, m.results
		s.mu.Unlock()
	}
	n := 0
	for _, p := range buildGroupMembers(req.ID, req.Op, req.Channel, m) {
		n += len(p)
		s.sendPacket(p, addr)
	}
	s.largeReplies.charge(addr.String(), account, n, now)
}

// groupMembers carries out req of phone c about the group at key and answers
// it. repeat: the results of the same request, carried out already.
func (s *Server) groupMembers(c *Client, key string, req *GroupMembersRequest, repeat []byte, now time.Time) groupMembers {
	a := s.groupMgr.adhocInfo(key)
	if a == nil || !s.groupMgr.isMember(key, c.AgencyID, c.Username, c.Account) {
		return groupMembers{status: groupStatusUnavailable}
	}
	s.groupMgr.mu.Lock()
	maker := a.isCreator(c.AgencyID, c.Username, c.Account)
	s.groupMgr.mu.Unlock()
	var results []byte
	switch {
	case req.Op != groupOpList && !maker:
		return groupMembers{status: groupStatusNotMaker}
	case repeat != nil:
		results = repeat
	case req.Op == groupOpInvite:
		results = s.groupInvite(c, key, a, req.Names, now)
	case req.Op == groupOpRemove:
		results = s.groupRemove(c, key, a, req.Names)
	case req.Op != groupOpList:
		return groupMembers{status: groupStatusUnavailable} // not known to this server
	}
	members, invited, creator, ok := s.groupMgr.adhocRoster(key, a.id)
	if !ok {
		return groupMembers{status: groupStatusUnavailable} // ended just now
	}
	m := groupMembers{results: results}
	if maker {
		m.flags = groupFlagMaker
	} else {
		invited = nil
	}
	self := userKey(c.AgencyID, c.Username)
	s.mu.RLock()
	defer s.mu.RUnlock()
	add := func(list map[string]string, flags byte) {
		keys := make([]string, 0, len(list))
		for k := range list {
			keys = append(keys, k)
		}
		// The maker, the phone's own agency, then the partners.
		rank := func(k string) int {
			agency, _ := splitUserKey(k)
			switch {
			case k == creator:
				return 0
			case agency == c.AgencyID:
				return 1
			}
			return 2
		}
		sort.Slice(keys, func(i, j int) bool {
			if ri, rj := rank(keys[i]), rank(keys[j]); ri != rj {
				return ri < rj
			}
			li, lj := s.groupLabelLocked(keys[i], c.AgencyID), s.groupLabelLocked(keys[j], c.AgencyID)
			return li < lj || li == lj && keys[i] < keys[j]
		})
		for _, k := range keys {
			f := flags
			if k == creator {
				f |= groupUnitMaker
			}
			if k == self {
				f |= groupUnitSelf
			}
			// Online: that login, not another account under the callsign.
			if u := s.clients[k]; u != nil && (list[k] == "" || u.Account == "" || list[k] == u.Account) {
				f |= groupUnitOnline
			}
			m.units = append(m.units, groupUnit{f, s.groupLabelLocked(k, c.AgencyID)})
		}
	}
	add(members, 0)
	add(invited, groupUnitWaiting)
	return m
}

// groupLabelLocked: unit (userKey) as a phone of agency names it, the
// roster's way. Caller holds s.mu.
func (s *Server) groupLabelLocked(unit, agency string) string {
	a, name := splitUserKey(unit)
	if a == agency {
		return name
	}
	return name + rosterAgencySuffix + s.agencyNameLocked(a) + ")"
}

// groupInvite invites the units names of c's agency and its mutual-aid
// partners to c's own group a, as its making would have.
func (s *Server) groupInvite(c *Client, key string, a *adhocChannel, names []string, now time.Time) []byte {
	members, invited, _, ok := s.groupMgr.adhocRoster(key, a.id)
	if !ok {
		return nil
	}
	asked := s.groupMgr.askedSince(key, a.id, now.Add(-groupInviteAgain))
	results := make([]byte, len(names))
	invite := map[string]string{}
	var addrs []*net.UDPAddr
	var shown []string
	s.mu.RLock()
	reach := s.mutualAidAgenciesLocked(c.AgencyID)
	for i, name := range names {
		u := s.findClientInAgencies(name, reach, c.AgencyID)
		if !s.adhocInvitableLocked(u) {
			// Unknown, offline, not linked: one answer, as at the making.
			results[i] = groupResultNotThere
			continue
		}
		k := userKey(u.AgencyID, u.Username)
		_, member := members[k]
		_, twice := invite[k]
		_, waiting := invited[k]
		switch {
		case member:
			results[i] = groupResultMember
		case twice:
			results[i] = groupResultDone
		case waiting && asked[k]:
			results[i] = groupResultWaiting
		default:
			invite[k] = u.Account
			addrs = append(addrs, u.Addr)
			shown = append(shown, s.groupLabelLocked(k, c.AgencyID))
		}
	}
	s.mu.RUnlock()
	if len(invite) > 0 && s.groupMgr.inviteMore(key, a.id, invite) {
		s.sendAdhocInvites(a, addrs)
		s.adhocMembersLog(c.Username, c.AgencyID, a, "group_members_invited", "Invited to", shown)
	}
	return results
}

// askedSince: the units of the group that were sent an invite after t.
func (gm *GroupManager) askedSince(key, id string, t time.Time) map[string]bool {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	out := map[string]bool{}
	if a := gm.adhoc[key]; a != nil && a.id == id {
		for k := range a.invited {
			at, again := a.invitedAt[k]
			if !again {
				at = a.createdAt
			}
			out[k] = at.After(t)
		}
	}
	return out
}

// groupRemove takes the units names out of c's own group a, or withdraws
// their invites. They may be offline: the names are matched with the group's
// own list, as the answer writes it.
func (s *Server) groupRemove(c *Client, key string, a *adhocChannel, names []string) []byte {
	members, invited, creator, ok := s.groupMgr.adhocRoster(key, a.id)
	if !ok {
		return nil
	}
	units := map[string][]string{} // name -> units
	s.mu.RLock()
	for _, list := range []map[string]string{members, invited} {
		for k := range list {
			label := s.groupLabelLocked(k, c.AgencyID)
			units[label] = append(units[label], k)
		}
	}
	s.mu.RUnlock()
	results := make([]byte, len(names))
	gone := map[string]bool{}
	var shown []string
	for i, name := range names {
		u := units[name]
		switch {
		case len(u) != 1: // nobody, or two agencies of one name: not a guess
			results[i] = groupResultNotThere
		case u[0] == creator:
			results[i] = groupResultIsMaker
		case gone[u[0]]:
			results[i] = groupResultDone
		default:
			// The maker stays, so this never empties the group.
			if was, _ := s.groupMgr.dropUnit(key, a.id, u[0]); !was {
				results[i] = groupResultNotThere
				continue
			}
			gone[u[0]] = true
			s.tellTakenOut(a, u[0], members)
			shown = append(shown, name)
		}
	}
	if len(shown) > 0 {
		s.adhocMembersLog(c.Username, c.AgencyID, a, "group_member_removed", "Taken out of", shown)
	}
	return results
}
