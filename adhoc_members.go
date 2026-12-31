// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Members of a live ad-hoc group, managed from the dashboard (Mutual Aid
// page, "Ad-hoc groups"). Phones make the groups (groups_mcx.go); here an
// admin invites more units to a group that is on, or takes one out of it. The
// phone that made the group does the same with GROUP_MEMBERS
// (group_members.go), on the functions below.
//
// Inviting is what making a group does: the unit must be signed in, of the
// group's agency or a mutual-aid partner, and gets the same invite (0x28). It
// is a member once its user accepts, so nobody is put into a group unasked
// and every published app can be invited. Nothing changes for the others.
//
// Taking a unit out: its phone is told the channel is gone, as when a group
// ends, and from then on it neither hears the group nor can talk in it
// (adhoc_access.go) or accept an old invite. The creator can't be taken out
// (a broadcast group has no other talker): the group is removed instead.
//
// An agency admin manages the groups its own agency's units made, a super
// admin all of them. Any user of the agency may make a group, so this gives
// an admin nothing new there.

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

// adhocInviteMax: the most units one request invites.
const adhocInviteMax = 200

type adhocUnitJSON struct {
	AgencyID string `json:"agency_id"`
	Agency   string `json:"agency"`
	Username string `json:"username"` // the callsign
	Creator  bool   `json:"creator,omitempty"`
	Invited  bool   `json:"invited,omitempty"` // has not accepted
	Online   bool   `json:"online"`
}

func sortAdhocUnits(list []adhocUnitJSON) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].Invited != list[j].Invited {
			return !list[i].Invited
		}
		if list[i].AgencyID != list[j].AgencyID {
			return list[i].AgencyID < list[j].AgencyID
		}
		return list[i].Username < list[j].Username
	})
}

// adhocRoster: who is in the group at key and who was invited, or nil when
// it is not the group id ("" = whichever is there).
func (gm *GroupManager) adhocRoster(key, id string) (members, invited map[string]string, creator string, ok bool) {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	if a == nil || id != "" && a.id != id {
		return nil, nil, "", false
	}
	members, invited = map[string]string{}, map[string]string{}
	for k, acct := range a.memberKeys {
		members[k] = acct
	}
	for k, acct := range a.invited {
		if _, in := members[k]; !in {
			invited[k] = acct
		}
	}
	return members, invited, userKey(agencyFromKey(key), a.createdBy), true
}

// inviteMore adds invited (userKey -> login account) to the group id at key.
func (gm *GroupManager) inviteMore(key, id string, invited map[string]string) bool {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	if a == nil || a.id != id {
		return false
	}
	// A new map: the one in place may be read elsewhere.
	all := make(map[string]string, len(a.invited)+len(invited))
	for k, acct := range a.invited {
		all[k] = acct
	}
	for k, acct := range invited {
		all[k] = acct
	}
	a.invited = all
	if a.invitedAt == nil {
		a.invitedAt = map[string]time.Time{}
	}
	now := time.Now()
	for k := range invited {
		a.invitedAt[k] = now
	}
	gm.dirty = true
	return true
}

func withoutKey(m map[string]string, key string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		if k != key {
			out[k] = v
		}
	}
	return out
}

// dropUnit takes unit (userKey) out of the group id at key: its membership
// and its invitation. False when it had neither. ended: the group, when no
// member is left: it is off the list, the caller tells the phones
// (dissolveAdhocChannel).
func (gm *GroupManager) dropUnit(key, id, unit string) (was bool, ended *adhocChannel) {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	if a == nil || a.id != id || !gm.dropUnitLocked(a, unit) {
		return false, nil
	}
	if len(a.memberKeys) > 0 {
		return true, nil
	}
	delete(gm.adhoc, key)
	return true, a
}

func (gm *GroupManager) dropUnitLocked(a *adhocChannel, unit string) bool {
	_, member := a.memberKeys[unit]
	_, invited := a.invited[unit]
	if !member && !invited {
		return false
	}
	delete(a.memberKeys, unit)
	a.invited = withoutKey(a.invited, unit)
	delete(a.invitedAt, unit)
	gm.changed()
	return true
}

// adhocGroupsFor is the dashboard's list of the live groups: of agencyID, or
// all of them for "".
func (s *Server) adhocGroupsFor(agencyID string) []map[string]interface{} {
	out := []map[string]interface{}{}
	for _, g := range s.groupMgr.adhocGroupList() {
		ag := g["agency_id"].(string)
		if agencyID != "" && ag != agencyID {
			continue
		}
		members, invited, creator, ok := s.groupMgr.adhocRoster(channelKey(ag, g["channel"].(int)), g["id"].(string))
		if !ok {
			continue // ended just now
		}
		units := []adhocUnitJSON{}
		s.mu.RLock()
		add := func(list map[string]string, pending bool) {
			for k := range list {
				a, name := splitUserKey(k)
				units = append(units, adhocUnitJSON{AgencyID: a, Agency: s.agencyNameLocked(a), Username: name,
					Creator: k == creator, Invited: pending, Online: s.clients[k] != nil})
			}
		}
		add(members, false)
		add(invited, true)
		s.mu.RUnlock()
		sortAdhocUnits(units)
		g["units"] = units
		out = append(out, g)
	}
	return out
}

// adhocInvitableLocked: unit c may be invited to a group: a phone, not a
// console, a browser guest (neither can accept) or a radio gateway. Caller
// holds s.mu.
func (s *Server) adhocInvitableLocked(c *Client) bool {
	return c != nil && c.Addr != nil && !isConsoleAddr(c.Addr) && !isWebGuestAddr(c.Addr) && !s.isGatewayLogin(c)
}

// adhocRequest: the group a request names, or it is answered. An agency
// admin gets the same answer for another agency's group as for none.
func (s *Server) adhocRequest(w http.ResponseWriter, r *http.Request) (agency, key string, ok bool) {
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	own, isSuper := s.callerAgency(r)
	ch, err := strconv.Atoi(vars["channel"])
	agency = vars["agency"]
	key = channelKey(agency, ch)
	if err != nil || !isSuper && agency != own || s.groupMgr.adhocInfo(key) == nil {
		writeJSONError(w, http.StatusNotFound, "ad-hoc group not found")
		return "", "", false
	}
	return agency, key, true
}

// handleAdhocPeople: GET /api/adhoc-groups/{agency}/{channel}/people: the
// units that can be invited now and are not in the group.
func (s *Server) handleAdhocPeople(w http.ResponseWriter, r *http.Request) {
	agency, key, ok := s.adhocRequest(w, r)
	if !ok {
		return
	}
	members, invited, _, _ := s.groupMgr.adhocRoster(key, "")
	out := []adhocUnitJSON{}
	s.mu.RLock()
	s.eachClientOfLocked(s.mutualAidAgenciesLocked(agency), func(c *Client) {
		k := userKey(c.AgencyID, c.Username)
		if _, in := members[k]; in || !s.adhocInvitableLocked(c) {
			return
		}
		_, pending := invited[k]
		out = append(out, adhocUnitJSON{AgencyID: c.AgencyID, Agency: s.agencyNameLocked(c.AgencyID), Username: c.Username, Invited: pending, Online: true})
	})
	s.mu.RUnlock()
	sortAdhocUnits(out)
	json.NewEncoder(w).Encode(out)
}

type adhocUnitRef struct {
	AgencyID string `json:"agency_id"`
	Username string `json:"username"`
}

// handleAdhocInvite: POST /api/adhoc-groups/{agency}/{channel}/members
// {id, members: [{agency_id, username}]} invites more units.
// -> {invited, not_online: ["..."]}; a unit in the group already is left alone.
func (s *Server) handleAdhocInvite(w http.ResponseWriter, r *http.Request) {
	agency, key, ok := s.adhocRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		ID      string         `json:"id"`
		Members []adhocUnitRef `json:"members"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.ID == "" || len(req.Members) == 0 {
		writeJSONError(w, http.StatusBadRequest, "id and members are required")
		return
	}
	if len(req.Members) > adhocInviteMax {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("at most %d units at once", adhocInviteMax))
		return
	}
	a := s.groupMgr.adhocInfo(key)
	members, _, _, ok := s.groupMgr.adhocRoster(key, req.ID)
	if a == nil || !ok {
		writeJSONError(w, http.StatusNotFound, "this group has ended")
		return
	}
	invited := map[string]string{}
	var addrs []*net.UDPAddr
	names, missing := []string{}, []string{}
	s.mu.RLock()
	reach := s.mutualAidAgenciesLocked(agency)
	for _, m := range req.Members {
		k := userKey(m.AgencyID, m.Username)
		if _, in := members[k]; in {
			continue
		}
		if _, twice := invited[k]; twice {
			continue
		}
		c := s.clients[k]
		if !reach[m.AgencyID] || !s.adhocInvitableLocked(c) {
			// Unknown, offline or not linked: one answer, as at the making.
			missing = append(missing, m.Username)
			continue
		}
		invited[k] = c.Account
		addrs = append(addrs, c.Addr)
		if m.AgencyID == agency {
			names = append(names, c.Username)
		} else {
			names = append(names, s.partnerLabelLocked(c))
		}
	}
	s.mu.RUnlock()
	if len(invited) > 0 {
		if !s.groupMgr.inviteMore(key, req.ID, invited) {
			writeJSONError(w, http.StatusNotFound, "this group has ended")
			return
		}
		s.sendAdhocInvites(a, addrs)
		s.adhocMembersLog(s.sessionUser(r), agency, a, "group_members_invited", "Invited to", names)
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"invited": len(invited), "not_online": missing})
}

// handleAdhocRemoveMember: POST /api/adhoc-groups/{agency}/{channel}/members/remove
// {id, agency_id, username} takes one unit out, or withdraws its invite.
func (s *Server) handleAdhocRemoveMember(w http.ResponseWriter, r *http.Request) {
	agency, key, ok := s.adhocRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		ID string `json:"id"`
		adhocUnitRef
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || req.ID == "" || req.Username == "" {
		writeJSONError(w, http.StatusBadRequest, "id and username are required")
		return
	}
	unit := userKey(req.AgencyID, req.Username)
	a := s.groupMgr.adhocInfo(key)
	members, _, creator, ok := s.groupMgr.adhocRoster(key, req.ID)
	if a == nil || !ok {
		writeJSONError(w, http.StatusNotFound, "this group has ended")
		return
	}
	if unit == creator {
		writeJSONError(w, http.StatusConflict, "this unit made the group: remove the group instead")
		return
	}
	was, ended := s.groupMgr.dropUnit(key, req.ID, unit)
	if !was {
		writeJSONError(w, http.StatusNotFound, "this unit is not in the group")
		return
	}
	s.tellTakenOut(a, unit, members)
	name := req.Username
	if req.AgencyID != agency {
		s.mu.RLock()
		name += rosterAgencySuffix + s.agencyNameLocked(req.AgencyID) + ")"
		s.mu.RUnlock()
	}
	s.adhocMembersLog(s.sessionUser(r), agency, a, "group_member_removed", "Taken out of", []string{name})
	if ended != nil {
		s.dissolveAdhocChannel(ended)
	}
	w.Write([]byte(`{"ok":true}`))
}

// sendAdhocInvites: the invite a group's making sends, to more units.
func (s *Server) sendAdhocInvites(a *adhocChannel, addrs []*net.UDPAddr) {
	pkt := buildGroupInvite(a.channel, a.name, a.groupType, a.createdBy)
	for _, addr := range addrs {
		s.sendPacket(pkt, addr)
	}
}

// tellTakenOut tells unit, dropped from the group, that the channel is gone
// (members: who was in it before). A unit that was only invited is told
// nothing, and neither is another account that has the callsign by now.
func (s *Server) tellTakenOut(a *adhocChannel, unit string, members map[string]string) {
	acct, member := members[unit]
	var addr *net.UDPAddr
	s.mu.RLock()
	if c := s.clients[unit]; c != nil && member && (acct == "" || c.Account == acct) {
		addr = c.Addr
	}
	s.mu.RUnlock()
	if addr != nil {
		s.sendPacket(SerializeChannelSwitch(&ChannelSwitchPacket{Channel: a.channel, ChannelName: a.name, Active: false}), addr)
	}
}

func (s *Server) adhocMembersLog(by, agency string, a *adhocChannel, kind, what string, names []string) {
	shown := names
	if len(shown) > 10 {
		shown = append(append([]string(nil), shown[:10]...), fmt.Sprintf("and %d more", len(names)-10))
	}
	s.activityLog.Add(kind, a.createdBy, fmt.Sprintf("%s group %s (channel %d) by %s: %s", what, cleanLabelPart(a.name, adhocInviteNoteNameMax), a.channel, by, strings.Join(shown, ", ")), agency)
	log.Printf("Ad-hoc group %q (ch %d) [%s]: %s by %q: %q (group made %s)", a.name, a.channel, agency, kind, by, names, a.createdAt.Format(time.RFC3339))
}
