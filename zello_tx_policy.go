// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Zello channels: channel records, who may transmit into Zello, and sharing a
// mapping with every agency.
//
// A Zello channel can be a live channel of another organisation's network, so
// this is fail closed throughout:
//
//   - Every mapping is LISTEN ONLY until an admin chooses otherwise. Its
//     tx_policy is "everyone", "owner", "selected" or "none"; missing, empty
//     and unknown all mean "none". (An LMR bridge reads "" as everyone, for
//     old files; tx_rule.go explains the difference.)
//   - "owner" is the bridge's OwnerAgencyID, the agency that controls the
//     bridge (zellobridge_agency_api.go). A bridge with no owning agency has
//     no "owner" choice: "owner" there lets nobody transmit, and the API
//     refuses to set it.
//   - forwardMeshAudioToZello, the only place audio is sent to Zello, checks
//     the policy itself, whatever its caller already checked.
//
// Each mapping (one Zello channel on one mesh channel number) has its own
// policy, chosen agencies, chosen accounts and share-all switch, with the
// same meaning as on an LMR bridge. Listening is never affected.
//
// Channel records: a phone tuned to a mapping's channel must be IN that
// channel's record to hear it, and the record must exist for its own audio
// to go anywhere. ensureLMRChannel did this for LMR; Zello mappings had no
// record at all (only always-listen heard them), which also meant no phone
// ever transmitted into Zello. syncZelloChannelsLocked keeps one record per
// mapping per agency it reaches.

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"

	"github.com/gorilla/mux"
)

// validZelloTxPolicy: the values the API accepts. "" is not one of them: a
// write says what it means.
func validZelloTxPolicy(p string) bool {
	switch p {
	case txEveryone, txOwner, txSelected, txNone:
		return true
	}
	return false
}

// zelloPolicy is a mapping's canonical policy: anything but an explicit
// "everyone", "owner" or "selected" is "none".
func zelloPolicy(m *ZelloMapping) string {
	switch m.TxPolicy {
	case txEveryone, txOwner, txSelected:
		return m.TxPolicy
	}
	return txNone
}

// zelloRule resolves a mapping's transmit rule (tx_rule.go).
func zelloRule(b *ZelloBridge, m *ZelloMapping) txRule {
	return txRule{policy: zelloPolicy(m), owner: b.OwnerAgencyID, agencies: m.TxAgencies, users: m.TxUsers}
}

// zelloSlot is the one-talker interlock key of a mapping: two agencies on one
// Zello channel must not both stream into it at once.
func zelloSlot(b *ZelloBridge, m *ZelloMapping) string {
	return "zello\x00" + b.ID + "\x00" + m.ZelloChannel
}

// normalizeZelloTxOnLoad checks the transmit fields of a bridge read from
// disk. Unknown policies become "none" and are logged; share-all with
// "everyone" (never written by the API) becomes "none". Today's files have no
// such fields at all, so every mapping loads listen only.
func normalizeZelloTxOnLoad(b *ZelloBridge) {
	for i := range b.Mappings {
		m := &b.Mappings[i]
		if m.TxPolicy != "" && !validZelloTxPolicy(m.TxPolicy) {
			log.Printf("Zello: bridge %s channel %q has unknown tx_policy %q; treating it as listen only", b.ID, m.ZelloChannel, m.TxPolicy)
			m.TxPolicy = txNone
		}
		if m.ShareAll && zelloPolicy(m) == txEveryone {
			log.Printf("Zello: bridge %s channel %q is shared with every agency but lets everyone transmit; treating it as listen only", b.ID, m.ZelloChannel)
			m.TxPolicy = txNone
		}
		m.TxAgencies = dedupeNonEmpty(m.TxAgencies)
		m.TxUsers = dedupeNonEmpty(m.TxUsers)
	}
}

// zelloMappingAgenciesLocked is every agency a mapping reaches: its primary
// and extras, then (share-all) every other agency except guest events,
// sorted. Fan-out, announcements and channel records all use this. Caller
// holds s.mu.
func (s *Server) zelloMappingAgenciesLocked(m *ZelloMapping) []string {
	out := m.targetAgencies()
	if m.ShareAll {
		var extra []string
		for id := range s.agencies {
			if shareAllReaches(id) && !m.listsAgency(id) {
				extra = append(extra, id)
			}
		}
		sort.Strings(extra)
		out = append(out, extra...)
	}
	return out
}

// --- channel records ------------------------------------------------------------

// syncZelloChannelsLocked makes the channel records match the mappings: one
// per mapping per agency it reaches, created when missing and removed from
// the Zello blocks when no mapping needs it any more (a record another
// mapping still uses stays). Numbers outside the Zello blocks (an old
// mapping on a pre-made 0-99 record) are created if missing but never
// removed. Caller holds s.mu for writing.
func (s *Server) syncZelloChannelsLocked() {
	want := map[string]string{} // channel key -> Zello channel name
	for _, b := range s.zelloBridges {
		maps := b.normalizeMappings() // the write-locked point every mapping change passes
		for i := range maps {
			m := &maps[i]
			if m.ZelloChannel == "" {
				continue
			}
			for _, a := range s.zelloMappingAgenciesLocked(m) {
				want[channelKey(a, m.MeshChannel)] = m.ZelloChannel
			}
		}
	}
	for key, name := range want {
		if _, ok := s.channels[key]; !ok {
			s.channels[key] = &Channel{ID: channelNumFromKey(key), Name: "Zello: " + name, Clients: make(map[string]*Client)}
		}
	}
	for key := range s.channels {
		if _, needed := want[key]; !needed && isZelloChannel(channelNumFromKey(key)) {
			delete(s.channels, key)
		}
	}
}

// ensureZelloChannelsForAgencyLocked creates the records an agency needs:
// for a new agency, that is its share-all mappings (and any mapping that
// already names it). Caller holds s.mu for writing.
func (s *Server) ensureZelloChannelsForAgencyLocked(agencyID string) {
	for _, b := range s.zelloBridges {
		maps := b.effectiveMappings()
		for i := range maps {
			m := &maps[i]
			if m.ZelloChannel == "" || !m.servesAgency(agencyID) {
				continue
			}
			key := channelKey(agencyID, m.MeshChannel)
			if _, ok := s.channels[key]; !ok {
				s.channels[key] = &Channel{ID: m.MeshChannel, Name: "Zello: " + m.ZelloChannel, Clients: make(map[string]*Client)}
			}
		}
	}
}

// pruneZelloTxLocked drops chosen agencies and accounts a mapping no longer
// reaches (an unshare, share-all off, an account gone), as pruneLMRTxLocked
// does for a bridge. Caller holds s.mu for writing.
func (s *Server) pruneZelloTxLocked(m *ZelloMapping) {
	if len(m.TxAgencies) == 0 && len(m.TxUsers) == 0 {
		return
	}
	reach := map[string]bool{}
	for _, a := range s.zelloMappingAgenciesLocked(m) {
		reach[a] = true
	}
	m.TxAgencies = filterStrings(m.TxAgencies, func(a string) bool { return reach[a] })
	m.TxUsers = filterStrings(m.TxUsers, func(k string) bool {
		u := s.users[k]
		return u != nil && reach[u.AgencyID]
	})
}

// --- the last gate into Zello -----------------------------------------------------

// zelloSendAllowedLocked is forwardMeshAudioToZello's own check, made for
// every frame whatever its caller already checked: the mapping must be on a
// Zello-block number, the sender must be allowed by its policy (a console
// only at agency level), and a guest only where the bridge allows guests.
// Caller holds s.mu (read is enough).
func (s *Server) zelloSendAllowedLocked(b *ZelloBridge, m *ZelloMapping, src *Client) (ok bool, acct, why string) {
	if !isZelloChannel(m.MeshChannel) {
		return false, "", "the mapping is not on a Zello channel number"
	}
	console := isConsoleAddr(src.Addr)
	if !console {
		acct = s.accountKeyLocked(src)
	}
	if !zelloRule(b, m).allows(src.AgencyID, acct) {
		return false, acct, "not allowed to transmit on this channel (" + txPolicyLabel(zelloPolicy(m)) + ")"
	}
	if !console && !b.AllowGuests && isGuestAccount(s.accountFor(src), src.AgencyID) {
		return false, acct, "guests may not transmit on this bridge"
	}
	return true, acct, ""
}

// --- dashboard view -----------------------------------------------------------------

// zelloTxView is one mapping's transmit settings as a dashboard shows them.
type zelloTxView struct {
	ZelloChannel string `json:"zello_channel"`
	MeshChannel  int    `json:"mesh_channel"`
	TxPolicy     string `json:"tx_policy"` // canonical: "none" when nothing is set
	ShareAll     bool   `json:"share_all"`
	TxSummary    string `json:"tx_summary,omitempty"`
	ImageID      string `json:"image_id"` // its own channel image (channel_images.go)
	// Owner (or server admin) only: what this caller may see and choose.
	TxAgencies []map[string]string `json:"tx_agencies,omitempty"`
	TxUsers    []map[string]string `json:"tx_users,omitempty"`
	TxReach    []map[string]string `json:"tx_reach,omitempty"`
	TxHidden   int                 `json:"tx_hidden,omitempty"`
}

// zelloTxViewLocked builds a mapping's view. owner: the caller may edit
// (the owner agency or a server admin); mine: the caller's agency (for its
// summary, and for which users it may see). Caller holds s.mu.
func (s *Server) zelloTxViewLocked(b *ZelloBridge, m *ZelloMapping, mine string, isSuper, owner bool) zelloTxView {
	v := zelloTxView{ZelloChannel: m.ZelloChannel, MeshChannel: m.MeshChannel, TxPolicy: zelloPolicy(m), ShareAll: m.ShareAll, ImageID: imageIDHex(m.Image)}
	if mine != "" {
		v.TxSummary = zelloRule(b, m).summary(mine, "channel")
	}
	if !owner {
		return v
	}
	name := func(id string) string {
		if a, ok := s.agencies[id]; ok && a.Name != "" {
			return a.Name
		}
		return id
	}
	visibleAgency, _ := s.txVisibilityLocked(isSuper, mine, m.listsAgency)
	v.TxAgencies, v.TxUsers, v.TxReach = []map[string]string{}, []map[string]string{}, []map[string]string{}
	for _, a := range s.zelloMappingAgenciesLocked(m) {
		if visibleAgency(a) {
			v.TxReach = append(v.TxReach, map[string]string{"id": a, "name": name(a)})
		}
	}
	for _, a := range m.TxAgencies {
		if visibleAgency(a) {
			v.TxAgencies = append(v.TxAgencies, map[string]string{"id": a, "name": name(a)})
		} else {
			v.TxHidden++
		}
	}
	for _, k := range m.TxUsers {
		u := s.users[k]
		if u == nil {
			continue
		}
		if isSuper || u.AgencyID == mine {
			v.TxUsers = append(v.TxUsers, map[string]string{
				"key": k, "username": u.Username, "name": u.Name, "agency_id": u.AgencyID, "agency_name": name(u.AgencyID)})
		} else {
			v.TxHidden++
		}
	}
	return v
}

// mappingsForView copies a bridge's mappings for an owner's page without the
// raw chosen lists (zelloTxView carries those, filtered). Caller holds s.mu.
func mappingsForView(b *ZelloBridge) []ZelloMapping {
	src := b.effectiveMappings()
	out := make([]ZelloMapping, len(src))
	for i := range src {
		out[i] = ZelloMapping{ZelloChannel: src[i].ZelloChannel, MeshChannel: src[i].MeshChannel,
			AgencyID: src[i].AgencyID, ExtraAgencies: src[i].ExtraAgencies,
			TxPolicy: zelloPolicy(&src[i]), ShareAll: src[i].ShareAll}
	}
	return out
}

// --- API ------------------------------------------------------------------------------
//
// PUT /api/my-agency/zello-bridges/{id}/transmit  (owner agency admin, or server admin)
// PUT /api/zello-bridges/{id}/transmit            (server admin)
//
//	{"zello_channel": "Ops", "tx_policy": "selected", "tx_agencies": ["fire"], "tx_users": ["fire:bob"], "share_all": false}
//
// zello_channel picks the mapping; the rest is optional and what is left out
// is kept. Only a server admin may turn share_all on; the owner may turn it
// off.

type zelloTxRequest struct {
	ZelloChannel string    `json:"zello_channel"`
	TxPolicy     *string   `json:"tx_policy"`
	TxAgencies   *[]string `json:"tx_agencies"`
	TxUsers      *[]string `json:"tx_users"`
	ShareAll     *bool     `json:"share_all"`
}

func (s *Server) handleZelloMappingTransmit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper := s.callerAgency(r)
	by := "server admin"
	if sess := s.getSession(r); sess != nil && sess.Username != "" {
		by = sess.Username
	}
	var req zelloTxRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil || req.ZelloChannel == "" {
		writeJSONError(w, http.StatusBadRequest, "zello_channel is required")
		return
	}

	var (
		added, removed []string
		channel        int
		bridgeName     string
		owner          string
		enabled        bool
		changes        []string
		resp           map[string]interface{}
	)
	code, msg := func() (int, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		b := s.zelloBridges[id]
		if b == nil {
			return http.StatusNotFound, "bridge not found"
		}
		if !b.ownedBy(mine) && !isSuper {
			return http.StatusForbidden, "only the owning agency can change who may transmit on this bridge"
		}
		maps := b.normalizeMappings() // written through m below
		var m *ZelloMapping
		for i := range maps {
			if maps[i].ZelloChannel == req.ZelloChannel {
				m = &maps[i]
				break
			}
		}
		if m == nil {
			return http.StatusNotFound, "that Zello channel is not mapped on this bridge"
		}

		policy := zelloPolicy(m)
		if req.TxPolicy != nil {
			policy = strings.TrimSpace(*req.TxPolicy)
			if !validZelloTxPolicy(policy) {
				return http.StatusBadRequest, "unknown transmit policy"
			}
		}
		if policy == txOwner && b.OwnerAgencyID == "" {
			return http.StatusBadRequest, "this bridge has no owning agency: choose the agencies that can transmit instead"
		}
		shareAll := m.ShareAll
		if req.ShareAll != nil {
			shareAll = *req.ShareAll
		}
		if shareAll && !m.ShareAll && !isSuper {
			return http.StatusForbidden, "only the server admin can share a channel with every agency"
		}
		if shareAll && policy == txEveryone {
			if m.ShareAll {
				return http.StatusBadRequest, "this channel is shared with every agency: choose who can transmit (it cannot be everyone), or turn off sharing with every agency first"
			}
			return http.StatusBadRequest, "choose who can transmit before sharing with every agency"
		}
		if shareAll && !m.ShareAll {
			// Every agency gets this channel number: nothing else may hold it.
			for _, ob := range s.zelloBridges {
				om := ob.effectiveMappings()
				for i := range om {
					if &om[i] != m && om[i].MeshChannel == m.MeshChannel {
						return http.StatusConflict, fmt.Sprintf("channel %d is also used by another Zello mapping; give one of them another number before sharing it with every agency", m.MeshChannel)
					}
				}
			}
		}

		reaches := func(a string) bool {
			if s.agencies[a] == nil {
				return false
			}
			return m.listsAgency(a) || (shareAll && shareAllReaches(a))
		}
		visibleAgency, visibleUser := s.txVisibilityLocked(isSuper, mine, m.listsAgency)
		agencies, users := m.TxAgencies, m.TxUsers
		if policy != txSelected {
			agencies, users = nil, nil
		} else {
			var msg string
			agencies, users, msg = s.resolveTxChoicesLocked(txChoices{
				reqAgencies: req.TxAgencies, reqUsers: req.TxUsers,
				curAgencies: m.TxAgencies, curUsers: m.TxUsers,
				reaches: reaches, visibleAgency: visibleAgency, visibleUser: visibleUser, what: "channel",
			})
			if msg != "" {
				return http.StatusBadRequest, msg
			}
		}

		if old := zelloPolicy(m); policy != old {
			changes = append(changes, "who can transmit: "+txPolicyLabel(old)+" -> "+txPolicyLabel(policy))
		}
		if policy == txSelected && (!sameStrings(agencies, m.TxAgencies) || !sameStrings(users, m.TxUsers)) {
			changes = append(changes, fmt.Sprintf("chosen: %d agencies, %d users", len(agencies), len(users)))
		}
		if shareAll != m.ShareAll {
			changes = append(changes, map[bool]string{true: "shared with every agency: ON", false: "shared with every agency: off"}[shareAll])
		}

		before := s.zelloMappingAgenciesLocked(m)
		m.TxPolicy, m.TxAgencies, m.TxUsers, m.ShareAll = policy, agencies, users, shareAll
		after := s.zelloMappingAgenciesLocked(m)
		added, removed = diffStrings(after, before), diffStrings(before, after)
		s.syncZelloChannelsLocked()
		channel, bridgeName, owner, enabled = m.MeshChannel, b.Name, b.OwnerAgencyID, b.Enabled
		v := s.zelloTxViewLocked(b, m, mine, isSuper, true)
		resp = map[string]interface{}{"status": "ok", "transmit": v}
		return 0, ""
	}()
	if code != 0 {
		writeJSONError(w, code, msg)
		return
	}

	if enabled && len(added) > 0 {
		pkt := SerializeChannelSwitch(&ChannelSwitchPacket{Channel: channel, ChannelName: req.ZelloChannel, Active: true})
		go func() {
			set := map[string]bool{}
			for _, a := range added {
				set[a] = true
			}
			s.mu.RLock()
			targets := s.clientAddrsInLocked(set)
			s.mu.RUnlock()
			for _, a := range targets {
				s.sendPacket(pkt, a)
			}
		}()
	}
	if len(removed) > 0 {
		go func() {
			for _, a := range removed {
				s.announceChannelRemoval(a, channel, req.ZelloChannel)
			}
		}()
	}
	if err := s.saveZelloBridges(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	if len(changes) > 0 {
		who := by
		if isSuper {
			who = by + " (server admin)"
		}
		detail := "Zello channel " + req.ZelloChannel + " (ch " + itoa(channel) + ", bridge " + bridgeName + "): " + strings.Join(changes, "; ")
		log.Printf("Zello: channel %q (ch %d): %s by %q", req.ZelloChannel, channel, strings.Join(changes, "; "), who)
		s.addActivity("zello_tx_policy", who, detail, owner)
	}
	json.NewEncoder(w).Encode(resp)
}

// clientAddrsInLocked: the addresses of every phone (not radio gateways) of
// the given agencies. Caller holds s.mu (read is enough).
func (s *Server) clientAddrsInLocked(agencies map[string]bool) []*net.UDPAddr {
	var out []*net.UDPAddr
	for _, c := range s.clients {
		if agencies[c.AgencyID] && c.Addr != nil && !s.isGatewayLogin(c) {
			out = append(out, c.Addr)
		}
	}
	return out
}
