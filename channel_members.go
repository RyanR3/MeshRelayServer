// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Who is on a channel (docs/CHANNEL_MEMBERS.md is the wire specification; the
// vectors are in testdata/channel_members_vectors.json).
//
// CHANNEL_COUNTS (0x46) tells a phone how many others would hear it on a
// channel. This is the same question answered with names, one channel at a
// time and only when the phone asks (its user opened the channel's menu):
//
//	CHANNEL_MEMBERS_REQUEST (0x4B, phone -> server)
//	CHANNEL_MEMBERS         (0x4C, server -> phone): two name lists, the units
//	    tuned to the channel and the units that always listen to it, with the
//	    RADIO and CONSOLE flags of the counts.
//
// Nothing is pushed and nothing is subscribed to, so a low-power phone is
// never woken for it.
//
// The rule is the counts' own (countsPass, channel_counts.go): a unit is
// named only if it would hear the asker talk on that channel now. Names are
// more than numbers, so two things are stricter here than for a count:
//
//   - The channel must be one the asker HAS (membersAllowedLocked). Having
//     put a number on its always-listen list, or having tuned to it, is not
//     enough. Every refusal is the same answer, whether the channel exists or
//     not.
//   - An ad-hoc group is answered to its members and names its members, on
//     the exact membership the relay uses (adhoc_access.go).

import (
	"encoding/binary"
	"errors"
	"net"
	"sort"
	"time"
)

const (
	PacketTypeChannelMembersRequest byte = 0x4B // phone -> server
	PacketTypeChannelMembers        byte = 0x4C // server -> phone

	membersVersion byte = 1

	membersOK          byte = 0
	membersUnavailable byte = 1 // not a channel the asker may ask about

	membersReqBody = 7      // ver, u16 id, i32 channel
	membersHead    = 16 + 4 // the fixed fields | nTuned nListening
	// membersMaxPacket: the largest 0x4C before sealing, as roster v2's.
	membersMaxPacket = roster2MaxPacket
	membersNameMax   = membersMaxPacket - membersHead - 2
	// membersMaxPages: the most pages of one answer (8,800 bytes, several
	// hundred units). Past it the lists are cut;
	// the totals still say how many there are.
	membersMaxPages = 8

	// membersMinGap: at most one answer per phone per gap. A request inside
	// it is answered when the gap is over; of several, only the newest.
	membersMinGap = time.Second
)

// ChannelMembersRequest is a parsed 0x4B.
type ChannelMembersRequest struct {
	Version byte
	ID      uint16 // the phone's own number for the request, echoed
	Channel int
}

// ParseChannelMembersRequest parses the body of a 0x4B. Another version
// parses (its body is not looked at) and is ignored by the handler; bytes
// after the known fields are ignored.
func ParseChannelMembersRequest(body []byte) (*ChannelMembersRequest, error) {
	if len(body) < 1 {
		return nil, errors.New("channel members request too short")
	}
	r := &ChannelMembersRequest{Version: body[0]}
	if r.Version != membersVersion {
		return r, nil
	}
	if len(body) < membersReqBody {
		return nil, errors.New("channel members request too short")
	}
	r.ID = binary.BigEndian.Uint16(body[1:3])
	r.Channel = int(int32(binary.BigEndian.Uint32(body[3:7])))
	return r, nil
}

// SerializeChannelMembersRequest builds a 0x4B (the phone's side; tests).
func SerializeChannelMembersRequest(id uint16, ch int) []byte {
	b := []byte{PacketTypeChannelMembersRequest, membersVersion}
	b = binary.BigEndian.AppendUint16(b, id)
	return binary.BigEndian.AppendUint32(b, uint32(int32(ch)))
}

// channelMembers is one answer, before it is split into pages.
type channelMembers struct {
	status    byte
	flags     byte // countsChRadio, countsChConsole
	tuned     []string
	listening []string
}

// buildChannelMembers serializes an answer as its pages. The names run on
// from page to page, the tuned units first, and stop after membersMaxPages.
func buildChannelMembers(id uint16, ch int, m channelMembers) [][]byte {
	type page struct{ tuned, listening []string }
	pages := []page{{}}
	size, full := membersHead, false
	put := func(names []string, listening bool) {
		for _, n := range names {
			if full {
				return
			}
			if len(n) > membersNameMax {
				continue // callsigns and agency names are far shorter
			}
			if size+2+len(n) > membersMaxPacket {
				if len(pages) == membersMaxPages {
					full = true
					return
				}
				pages, size = append(pages, page{}), membersHead
			}
			p := &pages[len(pages)-1]
			if listening {
				p.listening = append(p.listening, n)
			} else {
				p.tuned = append(p.tuned, n)
			}
			size += 2 + len(n)
		}
	}
	put(m.tuned, false)
	put(m.listening, true)

	out := make([][]byte, len(pages))
	for i, p := range pages {
		b := []byte{PacketTypeChannelMembers, membersVersion}
		b = binary.BigEndian.AppendUint16(b, id)
		b = binary.BigEndian.AppendUint32(b, uint32(int32(ch)))
		b = append(b, m.status, m.flags)
		b = binary.BigEndian.AppendUint16(b, uint16(min(len(m.tuned), 0xFFFF)))
		b = binary.BigEndian.AppendUint16(b, uint16(min(len(m.listening), 0xFFFF)))
		b = append(b, byte(i), byte(len(pages)))
		for _, names := range [][]string{p.tuned, p.listening} {
			b = binary.BigEndian.AppendUint16(b, uint16(len(names)))
			for _, n := range names {
				b = appendRosterName(b, n)
			}
		}
		out[i] = b
	}
	return out
}

// ChannelMembersPacket is one parsed page, as a client reads it (tests,
// vectors).
type ChannelMembersPacket struct {
	Version        byte
	ID             uint16
	Channel        int
	Status         byte
	Flags          byte
	TunedTotal     int
	ListeningTotal int
	PageIndex      int
	PageCount      int
	Tuned          []string
	Listening      []string
}

var errChannelMembersIgnore = errors.New("channel members: ignore")

// ParseChannelMembers parses a whole 0x4C the way the spec tells a client to:
// another version and anything malformed or truncated is
// errChannelMembersIgnore, never a panic.
func ParseChannelMembers(pkt []byte) (*ChannelMembersPacket, error) {
	if len(pkt) < membersHead || pkt[0] != PacketTypeChannelMembers || pkt[1] != membersVersion {
		return nil, errChannelMembersIgnore
	}
	p := &ChannelMembersPacket{
		Version: pkt[1], ID: binary.BigEndian.Uint16(pkt[2:]), Channel: int(int32(binary.BigEndian.Uint32(pkt[4:]))),
		Status: pkt[8], Flags: pkt[9],
		TunedTotal: int(binary.BigEndian.Uint16(pkt[10:])), ListeningTotal: int(binary.BigEndian.Uint16(pkt[12:])),
		PageIndex: int(pkt[14]), PageCount: int(pkt[15]),
	}
	if p.PageCount < 1 || p.PageIndex >= p.PageCount {
		return nil, errChannelMembersIgnore
	}
	r := pkt[16:]
	names := func() ([]string, bool) {
		if len(r) < 2 {
			return nil, false
		}
		n := int(binary.BigEndian.Uint16(r))
		r = r[2:]
		if n > len(r)/2 { // every name takes at least 2 bytes
			return nil, false
		}
		out := make([]string, 0, n)
		for i := 0; i < n; i++ {
			if len(r) < 2 {
				return nil, false
			}
			l := int(binary.BigEndian.Uint16(r))
			if r = r[2:]; l > len(r) {
				return nil, false
			}
			out = append(out, string(r[:l]))
			r = r[l:]
		}
		return out, true
	}
	var ok1, ok2 bool
	p.Tuned, ok1 = names()
	p.Listening, ok2 = names()
	if !ok1 || !ok2 {
		return nil, errChannelMembersIgnore
	}
	return p, nil
}

// --- the answer ------------------------------------------------------------------

// membersAllowedLocked: may phone c ask who is on ch? The channel must be one
// it has: a talkgroup of its agency (or any talkgroup number it is on: only
// its own agency's units are ever there), a mutual-aid channel of its agency,
// an LMR bridge, Zello channel or shared channel that reaches its agency, or
// an ad-hoc group it is a member of. An LMR gateway login: its own bridge.
// Never EMERGENCY. No limit of countsMaxEntries here, and a shared channel
// need not be tuned: the phone names the one channel it asks about. Caller
// holds s.mu.
func (s *Server) membersAllowedLocked(c *Client, p *countsPass, ch int) bool {
	if ch == EmergencyChannel || !monitorableChannel(ch) {
		return false
	}
	if b := p.gateway(c); b != nil {
		return b.Channel == ch && b.servesAgency(c.AgencyID)
	}
	if !p.person(c) {
		return false // a disabled account or an expired guest, about to be signed out
	}
	if key := s.adhocKeyOnLocked(c.AgencyID, ch); key != "" {
		return s.groupMgr.isMember(key, c.AgencyID, c.Username, c.Account)
	}
	switch {
	case isDirChannel(ch):
		d := s.dirChannelForNumberLocked(ch)
		return d != nil && d.servesAgency(c.AgencyID)
	case isLMRChannel(ch):
		b := s.lmrBridgeForChannel(ch)
		return b != nil && b.servesAgency(c.AgencyID)
	case isZelloChannel(ch):
		for _, b := range s.zelloBridges {
			for _, m := range b.effectiveMappings() {
				if m.ZelloChannel != "" && m.MeshChannel == ch && m.servesAgency(c.AgencyID) {
					return true
				}
			}
		}
		return false
	}
	for _, l := range s.mutualAidLinks {
		if l.Active && l.Channel == ch && containsString(l.Agencies, c.AgencyID) {
			return true
		}
	}
	if isSharedChannel(ch) || !isTalkgroupChannel(ch) {
		return false // a shared number nothing of its agency's is on
	}
	a := s.agencies[c.AgencyID]
	return (a != nil && ch < a.talkgroupCount()) || c.Channel == ch || containsInt(c.MonitoredChannels, ch)
}

// channelMembersLocked: who would hear phone r talk on ch now, by name.
// Caller holds s.mu (read is enough).
func (s *Server) channelMembersLocked(r *Client, ch int, now time.Time) channelMembers {
	p := s.newCountsPassLocked(now)
	if !s.membersAllowedLocked(r, p, ch) {
		return channelMembers{status: membersUnavailable}
	}
	group := s.adhocKeyOnLocked(r.AgencyID, ch)
	agency := r.AgencyID
	if s.channels[channelKey(agency, ch)] == nil {
		// Nobody of the asker's agency has used this channel yet, so the
		// agency has no record of it (the asker's JOIN would make one). The
		// record of any agency it is shared with reaches the same units.
		others := s.getMutualAidPartners(agency, ch)
		if group != "" {
			others = []string{agencyFromKey(group)}
		}
		for _, a := range others {
			if s.channels[channelKey(a, ch)] != nil {
				agency = a
				break
			}
		}
	}
	au := p.audience(agency, ch)
	if au.none {
		return channelMembers{}
	}
	self := userKey(r.AgencyID, r.Username)
	heard := au.people
	var extraGw []*LMRBridge
	if group != "" {
		// A private group: its members, wherever they are tuned, and nobody
		// else on the number (relayAudioOn's group passes).
		members := s.groupMgr.membersSnapshot(group)
		heard = map[string]struct{}{}
		for _, k := range s.groupMgr.memberKeysOf(group) {
			mc := s.clients[k]
			if mc == nil || mc.Addr == nil || members == nil || !members.allows(mc) {
				continue
			}
			if b := p.gateway(mc); b != nil {
				if !s.gatewayPaused(mc) {
					extraGw = append(extraGw, b)
				}
			} else if p.person(mc) {
				heard[k] = struct{}{}
			}
		}
	}
	m := channelMembers{flags: p.flags(r, ch, au, extraGw, self)}
	var own, partners [2][]string // 0 tuned, 1 listening
	for k := range heard {
		c := s.clients[k]
		if k == self || c == nil {
			continue
		}
		i := 1
		if c.Channel == ch {
			i = 0 // tuned, whether or not it also always-listens
		}
		if c.AgencyID == r.AgencyID {
			own[i] = append(own[i], c.Username)
		} else {
			partners[i] = append(partners[i], s.partnerLabelLocked(c))
		}
	}
	for i := range own {
		sort.Strings(own[i])
		sort.Strings(partners[i])
	}
	m.tuned = append(own[0], partners[0]...)
	m.listening = append(own[1], partners[1]...)
	return m
}

// handleChannelMembersRequest answers a 0x4B: at once, or when the phone's
// gap is over. Every request of a signed-in phone that parses is answered
// (of several inside one gap, the newest), so a phone that hears nothing is
// on an older server or has lost a packet.
func (s *Server) handleChannelMembersRequest(req *ChannelMembersRequest, addr *net.UDPAddr) {
	if req == nil || req.Version != membersVersion || isConsoleAddr(addr) || !s.isAuthenticated(addr) {
		return
	}
	now := time.Now()
	s.mu.Lock()
	c, key := s.findClientByAddr(addr)
	if c == nil || c.AgencyID == "" {
		s.mu.Unlock()
		return
	}
	waiting := c.membersReq != nil
	c.membersReq = req
	if waiting {
		s.mu.Unlock()
		return // the timer below answers this one instead
	}
	wait := membersMinGap - now.Sub(c.membersAt)
	// The session's and the login account's budgets for large replies
	// (large_replies.go); a phone that opens menus by hand never meets them.
	if bw := s.largeReplies.wait(addr.String(), membersAccount(c), now); bw > 0 && bw > wait {
		wait = bw
		s.logEvery("members#"+membersAccount(c), "Channel members request from %q [%s] at %s delayed %v: the phone's or its account's budget for large replies is spent",
			c.Username, c.AgencyID, addr, bw.Round(time.Second))
	}
	s.mu.Unlock()
	if wait > 0 {
		time.AfterFunc(wait, func() { s.sendChannelMembers(key, c) })
		return
	}
	s.sendChannelMembers(key, c)
}

func membersAccount(c *Client) string {
	if c.Account != "" {
		return c.Account
	}
	return userKey(c.AgencyID, c.Username)
}

// sendChannelMembers answers c's waiting request, worked out now.
func (s *Server) sendChannelMembers(key string, c *Client) {
	now := time.Now()
	s.mu.Lock()
	req := c.membersReq
	c.membersReq = nil
	if req == nil || s.clients[key] != c || c.Addr == nil || s.authenticatedAddrs[c.Addr.String()] != c.AgencyID {
		s.mu.Unlock()
		return // signed out meanwhile
	}
	c.membersAt = now
	addr, account := c.Addr, membersAccount(c)
	s.mu.Unlock()

	s.mu.RLock()
	m := s.channelMembersLocked(c, req.Channel, now)
	s.mu.RUnlock()
	n := 0
	for _, p := range buildChannelMembers(req.ID, req.Channel, m) {
		n += len(p)
		s.sendPacket(p, addr)
	}
	s.largeReplies.charge(addr.String(), account, n, now)
}
