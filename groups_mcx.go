// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/binary"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// MCX Step 4 — MCX group types, carried by floor-controlled channels. A channel's
// type changes its floor behavior (built on the Step 3 floor controller):
//
//   preconfigured — standard floor-controlled channel (default; today's behavior)
//   broadcast     — only the designated transmitter may hold the floor; everyone
//                   else is denied (one talker, all listen — e.g. IC to all units)
//   emergency     — every floor request is treated as Priority 1 (always preempts)
//
// Ad-hoc groups are dynamically created broadcast/preconfigured channels that
// last until they are removed or left (adhoc_store.go). Membership for
// pre-configured/emergency is the channel's members; broadcast adds a
// designated transmitter.

const (
	GroupTypePreconfigured = "preconfigured"
	GroupTypeBroadcast     = "broadcast"
	GroupTypeEmergency     = "emergency"
	GroupTypeAdhoc         = "adhoc" // dynamically created; behaves like preconfigured for floor
)

// adhocChannel is a group made from a phone. key, channel, name, groupType,
// createdBy, createdAt and id are read without gm.mu: a change makes a new one.
type adhocChannel struct {
	key       string
	channel   int
	name      string
	groupType string
	createdBy string
	createdAt time.Time
	// creatorAcct: the login account that made it (its quota). invited:
	// who was invited (userKey of agency and callsign, exact) -> the login
	// account that held the callsign then ("" when not known); only they
	// may accept, and only from that account: another account that takes
	// the callsign while its unit is offline is not invited.
	creatorAcct string
	invited     map[string]string
	// invitedAt: when a unit was last sent an invite after the making (the
	// maker's phone may not repeat one at once, group_members.go).
	invitedAt map[string]time.Time
	// memberKeys: the creator and every member who accepted, as userKey of
	// their own agency and callsign, exact, with the login account that
	// accepted ("" when not known). Membership is decided on these
	// (adhoc_access.go): a bare callsign matched in any linked agency, or
	// in another letter case, let a partner unit pose as the creator.
	memberKeys map[string]string
	// id: this group, distinct from any earlier group on the same number
	// (recordings made in it carry it).
	id string
}

// Ad-hoc groups share the block of channels 50-98 with mutual-aid links
// and Zello mappings, server-wide. So that one user (or one agency) cannot
// take them all: at most adhocMaxPerAccount live groups per login account
// and adhocMaxPerAgency per agency. No group ends by a timer, so a full block
// or quota is freed by whoever made a group or by an admin: admins list them
// (GET /api/adhoc-groups), dissolve them (DELETE
// /api/adhoc-groups/{agency}/{channel}), invite more units and take one out
// (adhoc_members.go).
const (
	adhocMaxPerAccount = 3
	adhocMaxPerAgency  = 10
)

// adhocQuotaLocked: may account (of agencyID) create another group? Caller
// holds gm.mu.
func (gm *GroupManager) adhocQuotaLocked(agencyID, account string) (bool, string) {
	mine, agency := []string{}, 0
	for key, a := range gm.adhoc {
		if agencyFromKey(key) == agencyID {
			agency++
		}
		if account != "" && a.creatorAcct == account {
			mine = append(mine, "\""+cleanLabelPart(a.name, adhocInviteNoteNameMax)+"\"")
		}
	}
	if len(mine) >= adhocMaxPerAccount {
		sort.Strings(mine)
		return false, "you already have " + itoa(adhocMaxPerAccount) + " groups, the most one login may have: " + strings.Join(mine, ", ") +
			". Remove one first: open its menu in your channel list and choose Remove group."
	}
	if agency >= adhocMaxPerAgency {
		return false, "your agency already has " + itoa(adhocMaxPerAgency) + " groups, the most it may have. Someone who made one can remove it (Remove group in its menu), " +
			"or ask an admin to remove one that is no longer needed (dashboard, Mutual Aid page)."
	}
	return true, ""
}

// adhocGroupList is every live group, without its units (adhocGroupsFor).
func (gm *GroupManager) adhocGroupList() []map[string]interface{} {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	out := []map[string]interface{}{}
	for key, a := range gm.adhoc {
		out = append(out, map[string]interface{}{
			"agency_id": agencyFromKey(key), "channel": a.channel, "name": a.name,
			"created_by": a.createdBy, "created_at": a.createdAt.Format(time.RFC3339),
			"members": len(a.memberKeys), "id": a.id,
		})
	}
	return out
}

// GroupManager holds the ad-hoc groups (kept in a file, adhoc_store.go).
// Config-defined types live in Config (ChannelGroupTypes/BroadcastUsers).
type GroupManager struct {
	mu     sync.Mutex
	adhoc  map[string]*adhocChannel // key "agencyID:channel" -> ad-hoc info
	server *Server
	dirty  bool // changed since the last save; under mu

	saveMu     sync.Mutex // one save at a time; taken before mu
	file       string     // "" = not saved; set before the server listens
	saveAfter  time.Time
	saveFailed bool
}

func NewGroupManager(s *Server) *GroupManager {
	return &GroupManager{adhoc: make(map[string]*adhocChannel), server: s}
}

// GroupType returns the MCX group type for a channel key, checking ad-hoc runtime
// state first, then config, defaulting to preconfigured.
func (s *Server) GroupType(key string) string {
	if s.groupMgr != nil {
		s.groupMgr.mu.Lock()
		a := s.groupMgr.adhoc[key]
		s.groupMgr.mu.Unlock()
		if a != nil {
			return a.groupType
		}
	}
	if t, ok := s.config.ChannelGroupTypes[key]; ok && t != "" {
		return t
	}
	return GroupTypePreconfigured
}

// BroadcastUser returns the designated transmitter callsign for a broadcast
// channel, or "" if none configured.
func (s *Server) BroadcastUser(key string) string {
	// Ad-hoc broadcast stores its transmitter as createdBy.
	if s.groupMgr != nil {
		s.groupMgr.mu.Lock()
		a := s.groupMgr.adhoc[key]
		s.groupMgr.mu.Unlock()
		if a != nil && a.groupType == GroupTypeBroadcast {
			return a.createdBy
		}
	}
	return s.config.BroadcastUsers[key]
}

// canRequestFloor applies MCX group-type rules to a floor request. Returns
// (allowed, forcedPriority). For broadcast, only the designated transmitter is
// allowed. For emergency, everyone is forced to Priority 1. forcedPriority of 0
// means "use the user's provisioned priority".
func (s *Server) groupFloorRules(key, user string, userPriority uint8) (bool, uint8) {
	switch s.GroupType(key) {
	case GroupTypeBroadcast:
		bu := s.BroadcastUser(key)
		if bu == "" || bu == user {
			return true, userPriority
		}
		return false, 0 // non-transmitter cannot take the floor on a broadcast channel
	case GroupTypeEmergency:
		return true, PriorityEmergency // emergency channels: always top priority
	default:
		return true, userPriority
	}
}

// CreateAdhoc makes a group on channel number channel; it lasts until it is
// removed or its last member leaves. groupType is preconfigured or broadcast;
// broadcast designates createdBy as the transmitter. The creator is in it.
func (gm *GroupManager) CreateAdhoc(key string, channel int, name, groupType, createdBy string) {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	gm.addAdhocLocked(key, channel, name, groupType, createdBy)
}

func (gm *GroupManager) addAdhocLocked(key string, channel int, name, groupType, createdBy string) *adhocChannel {
	now := time.Now()
	a := &adhocChannel{
		key: key, channel: channel, name: name, groupType: groupType,
		createdBy: createdBy, createdAt: now,
		memberKeys: map[string]string{userKey(agencyFromKey(key), createdBy): ""},
		id:         key + "@" + itoa(int(now.UnixNano())),
	}
	gm.adhoc[key] = a
	gm.changed()
	return a
}

// createAdhocChecked is CreateAdhoc within the quotas, recording the
// creator's account and the invitees. False (and why) when over a quota.
func (gm *GroupManager) createAdhocChecked(key string, channel int, name, groupType, createdBy, account string, invited map[string]string) (bool, string) {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	if ok, why := gm.adhocQuotaLocked(agencyFromKey(key), account); !ok {
		return false, why
	}
	a := gm.addAdhocLocked(key, channel, name, groupType, createdBy)
	a.creatorAcct = account
	a.invited = invited
	a.memberKeys[userKey(agencyFromKey(key), createdBy)] = account
	return true, ""
}

// wasInvited: was user (callsign of agencyID, signed in as account) invited
// to the group, or did it create it? Exact agency and callsign.
func (gm *GroupManager) wasInvited(key, agencyID, user, account string) bool {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	return a != nil && (a.isCreator(agencyID, user, account) || a.invitedAs(agencyID, user, account))
}

// invitedAs: was (agencyID, user) invited, and is account the one that held
// the callsign then (when both are known)? Caller holds gm.mu.
func (a *adhocChannel) invitedAs(agencyID, user, account string) bool {
	want, ok := a.invited[userKey(agencyID, user)]
	return ok && (want == "" || account == "" || want == account)
}

// isCreator: the creator's own agency, callsign and (when both are known)
// login account. Caller holds gm.mu.
func (a *adhocChannel) isCreator(agencyID, user, account string) bool {
	return agencyFromKey(a.key) == agencyID && a.createdBy == user &&
		(a.creatorAcct == "" || account == "" || a.creatorAcct == account)
}

// acceptInvite adds user (callsign of agencyID, signed in as account) to the
// group when it was invited, or created it.
func (gm *GroupManager) acceptInvite(key, agencyID, user, account string) bool {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	if a == nil {
		return false
	}
	if !a.isCreator(agencyID, user, account) && !a.invitedAs(agencyID, user, account) {
		return false
	}
	a.memberKeys[userKey(agencyID, user)] = account
	gm.changed()
	return true
}

// declined: a unit that was invited and is not a member said no.
func (gm *GroupManager) declined(key, agencyID, user, account string) {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	unit := userKey(agencyID, user)
	if a == nil || !a.invitedAs(agencyID, user, account) {
		return
	}
	if _, member := a.memberKeys[unit]; !member {
		a.invited = withoutKey(a.invited, unit)
		gm.dirty = true
	}
}

// changed: the groups are to be saved, and membership decides who hears whom
// (channel_counts.go). Caller holds gm.mu.
func (gm *GroupManager) changed() {
	gm.dirty = true
	if gm.server != nil {
		gm.server.countsMarkAll()
	}
}

// adhocInfo returns the ad-hoc channel for a key (or nil).
func (gm *GroupManager) adhocInfo(key string) *adhocChannel {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	return gm.adhoc[key]
}

// findAdhocForSpeaker locates the ad-hoc group on `channel` that `user` belongs
// to, searching the speaker's own agency first and then any mutual-aid-linked
// agency. A group created in agency A and joined from agency B lives ONLY under
// A's key, so a lookup keyed on the speaker's agency finds nothing when B talks
// — which made cross-agency group audio work one way only.
// Returns the group's key, or "" if the user isn't in an ad-hoc group here.
func (s *Server) findAdhocForSpeaker(user, agencyID string, channel int) string {
	if s.groupMgr == nil {
		return ""
	}
	// Members are matched by their own agency and callsign, exactly (and
	// login account), never a same-named unit of a linked agency.
	account := ""
	s.mu.RLock()
	if c := s.clients[userKey(agencyID, user)]; c != nil {
		account = c.Account
	}
	s.mu.RUnlock()
	own := channelKey(agencyID, channel)
	if s.groupMgr.isMember(own, agencyID, user, account) {
		return own
	}
	for agency := range s.mutualAidAgencies(agencyID) {
		if agency == agencyID {
			continue
		}
		k := channelKey(agency, channel)
		if s.groupMgr.isMember(k, agencyID, user, account) {
			return k
		}
	}
	return ""
}

// addMember records an accepted member (callsign user of agencyID).
// Returns false if the group is gone.
func (gm *GroupManager) addMember(key, agencyID, user string) bool {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	if a == nil {
		return false
	}
	a.memberKeys[userKey(agencyID, user)] = ""
	gm.changed()
	return true
}

// buildGroupInfo builds a GROUP_INFO packet (0x27) describing a channel's MCX
// group type and (for broadcast) the designated transmitter.
func buildGroupInfo(channel int, groupType, broadcastUser string) []byte {
	buf := new(bytes.Buffer)
	buf.WriteByte(PacketTypeGroupInfo)
	binary.Write(buf, binary.BigEndian, int32(channel))
	putStr(buf, groupType)
	putStr(buf, broadcastUser)
	return buf.Bytes()
}

// sendGroupInfo sends the current group info for a channel to a client addr.
func (s *Server) sendGroupInfo(addr *net.UDPAddr, agencyID string, channel int) {
	key := channelKey(agencyID, channel)
	gt := s.GroupType(key)
	// Only send for non-default types (keeps normal channels quiet on the wire).
	if gt == GroupTypePreconfigured {
		return
	}
	s.sendPacket(buildGroupInfo(channel, gt, s.BroadcastUser(key)), addr)
}

// broadcastGroupInfo pushes the current group info to every client on a channel
// (e.g. after an admin changes the type). Always sends, including the default
// type, so clients that were on a broadcast/emergency channel clear their UI.
func (s *Server) broadcastGroupInfo(agencyID string, channel int) {
	key := channelKey(agencyID, channel)
	pkt := buildGroupInfo(channel, s.GroupType(key), s.BroadcastUser(key))
	s.broadcastFloorToChannel(key, pkt)
}

// ---- ad-hoc invite/accept wire format ----

func buildGroupInvite(channel int, groupName, groupType, createdBy string) []byte {
	buf := new(bytes.Buffer)
	buf.WriteByte(PacketTypeGroupInvite)
	binary.Write(buf, binary.BigEndian, int32(channel))
	putStr(buf, groupName)
	putStr(buf, groupType)
	putStr(buf, createdBy)
	return buf.Bytes()
}

// GroupInviteResponse parsed from a client.
type GroupInviteResponse struct {
	Channel int
	User    string
	Accept  bool
}

func ParseGroupInviteResponse(data []byte) (*GroupInviteResponse, error) {
	r := bytes.NewReader(data)
	var ch int32
	if err := binary.Read(r, binary.BigEndian, &ch); err != nil {
		return nil, err
	}
	user, err := getStr(r)
	if err != nil {
		return nil, err
	}
	accept, err := r.ReadByte()
	if err != nil {
		return nil, err
	}
	return &GroupInviteResponse{Channel: int(ch), User: user, Accept: accept == 1}, nil
}

// GroupDisband parsed from a client: creator explicitly deletes an ad-hoc group.
type GroupDisband struct {
	Channel int
	User    string
}

// ParseGroupDisband: [i32 channel][u16 userLen][user]
func ParseGroupDisband(data []byte) (*GroupDisband, error) {
	r := bytes.NewReader(data)
	var ch int32
	if err := binary.Read(r, binary.BigEndian, &ch); err != nil {
		return nil, err
	}
	user, err := getStr(r)
	if err != nil {
		return nil, err
	}
	return &GroupDisband{Channel: int(ch), User: user}, nil
}

// GroupCreateAdhoc parsed from a client.
type GroupCreateAdhoc struct {
	Creator   string
	GroupName string
	GroupType string
	Members   []string
}

func ParseGroupCreateAdhoc(data []byte) (*GroupCreateAdhoc, error) {
	r := bytes.NewReader(data)
	creator, err := getStr(r)
	if err != nil {
		return nil, err
	}
	name, err := getStr(r)
	if err != nil {
		return nil, err
	}
	gtype, err := getStr(r)
	if err != nil {
		return nil, err
	}
	var count uint16
	if err := binary.Read(r, binary.BigEndian, &count); err != nil {
		return nil, err
	}
	// Each member costs at least its 2-byte length: never reserve room for
	// more members than the packet can hold.
	if int(count) > r.Len()/2 {
		return nil, errLengthExceedsPacket
	}
	members := make([]string, 0, count)
	for i := 0; i < int(count); i++ {
		m, err := getStr(r)
		if err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return &GroupCreateAdhoc{Creator: creator, GroupName: name, GroupType: gtype, Members: members}, nil
}

// ---- server handlers ----

// handleGroupCreateAdhoc creates an ad-hoc group channel and invites members.
func (s *Server) handleGroupCreateAdhoc(pkt *GroupCreateAdhoc, addr *net.UDPAddr) {
	if !s.isAuthenticated(addr) {
		return
	}
	// The creator is the client this address is signed in as.
	s.mu.RLock()
	var creator *Client
	if c := s.senderClient(pkt.Creator, addr); c != nil {
		cp := *c
		creator = &cp
		pkt.Creator = c.Username
	}
	s.mu.RUnlock()
	if creator == nil {
		return
	}
	agencyID := creator.AgencyID

	// Who is invited, resolved now (own agency and mutual-aid partners).
	invitable := s.mutualAidAgencies(agencyID)
	invited := map[string]string{}
	var inviteAddrs []*net.UDPAddr
	var notFound []string          // requested names not invited, in request order
	requested := map[string]bool{} // distinct requested names (not the creator)
	s.mu.RLock()
	account := s.authAccounts[addr.String()]
	for _, m := range pkt.Members {
		if m == pkt.Creator {
			continue
		}
		// Resolve only among the invitable agencies (own + mutual-aid
		// linked), never a same-named user of an unrelated agency.
		mc := s.findClientInAgencies(m, invitable, agencyID)
		if mc != nil && s.isGatewayLogin(mc) {
			// A radio gateway is not a unit (it is not in the roster,
			// rosterNamesLocked): it stays on its radio's channel and is
			// told like a name that is not online.
			mc = nil
		}
		if mc != nil {
			invited[userKey(mc.AgencyID, mc.Username)] = mc.Account
			inviteAddrs = append(inviteAddrs, mc.Addr)
		}
		if strings.TrimSpace(m) == "" || requested[m] {
			continue
		}
		requested[m] = true
		if mc == nil {
			// Unknown, offline, or a unit of an agency with no link: the
			// same answer for all three (no other agency's names leak).
			notFound = append(notFound, m)
		}
	}
	s.mu.RUnlock()

	gtype := pkt.GroupType
	if gtype != GroupTypeBroadcast {
		gtype = GroupTypePreconfigured // ad-hoc is standard unless broadcast requested
	}
	// Allocate a free channel from the shared block, like mutual aid. The group
	// is made under the same lock: whatever else is given a number at that
	// moment sees it taken.
	made, why := false, ""
	s.mu.Lock()
	channel := s.pickAdhocChannel(agencyID)
	if channel >= 0 {
		made, why = s.groupMgr.createAdhocChecked(channelKey(agencyID, channel), channel, pkt.GroupName, gtype, pkt.Creator, account, invited)
	}
	s.mu.Unlock()
	if channel < 0 {
		// Never silent: the creator is told why, and the log says so.
		if s.bridgeTextNote.noteEvery("adhocfull#"+agencyID, time.Now(), time.Minute) {
			log.Printf("Ad-hoc group %q from %q [%s] not created: every private group channel number is in use by the agency or a linked agency (a unit on it, a bridge, or a channel name)", pkt.GroupName, pkt.Creator, agencyID)
		}
		s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: pkt.Creator,
			Content:   "Group not created: every private group channel number is in use by your agency or a linked agency (a unit is on it, a radio bridge is on it, or the channel has a name). Free one first: whoever made a group you no longer need can remove it, and an admin can on the dashboard (Mutual Aid page).",
			Timestamp: time.Now().UnixMilli()}), creator.Addr)
		return
	}
	if !made {
		if s.bridgeTextNote.noteEvery("adhoc#"+account, time.Now(), time.Minute) {
			log.Printf("Ad-hoc group %q from %q [%s] refused: %s", pkt.GroupName, pkt.Creator, agencyID, why)
			s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: pkt.Creator,
				Content: "Group not created: " + why, Timestamp: time.Now().UnixMilli()}), creator.Addr)
		}
		return
	}

	// Push the channel to the creator immediately (they're auto-joined).
	s.sendPacket(SerializeChannelSwitch(&ChannelSwitchPacket{Channel: channel, ChannelName: pkt.GroupName, Active: true}), creator.Addr)

	// Invite each requested member (skip the creator). Members may come from a
	// mutual-aid partner agency: linked agencies work the same incident, and the
	// roster now shows their users, so a group must be able to include them.
	invite := buildGroupInvite(channel, pkt.GroupName, gtype, pkt.Creator)
	for _, maddr := range inviteAddrs {
		s.sendPacket(invite, maddr)
	}
	log.Printf("Ad-hoc group %q (ch %d, %s) created by %q [%s], invited %d of %d requested", pkt.GroupName, channel, gtype, pkt.Creator, agencyID, len(inviteAddrs), len(pkt.Members))

	// Never silent: tell the creator who was not added (once a minute per
	// device and group name, like the refusals above).
	if note := adhocInviteNote(pkt.GroupName, notFound, len(requested)); note != "" &&
		s.bridgeTextNote.noteEvery("adhocinv#"+addr.String()+"#"+cleanLabelPart(pkt.GroupName, adhocInviteNoteNameMax), time.Now(), time.Minute) {
		s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: pkt.Creator,
			Content: note, Timestamp: time.Now().UnixMilli()}), creator.Addr)
	}
}

// Limits of the "not added" notice to a group's creator.
const (
	adhocInviteNoteNames   = 5     // names listed, then "and K more"
	adhocInviteNoteNameMax = 48    // characters per name (like an emergency label's callsign)
	adhocInviteNoteMaxLen  = 10000 // bytes: the content limit every text packet is parsed with
)

// adhocInviteNote: the text telling a group's creator which of the units it
// invited were not added, or "" when every one was. notFound are the
// requested names that were not signed in to this server (or not reachable
// from the creator's agency, which is told the same way), requested the
// number of distinct names requested.
func adhocInviteNote(group string, notFound []string, requested int) string {
	if len(notFound) == 0 || requested <= 0 {
		return ""
	}
	name := cleanLabelPart(group, adhocInviteNoteNameMax)
	if len(notFound) >= requested {
		return "Group \"" + name + "\" was created, but none of the units you invited are signed in to this server, so nobody was added."
	}
	head := "Group \"" + name + "\": " + itoa(len(notFound)) + " of " + itoa(requested) + " units you invited were not added."
	var list []string
	for _, m := range notFound {
		if len(list) == adhocInviteNoteNames {
			break
		}
		if c := cleanLabelPart(m, adhocInviteNoteNameMax); c != "" {
			list = append(list, c)
		}
	}
	if len(list) == 0 {
		return head
	}
	full := head + " Not signed in to this server: " + strings.Join(list, ", ")
	if more := len(notFound) - len(list); more > 0 {
		full += " and " + itoa(more) + " more"
	}
	full += "."
	if len(full) >= adhocInviteNoteMaxLen {
		return head
	}
	return full
}

// handleGroupInviteResponse processes accept/decline of an ad-hoc invite.
func (s *Server) handleGroupInviteResponse(resp *GroupInviteResponse, addr *net.UDPAddr) {
	if !s.isAuthenticated(addr) {
		return
	}
	s.mu.RLock()
	var client *Client
	if c := s.senderClient(resp.User, addr); c != nil {
		cp := *c
		client = &cp
		resp.User = c.Username
	}
	s.mu.RUnlock()
	if client == nil {
		return
	}
	// The group lives under the CREATOR's agency key. A member invited from a
	// mutual-aid partner agency would find nothing under their own key, so fall
	// back to searching the linked agencies.
	key := channelKey(client.AgencyID, resp.Channel)
	a := s.groupMgr.adhocInfo(key)
	if a == nil {
		for agency := range s.mutualAidAgencies(client.AgencyID) {
			if agency == client.AgencyID {
				continue
			}
			k := channelKey(agency, resp.Channel)
			if info := s.groupMgr.adhocInfo(k); info != nil {
				key, a = k, info
				break
			}
		}
	}
	if a == nil {
		return // the group has ended
	}
	if resp.Accept && !s.groupMgr.wasInvited(key, client.AgencyID, resp.User, client.Account) {
		s.logEveryNamed("adhocacc#"+addr.String(), resp.User, "Ad-hoc group %q (ch %d): accept from %q [%s] refused — not invited (or invited under another account)", a.name, resp.Channel, resp.User, client.AgencyID)
		return
	}
	if resp.Accept {
		// Only someone who was invited (B: an accept is not an invitation).
		if s.groupMgr.acceptInvite(key, client.AgencyID, resp.User, client.Account) {
			// Push the channel to the accepting member so it appears in their list.
			s.sendPacket(SerializeChannelSwitch(&ChannelSwitchPacket{Channel: resp.Channel, ChannelName: a.name, Active: true}), client.Addr)
		}
	}
	if !resp.Accept {
		// Declined: no longer waiting, so it can be invited again.
		s.groupMgr.declined(key, client.AgencyID, resp.User, client.Account)
	}
}

// removeAdhoc deletes an ad-hoc entry, returning it (nil if unknown).
func (gm *GroupManager) removeAdhoc(key string) *adhocChannel {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	delete(gm.adhoc, key)
	gm.changed()
	return a
}

// handleGroupDisband: the creator explicitly deletes an ad-hoc group. A
// member's request (the app's "Remove group", which says "otherwise it is just
// removed from your list") takes that member out of it, so the group is not
// put back in its list at the next JOIN; when it was the last one in it, the
// group ends. Anyone else's is ignored.
//
// This is the only way a member leaves. A sign-out, a lost connection, another
// channel, a disabled account or a server restart leaves it a member: every
// JOIN's reply names its groups (adhocGroupsOfLocked).
func (s *Server) handleGroupDisband(pkt *GroupDisband, addr *net.UDPAddr) {
	if !s.isAuthenticated(addr) {
		return
	}
	s.mu.RLock()
	var client *Client
	if c := s.senderClient(pkt.User, addr); c != nil {
		cp := *c
		client = &cp
		pkt.User = c.Username
	}
	s.mu.RUnlock()
	if client == nil {
		return
	}
	// The group may be a partner agency's (a member leaving it).
	key := s.adhocKeyOn(client.AgencyID, pkt.Channel)
	a := s.groupMgr.adhocInfo(key)
	if a == nil {
		return // not an ad-hoc group (mutual aid / Zello rows can't be disbanded)
	}
	s.groupMgr.mu.Lock()
	creator := a.isCreator(client.AgencyID, pkt.User, client.Account)
	s.groupMgr.mu.Unlock()
	if !creator && s.groupMgr.isMember(key, client.AgencyID, pkt.User, client.Account) {
		_, ended := s.groupMgr.dropUnit(key, a.id, userKey(client.AgencyID, pkt.User))
		// The app has taken the row off its screen; this makes it forget
		// the channel too.
		s.sendPacket(SerializeChannelSwitch(&ChannelSwitchPacket{Channel: a.channel, ChannelName: a.name, Active: false}), client.Addr)
		log.Printf("Ad-hoc group %q (ch %d): %q [%s] left it", a.name, a.channel, pkt.User, client.AgencyID)
		if ended != nil {
			s.dissolveAdhocChannel(ended)
		}
		return
	}
	if !creator {
		s.logEveryNamed("adhocdis#"+addr.String(), pkt.User, "Group disband refused: %q is not creator of %q (ch %d)", pkt.User, a.name, pkt.Channel)
		return
	}
	s.groupMgr.removeAdhoc(key)
	s.dissolveAdhocChannel(a)
	log.Printf("Ad-hoc group %q (ch %d) disbanded by creator %q", a.name, a.channel, pkt.User)
}

// dissolveAdhocChannel tells the phones that group a, taken off the list by the
// caller, is gone: those of its agency, and its members of other agencies.
func (s *Server) dissolveAdhocChannel(a *adhocChannel) {
	agencyID, channel, name := agencyFromKey(a.key), a.channel, a.name
	s.countsMarkAll() // channel_counts.go
	pkt := SerializeChannelSwitch(&ChannelSwitchPacket{Channel: channel, ChannelName: name, Active: false})
	s.mu.RLock()
	var addrs []*net.UDPAddr
	for k, c := range s.clients {
		acct, member := a.memberKeys[k]
		if c.AgencyID == agencyID || member && (acct == "" || c.Account == "" || acct == c.Account) {
			addrs = append(addrs, c.Addr)
		}
	}
	s.mu.RUnlock()
	for _, addr := range addrs {
		s.sendPacket(pkt, addr)
	}
	log.Printf("Ad-hoc group ch %d (%q) dissolved", channel, name)
}

// usedHighChannels returns every server-allocated channel already
// claimed by ANY feature: ad-hoc groups, Zello bridge mappings, and active
// mutual-aid links. All three share the same range, so each allocator must see
// all three or it will hand out a channel another feature already occupies
// (an ad-hoc group landing on a live Zello channel, for example).
// Caller must hold s.mu.
func (s *Server) usedHighChannels() map[int]bool {
	used := map[int]bool{}
	if s.groupMgr != nil {
		s.groupMgr.mu.Lock()
		for _, a := range s.groupMgr.adhoc {
			used[a.channel] = true
		}
		s.groupMgr.mu.Unlock()
	}
	for _, b := range s.zelloBridges {
		for _, m := range b.effectiveMappings() {
			// A shared mapping occupies its channel number in every agency it
			// reaches, so the number is off-limits regardless of agency.
			used[m.MeshChannel] = true
		}
	}
	for _, l := range s.mutualAidLinks {
		if l.Active {
			used[l.Channel] = true
		}
	}
	return used
}

// pickAdhocChannel finds a free channel in the shared block, not used by another ad-hoc
// group, Zello bridge mapping, or mutual-aid link, nor by the creator's
// agency or its partners at the moment (adhocBusyChannelsLocked). Caller
// holds s.mu.
func (s *Server) pickAdhocChannel(agencyID string) int {
	used := s.usedHighChannels()
	for ch := range s.adhocBusyChannelsLocked(agencyID) {
		used[ch] = true
	}
	// 50-98 first, then 10000-14999 with extended_channels on (channel_ranges.go).
	if ch, ok := s.pickChannel(sharedBlock, false, func(ch int) bool { return !used[ch] }); ok {
		s.ensureSharedExtChannelLocked(agencyID, ch) // the group lives under the creator's key
		return ch
	}
	return -1
}

// adhocBusyChannelsLocked: channel numbers a private group of agencyID
// must not be given because the creating agency or an agency linked to it
// (the only ones a group can include, and so the only ones it can cut
// off) uses them now: one of their units is tuned to it, a channel record
// of theirs has members, a radio bridge they share is on it, or they have
// named it. A group put on such a number cut the units there off (they
// were told the channel is a private group they are not in). Agencies are
// isolated, so units, names and bridges of unrelated agencies never count,
// and neither does listening or monitoring alone, by anyone. Caller holds
// s.mu.
func (s *Server) adhocBusyChannelsLocked(agencyID string) map[int]bool {
	related := s.mutualAidAgenciesLocked(agencyID)
	busy := map[int]bool{}
	for _, c := range s.clients {
		if related[c.AgencyID] {
			busy[c.Channel] = true
		}
	}
	for key, ch := range s.channels {
		if !related[agencyFromKey(key)] {
			continue
		}
		ch.mu.Lock()
		if len(ch.Clients) > 0 {
			busy[ch.ID] = true
		}
		ch.mu.Unlock()
	}
	for _, b := range s.lmrBridges {
		for _, a := range b.Agencies {
			if related[a] {
				busy[b.Channel] = true
			}
		}
	}
	for id := range related {
		if a := s.agencies[id]; a != nil {
			for n, name := range a.ChannelNames {
				if name != "" {
					busy[n] = true
				}
			}
		}
	}
	return busy
}

func indexByteLast(s string, b byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == b {
			return i
		}
	}
	return -1
}
