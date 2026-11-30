// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Shared channels and areas on the ATAK map (docs/MAP_MARKERS.md).
//
// The owning agency (or the server admin) gives a shared channel a position
// and switches on "Show on map". The server admin can also position whole
// areas (a county, say): one marker for every channel in it. The server then
// publishes CoT markers, as it does for LMR bridges (lmr_atak.go), on the TAK
// connection of every agency the channel reaches, and on the master TAK
// connection for agencies that share with it.
//
// What a marker says: the channel's name, area, wire number and random id
// (an area marker: the area's name), and the server's public identity key.
// Never the owner, the agencies on the channel, who can talk, users or any
// audio address. Anyone on those TAK servers sees it; using the channel still
// needs a MeshRelay login whose agency the channel reaches, and the plugin
// checks the id against the server's catalog before it does anything.
//
// The server admin picks the marker mode: "channels" (default), "areas",
// "both" or "off". Above dirMapMarkerCap channel markers, none is published.
//
// Publishing is the generic marker publisher (lmr_atak.go) in its paced
// form: a change goes out at once (within the pace), every marker is sent
// again every 5 minutes with a stale time 15 minutes ahead, and each TAK
// connection gets at most 20 events a second (burst 100). A withdrawal on one
// connection is skipped while another connection to the same TAK server still
// carries the marker, and one copy is enough where two connections reach the
// same TAK server and the same explicit TAK groups.
//
// Locking: as for LMR markers. The wanted set is built under s.mu (read) into
// immutable values; TAK connections are looked up and written with no lock
// held.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

// Marker icons. Both reuse the LMR marker's stock icon for now (checked on
// ATAK 5.6-5.8); one constant per kind so either can change on its own. The
// plugins recognise a marker by its <__meshrelay> detail, never the icon.
const (
	SharedMarkerIcon = LMRMarkerIcon
	AreaMarkerIcon   = LMRMarkerIcon
)

const (
	sharedMarkerUIDPrefix = "MeshRelay-SC-"
	areaMarkerUIDPrefix   = "MeshRelay-Area-"

	dirMarkerInterval = 5 * time.Minute  // re-send period
	dirMarkerStale    = 15 * time.Minute // stale = now + this
	dirMarkerRate     = 20               // events per second per TAK connection
	dirMarkerBurst    = 100
	dirMarkerRefresh  = time.Minute // the wanted set is rebuilt at least this often

	dirMapMarkerCapDefault = 2000 // channel markers; above it none is published
	dirMapManyHint         = 200  // the dashboard suggests area markers above this

	dirMapBodyMax     = 4 << 10
	dirMapBulkBodyMax = 128 << 10
	dirAreaBulkMax    = 1000

	sharedMarkerRemarks = "Shared talk channel on MeshRelay (channel %d). Listen or talk with the MeshRelay ATAK plugin if your agency has access."
	areaMarkerRemarks   = "MeshRelay talk channels for %s. Open the list with the MeshRelay ATAK plugin."

	// Text cut in the CoT, whatever got into the store (the API allows 32
	// and 64 characters).
	dirMarkerTextMax = 256
)

// Marker modes (server admin, Shared Channels page).
const (
	dirModeChannels = "channels"
	dirModeAreas    = "areas"
	dirModeBoth     = "both"
	dirModeOff      = "off"
)

func validDirMarkerMode(m string) bool {
	switch m {
	case dirModeChannels, dirModeAreas, dirModeBoth, dirModeOff:
		return true
	}
	return false
}

// dirArea is an area's map marker (server admin). The area itself is just
// the text channels carry in Area; the record only adds a position.
type dirArea struct {
	Name  string   `json:"name"` // display form; key = dirAreaKey(Name)
	Lat   *float64 `json:"lat,omitempty"`
	Lon   *float64 `json:"lon,omitempty"`
	MapOn bool     `json:"map_on,omitempty"`
	SetBy string   `json:"set_by,omitempty"`
}

// dirAreaKey: how areas are matched (the area half of dirNameKey).
func dirAreaKey(area string) string { return strings.ToLower(strings.TrimSpace(area)) }

func (a *dirArea) markerOn() bool {
	return a.MapOn && a.Lat != nil && a.Lon != nil && validLMRLocation(*a.Lat, *a.Lon) == nil
}

// mapMarkerOn: this channel's own marker is switched on and can be shown.
func (d *DirChannel) mapMarkerOn() bool {
	return d.Enabled && d.MapOn && d.Lat != nil && d.Lon != nil &&
		validLMRLocation(*d.Lat, *d.Lon) == nil && d.OwnerAgencyID != ""
}

// dirCheckMapLoaded is the load check of a channel's map fields (fail
// closed): a bad or half location is cleared and the marker switched off.
func dirCheckMapLoaded(d *DirChannel) {
	bad := (d.Lat == nil) != (d.Lon == nil)
	if !bad && d.Lat != nil && validLMRLocation(*d.Lat, *d.Lon) != nil {
		bad = true
	}
	if bad {
		log.Printf("Shared channels: channel %s (%d) has a bad map location; cleared and its marker switched off", d.ID, d.Number)
		d.Lat, d.Lon, d.MapOn = nil, nil, false
	}
	if d.MapOn && d.Lat == nil {
		d.MapOn = false
	}
}

// dirLoadAreasLocked takes the loaded area records and marker mode, failing
// closed. Caller holds s.mu for writing.
func (s *Server) dirLoadAreasLocked(areas []*dirArea, mode string) {
	s.dirAreas = map[string]*dirArea{}
	for _, a := range areas {
		if a == nil {
			continue
		}
		if err := dirAreaOK(a.Name); err != nil || a.Name == "" {
			log.Printf("Shared channels: area map marker %q dropped on load: %v", a.Name, err)
			continue
		}
		k := dirAreaKey(a.Name)
		if s.dirAreas[k] != nil {
			log.Printf("Shared channels: area map marker %q dropped on load: the area is listed twice", a.Name)
			continue
		}
		bad := (a.Lat == nil) != (a.Lon == nil)
		if !bad && a.Lat != nil && validLMRLocation(*a.Lat, *a.Lon) != nil {
			bad = true
		}
		if bad {
			log.Printf("Shared channels: area %q has a bad map location; cleared and its marker switched off", a.Name)
			a.Lat, a.Lon, a.MapOn = nil, nil, false
		}
		if a.MapOn && a.Lat == nil {
			a.MapOn = false
		}
		s.dirAreas[k] = a
	}
	s.dirMarkerMode = ""
	if mode != "" {
		if validDirMarkerMode(mode) {
			s.dirMarkerMode = mode
		} else {
			log.Printf("Shared channels: unknown marker_mode %q; using %q", mode, dirModeChannels)
		}
	}
}

func (s *Server) dirMarkerModeLocked() string {
	if validDirMarkerMode(s.dirMarkerMode) {
		return s.dirMarkerMode
	}
	return dirModeChannels
}

func (s *Server) dirMapMarkerCap() int {
	if s.config != nil && s.config.DirMapMarkersMax > 0 {
		return s.config.DirMapMarkersMax
	}
	return dirMapMarkerCapDefault
}

// dirMapPlan is what is published, server wide.
type dirMapPlan struct {
	Mode           string `json:"marker_mode"`
	ChannelMarkers int    `json:"channel_markers"` // channels whose marker is switched on and could show
	Cap            int    `json:"channel_marker_cap"`
	Capped         bool   `json:"capped"`    // more than Cap: no channel marker is published
	ManyHint       bool   `json:"many_hint"` // many channel markers shown: suggest areas
}

func (pl dirMapPlan) channelsPublished() bool {
	return (pl.Mode == dirModeChannels || pl.Mode == dirModeBoth) && !pl.Capped
}

func (pl dirMapPlan) areasPublished() bool {
	return pl.Mode == dirModeAreas || pl.Mode == dirModeBoth
}

// dirMapPlanLocked: caller holds s.mu.
func (s *Server) dirMapPlanLocked() dirMapPlan {
	pl := dirMapPlan{Mode: s.dirMarkerModeLocked(), Cap: s.dirMapMarkerCap()}
	for _, d := range s.dirChannels {
		if d.mapMarkerOn() {
			pl.ChannelMarkers++
		}
	}
	pl.Capped = pl.ChannelMarkers > pl.Cap
	pl.ManyHint = (pl.Mode == dirModeChannels || pl.Mode == dirModeBoth) && pl.ChannelMarkers > dirMapManyHint
	return pl
}

// dirMapState: for an owner's card, whether its marker is published.
func dirMapState(d *DirChannel, pl dirMapPlan) string {
	switch {
	case !d.MapOn || d.Lat == nil:
		return "off"
	case !d.mapMarkerOn():
		return "disabled"
	case !(pl.Mode == dirModeChannels || pl.Mode == dirModeBoth):
		return "mode"
	case pl.Capped:
		return "capped"
	}
	return "on"
}

// --- the marker ---------------------------------------------------------------

// dirMarker is one shared-channel or area marker, built once per pass and
// shared by every target.
type dirMarker struct {
	Kind    string // "shared" or "area"
	UID     string
	ID      string // channel id (shared)
	Channel int    // wire number (shared)
	Name    string // channel name (shared)
	Area    string // the area (both kinds)
	Lat     float64
	Lon     float64
	Server  string // identity key hex, "" for none
	key     string
}

// newDirMarker fills in the comparison key; the marker is not changed after.
func newDirMarker(m dirMarker) *dirMarker {
	m.key = ""
	m.key = fmt.Sprintf("%#v", m)
	return &m
}

func (m *dirMarker) markerKey() string { return m.key }

func (m *dirMarker) markerLog() string {
	if m.Kind == "area" {
		return fmt.Sprintf("ATAK marker for area %q", m.Area)
	}
	return fmt.Sprintf("ATAK marker for shared channel %q (ch %d)", m.Name, m.Channel)
}

func (m *dirMarker) markerCoT(now time.Time, stale time.Duration) string {
	if m.Kind == "area" {
		return areaMarkerCoT(m, now, stale)
	}
	return sharedMarkerCoT(m, now, stale)
}

func (m *dirMarker) markerWithdrawCoT(now time.Time) string {
	return m.markerCoT(now, 0) + cotDeleteCoT(m.UID, now)
}

// dirServerTag: the server part of the uids: the first 16 hex characters of
// the identity key, "local" without one.
func dirServerTag(server string) string {
	if server == "" {
		return "local"
	}
	if len(server) > 16 {
		return server[:16]
	}
	return server
}

func sharedMarkerUID(server, channelID string) string {
	return sharedMarkerUIDPrefix + dirServerTag(server) + "-" + channelID
}

func areaMarkerUID(server, areaKey string) string {
	h := sha256.Sum256([]byte(areaKey))
	return areaMarkerUIDPrefix + dirServerTag(server) + "-" + hex.EncodeToString(h[:8])
}

// sharedMarkerCallsign: the name, with the area in brackets when the name
// does not already say it.
func sharedMarkerCallsign(name, area string) string {
	if area == "" || strings.Contains(strings.ToLower(name), strings.ToLower(area)) {
		return name
	}
	return name + " (" + area + ")"
}

func cotIcon(path string) string {
	if path == "" {
		return ""
	}
	return `<usericon iconsetpath="` + xmlEsc(path) + `"/>`
}

func cotServerAttr(server string) string {
	if server == "" {
		return ""
	}
	return ` server="` + xmlEsc(server) + `"`
}

// sharedMarkerCoT builds a shared channel's marker. stale 0 is the withdraw
// copy.
func sharedMarkerCoT(m *dirMarker, now time.Time, stale time.Duration) string {
	name, area := cutUTF8(m.Name, dirMarkerTextMax), cutUTF8(m.Area, dirMarkerTextMax)
	ts := cotStamp(now)
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>`+
		`<event version="2.0" uid="%s" type="%s" how="h-g-i-g-o" time="%s" start="%s" stale="%s">`+
		`<point lat="%s" lon="%s" hae="9999999.0" ce="9999999.0" le="9999999.0"/>`+
		`<detail><contact callsign="%s"/>%s`+
		`<__meshrelay kind="shared" v="1" id="%s" channel="%d" name="%s" area="%s"%s/>`+
		`<remarks>%s</remarks></detail></event>`,
		xmlEsc(m.UID), xmlEsc(LMRMarkerType), ts, ts, cotStamp(now.Add(stale)),
		cotCoord(m.Lat), cotCoord(m.Lon),
		xmlEsc(sharedMarkerCallsign(name, area)), cotIcon(SharedMarkerIcon),
		xmlEsc(m.ID), m.Channel, xmlEsc(name), xmlEsc(area), cotServerAttr(m.Server),
		xmlEsc(fmt.Sprintf(sharedMarkerRemarks, m.Channel)))
}

// areaMarkerCoT builds an area's marker. No channel count: it differs per
// agency.
func areaMarkerCoT(m *dirMarker, now time.Time, stale time.Duration) string {
	area := cutUTF8(m.Area, dirMarkerTextMax)
	ts := cotStamp(now)
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>`+
		`<event version="2.0" uid="%s" type="%s" how="h-g-i-g-o" time="%s" start="%s" stale="%s">`+
		`<point lat="%s" lon="%s" hae="9999999.0" ce="9999999.0" le="9999999.0"/>`+
		`<detail><contact callsign="%s"/>%s`+
		`<__meshrelay kind="area" v="1" area="%s"%s/>`+
		`<remarks>%s</remarks></detail></event>`,
		xmlEsc(m.UID), xmlEsc(LMRMarkerType), ts, ts, cotStamp(now.Add(stale)),
		cotCoord(m.Lat), cotCoord(m.Lon),
		xmlEsc(area+" channels"), cotIcon(AreaMarkerIcon),
		xmlEsc(area), cotServerAttr(m.Server),
		xmlEsc(fmt.Sprintf(areaMarkerRemarks, area)))
}

// --- publisher ------------------------------------------------------------------

func (s *Server) dirMarkers() *takMarkerPublisher {
	s.dirPubOnce.Do(func() {
		p := newTakMarkerPublisher(s, "Shared channels")
		p.interval, p.stale, p.refresh = dirMarkerInterval, dirMarkerStale, dirMarkerRefresh
		p.rate, p.burst = dirMarkerRate, dirMarkerBurst
		p.sameServer, p.sameAudience = s.takTargetsSameServer, s.takTargetsSameAudience
		p.desired = func() map[string]map[string]takMarkerItem { return s.dirDesiredMarkers(s.takTargetsRunning()) }
		s.dirPub = p
	})
	return s.dirPub
}

// startDirMarkers runs the shared-channel publisher until the server shuts
// down.
func (s *Server) startDirMarkers() {
	go s.dirMarkers().run(s.shutdown)
}

// takTargetConn: the connection behind a publisher target, or nil.
func (s *Server) takTargetConn(target string) *takConn {
	if target == takMasterTarget {
		return s.takMasterConn()
	}
	return s.takConnFor(target)
}

func takConnUp(tc *takConn) bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.status == "connected" && tc.conn != nil
}

// takTargetsRunning: the targets that have a TAK connector running (agencies,
// and the master). Markers are only built for these: the others cannot be
// delivered to anyway, and a share-all channel would otherwise list every
// agency. A connector that starts kicks a pass when it connects.
func (s *Server) takTargetsRunning() map[string]bool {
	m := s.tak()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]bool, len(m.conns)+1)
	for a, c := range m.conns {
		if c != nil {
			out[a] = true
		}
	}
	if m.master != nil {
		out[takMasterTarget] = true
	}
	return out
}

// takTargetsSameServer: b is connected and goes to a's TAK server.
func (s *Server) takTargetsSameServer(a, b string) bool {
	ca, cb := s.takTargetConn(a), s.takTargetConn(b)
	return ca != nil && takConnUp(cb) && takSameServer(ca, cb)
}

// takTargetsSameAudience: a and b are both connected to the same TAK server
// with the same explicit TAK groups, so one copy reaches the same people.
// Connections that leave groups to the TAK server (none chosen) never count
// as the same: two accounts may belong to different groups.
func (s *Server) takTargetsSameAudience(a, b string) bool {
	ca, cb := s.takTargetConn(a), s.takTargetConn(b)
	if !takConnUp(ca) || !takConnUp(cb) || !takSameServer(ca, cb) {
		return false
	}
	ca.mu.Lock()
	ga := append([]string(nil), ca.cfg.Groups...)
	ca.mu.Unlock()
	cb.mu.Lock()
	gb := append([]string(nil), cb.cfg.Groups...)
	cb.mu.Unlock()
	return len(ga) > 0 && sameStrings(ga, gb)
}

// dirDesiredMarkers snapshots which shared-channel and area markers belong on
// which target. keep (nil = every target) limits it to targets with a
// connector. Takes the TAK locks, then s.mu for reading.
func (s *Server) dirDesiredMarkers(keep map[string]bool) map[string]map[string]takMarkerItem {
	viaMaster := map[string]bool{}
	for _, a := range s.takMasterOutboundAgencies() { // before s.mu: it takes the TAK locks
		viaMaster[a] = true
	}
	server := s.lmrServerID()
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string]map[string]takMarkerItem{}
	put := func(target string, m *dirMarker) {
		if keep != nil && !keep[target] {
			return
		}
		if out[target] == nil {
			out[target] = map[string]takMarkerItem{}
		}
		out[target][m.UID] = m
	}
	reachAll := []string(nil) // share-all reach, computed once
	shareAll := func() []string {
		if reachAll == nil {
			reachAll = []string{}
			for id := range s.agencies {
				if shareAllReaches(id) {
					reachAll = append(reachAll, id)
				}
			}
		}
		return reachAll
	}
	reach := func(d *DirChannel, into map[string]bool) {
		for _, a := range d.Agencies {
			into[a] = true
		}
		if d.ShareAll {
			for _, a := range shareAll() {
				into[a] = true
			}
		}
	}
	send := func(agencies map[string]bool, m *dirMarker) {
		for a := range agencies {
			if s.agencies[a] == nil {
				continue
			}
			put(a, m)
			if viaMaster[a] {
				put(takMasterTarget, m)
			}
		}
	}

	pl := s.dirMapPlanLocked()
	if pl.channelsPublished() {
		for _, d := range s.dirChannels {
			if !d.mapMarkerOn() {
				continue
			}
			m := newDirMarker(dirMarker{Kind: "shared", UID: sharedMarkerUID(server, d.ID), ID: d.ID, Channel: d.Number,
				Name: d.Name, Area: d.Area, Lat: *d.Lat, Lon: *d.Lon, Server: server})
			r := map[string]bool{}
			reach(d, r)
			send(r, m)
		}
	}
	if pl.areasPublished() {
		byArea := map[string]map[string]bool{}
		for _, d := range s.dirChannels {
			k := dirAreaKey(d.Area)
			if !d.Enabled || k == "" {
				continue
			}
			a := s.dirAreas[k]
			if a == nil || !a.markerOn() {
				continue
			}
			if byArea[k] == nil {
				byArea[k] = map[string]bool{}
			}
			reach(d, byArea[k])
		}
		for k, r := range byArea {
			a := s.dirAreas[k]
			send(r, newDirMarker(dirMarker{Kind: "area", UID: areaMarkerUID(server, k), Area: a.Name, Lat: *a.Lat, Lon: *a.Lon, Server: server}))
		}
	}
	return out
}

// withdrawDirFromMaster: before the master connection is switched off or
// removed, the shared-channel and area markers it carries are withdrawn,
// except where an agency's own connection to the same TAK server still
// carries one.
func (s *Server) withdrawDirFromMaster(mc *takConn) {
	now := time.Now()
	want := s.dirDesiredMarkers(s.takTargetsRunning())
	for id, it := range want[takMasterTarget] {
		kept := false
		for target, ms := range want {
			if target == takMasterTarget {
				continue
			}
			if _, ok := ms[id]; ok && takSameServer(mc, s.takTargetConn(target)) && takConnUp(s.takTargetConn(target)) {
				kept = true
				break
			}
		}
		if !kept {
			mc.send(it.markerWithdrawCoT(now))
		}
	}
}

// --- dashboard: delivery --------------------------------------------------------

// dirMapDeliveryFill adds where each shown marker goes to the owner views:
// an agency admin its own TAK link (one row), the server admin counts of
// agencies by where their copy goes ("own", "master", "both", "none"): a
// share-all channel can reach hundreds of agencies. Takes TAK locks and
// s.mu; the caller holds none.
func (s *Server) dirMapDeliveryFill(views []dirView, mine string, isSuper bool) {
	cache := map[string]lmrAtakAgencyState{}
	state := func(a string) lmrAtakAgencyState {
		st, ok := cache[a]
		if !ok {
			st = s.lmrAtakDelivery(a)
			cache[a] = st
		}
		return st
	}
	var allCounts map[string]int
	for i := range views {
		v := &views[i]
		if v.Access != "owner" || v.MapState != "on" {
			continue
		}
		if !isSuper {
			st := state(mine)
			st.Name = ""
			v.MapMarker = &st
			continue
		}
		counts := map[string]int{"own": 0, "master": 0, "both": 0, "none": 0}
		if v.mapShareAll {
			if allCounts == nil {
				allCounts = map[string]int{"own": 0, "master": 0, "both": 0, "none": 0}
				s.mu.RLock()
				var ids []string
				for id := range s.agencies {
					if shareAllReaches(id) {
						ids = append(ids, id)
					}
				}
				s.mu.RUnlock()
				for _, a := range ids {
					allCounts[state(a).Sent]++
				}
			}
			for k, n := range allCounts {
				counts[k] = n
			}
		}
		for _, a := range v.mapListed {
			if v.mapShareAll && shareAllReaches(a) {
				continue // counted above
			}
			counts[state(a).Sent]++
		}
		v.MapCounts = counts
	}
}

// --- API: one channel -----------------------------------------------------------

// handleDirChannelMap sets a shared channel's map marker: the switch and the
// position, replaced as a whole. The owning agency or the server admin, like
// every other change to the channel.
//
//	PUT {"show_on_map": true, "lat": 39.83, "lon": -98.58}
//	PUT {"show_on_map": false, "lat": null, "lon": null}   (clears the position)
func (s *Server) handleDirChannelMap(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper, by := dirCaller(r, s)
	if !isSuper && mine == "" {
		writeJSONError(w, http.StatusForbidden, "no agency for this account")
		return
	}
	var req struct {
		ShowOnMap bool     `json:"show_on_map"`
		Lat       *float64 `json:"lat"`
		Lon       *float64 `json:"lon"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, dirMapBodyMax)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if (req.Lat == nil) != (req.Lon == nil) {
		writeJSONError(w, http.StatusBadRequest, "enter both latitude and longitude, or neither")
		return
	}
	if req.Lat != nil {
		if err := validLMRLocation(*req.Lat, *req.Lon); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.ShowOnMap && req.Lat == nil {
		writeJSONError(w, http.StatusBadRequest, "set the channel's position before showing it on the map")
		return
	}

	s.mu.Lock()
	d, code, msg := s.dirForCallerLocked(id, mine, isSuper)
	if d == nil {
		s.mu.Unlock()
		writeJSONError(w, code, msg)
		return
	}
	d.MapOn = req.ShowOnMap
	d.Lat, d.Lon = copyFloat(req.Lat), copyFloat(req.Lon)
	d.MapBy = by
	v := s.dirViewLocked(d, mine, isSuper, s.dirDupCountsLocked())
	v.fillMap(d, s.dirMapPlanLocked())
	owner := d.OwnerAgencyID
	err := s.saveDirChannelsLocked()
	s.mu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	views := []dirView{v}
	s.dirMapDeliveryFill(views, mine, isSuper)
	where := "no position"
	if req.Lat != nil {
		where = cotCoord(*req.Lat) + ", " + cotCoord(*req.Lon)
	}
	detail := fmt.Sprintf("Shared channel %s (%d): map marker %s (%s)", v.Name, v.Number,
		map[bool]string{true: "ON", false: "off"}[req.ShowOnMap], where)
	log.Printf("Shared channels: %s (by %q)", detail, by)
	s.addActivity("dir_channel_changed", by, detail, owner)
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "channel": views[0]})
}

// fillMap adds the owner's map fields to a view.
func (v *dirView) fillMap(d *DirChannel, pl dirMapPlan) {
	if v.Access != "owner" {
		return
	}
	v.ShowOnMap, v.Lat, v.Lon, v.MapBy = d.MapOn, copyFloat(d.Lat), copyFloat(d.Lon), d.MapBy
	v.MapState = dirMapState(d, pl)
	v.mapListed, v.mapShareAll = append([]string(nil), d.Agencies...), d.ShareAll
}

// --- API: bulk positions ----------------------------------------------------------

// splitLatLon cuts "<head>, lat, lon" from the right, so the head may hold
// commas (an area name).
func splitLatLon(line string) (head string, lat, lon float64, err error) {
	i := strings.LastIndex(line, ",")
	if i < 0 {
		return "", 0, 0, fmt.Errorf("expected: name or number, latitude, longitude")
	}
	j := strings.LastIndex(line[:i], ",")
	if j < 0 {
		return "", 0, 0, fmt.Errorf("expected: name or number, latitude, longitude")
	}
	head = strings.TrimSpace(line[:j])
	latS, lonS := strings.TrimSpace(line[j+1:i]), strings.TrimSpace(line[i+1:])
	if lat, err = strconv.ParseFloat(latS, 64); err != nil {
		return "", 0, 0, fmt.Errorf("latitude %q is not a number", cutUTF8(latS, 32))
	}
	if lon, err = strconv.ParseFloat(lonS, 64); err != nil {
		return "", 0, 0, fmt.Errorf("longitude %q is not a number", cutUTF8(lonS, 32))
	}
	if err := validLMRLocation(lat, lon); err != nil {
		return "", 0, 0, err
	}
	return head, lat, lon, nil
}

func bulkLines(text string) []string {
	var out []string
	for _, raw := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		if raw = strings.TrimSpace(raw); raw != "" {
			out = append(out, raw)
		}
	}
	return out
}

// handleDirChannelMapBulk positions many channels at once: one
// "<number or id>, lat, lon" per line, each checked like the single call
// (owner only); all or nothing. show_on_map (default true) is set on every
// one.
func (s *Server) handleDirChannelMapBulk(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	mine, isSuper, by := dirCaller(r, s)
	if !isSuper && mine == "" {
		writeJSONError(w, http.StatusForbidden, "no agency for this account")
		return
	}
	var req struct {
		Lines     string `json:"lines"`
		ShowOnMap *bool  `json:"show_on_map"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, dirMapBulkBodyMax)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	show := req.ShowOnMap == nil || *req.ShowOnMap
	lines := bulkLines(req.Lines)
	max := dirBulkMax
	if !isSuper {
		max = dirAgencyBulkMax
	}
	switch {
	case len(lines) == 0:
		writeJSONError(w, http.StatusBadRequest, "paste at least one line: channel number, latitude, longitude")
		return
	case len(lines) > max:
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("at most %d channels at a time", max))
		return
	}
	type change struct {
		d        *DirChannel
		lat, lon float64
	}
	s.mu.Lock()
	var changes []change
	seen := map[string]bool{}
	for i, ln := range lines {
		fail := func(code int, msg string) {
			s.mu.Unlock()
			writeJSONError(w, code, fmt.Sprintf("line %d: %s", i+1, msg))
		}
		head, lat, lon, err := splitLatLon(ln)
		if err != nil {
			fail(http.StatusBadRequest, err.Error())
			return
		}
		id := head
		if n, err := strconv.Atoi(head); err == nil && len(head) == 5 {
			if d := s.dirByNumber[n]; d != nil {
				id = d.ID
			} else {
				fail(http.StatusNotFound, fmt.Sprintf("no shared channel %d", n))
				return
			}
		}
		d, code, msg := s.dirForCallerLocked(id, mine, isSuper)
		if d == nil {
			fail(code, msg)
			return
		}
		if seen[d.ID] {
			fail(http.StatusBadRequest, fmt.Sprintf("channel %d is listed twice", d.Number))
			return
		}
		seen[d.ID] = true
		changes = append(changes, change{d, lat, lon})
	}
	owners := map[string]bool{}
	for _, c := range changes {
		lat, lon := c.lat, c.lon
		c.d.Lat, c.d.Lon, c.d.MapOn, c.d.MapBy = &lat, &lon, show, by
		owners[c.d.OwnerAgencyID] = true
	}
	err := s.saveDirChannelsLocked()
	s.mu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	detail := fmt.Sprintf("Positioned %d shared channel(s) on the map (markers %s)", len(changes), map[bool]string{true: "on", false: "off"}[show])
	log.Printf("Shared channels: %s (by %q)", detail, by)
	for o := range owners {
		s.addActivity("dir_channel_changed", by, detail, o)
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "updated": len(changes)})
}

// --- API: areas and the mode (server admin) ------------------------------------------

type dirAreaView struct {
	Name      string   `json:"name"`
	Channels  int      `json:"channels"`
	Enabled   int      `json:"enabled"`
	Lat       *float64 `json:"lat"`
	Lon       *float64 `json:"lon"`
	ShowOnMap bool     `json:"show_on_map"`
	Record    bool     `json:"record"`             // a marker record exists (server admin set it)
	Orphaned  bool     `json:"orphaned,omitempty"` // a record with no channel left in the area
	Published bool     `json:"published"`          // its marker is being published
	SetBy     string   `json:"set_by,omitempty"`
}

// handleGetDirAreas: the areas found in the channels, with their markers, and
// the server-wide marker plan.
func (s *Server) handleGetDirAreas(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s.mu.RLock()
	pl := s.dirMapPlanLocked()
	views := map[string]*dirAreaView{}
	for _, d := range s.dirChannels {
		k := dirAreaKey(d.Area)
		if k == "" {
			continue
		}
		v := views[k]
		if v == nil {
			v = &dirAreaView{Name: d.Area}
			views[k] = v
		} else if d.Area < v.Name {
			v.Name = d.Area // a stable display form when spellings differ
		}
		v.Channels++
		if d.Enabled {
			v.Enabled++
		}
	}
	for k, a := range s.dirAreas {
		v := views[k]
		if v == nil {
			v = &dirAreaView{Orphaned: true}
			views[k] = v
		}
		v.Name, v.Lat, v.Lon, v.ShowOnMap, v.SetBy, v.Record = a.Name, copyFloat(a.Lat), copyFloat(a.Lon), a.MapOn, a.SetBy, true
		v.Published = pl.areasPublished() && a.markerOn() && v.Enabled > 0
	}
	s.mu.RUnlock()
	list := make([]*dirAreaView, 0, len(views))
	for _, v := range views {
		list = append(list, v)
	}
	sort.Slice(list, func(i, j int) bool {
		ki, kj := dirAreaKey(list[i].Name), dirAreaKey(list[j].Name)
		if ki != kj {
			return ki < kj
		}
		return list[i].Name < list[j].Name
	})
	json.NewEncoder(w).Encode(map[string]interface{}{"plan": pl, "areas": list})
}

type dirAreaRequest struct {
	Name      string   `json:"name"`
	Lat       *float64 `json:"lat"`
	Lon       *float64 `json:"lon"`
	ShowOnMap bool     `json:"show_on_map"`
}

// checkDirArea validates one area request.
func checkDirArea(req *dirAreaRequest) string {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return "enter the area's name"
	}
	if err := dirAreaOK(req.Name); err != nil {
		return err.Error()
	}
	if (req.Lat == nil) != (req.Lon == nil) {
		return "enter both latitude and longitude, or neither"
	}
	if req.Lat != nil {
		if err := validLMRLocation(*req.Lat, *req.Lon); err != nil {
			return err.Error()
		}
	}
	if req.ShowOnMap && req.Lat == nil {
		return "set the area's position before showing it on the map"
	}
	return ""
}

func (s *Server) putDirAreaLocked(req dirAreaRequest, by string) {
	if s.dirAreas == nil {
		s.dirAreas = map[string]*dirArea{}
	}
	s.dirAreas[dirAreaKey(req.Name)] = &dirArea{Name: req.Name, Lat: copyFloat(req.Lat), Lon: copyFloat(req.Lon), MapOn: req.ShowOnMap, SetBy: by}
}

// handleSetDirArea creates or replaces one area's marker:
// {"name","lat","lon","show_on_map"}. Names go in the body: they hold spaces.
func (s *Server) handleSetDirArea(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _, by := dirCaller(r, s)
	var req dirAreaRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, dirMapBodyMax)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if msg := checkDirArea(&req); msg != "" {
		writeJSONError(w, http.StatusBadRequest, msg)
		return
	}
	s.mu.Lock()
	s.putDirAreaLocked(req, by)
	err := s.saveDirChannelsLocked()
	s.mu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	detail := fmt.Sprintf("Area %q map marker %s", req.Name, map[bool]string{true: "ON", false: "off"}[req.ShowOnMap])
	log.Printf("Shared channels: %s (by %q)", detail, by)
	s.addActivity("dir_area_changed", by, detail, "")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleBulkDirAreas positions many areas: one "Area, lat, lon" per line (the
// area may hold commas); all or nothing; show_on_map (default true) on all.
func (s *Server) handleBulkDirAreas(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _, by := dirCaller(r, s)
	var req struct {
		Lines     string `json:"lines"`
		ShowOnMap *bool  `json:"show_on_map"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, dirMapBulkBodyMax)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	show := req.ShowOnMap == nil || *req.ShowOnMap
	lines := bulkLines(req.Lines)
	switch {
	case len(lines) == 0:
		writeJSONError(w, http.StatusBadRequest, "paste at least one line: area, latitude, longitude")
		return
	case len(lines) > dirAreaBulkMax:
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("at most %d areas at a time", dirAreaBulkMax))
		return
	}
	var reqs []dirAreaRequest
	seen := map[string]bool{}
	for i, ln := range lines {
		name, lat, lon, err := splitLatLon(ln)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("line %d: %s", i+1, err.Error()))
			return
		}
		ar := dirAreaRequest{Name: name, Lat: &lat, Lon: &lon, ShowOnMap: show}
		if msg := checkDirArea(&ar); msg != "" {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("line %d: %s", i+1, msg))
			return
		}
		if k := dirAreaKey(ar.Name); seen[k] {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("line %d: area %q is listed twice", i+1, ar.Name))
			return
		} else {
			seen[k] = true
		}
		reqs = append(reqs, ar)
	}
	s.mu.Lock()
	for _, ar := range reqs {
		s.putDirAreaLocked(ar, by)
	}
	err := s.saveDirChannelsLocked()
	s.mu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	detail := fmt.Sprintf("Positioned %d area(s) on the map", len(reqs))
	log.Printf("Shared channels: %s (by %q)", detail, by)
	s.addActivity("dir_area_changed", by, detail, "")
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "updated": len(reqs)})
}

// handleRemoveDirArea removes an area's marker record: {"name"}.
func (s *Server) handleRemoveDirArea(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _, by := dirCaller(r, s)
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, dirMapBodyMax)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	k := dirAreaKey(req.Name)
	s.mu.Lock()
	a := s.dirAreas[k]
	if k == "" || a == nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "no map marker for that area")
		return
	}
	delete(s.dirAreas, k)
	err := s.saveDirChannelsLocked()
	s.mu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	detail := fmt.Sprintf("Area %q map marker removed", a.Name)
	log.Printf("Shared channels: %s (by %q)", detail, by)
	s.addActivity("dir_area_changed", by, detail, "")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleDirMapSettings sets the marker mode: {"marker_mode": "channels" |
// "areas" | "both" | "off"}.
func (s *Server) handleDirMapSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _, by := dirCaller(r, s)
	var req struct {
		Mode string `json:"marker_mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, dirMapBodyMax)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if !validDirMarkerMode(req.Mode) {
		writeJSONError(w, http.StatusBadRequest, "marker_mode must be channels, areas, both or off")
		return
	}
	s.mu.Lock()
	old := s.dirMarkerModeLocked()
	s.dirMarkerMode = req.Mode
	pl := s.dirMapPlanLocked()
	err := s.saveDirChannelsLocked()
	s.mu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	if old != req.Mode {
		detail := fmt.Sprintf("Map marker mode %s -> %s", old, req.Mode)
		log.Printf("Shared channels: %s (by %q)", detail, by)
		s.addActivity("dir_area_changed", by, detail, "")
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "plan": pl})
}
