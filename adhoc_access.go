// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Who may use an ad-hoc group's channel.
//
// An ad-hoc group (0x2A) is private: its creator and the units that
// accepted its invitation. Its channel is a number in the shared block
// (50-98) that every agency has a record for, so before, any unit of the
// group's agency that JOINed or always-listened to that number heard the
// group, talked and texted into it and read its recorded history; a
// partner-agency unit that JOINed under the creator's callsign was taken
// for the creator; and a callsign in another letter case passed as an
// invited one.
//
// Now membership is the exact agency and callsign (and the login account
// that accepted, when known; an invitation is bound to the account that
// held the callsign when it was invited), and on the group's channel, in
// its agency and in every mutual-aid partner's record of the number:
//   - a JOIN by a non-member does not put it on the channel (it hears
//     nothing there and is told once);
//   - its always-listen copy is not sent to non-members;
//   - a member hears it as it hears any channel: tuned to it, or always
//     listening to it. One that is neither gets nothing (adhocHearersLocked;
//     before, every member got the audio wherever it was tuned, untagged, so
//     it played as if it were on the member's own channel);
//   - a non-member's audio and channel text are not relayed, and nobody
//     but members gets the group's audio, text or floor packets, checked
//     where they are sent (a unit tuned to the number before the group was
//     made, or a partner unit tuned to it, hears nothing);
//   - the phone history and recording download of the channel are for
//     members, and show only that group's recordings (made in it, tagged
//     with the group's id); a dissolved group's recordings stay on the
//     dashboard but are no longer offered to phones.
//
// Dispatch consoles of the group's agency are not limited: dispatch sees
// and hears its agency's traffic, ad-hoc groups included, as before, and
// the dashboard's recordings follow the dashboard's rules.

import (
	"log"
	"net"
	"sort"
	"time"
)

// isMember: is user (callsign of agencyID, signed in as account) the
// group's creator or a member who accepted? Exact; an account recorded at
// accept time must match when both are known.
func (gm *GroupManager) isMember(key, agencyID, user, account string) bool {
	if gm == nil {
		return false
	}
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	if a == nil {
		return false
	}
	if a.isCreator(agencyID, user, account) {
		return true
	}
	acct, ok := a.memberKeys[userKey(agencyID, user)]
	return ok && (acct == "" || account == "" || acct == account)
}

// adhocGroupsOfLocked: the live groups c made or accepted, of its own agency
// or one linked to it now (a partner's group cannot be used without the
// link), by channel number. Caller holds s.mu.
func (s *Server) adhocGroupsOfLocked(c *Client) []channelAnnouncement {
	gm := s.groupMgr
	if !gm.anyAdhoc() {
		return nil
	}
	reach := s.mutualAidAgenciesLocked(c.AgencyID)
	gm.mu.Lock()
	defer gm.mu.Unlock()
	var out []channelAnnouncement
	for key, a := range gm.adhoc {
		acct, ok := a.memberKeys[userKey(c.AgencyID, c.Username)]
		if reach[agencyFromKey(key)] && (a.isCreator(c.AgencyID, c.Username, c.Account) ||
			ok && (acct == "" || c.Account == "" || acct == c.Account)) {
			out = append(out, channelAnnouncement{a.channel, a.name, "ad-hoc group"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].channel < out[j].channel })
	return out
}

// adhocHearersLocked calls fn for each member of the group on key (channel
// number ch) that hears it now: signed in, and tuned to the channel or always
// listening to it. The relay, the listener counts and the member lists all
// use it, so they agree. A paused radio gateway is left out. Caller holds
// s.mu (read is enough).
func (s *Server) adhocHearersLocked(key string, ch int, fn func(k string, c *Client, tuned bool)) {
	// The record under a member's callsign must be the member's own
	// account's (another account may take the callsign while the member is
	// offline): allows checks it.
	in := s.groupMgr.membersSnapshot(key)
	if in == nil {
		return
	}
	for k := range in.keys {
		c := s.clients[k]
		if c == nil || c.Addr == nil || !in.allows(c) || s.gatewayPaused(c) {
			continue
		}
		if tuned := c.Channel == ch; tuned || containsInt(c.MonitoredChannels, ch) {
			fn(k, c, tuned)
		}
	}
}

// groupIDAt: the id of the group on key now, or "".
func (gm *GroupManager) groupIDAt(key string) string {
	if gm == nil {
		return ""
	}
	gm.mu.Lock()
	defer gm.mu.Unlock()
	if a := gm.adhoc[key]; a != nil {
		return a.id
	}
	return ""
}

// byID: the live group with this id (its key), or "".
func (gm *GroupManager) byID(id string) string {
	if gm == nil || id == "" {
		return ""
	}
	gm.mu.Lock()
	defer gm.mu.Unlock()
	for k, a := range gm.adhoc {
		if a.id == id {
			return k
		}
	}
	return ""
}

// adhocMembers is a snapshot of a group's members (userKey -> the login
// account that accepted, "" when not known) and its agency, for filtering
// recipients without holding gm.mu. nil = no group.
type adhocMembers struct {
	agency string
	keys   map[string]string
}

// has: is (agency, user, account) a member? As isMember.
func (m *adhocMembers) has(agency, user, account string) bool {
	acct, ok := m.keys[userKey(agency, user)]
	return ok && (acct == "" || account == "" || acct == account)
}

// allows: may c receive the group's traffic? No group: everyone. Dispatch
// consoles of the group's own agency are not limited (adhoc_access.go top).
func (m *adhocMembers) allows(c *Client) bool {
	if m == nil || c == nil || m.has(c.AgencyID, c.Username, c.Account) {
		return true
	}
	return isConsoleAddr(c.Addr) && c.AgencyID == m.agency
}

// membersSnapshot copies the group's members (nil when there is no group).
func (gm *GroupManager) membersSnapshot(key string) *adhocMembers {
	if gm == nil || key == "" {
		return nil
	}
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	if a == nil {
		return nil
	}
	out := &adhocMembers{agency: agencyFromKey(key), keys: make(map[string]string, len(a.memberKeys))}
	for k, v := range a.memberKeys {
		out.keys[k] = v
	}
	return out
}

// anyAdhoc: is there an ad-hoc group at all (the usual answer is no).
func (gm *GroupManager) anyAdhoc() bool {
	if gm == nil {
		return false
	}
	gm.mu.Lock()
	defer gm.mu.Unlock()
	return len(gm.adhoc) > 0
}

// adhocKeyOnLocked: the key of the ad-hoc group on number ch that units of
// agencyID share: one made in agencyID or in a mutual-aid partner (a
// partner's invited member sits on the number under its own agency, so
// its agency's record of the number is the group's too). Group numbers are
// unique on the server. "" = none. Caller holds s.mu.
func (s *Server) adhocKeyOnLocked(agencyID string, ch int) string {
	if !s.groupMgr.anyAdhoc() {
		return ""
	}
	if k := channelKey(agencyID, ch); s.groupMgr.adhocInfo(k) != nil {
		return k
	}
	for agency := range s.mutualAidAgenciesLocked(agencyID) {
		if k := channelKey(agency, ch); agency != agencyID && s.groupMgr.adhocInfo(k) != nil {
			return k
		}
	}
	return ""
}

// adhocKeyOn is adhocKeyOnLocked for callers without s.mu.
func (s *Server) adhocKeyOn(agencyID string, ch int) string {
	if !s.groupMgr.anyAdhoc() {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.adhocKeyOnLocked(agencyID, ch)
}

// adhocClosedTo: c's channel is an ad-hoc group (of its agency, or of a
// mutual-aid partner) that c is not a member of. Takes s.mu (read).
func (s *Server) adhocClosedTo(c *Client) bool {
	if !s.groupMgr.anyAdhoc() {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.adhocClosedToLocked(c)
}

// adhocClosedToLocked is adhocClosedTo for callers holding s.mu.
func (s *Server) adhocClosedToLocked(c *Client) bool {
	if s.groupMgr == nil || c == nil || isConsoleAddr(c.Addr) {
		return false
	}
	key := s.adhocKeyOnLocked(c.AgencyID, c.Channel)
	if key == "" {
		return false
	}
	return !s.groupMgr.isMember(key, c.AgencyID, c.Username, c.Account)
}

// noteAdhocRefused tells a non-member once a minute why the group's
// channel is silent for it.
func (s *Server) noteAdhocRefused(c *Client, addr *net.UDPAddr, what string) {
	if addr == nil || !s.bridgeTextNote.noteEvery("adhoc#"+userKey(c.AgencyID, c.Username)+"#"+itoa(c.Channel), time.Now(), time.Minute) {
		return
	}
	log.Printf("Ad-hoc group ch %d [%s]: %q is not a member (%s refused)", c.Channel, c.AgencyID, c.Username, what)
	s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: c.Username,
		Content:   "Channel " + itoa(c.Channel) + " is a private group you are not a member of.",
		Timestamp: time.Now().UnixMilli()}), addr)
}

// adhocRecordingVisible: may the phone of (agency, user, account) see a
// recording (its history entry or audio)? Recordings tagged with a group
// are for that live group's members; an untagged recording on a number
// that is an ad-hoc group of the agency now (made there before the group)
// is not shown while the group lasts.
func (s *Server) adhocRecordingVisible(info *RecordingInfo, agency, user, account string) bool {
	if s.groupMgr == nil {
		return true
	}
	if info.Group != "" {
		key := s.groupMgr.byID(info.Group)
		return key != "" && s.groupMgr.isMember(key, agency, user, account)
	}
	// Untagged: made before any group now on its number existed (in the
	// agency or a mutual-aid partner).
	return s.adhocKeyOn(agency, info.Channel) == ""
}
