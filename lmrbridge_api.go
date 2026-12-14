// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// HTTP API for LMR bridges (super_admin only), mirroring the mutual-aid
// endpoints: list, create, update agencies, toggle, delete.

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"

	"github.com/gorilla/mux"
)

// lmrBridgeView is the API shape: the stored bridge plus agency display names,
// so the dashboard can render chips without a second lookup.
type lmrBridgeView struct {
	*LMRBridge
	AgencyNames []string `json:"agency_names"`
	Online      bool     `json:"online"`
	// GatewayDisabled: its gateway login is disabled (identity.go): the
	// bridge is stopped whatever its own switch says.
	GatewayDisabled bool `json:"gateway_disabled,omitempty"`
	// Reach is every agency the bridge reaches (the explicit list, plus every
	// agency when shared with all), for the transmit pickers.
	Reach []map[string]string `json:"reach"`
	// Where the ATAK marker goes, per agency: its own TAK link and the
	// master TAK connection (lmr_atak.go).
	ATAKMarker []lmrAtakAgencyState `json:"atak_marker,omitempty"`
	ImageID    string               `json:"image_id"` // its own channel image (channel_images.go)
	// FeedsShared: the shared channel its radio is linked into, or nil
	// (lmr_shared_link.go).
	FeedsShared *lmrFeedsView `json:"feeds_shared,omitempty"`
	// GatewayOnShared: its gateway login is tuned to a shared channel, where
	// it hears nothing (lmr_shared_link.go).
	GatewayOnShared *lmrGwOnSharedView `json:"gateway_on_shared,omitempty"`
}

// handleGetLMRBridges returns every bridge, newest config first.
func (s *Server) handleGetLMRBridges(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	s.mu.RLock()
	out := make([]lmrBridgeView, 0, len(s.lmrBridges))
	for _, b := range s.lmrBridges {
		names := make([]string, 0, len(b.Agencies))
		for _, aid := range b.Agencies {
			if a, ok := s.agencies[aid]; ok && a.Name != "" {
				names = append(names, a.Name)
			} else {
				names = append(names, aid)
			}
		}
		// The gateway is "online" when its account has a live client record.
		online := false
		if owner := b.ownerAgency(); owner != "" {
			if _, ok := s.clients[userKey(owner, b.Username)]; ok {
				online = true
			}
		}
		name := func(id string) string {
			if a, ok := s.agencies[id]; ok && a.Name != "" {
				return a.Name
			}
			return id
		}
		v := lmrBridgeView{LMRBridge: b, AgencyNames: names, Online: online, Reach: []map[string]string{}, ImageID: imageIDHex(b.Image),
			FeedsShared: s.radioFeedsLocked(b, ""), GatewayOnShared: s.gatewayOnSharedLocked(b)}
		if u := s.users[userKey(b.ownerAgency(), b.Username)]; u != nil && u.Disabled != nil {
			v.GatewayDisabled = true
		}
		reach := s.lmrBridgeAgenciesLocked(b)
		for _, a := range reach {
			v.Reach = append(v.Reach, map[string]string{"id": a, "name": name(a)})
		}
		if b.ShowInATAK {
			// Every agency the marker goes to: listed, or all (share-all).
			for _, a := range reach {
				v.ATAKMarker = append(v.ATAKMarker, lmrAtakAgencyState{AgencyID: a, Name: name(a)})
			}
		}
		out = append(out, v)
	}
	s.mu.RUnlock()

	// TAK link states are read after s.mu is released (lmr_atak.go locking).
	for i := range out {
		for j := range out[i].ATAKMarker {
			name := out[i].ATAKMarker[j].Name
			out[i].ATAKMarker[j] = s.lmrAtakDelivery(out[i].ATAKMarker[j].AgencyID)
			out[i].ATAKMarker[j].Name = name
		}
	}

	json.NewEncoder(w).Encode(out)
}

// handleCreateLMRBridge provisions a bridge: allocates a channel from the LMR
// block, creates the gateway user account, and announces the channel.
// validateLMRBridgeNames checks the names of a new or edited bridge with the
// rules used for every other account and display name (web_security.go):
// the gateway account's login name, the bridge name and the channel name are
// shown to other users and written to logs and files. Empty name fields are
// allowed (a default is used).
func validateLMRBridgeNames(username *string, name, channelName *string) error {
	if username != nil {
		if err := validateNewAccountName(*username); err != nil {
			return err
		}
	}
	if name != nil {
		if err := validateDisplayName("bridge name", *name); err != nil {
			return err
		}
	}
	if channelName != nil {
		if err := validateDisplayName("channel name", *channelName); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) handleCreateLMRBridge(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Name        string   `json:"name"`
		Username    string   `json:"username"`
		Password    string   `json:"password"`
		Agencies    []string `json:"agencies"`
		ChannelName string   `json:"channel_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}

	if req.Username == "" || req.Password == "" {
		writeJSONError(w, http.StatusBadRequest, "gateway username and password are required")
		return
	}
	if err := validateNewPassword(req.Password); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateLMRBridgeNames(&req.Username, &req.Name, &req.ChannelName); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// One agency is enough here (unlike mutual aid, which patches agencies to
	// each other): a bridge with a single agency is a plain radio link.
	if len(req.Agencies) < 1 {
		writeJSONError(w, http.StatusBadRequest, "at least one agency is required")
		return
	}
	seen := map[string]bool{}
	for _, a := range req.Agencies {
		if seen[a] {
			writeJSONError(w, http.StatusBadRequest, "duplicate agency in list")
			return
		}
		seen[a] = true
	}

	channelName := req.ChannelName
	if channelName == "" {
		channelName = DefaultLMRChannelName
	}

	session := s.getSession(r)
	createdBy := ""
	if session != nil {
		createdBy = session.Username
	}

	s.mu.Lock()
	for _, aid := range req.Agencies {
		if _, ok := s.agencies[aid]; !ok {
			s.mu.Unlock()
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("agency %s not found", aid))
			return
		}
	}
	// Scoped to the owning agency: gateway accounts are per-agency, so another
	// agency using this name is not a conflict.
	if s.lmrBridgeByUsername(req.Agencies[0], req.Username) != nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict,
			"a bridge in this agency already uses that gateway username")
		return
	}
	// A gateway account can outlive its bridge if an earlier delete failed
	// part-way. Say which it is, rather than letting AddUser fail later with a
	// message about users that does not mention bridges.
	if s.accountNameTakenLocked(req.Agencies[0], req.Username, "") { // any letter case
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict,
			"an account named \""+req.Username+"\" already exists in this agency — "+
				"pick another gateway username, or remove that user first")
		return
	}
	channel := s.pickLMRChannel()
	if channel == 0 {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict,
			s.lmrNoChannelError())
		return
	}

	b := &LMRBridge{
		ID:   newLMRBridgeID(),
		Name: req.Name,
		// A super_admin bridge is owned by the first agency it serves — the
		// same agency its gateway account is created under.
		OwnerAgencyID: req.Agencies[0],
		Username:      req.Username,
		Agencies:      req.Agencies,
		Channel:       channel,
		ChannelName:   channelName,
		Enabled:       true,
		CreatedAt:     nowRFC3339(),
		CreatedBy:     createdBy,
	}
	// The agencies it is created with reach it from its creation
	// (lmr_history.go).
	syncLMRGrantsLocked(b, b.CreatedAt)
	for _, aid := range b.Agencies {
		s.ensureLMRChannel(aid, channel, b.displayName())
	}
	s.lmrBridges[b.ID] = b
	owner := b.ownerAgency()
	s.mu.Unlock()

	// The gateway account is a normal PTT user, so the normal (encrypted)
	// sign-in works with no special case.
	if _, err := s.AddUser(req.Username, "LMR Gateway: "+b.displayName(), req.Password, owner, "user"); err != nil {
		// Roll the bridge back so a failed account doesn't leave a dead row.
		s.mu.Lock()
		delete(s.lmrBridges, b.ID)
		s.mu.Unlock()
		s.lmrGatewaysChanged(owner)
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("failed to create gateway user: %s", err.Error()))
		return
	}
	if err := s.saveUsersUnlocked(); err != nil {
		log.Printf("LMR: failed to save users after creating gateway account: %v", err)
	}

	go s.notifyLMRChannel(b.Agencies, b.Channel, b.displayName(), true)
	s.lmrGatewaysChanged(owner) // its login is a gateway now: not in the roster (roster2.go)

	if err := s.saveLMRBridges(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save: %s", err.Error()))
		return
	}

	log.Printf("LMR: created bridge %s user=%q by %q", describeLMRBridge(b), b.Username, createdBy)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok", "id": b.ID, "channel": b.Channel,
	})
}

// handleUpdateLMRBridge changes a bridge's agency set and/or display name.
// Agencies removed from the set have the channel withdrawn; agencies added get
// it announced.
func (s *Server) handleUpdateLMRBridge(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]

	var req struct {
		Name        *string   `json:"name"`
		ChannelName *string   `json:"channel_name"`
		Agencies    *[]string `json:"agencies"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if err := validateLMRBridgeNames(nil, req.Name, req.ChannelName); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	b, ok := s.lmrBridges[id]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "bridge not found")
		return
	}

	// Reach, not just the list: a share-all bridge reaches more than it lists.
	oldAgencies := s.lmrBridgeAgenciesLocked(b)
	oldName := b.displayName()

	if req.Name != nil {
		b.Name = *req.Name
	}
	if req.ChannelName != nil {
		b.ChannelName = *req.ChannelName
	}
	if req.Agencies != nil {
		if len(*req.Agencies) < 1 {
			s.mu.Unlock()
			writeJSONError(w, http.StatusBadRequest, "at least one agency is required")
			return
		}
		seen := map[string]bool{}
		for _, a := range *req.Agencies {
			if seen[a] {
				s.mu.Unlock()
				writeJSONError(w, http.StatusBadRequest, "duplicate agency in list")
				return
			}
			seen[a] = true
			if _, ok := s.agencies[a]; !ok {
				s.mu.Unlock()
				writeJSONError(w, http.StatusNotFound, fmt.Sprintf("agency %s not found", a))
				return
			}
		}
		b.Agencies = *req.Agencies
		// An agency added gets its grant time now, one removed loses it
		// (lmr_history.go).
		syncLMRGrantsLocked(b, nowRFC3339())
		for _, aid := range b.Agencies {
			s.ensureLMRChannel(aid, b.Channel, b.displayName())
		}
	}

	newAgencies := s.lmrBridgeAgenciesLocked(b)
	// An agency taken off the bridge loses its transmit grants with it, and
	// its channel record, as an unshare does.
	s.pruneLMRTxLocked(b)
	for _, a := range diffStrings(oldAgencies, newAgencies) {
		if a != b.ownerAgency() { // the gateway's own channel record stays
			delete(s.channels, channelKey(a, b.Channel))
		}
	}
	channel := b.Channel
	newName := b.displayName()
	enabled := b.Enabled
	s.mu.Unlock()

	// Withdraw from agencies that were dropped.
	nowSet := map[string]bool{}
	for _, a := range newAgencies {
		nowSet[a] = true
	}
	var removed []string
	for _, a := range oldAgencies {
		if !nowSet[a] {
			removed = append(removed, a)
		}
	}
	if len(removed) > 0 {
		go s.notifyLMRChannel(removed, channel, oldName, false)
	}
	if enabled {
		go s.notifyLMRChannel(newAgencies, channel, newName, true)
	}
	s.lmrMarkersChanged() // ATAK marker follows the bridge (lmr_atak.go)

	if err := s.saveLMRBridges(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save: %s", err.Error()))
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleToggleLMRBridge enables/disables a bridge, announcing or withdrawing
// its channel accordingly.
func (s *Server) handleToggleLMRBridge(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]

	s.mu.Lock()
	b, ok := s.lmrBridges[id]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "bridge not found")
		return
	}
	b.Enabled = !b.Enabled
	enabled := b.Enabled
	agencies := s.lmrBridgeAgenciesLocked(b)
	channel, name := b.Channel, b.displayName()
	s.refreshPausedGateways()
	s.noteRadioLinkPauseLocked(b, enabled, "server admin")
	s.mu.Unlock()

	go s.notifyLMRChannel(agencies, channel, name, enabled)
	s.lmrMarkersChanged() // ATAK marker follows the bridge (lmr_atak.go)

	if err := s.saveLMRBridges(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save: %s", err.Error()))
		return
	}
	log.Printf("LMR: bridge %s enabled=%v", id, enabled)
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "enabled": enabled})
}

// handleDeleteLMRBridge removes a bridge, withdraws its channel, and deletes
// the gateway account it owns.
func (s *Server) handleDeleteLMRBridge(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]

	s.mu.Lock()
	b, ok := s.lmrBridges[id]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "bridge not found")
		return
	}
	agencies := s.lmrBridgeAgenciesLocked(b)
	channel, name := b.Channel, b.displayName()
	username, owner := b.Username, b.ownerAgency()
	delete(s.lmrBridges, id)
	// Drop the agency-scoped channel records this bridge created.
	for _, a := range agencies {
		delete(s.channels, channelKey(a, channel))
	}

	// Tear the gateway account down the way a guest event does: remove the
	// account, revoke any enrollment tokens issued for it, and kick the session
	// if the gateway is connected. Leaving any of these behind would let a
	// deleted bridge's gateway keep talking or re-enrol.
	var kickAddrs []*net.UDPAddr
	var kickKeys []string
	if owner != "" && username != "" {
		delete(s.users, userKey(owner, username))
		for tok, et := range s.enrollmentTokens {
			if et.Username == username && et.AgencyID == owner {
				delete(s.enrollmentTokens, tok)
			}
		}
		ck := userKey(owner, username)
		if c, ok := s.clients[ck]; ok {
			kickAddrs = append(kickAddrs, c.Addr)
			kickKeys = append(kickKeys, ck)
		}
	}
	// Guests the gateway login invited go with it (identity.go).
	guestKicks, _ := s.removeOrphanGuestsLocked()
	// A shared channel it fed loses its radio link (lmr_shared_link.go).
	if s.dirByBridge[id] != nil {
		if err := s.saveDirChannelsLocked(); err != nil {
			log.Printf("Shared channels: failed to save after deleting LMR bridge %s: %v", id, err)
		}
	}
	s.mu.Unlock()
	s.finishSessionKicks(guestKicks, "Your account was removed")

	for i, addr := range kickAddrs {
		resp := SerializeAuthResponse(&AuthResponsePacket{
			Success: false,
			Revoked: true,
			Message: "LMR bridge removed",
		})
		s.sendPacket(resp, addr)
		s.mu.Lock()
		s.dropClientLocked(kickKeys[i])
		delete(s.authenticatedAddrs, addr.String())
		s.authMirror.Delete(addr.String())
		delete(s.authAccounts, addr.String())
		s.mu.Unlock()
	}

	s.lmrGatewaysChanged(owner) // its login is no longer a gateway (roster2.go)
	go s.notifyLMRChannel(agencies, channel, name, false)
	s.lmrMarkersChanged() // ATAK marker follows the bridge (lmr_atak.go)

	if err := s.saveUsersUnlocked(); err != nil {
		log.Printf("LMR: failed to save users after deleting gateway account: %v", err)
	}
	if err := s.saveLMRBridges(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save: %s", err.Error()))
		return
	}
	log.Printf("LMR: deleted bridge %s (ch %d, user %q)", id, channel, username)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// writeJSONError keeps the handlers above terse.
func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	b, _ := json.Marshal(map[string]string{"error": msg})
	w.Write(b)
}

// writeErrorBody writes {"error": msg} (status already written), JSON-encoded:
// an error text with a quote in it used to make the reply invalid JSON.
func writeErrorBody(w http.ResponseWriter, msg string) {
	b, _ := json.Marshal(map[string]string{"error": msg})
	w.Write(b)
}
