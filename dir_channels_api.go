// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Dashboard API for shared ("directory") channels (dir_channels.go).
//
// The same handlers serve two route sets:
//
//	/api/dir-channels...             server admin: every channel
//	/api/my-agency/dir-channels...   agency admin: its own channels, and read
//	                                 only the ones that reach it
//
// An agency admin creates and manages channels its agency owns and shares
// them like a bridge (listed or discoverable agencies); only the server admin
// turns "share with every agency" on. Every change writes an activity entry.

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"

	"github.com/gorilla/mux"
)

// dirView is one channel as the dashboard shows it.
type dirView struct {
	ID          string              `json:"id"`
	Number      int                 `json:"number"`
	Name        string              `json:"name"`
	Area        string              `json:"area"`
	Service     string              `json:"service"`
	Enabled     bool                `json:"enabled"`
	OwnerID     string              `json:"owner_agency_id"`
	FormerOwner string              `json:"former_owner,omitempty"` // owner agency deleted: ownerless
	OwnerName   string              `json:"owner_name"`
	Access      string              `json:"access"`   // "owner" | "shared"
	ImageID     string              `json:"image_id"` // its own channel image (channel_images.go)
	ShareAll    bool                `json:"share_all"`
	AllowGuests bool                `json:"allow_guests"`
	TxPolicy    string              `json:"tx_policy"` // canonical; "none" when nothing is set
	TxSummary   string              `json:"tx_summary,omitempty"`
	Duplicate   bool                `json:"duplicate,omitempty"` // another channel has the same name and area
	CreatedAt   string              `json:"created_at,omitempty"`
	CreatedBy   string              `json:"created_by,omitempty"`
	Agencies    []map[string]string `json:"agencies,omitempty"` // owner: the explicit list (without itself)
	TxAgencies  []map[string]string `json:"tx_agencies,omitempty"`
	TxUsers     []map[string]string `json:"tx_users,omitempty"`
	TxReach     []map[string]string `json:"tx_reach,omitempty"`
	TxHidden    int                 `json:"tx_hidden,omitempty"`

	// Map marker (dir_markers.go), owners only: a channel merely shared
	// with the caller gets no position beyond what the catalog gives.
	ShowOnMap bool                `json:"show_on_map,omitempty"`
	Lat       *float64            `json:"lat,omitempty"`
	Lon       *float64            `json:"lon,omitempty"`
	MapBy     string              `json:"map_by,omitempty"`
	MapState  string              `json:"map_state,omitempty"`  // "off", "disabled", "mode", "capped" or "on"
	MapMarker *lmrAtakAgencyState `json:"map_marker,omitempty"` // agency admin: its own TAK link
	MapCounts map[string]int      `json:"map_counts,omitempty"` // server admin: agencies by where their copy goes

	// Radio link (lmr_shared_link.go). Every agency that sees the channel:
	// whether a radio is behind it and whether talking there can reach it.
	// The owner and the server admin also get the link and the bridges it
	// may pick.
	RadioLinked  bool             `json:"radio_linked,omitempty"`
	RadioTx      bool             `json:"radio_tx,omitempty"`
	Radio        *dirRadioView    `json:"radio,omitempty"`
	RadioChoices []dirRadioChoice `json:"radio_choices,omitempty"`

	mapListed   []string
	mapShareAll bool
}

func (s *Server) dirAgencyName(id string) string {
	if a := s.agencies[id]; a != nil && a.Name != "" {
		return a.Name
	}
	return id
}

// dirViewLocked builds a view for the caller. Caller holds s.mu.
func (s *Server) dirViewLocked(d *DirChannel, mine string, isSuper bool, dup map[string]int) dirView {
	owner := isSuper || d.OwnerAgencyID == mine
	v := dirView{ID: d.ID, Number: d.Number, Name: d.Name, Area: d.Area, Service: d.Service, Enabled: d.Enabled, ImageID: imageIDHex(d.Image),
		OwnerID: d.OwnerAgencyID, OwnerName: s.dirAgencyName(d.OwnerAgencyID), FormerOwner: d.FormerOwner, Access: "shared",
		ShareAll: d.ShareAll, AllowGuests: d.AllowGuests, TxPolicy: dirPolicy(d), Duplicate: dup[dirNameKey(d.Name, d.Area)] > 1}
	if mine != "" {
		v.TxSummary = d.txRule().summary(mine, "channel")
	}
	s.fillRadioLocked(&v, d, owner, mine)
	if !owner {
		return v
	}
	v.Access = "owner"
	v.CreatedAt, v.CreatedBy = d.CreatedAt, d.CreatedBy
	visibleAgency, _ := s.txVisibilityLocked(isSuper, mine, d.listsAgency)
	v.Agencies, v.TxAgencies, v.TxUsers, v.TxReach = []map[string]string{}, []map[string]string{}, []map[string]string{}, []map[string]string{}
	for _, a := range d.Agencies {
		if a != d.OwnerAgencyID {
			v.Agencies = append(v.Agencies, map[string]string{"id": a, "name": s.dirAgencyName(a)})
		}
	}
	for _, a := range s.dirAgenciesLocked(d) {
		if visibleAgency(a) {
			v.TxReach = append(v.TxReach, map[string]string{"id": a, "name": s.dirAgencyName(a)})
		}
	}
	for _, a := range d.TxAgencies {
		if visibleAgency(a) {
			v.TxAgencies = append(v.TxAgencies, map[string]string{"id": a, "name": s.dirAgencyName(a)})
		} else {
			v.TxHidden++
		}
	}
	for _, k := range d.TxUsers {
		u := s.users[k]
		if u == nil {
			continue
		}
		if isSuper || u.AgencyID == mine {
			v.TxUsers = append(v.TxUsers, map[string]string{"key": k, "username": u.Username, "name": u.Name,
				"agency_id": u.AgencyID, "agency_name": s.dirAgencyName(u.AgencyID)})
		} else {
			v.TxHidden++
		}
	}
	return v
}

func (s *Server) dirDupCountsLocked() map[string]int {
	dup := map[string]int{}
	for _, d := range s.dirChannels {
		dup[dirNameKey(d.Name, d.Area)]++
	}
	return dup
}

// handleGetDirChannels: the server admin gets every channel; an agency admin
// its own and (read only) the ones that reach it.
func (s *Server) handleGetDirChannels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	mine, isSuper := s.callerAgency(r)
	if strings.HasPrefix(r.URL.Path, "/api/my-agency/") && !isSuper && mine == "" {
		writeJSONError(w, http.StatusForbidden, "no agency for this account")
		return
	}
	s.mu.RLock()
	dup := s.dirDupCountsLocked()
	pl := s.dirMapPlanLocked()
	out := make([]dirView, 0)
	for _, d := range s.dirChannels {
		if isSuper || d.OwnerAgencyID == mine || (d.Enabled && d.servesAgency(mine)) {
			v := s.dirViewLocked(d, mine, isSuper, dup)
			v.fillMap(d, pl)
			out = append(out, v)
		}
	}
	s.mu.RUnlock()
	s.dirMapDeliveryFill(out, mine, isSuper) // takes TAK locks: after s.mu
	sort.Slice(out, func(i, j int) bool {
		ki := strings.ToLower(out[i].Area) + "\x00" + strings.ToLower(out[i].Name) + "\x00" + out[i].ID
		kj := strings.ToLower(out[j].Area) + "\x00" + strings.ToLower(out[j].Name) + "\x00" + out[j].ID
		return ki < kj
	})
	json.NewEncoder(w).Encode(out)
}

// dirCreateSpec is what one create (or each line of a bulk create) asks for.
type dirCreateSpec struct {
	Name, Area, Service, Owner string
	ShareAll, AllowGuests      bool
	TxPolicy                   string
	Agencies                   []string // extra explicit agencies (server admin)
}

// createDirLocked validates and creates one channel. Returns a message for a
// 400/403/409 when it cannot. Caller holds s.mu for writing.
func (s *Server) createDirLocked(sp dirCreateSpec, isSuper bool, by string) (*DirChannel, int, string) {
	s.dirInitLocked()
	if err := validDirName(sp.Name); err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}
	if err := dirAreaOK(sp.Area); err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}
	if !validDirService(sp.Service) {
		return nil, http.StatusBadRequest, "unknown service"
	}
	if s.agencies[sp.Owner] == nil {
		return nil, http.StatusBadRequest, "owner agency not found"
	}
	if sp.ShareAll && !isSuper {
		return nil, http.StatusForbidden, "only the server admin can share a channel with every agency"
	}
	policy := sp.TxPolicy
	if policy == "" {
		policy = txNone
	}
	if !validZelloTxPolicy(policy) || policy == txSelected {
		// "selected" needs choices: set it afterwards with the transmit call.
		return nil, http.StatusBadRequest, "who can talk must be everyone, owner or none when creating (choose agencies and users afterwards)"
	}
	agencies := []string{sp.Owner}
	for _, a := range dedupeNonEmpty(sp.Agencies) {
		if a == sp.Owner {
			continue
		}
		if !isSuper || s.agencies[a] == nil {
			return nil, http.StatusBadRequest, fmt.Sprintf("agency %q not found", a)
		}
		agencies = append(agencies, a)
	}
	if len(s.dirChannels) >= dirMaxChannels {
		return nil, http.StatusConflict, fmt.Sprintf("the shared channel limit (%d) is reached", dirMaxChannels)
	}
	if !isSuper {
		// An agency admin cannot use up the server's block for everyone.
		owned := 0
		for _, d := range s.dirChannels {
			if d.OwnerAgencyID == sp.Owner {
				owned++
			}
		}
		if owned >= s.dirPerAgencyCap() {
			return nil, http.StatusConflict, fmt.Sprintf("your agency already owns %d shared channels, the most an agency may own (ask the server admin)", owned)
		}
	}
	n := s.pickDirNumberLocked()
	if n == 0 {
		return nil, http.StatusConflict, fmt.Sprintf("no free shared channel number (block %d-%d is used up)", DirChannelMin, DirChannelMax)
	}
	d := &DirChannel{ID: newDirChannelID(), Number: n, Name: sp.Name, OwnerAgencyID: sp.Owner, Area: sp.Area,
		Service: sp.Service, Enabled: true, CreatedAt: dirStamp(), CreatedBy: by, Agencies: agencies,
		ShareAll: sp.ShareAll, TxPolicy: policy, AllowGuests: sp.AllowGuests}
	for s.dirChannels[d.ID] != nil {
		d.ID = newDirChannelID()
	}
	s.dirChannels[d.ID] = d
	s.dirByNumber[n] = d
	return d, 0, ""
}

type dirCreateRequest struct {
	Name        string   `json:"name"`
	Area        string   `json:"area"`
	Service     string   `json:"service"`
	Owner       string   `json:"owner_agency_id"` // server admin; an agency admin always owns what it creates
	ShareAll    bool     `json:"share_all"`
	AllowGuests bool     `json:"allow_guests"`
	TxPolicy    string   `json:"tx_policy"`
	Agencies    []string `json:"agencies"`
	Lines       string   `json:"lines"` // bulk: one "name" or "name, area" per line
}

func dirCaller(r *http.Request, s *Server) (mine string, isSuper bool, by string) {
	mine, isSuper = s.callerAgency(r)
	by = "server admin"
	if sess := s.getSession(r); sess != nil && sess.Username != "" {
		by = sess.Username
	}
	if isSuper {
		by += " (server admin)"
	}
	return
}

// handleCreateDirChannel creates one channel.
func (s *Server) handleCreateDirChannel(w http.ResponseWriter, r *http.Request) {
	s.createDirChannels(w, r, false)
}

// handleBulkCreateDirChannels creates one channel per line of "lines", all
// with the same owner, service, sharing and talk settings.
func (s *Server) handleBulkCreateDirChannels(w http.ResponseWriter, r *http.Request) {
	s.createDirChannels(w, r, true)
}

const dirBulkMax = 1000

func (s *Server) createDirChannels(w http.ResponseWriter, r *http.Request, bulk bool) {
	w.Header().Set("Content-Type", "application/json")
	mine, isSuper, by := dirCaller(r, s)
	var req dirCreateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	owner := mine
	if isSuper && req.Owner != "" {
		owner = req.Owner
	}
	if owner == "" {
		writeJSONError(w, http.StatusBadRequest, "choose the owning agency")
		return
	}
	type line struct{ name, area string }
	var lines []line
	if bulk {
		for _, raw := range strings.Split(strings.ReplaceAll(req.Lines, "\r", ""), "\n") {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			name, area, _ := strings.Cut(raw, ",")
			lines = append(lines, line{strings.TrimSpace(name), strings.TrimSpace(area)})
		}
		if len(lines) == 0 {
			writeJSONError(w, http.StatusBadRequest, "paste at least one channel name")
			return
		}
		max := dirBulkMax
		if !isSuper {
			max = dirAgencyBulkMax
		}
		if len(lines) > max {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("at most %d channels at a time", max))
			return
		}
	} else {
		lines = []line{{strings.TrimSpace(req.Name), strings.TrimSpace(req.Area)}}
	}

	s.mu.Lock()
	// All or nothing: every line is checked before any is created (a
	// refused bulk create also gives back retired numbers it took).
	retiredBefore := append([]dirRetired(nil), s.dirRetired...)
	var created []*DirChannel
	for i, ln := range lines {
		d, code, msg := s.createDirLocked(dirCreateSpec{Name: ln.name, Area: ln.area, Service: req.Service, Owner: owner,
			ShareAll: req.ShareAll, AllowGuests: req.AllowGuests, TxPolicy: req.TxPolicy, Agencies: req.Agencies}, isSuper, by)
		if d == nil {
			for _, c := range created {
				delete(s.dirChannels, c.ID)
				delete(s.dirByNumber, c.Number)
			}
			s.dirRetired = retiredBefore
			s.mu.Unlock()
			if bulk {
				msg = fmt.Sprintf("line %d: %s", i+1, msg)
			}
			writeJSONError(w, code, msg)
			return
		}
		created = append(created, d)
	}
	dup := s.dirDupCountsLocked()
	views := make([]dirView, 0, len(created))
	dups := 0
	for _, d := range created {
		v := s.dirViewLocked(d, mine, isSuper, dup)
		if v.Duplicate {
			dups++
		}
		views = append(views, v)
	}
	err := s.saveDirChannelsLocked()
	s.mu.Unlock()
	s.catalogTouch()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	detail := fmt.Sprintf("Created %d shared channel(s) owned by %s: %s", len(created), owner, dirNames(created))
	log.Printf("Shared channels: %s (by %q)", detail, by)
	s.addActivity("dir_channel_created", by, detail, owner)
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "channels": views, "duplicates": dups})
}

func dirNames(list []*DirChannel) string {
	var names []string
	for i, d := range list {
		if i == 10 {
			names = append(names, fmt.Sprintf("and %d more", len(list)-10))
			break
		}
		names = append(names, fmt.Sprintf("%s (%d)", d.Name, d.Number))
	}
	return strings.Join(names, ", ")
}

// dirForCallerLocked finds the channel and checks the caller may change it.
func (s *Server) dirForCallerLocked(id, mine string, isSuper bool) (*DirChannel, int, string) {
	d := s.dirChannels[id]
	if d == nil {
		return nil, http.StatusNotFound, "channel not found"
	}
	if !isSuper && d.OwnerAgencyID != mine {
		return nil, http.StatusForbidden, "only the owning agency can change this channel"
	}
	return d, 0, ""
}

// handleUpdateDirChannel changes name, area, service, enabled, guests.
func (s *Server) handleUpdateDirChannel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper, by := dirCaller(r, s)
	var req struct {
		Name        *string `json:"name"`
		Area        *string `json:"area"`
		Service     *string `json:"service"`
		Enabled     *bool   `json:"enabled"`
		AllowGuests *bool   `json:"allow_guests"`
		Owner       *string `json:"owner_agency_id"` // server admin: reassign (an ownerless channel, say)
		// Letting guests talk lets them key a linked radio with transmit
		// on (radio_keyers.go): confirmed first.
		ConfirmRadio       bool `json:"confirm_radio"`
		ConfirmEveryAgency bool `json:"confirm_every_agency"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	s.mu.Lock()
	d, code, msg := s.dirForCallerLocked(id, mine, isSuper)
	if d == nil {
		s.mu.Unlock()
		writeJSONError(w, code, msg)
		return
	}
	before := s.radioKeyersLocked(d)
	if req.AllowGuests != nil && *req.AllowGuests && !d.AllowGuests {
		nd := *d
		nd.AllowGuests = true
		if ask := s.radioWidenCheckLocked(before, &nd, req.ConfirmRadio, req.ConfirmEveryAgency); ask != nil {
			s.mu.Unlock()
			writeRadioConfirm(w, ask)
			return
		}
	}
	var changes []string
	if req.Owner != nil && *req.Owner != d.OwnerAgencyID {
		if !isSuper {
			s.mu.Unlock()
			writeJSONError(w, http.StatusForbidden, "only the server admin can give a channel to another agency")
			return
		}
		if s.agencies[*req.Owner] == nil {
			s.mu.Unlock()
			writeJSONError(w, http.StatusBadRequest, "owner agency not found")
			return
		}
		changes = append(changes, fmt.Sprintf("owner %q -> %q", nonEmpty(d.OwnerAgencyID, d.FormerOwner+" (deleted)"), *req.Owner))
		d.OwnerAgencyID, d.FormerOwner = *req.Owner, ""
		if !d.listsAgency(d.OwnerAgencyID) {
			d.Agencies = append(d.Agencies, d.OwnerAgencyID)
		}
	}
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if err := validDirName(n); err != nil {
			s.mu.Unlock()
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if n != d.Name {
			changes = append(changes, fmt.Sprintf("name %q -> %q", d.Name, n))
			d.Name = n
			for a := range d.recAgencies {
				if c := s.channels[channelKey(a, d.Number)]; c != nil {
					c.Name = n
				}
			}
		}
	}
	if req.Area != nil {
		a := strings.TrimSpace(*req.Area)
		if err := dirAreaOK(a); err != nil {
			s.mu.Unlock()
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if a != d.Area {
			changes = append(changes, fmt.Sprintf("area %q -> %q", d.Area, a))
			d.Area = a
		}
	}
	if req.Service != nil {
		if !validDirService(*req.Service) {
			s.mu.Unlock()
			writeJSONError(w, http.StatusBadRequest, "unknown service")
			return
		}
		if *req.Service != d.Service {
			changes = append(changes, fmt.Sprintf("service %q -> %q", d.Service, *req.Service))
			d.Service = *req.Service
		}
	}
	if req.AllowGuests != nil && *req.AllowGuests != d.AllowGuests {
		d.AllowGuests = *req.AllowGuests
		changes = append(changes, map[bool]string{true: "guests may talk", false: "guests listen only"}[d.AllowGuests])
	}
	var withdrawn []dirWithdrawal
	if req.Enabled != nil && *req.Enabled != d.Enabled {
		if *req.Enabled && d.OwnerAgencyID == "" {
			s.mu.Unlock()
			writeJSONError(w, http.StatusBadRequest, "give the channel an owning agency before enabling it")
			return
		}
		d.Enabled = *req.Enabled
		changes = append(changes, map[bool]string{true: "enabled", false: "disabled"}[d.Enabled])
		if !d.Enabled {
			withdrawn = s.withdrawDirLocked(d, false)
		}
	}
	err := s.saveDirChannelsLocked() // validates the link (an owner change drops it)
	s.noteRadioKeyersLocked(d, before, by)
	dup := s.dirDupCountsLocked()
	v := s.dirViewLocked(d, mine, isSuper, dup)
	owner := d.OwnerAgencyID
	s.mu.Unlock()
	s.sendDirWithdrawals(withdrawn)
	s.catalogTouch()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	if len(changes) > 0 {
		detail := fmt.Sprintf("Shared channel %s (%d): %s", v.Name, v.Number, strings.Join(changes, "; "))
		log.Printf("Shared channels: %s (by %q)", detail, by)
		s.addActivity("dir_channel_changed", by, detail, owner)
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "channel": v})
}

// handleDeleteDirChannel deletes a channel. Its number is retired for good.
func (s *Server) handleDeleteDirChannel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper, by := dirCaller(r, s)
	s.mu.Lock()
	d, code, msg := s.dirForCallerLocked(id, mine, isSuper)
	if d == nil {
		s.mu.Unlock()
		writeJSONError(w, code, msg)
		return
	}
	withdrawn := s.withdrawDirLocked(d, true)
	delete(s.dirChannels, d.ID)
	delete(s.dirByNumber, d.Number)
	s.dirRetired = append(s.dirRetired, dirRetired{ID: d.ID, Number: d.Number, Name: d.Name, DeletedAt: dirStamp()})
	err := s.saveDirChannelsLocked()
	s.mu.Unlock()
	s.sendDirWithdrawals(withdrawn)
	s.catalogTouch()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	detail := fmt.Sprintf("Deleted shared channel %s (%d)", d.Name, d.Number)
	log.Printf("Shared channels: %s (by %q)", detail, by)
	s.addActivity("dir_channel_deleted", by, detail, d.OwnerAgencyID)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleShareDirChannel grants an agency USE of a channel the caller owns.
func (s *Server) handleShareDirChannel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper, by := dirCaller(r, s)
	var req struct {
		AgencyID string `json:"agency_id"`
		// A linked radio with transmit on (radio_keyers.go): an agency that
		// may then talk here may key it too, so that is confirmed first.
		ConfirmRadio       bool `json:"confirm_radio"`
		ConfirmEveryAgency bool `json:"confirm_every_agency"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.AgencyID == "" {
		writeJSONError(w, http.StatusBadRequest, "agency_id is required")
		return
	}
	var ask *radioConfirm
	code, msg := func() (int, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		d, code, msg := s.dirForCallerLocked(id, mine, isSuper)
		if d == nil {
			return code, msg
		}
		if d.listsAgency(req.AgencyID) {
			return http.StatusConflict, "that agency already has access"
		}
		target := s.agencies[req.AgencyID]
		if target == nil || (!isSuper && !target.Discoverable) {
			return http.StatusNotFound, "agency not found"
		}
		if !isSuper {
			if me := s.agencies[mine]; me == nil || !me.Discoverable {
				return http.StatusForbidden, "make your agency discoverable before sharing a channel"
			}
		}
		before := s.radioKeyersLocked(d)
		nd := *d
		nd.Agencies = append(append([]string(nil), d.Agencies...), req.AgencyID)
		if ask = s.radioWidenCheckLocked(before, &nd, req.ConfirmRadio, req.ConfirmEveryAgency); ask != nil {
			return http.StatusConflict, ask.msg
		}
		d.Agencies = append(d.Agencies, req.AgencyID)
		s.noteRadioKeyersLocked(d, before, by)
		if err := s.saveDirChannelsLocked(); err != nil {
			return http.StatusInternalServerError, "failed to save: " + err.Error()
		}
		return 0, ""
	}()
	if ask != nil {
		writeRadioConfirm(w, ask)
		return
	}
	if code != 0 {
		writeJSONError(w, code, msg)
		return
	}
	s.catalogTouch()
	s.addActivity("dir_channel_changed", by, "Shared channel "+id+" shared with agency "+req.AgencyID, mine)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleUnshareDirChannel revokes an agency's access: the owner may remove
// anyone but itself, an agency may remove only itself (leave).
func (s *Server) handleUnshareDirChannel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper, by := dirCaller(r, s)
	var req struct {
		AgencyID string `json:"agency_id"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	var withdrawn []dirWithdrawal
	code, msg := func() (int, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		d := s.dirChannels[id]
		if d == nil {
			return http.StatusNotFound, "channel not found"
		}
		target := req.AgencyID
		if target == "" {
			target = mine
		}
		if !isSuper && d.OwnerAgencyID != mine && target != mine {
			return http.StatusForbidden, "you can only remove your own access"
		}
		if target == d.OwnerAgencyID {
			return http.StatusBadRequest, "the owning agency cannot leave its own channel — delete it instead"
		}
		if !d.listsAgency(target) {
			if d.ShareAll && d.servesAgency(target) {
				return http.StatusConflict, "this channel is shared with every agency by the server admin, so an agency cannot leave it; ask the server admin"
			}
			return http.StatusNotFound, "that agency does not have access"
		}
		before := s.radioKeyersLocked(d)
		d.Agencies = filterStrings(d.Agencies, func(a string) bool { return a != target })
		s.pruneDirTxLocked(d)
		withdrawn = s.withdrawDirLocked(d, false)
		s.noteRadioKeyersLocked(d, before, by)
		if err := s.saveDirChannelsLocked(); err != nil {
			return http.StatusInternalServerError, "failed to save: " + err.Error()
		}
		return 0, ""
	}()
	if code != 0 {
		writeJSONError(w, code, msg)
		return
	}
	s.sendDirWithdrawals(withdrawn)
	s.catalogTouch()
	s.addActivity("dir_channel_changed", by, "Shared channel "+id+": access removed", mine)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// pruneDirTxLocked drops grants to agencies and accounts the channel no
// longer reaches. Caller holds s.mu for writing.
func (s *Server) pruneDirTxLocked(d *DirChannel) {
	reach := map[string]bool{}
	for _, a := range s.dirAgenciesLocked(d) {
		reach[a] = true
	}
	d.TxAgencies = filterStrings(d.TxAgencies, func(a string) bool { return reach[a] })
	d.TxUsers = filterStrings(d.TxUsers, func(k string) bool {
		u := s.users[k]
		return u != nil && reach[u.AgencyID]
	})
}

// handleDirChannelTransmit sets who can talk and share-all, as the bridge
// transmit calls do: {tx_policy, tx_agencies, tx_users, share_all}.
func (s *Server) handleDirChannelTransmit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper, by := dirCaller(r, s)
	var req lmrTxRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	var (
		changes   []string
		withdrawn []dirWithdrawal
		v         dirView
		owner     string
		ask       *radioConfirm
	)
	code, msg := func() (int, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		d, code, msg := s.dirForCallerLocked(id, mine, isSuper)
		if d == nil {
			return code, msg
		}
		before := s.radioKeyersLocked(d)
		policy := dirPolicy(d)
		if req.TxPolicy != nil {
			policy = strings.TrimSpace(*req.TxPolicy)
			if !validZelloTxPolicy(policy) {
				return http.StatusBadRequest, "unknown transmit policy"
			}
		}
		shareAll := d.ShareAll
		if req.ShareAll != nil {
			shareAll = *req.ShareAll
		}
		if shareAll && !d.ShareAll && !isSuper {
			return http.StatusForbidden, "only the server admin can share a channel with every agency"
		}
		reaches := func(a string) bool {
			return s.agencies[a] != nil && (d.listsAgency(a) || (shareAll && shareAllReaches(a)))
		}
		visibleAgency, visibleUser := s.txVisibilityLocked(isSuper, mine, d.listsAgency)
		agencies, users := []string(nil), []string(nil)
		if policy == txSelected {
			var m string
			agencies, users, m = s.resolveTxChoicesLocked(txChoices{
				reqAgencies: req.TxAgencies, reqUsers: req.TxUsers, curAgencies: d.TxAgencies, curUsers: d.TxUsers,
				reaches: reaches, visibleAgency: visibleAgency, visibleUser: visibleUser, what: "channel",
			})
			if m != "" {
				return http.StatusBadRequest, m
			}
		}
		// Everyone who may talk here keys a linked radio with transmit on:
		// a change that lets more people key it is confirmed first.
		nd := *d
		nd.TxPolicy, nd.TxAgencies, nd.TxUsers, nd.ShareAll = policy, agencies, users, shareAll
		s.pruneDirTxLocked(&nd)
		if ask = s.radioWidenCheckLocked(before, &nd, req.ConfirmRadio, req.ConfirmEveryAgency); ask != nil {
			return http.StatusConflict, ask.msg
		}
		if old := dirPolicy(d); old != policy {
			changes = append(changes, "who can talk: "+txPolicyLabel(old)+" -> "+txPolicyLabel(policy))
		}
		if policy == txSelected && (!sameStrings(agencies, d.TxAgencies) || !sameStrings(users, d.TxUsers)) {
			changes = append(changes, fmt.Sprintf("chosen: %d agencies, %d users", len(agencies), len(users)))
		}
		if shareAll != d.ShareAll {
			changes = append(changes, map[bool]string{true: "shared with every agency: ON", false: "shared with every agency: off"}[shareAll])
		}
		d.TxPolicy, d.TxAgencies, d.TxUsers, d.ShareAll = policy, agencies, users, shareAll
		s.pruneDirTxLocked(d)
		withdrawn = s.withdrawDirLocked(d, false)
		s.noteRadioKeyersLocked(d, before, by)
		v, owner = s.dirViewLocked(d, mine, isSuper, s.dirDupCountsLocked()), d.OwnerAgencyID
		if err := s.saveDirChannelsLocked(); err != nil {
			return http.StatusInternalServerError, "failed to save: " + err.Error()
		}
		return 0, ""
	}()
	if ask != nil {
		writeRadioConfirm(w, ask)
		return
	}
	if code != 0 {
		writeJSONError(w, code, msg)
		return
	}
	s.sendDirWithdrawals(withdrawn)
	s.catalogTouch()
	if len(changes) > 0 {
		detail := fmt.Sprintf("Shared channel %s (%d): %s", v.Name, v.Number, strings.Join(changes, "; "))
		log.Printf("Shared channels: %s (by %q)", detail, by)
		s.addActivity("dir_channel_changed", by, detail, owner)
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "channel": v})
}
