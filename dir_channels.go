// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Shared channels (code name "directory channels").
//
// A statewide server needs hundreds of channels many agencies can use: one
// mutual-aid talk channel per county, open to every agency, for example. A
// mutual-aid link does not scale to that (it lists agencies, merges their
// rosters and has 49 numbers), and announcing every channel to every phone
// at sign-in does not either. A directory channel instead belongs to the
// server's directory:
//
//   - its number comes from its own block, 25000-29999, and is never handed
//     to another directory channel, even after this one is deleted (the
//     retired list in the file keeps it);
//   - who may SEE and LISTEN is the access model LMR bridges have: Agencies
//     (the owner and explicit shares) plus ShareAll (every agency except
//     guest events, present and future); only the server admin turns
//     ShareAll on;
//   - who may TALK is a txRule (tx_rule.go) stored explicitly, as for Zello:
//     "everyone", "owner", "selected" or "none"; missing or unknown is
//     "none". ShareAll with "everyone" IS allowed here: an open county
//     channel is exactly that, and there is no radio or other network
//     behind it;
//   - guests (invited from the app, or guest-event accounts) talk only where
//     AllowGuests is on, like on a bridge;
//   - it is NOT announced at sign-in. Phones that declare the catalog
//     capability find it in the catalog (catalog.go) and decide which to
//     keep; older phones never see one.
//
// Routing is the per-agency channel record plus partner fan-out a share-all
// LMR bridge without a gateway uses. Records are made lazily, on a JOIN or a
// monitor list naming the number, and only for an agency the channel
// reaches; a phone of any other agency that names the number gets nothing.
// Sharing never merges rosters.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// dirServices are the values Service may take ("" = not set).
var dirServices = []string{"law", "fire", "ems", "emergency-management", "public-works", "other"}

func validDirService(v string) bool {
	if v == "" {
		return true
	}
	return containsString(dirServices, v)
}

const (
	dirMaxChannels = DirChannelMax - DirChannelMin + 1 // the block size
	dirMaxAreaLen  = 64
)

// DirChannel is one shared channel.
type DirChannel struct {
	ID            string `json:"id"`
	Number        int    `json:"number"`
	Name          string `json:"name"`
	OwnerAgencyID string `json:"owner_agency_id"`
	Area          string `json:"area,omitempty"`
	Service       string `json:"service,omitempty"`
	Enabled       bool   `json:"enabled"`
	CreatedAt     string `json:"created_at"`
	CreatedBy     string `json:"created_by"`
	// FormerOwner: the owner agency was deleted (or unknown on load). The
	// channel is then disabled, owned by nobody and only the server admin
	// manages it (reassign or delete); an agency created later under the
	// same id inherits nothing.
	FormerOwner string `json:"former_owner,omitempty"`

	// Who sees and listens.
	Agencies []string `json:"agencies"`
	ShareAll bool     `json:"share_all,omitempty"`
	// Who talks (explicit; missing = "none").
	TxPolicy    string   `json:"tx_policy,omitempty"`
	TxAgencies  []string `json:"tx_agencies,omitempty"`
	TxUsers     []string `json:"tx_users,omitempty"`
	AllowGuests bool     `json:"allow_guests,omitempty"`

	// When each agency gained reach, for recordings (dispatch_shared.go): a
	// console sees another agency's recordings on this channel only from
	// then on, never months of earlier traffic. Grants: agency on the list
	// -> RFC 3339 time it was added (a removal and re-add starts again);
	// ShareAllSince: when share-all was turned on (an agency created later
	// starts at its own creation). Kept in step by syncDirGrantsLocked.
	Grants        map[string]string `json:"grants,omitempty"`
	ShareAllSince string            `json:"share_all_since,omitempty"`

	// Image: its own channel image (stored hash, channel_images.go).
	Image string `json:"image,omitempty"`

	// Map marker (dir_markers.go): switched on, position, who last set it.
	MapOn bool     `json:"map_on,omitempty"`
	Lat   *float64 `json:"lat,omitempty"`
	Lon   *float64 `json:"lon,omitempty"`
	MapBy string   `json:"map_by,omitempty"`

	// Radio link (lmr_shared_link.go): the id of one LMR bridge of the same
	// owner agency whose radio is heard on this channel; RadioTx lets people
	// talking here key that radio (everyone this channel lets talk: the
	// bridge's own transmit rules govern only the bridge's own channel);
	// RadioKeepMarker keeps the bridge's own ATAK marker on the map next to
	// this channel's. All left out when unset, so older files load unchanged
	// (an older server drops them if it saves the file: the link is gone).
	RadioBridge     string `json:"radio_bridge,omitempty"`
	RadioTx         bool   `json:"radio_tx,omitempty"`
	RadioKeepMarker bool   `json:"radio_keep_marker,omitempty"`

	// recAgencies: agencies that have a channel record for this number now
	// (made lazily). Partner fan-out walks this set, not every agency.
	recAgencies map[string]bool
}

// dirRetired remembers a deleted channel's number so it is never reused.
type dirRetired struct {
	ID        string `json:"id"`
	Number    int    `json:"number"`
	Name      string `json:"name"`
	DeletedAt string `json:"deleted_at"`
}

type dirChannelFile struct {
	Channels []*DirChannel `json:"channels"`
	Retired  []dirRetired  `json:"retired"`
	// Map markers (dir_markers.go). Both are left out until used, so a file
	// stays readable by older servers (which drop them if they save it).
	Areas      []*dirArea `json:"areas,omitempty"`
	MarkerMode string     `json:"marker_mode,omitempty"`
}

func (d *DirChannel) listsAgency(agencyID string) bool { return containsString(d.Agencies, agencyID) }

// servesAgency: may this agency see and listen to the channel?
func (d *DirChannel) servesAgency(agencyID string) bool {
	if agencyID == "" {
		return false
	}
	return d.listsAgency(agencyID) || (d.ShareAll && shareAllReaches(agencyID))
}

// dirPolicy is the canonical policy: anything unknown is "none".
func dirPolicy(d *DirChannel) string {
	switch d.TxPolicy {
	case txEveryone, txOwner, txSelected:
		return d.TxPolicy
	}
	return txNone
}

func (d *DirChannel) txRule() txRule {
	return txRule{policy: dirPolicy(d), owner: d.OwnerAgencyID, agencies: d.TxAgencies, users: d.TxUsers}
}

// --- persistence -------------------------------------------------------------

func (s *Server) dirChannelsFile() string {
	if s.config != nil && s.config.DirChannelFile != "" {
		return s.config.DirChannelFile
	}
	return "dir_channels.json"
}

// loadDirChannels reads the file; a missing file is not an error.
//
// It never starts empty over a file it could not read: an unreadable file
// is moved aside (dir_channels.json.unreadable-<time>) and every
// shared-channel number found in it by a plain text scan is reserved (put on
// the retired list), so no new channel can take a number a phone may still
// have saved for one of the lost ones. The server keeps running; an admin
// can repair the moved file and put it back while the server is stopped.
//
// Each record is checked like the API checks it, failing closed: a channel
// with a bad name, area or service is kept but disabled; one whose owner
// agency does not exist is kept, disabled and owned by nobody (server admin
// only). A duplicate id or number keeps the first and drops the rest; a live
// channel's number is taken off the retired list. All logged.
func (s *Server) loadDirChannels() {
	path := s.dirChannelsFile()
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Shared channels: failed to read %s: %v", path, err)
			s.noteLoadFailure("shared channels")
		}
		return
	}
	var f dirChannelFile
	if err := json.Unmarshal(data, &f); err != nil {
		s.dirLoadUnreadable(path, data, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirInitLocked()
	migrated := false
	defer func() {
		if migrated {
			if err := s.saveDirChannelsLocked(); err != nil {
				log.Printf("Shared channels: failed to save grant times: %v", err)
			}
		}
	}()
	for _, d := range f.Channels {
		if d == nil {
			continue
		}
		switch {
		case d.ID == "":
			log.Printf("Shared channels: a channel without an id (number %d) skipped", d.Number)
			continue
		case s.dirChannels[d.ID] != nil:
			log.Printf("Shared channels: duplicate id %s (number %d) skipped, the first is kept", d.ID, d.Number)
			continue
		case !isDirChannel(d.Number):
			log.Printf("Shared channels: channel %s has number %d outside %d-%d, skipped", d.ID, d.Number, DirChannelMin, DirChannelMax)
			continue
		case s.dirByNumber[d.Number] != nil:
			log.Printf("Shared channels: channel %s has number %d, already used by %s; skipped", d.ID, d.Number, s.dirByNumber[d.Number].ID)
			continue
		}
		s.dirCheckLoadedLocked(d)
		// Upgrade: a channel saved before grant times existed gets "now" for
		// every agency on it, so nothing recorded before the upgrade is
		// newly shown to another agency (the owner always sees its own).
		if syncDirGrantsLocked(d, dirStamp()) {
			migrated = true
		}
		s.dirChannels[d.ID] = d
		s.dirByNumber[d.Number] = d
	}
	seen := map[int]bool{}
	for _, r := range f.Retired {
		if s.dirByNumber[r.Number] != nil || seen[r.Number] || !isDirChannel(r.Number) {
			log.Printf("Shared channels: retired number %d dropped (live, repeated or outside the block)", r.Number)
			continue
		}
		seen[r.Number] = true
		s.dirRetired = append(s.dirRetired, r)
	}
	s.dirLoadAreasLocked(f.Areas, f.MarkerMode)
	// Radio links: checked against the bridges (loaded first) and each
	// other; a link that does not hold is dropped and logged.
	if s.syncRadioLinksLocked("on load") {
		migrated = true
	}
	log.Printf("Shared channels: loaded %d (%d retired numbers, %d area map markers)", len(s.dirChannels), len(s.dirRetired), len(s.dirAreas))
}

// dirCheckLoadedLocked validates one loaded channel (see loadDirChannels).
func (s *Server) dirCheckLoadedLocked(d *DirChannel) {
	disable := func(why string) {
		if d.Enabled {
			log.Printf("Shared channels: channel %s (%d) disabled on load: %s", d.ID, d.Number, why)
		}
		d.Enabled = false
	}
	if d.TxPolicy != "" && !validZelloTxPolicy(d.TxPolicy) {
		log.Printf("Shared channels: channel %s has unknown tx_policy %q; treating it as listen only", d.ID, d.TxPolicy)
		d.TxPolicy = txNone
	}
	if err := validDirName(d.Name); err != nil {
		disable(err.Error())
	}
	if err := dirAreaOK(d.Area); err != nil {
		disable(err.Error())
	}
	if !validDirService(d.Service) {
		disable("unknown service " + d.Service)
		d.Service = ""
	}
	if d.OwnerAgencyID == "" || s.agencies[d.OwnerAgencyID] == nil {
		if d.OwnerAgencyID != "" {
			d.FormerOwner = d.OwnerAgencyID
		}
		d.OwnerAgencyID = ""
		disable("its owner agency does not exist; only the server admin can manage it")
	}
	d.Agencies = dedupeNonEmpty(d.Agencies)
	d.TxAgencies = dedupeNonEmpty(d.TxAgencies)
	d.TxUsers = dedupeNonEmpty(d.TxUsers)
	dirCheckMapLoaded(d)
}

var dirNumberScan = regexp.MustCompile(`"number"\s*:\s*(\d{5})`)

// dirLoadUnreadable handles a file that does not parse: moved aside, its
// numbers reserved (loadDirChannels says why), and the reservation saved.
func (s *Server) dirLoadUnreadable(path string, data []byte, perr error) {
	s.noteLoadFailure("shared channels")
	aside := path + ".unreadable-" + time.Now().Format("20060102-150405")
	moveErr := os.Rename(path, aside)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirInitLocked()
	reserved := 0
	for _, m := range dirNumberScan.FindAllSubmatch(data, -1) {
		n, _ := strconv.Atoi(string(m[1]))
		if isDirChannel(n) && !containsRetired(s.dirRetired, n) {
			s.dirRetired = append(s.dirRetired, dirRetired{Number: n, Name: "(from an unreadable file)", DeletedAt: dirStamp()})
			reserved++
		}
	}
	log.Printf("SHARED CHANNELS FILE UNREADABLE: %s: %v. Moved to %s (move error: %v). No shared channel is loaded; "+
		"%d number(s) found in it are reserved so no new channel can take them. Repair the file and put it back while the server is stopped.",
		path, perr, aside, moveErr, reserved)
	if err := s.saveDirChannelsLocked(); err != nil {
		log.Printf("Shared channels: failed to save the reserved numbers: %v", err)
	}
}

func containsRetired(list []dirRetired, n int) bool {
	for _, r := range list {
		if r.Number == n {
			return true
		}
	}
	return false
}

func (s *Server) dirInitLocked() {
	if s.dirChannels == nil {
		s.dirChannels = map[string]*DirChannel{}
	}
	if s.dirByNumber == nil {
		s.dirByNumber = map[int]*DirChannel{}
	}
}

// saveDirChannelsLocked writes the file. Caller holds s.mu for writing.
// Every shared-channel change passes through here, so it also asks the map
// marker publishers for a pass (never blocks).
func (s *Server) saveDirChannelsLocked() error {
	// A change of owner, or a bridge gone, can break a radio link: it is
	// dropped (and logged) before the file is written.
	s.syncRadioLinksLocked("")
	s.catalogChanged()    // catalogs are built from this (catalog.go)
	s.takMarkersChanged() // and the map markers (dir_markers.go)
	f := dirChannelFile{Channels: make([]*DirChannel, 0, len(s.dirChannels)), Retired: s.dirRetired,
		MarkerMode: s.dirMarkerMode}
	for _, a := range s.dirAreas {
		f.Areas = append(f.Areas, a)
	}
	sort.Slice(f.Areas, func(i, j int) bool { return dirAreaKey(f.Areas[i].Name) < dirAreaKey(f.Areas[j].Name) })
	now := dirStamp()
	for _, d := range s.dirChannels {
		syncDirGrantsLocked(d, now)
		f.Channels = append(f.Channels, d)
	}
	sort.Slice(f.Channels, func(i, j int) bool { return f.Channels[i].Number < f.Channels[j].Number })
	if f.Retired == nil {
		f.Retired = []dirRetired{}
	}
	return writeJSONFileAtomic(s.dirChannelsFile(), f)
}

// saveDirChannels is saveDirChannelsLocked for callers not holding s.mu.
func (s *Server) saveDirChannels() error {
	s.mu.Lock() // the save keeps grant times in step (syncDirGrantsLocked): it writes
	defer s.mu.Unlock()
	return s.saveDirChannelsLocked()
}

// --- allocation -----------------------------------------------------------------

// dirRetiredMinAge: a deleted channel's number is handed out again only when
// the block has no never-used number left, and only after this long, so a
// phone's saved favourite does not land on a different channel soon after a
// delete.
const dirRetiredMinAge = 30 * 24 * time.Hour

// Defaults for the per-agency limits (agency admins only).
const (
	dirDefaultPerAgency = 100
	dirAgencyBulkMax    = 100
)

func (s *Server) dirPerAgencyCap() int {
	if s.config != nil && s.config.DirChannelsPerAgency > 0 {
		return s.config.DirChannelsPerAgency
	}
	return dirDefaultPerAgency
}

// pickDirNumberLocked returns the lowest number in the block that no channel
// uses and no retired channel ever used. When there is none, the number of
// the oldest retired channel deleted at least dirRetiredMinAge ago (and its
// retired entry is dropped: the number is live again). 0 when neither.
func (s *Server) pickDirNumberLocked() int {
	taken := make(map[int]bool, len(s.dirByNumber)+len(s.dirRetired))
	for n := range s.dirByNumber {
		taken[n] = true
	}
	for _, r := range s.dirRetired {
		taken[r.Number] = true
	}
	for n := DirChannelMin; n <= DirChannelMax; n++ {
		if !taken[n] {
			return n
		}
	}
	oldest, at := -1, time.Time{}
	for i, r := range s.dirRetired {
		t, err := time.Parse(time.RFC3339, r.DeletedAt)
		if err != nil || time.Since(t) < dirRetiredMinAge || s.dirByNumber[r.Number] != nil {
			continue
		}
		if oldest < 0 || t.Before(at) {
			oldest, at = i, t
		}
	}
	if oldest < 0 {
		return 0
	}
	n := s.dirRetired[oldest].Number
	s.dirRetired = append(s.dirRetired[:oldest:oldest], s.dirRetired[oldest+1:]...)
	return n
}

func newDirChannelID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// --- lookup and records ------------------------------------------------------------

// dirChannelForNumberLocked: the ENABLED channel on a number, or nil. Caller
// holds s.mu.
func (s *Server) dirChannelForNumberLocked(n int) *DirChannel {
	if !isDirChannel(n) {
		return nil
	}
	if d := s.dirByNumber[n]; d != nil && d.Enabled {
		return d
	}
	return nil
}

// ensureDirRecordLocked makes the agency's channel record for a directory
// number, if the channel is enabled and reaches the agency. Reports whether
// the agency now has one. Caller holds s.mu for writing.
func (s *Server) ensureDirRecordLocked(agencyID string, n int) bool {
	d := s.dirChannelForNumberLocked(n)
	if d == nil || !d.servesAgency(agencyID) || s.agencies[agencyID] == nil {
		return false
	}
	key := channelKey(agencyID, n)
	if _, ok := s.channels[key]; !ok {
		s.channels[key] = &Channel{ID: n, Name: d.Name, Clients: make(map[string]*Client)}
	}
	if d.recAgencies == nil {
		d.recAgencies = map[string]bool{}
	}
	d.recAgencies[agencyID] = true
	return true
}

// dirPartnersLocked: the other agencies with a record for this directory
// number that the channel still reaches: where its audio goes. Caller holds
// s.mu (read is enough).
func (s *Server) dirPartnersLocked(agencyID string, n int) []string {
	d := s.dirChannelForNumberLocked(n)
	if d == nil || !d.servesAgency(agencyID) {
		return nil
	}
	var out []string
	for a := range d.recAgencies {
		if a != agencyID && d.servesAgency(a) {
			out = append(out, a)
		}
	}
	return out
}

// dirWithdrawal is one capable phone, or one dispatch console (console set),
// to tell that a number is gone.
type dirWithdrawal struct {
	addr    *net.UDPAddr
	n       int
	name    string
	console *DispatchConn
	id      string
}

// withdrawDirLocked removes the records of agencies the channel no longer
// reaches (all of them when it is disabled or deleted) and lists the
// catalog-capable phones of those agencies tuned to or monitoring the number,
// to be told after s.mu is released (sendDirWithdrawals). Older phones are
// never told: they never learned the number. Caller holds s.mu for writing.
func (s *Server) withdrawDirLocked(d *DirChannel, gone bool) []dirWithdrawal {
	var out []dirWithdrawal
	lost := map[string]bool{}
	for a := range d.recAgencies {
		if gone || !d.Enabled || !d.servesAgency(a) {
			lost[a] = true
			delete(d.recAgencies, a)
			delete(s.channels, channelKey(a, d.Number))
		}
	}
	// Phones of any agency the channel no longer reaches, record or not (a
	// capable phone may monitor a number before its first JOIN).
	for _, c := range s.clients {
		if !c.CatalogAware || c.Addr == nil {
			continue
		}
		if !(lost[c.AgencyID] || gone || !d.Enabled || !d.servesAgency(c.AgencyID)) {
			continue
		}
		if c.Channel == d.Number || containsInt(c.MonitoredChannels, d.Number) {
			out = append(out, dirWithdrawal{addr: c.Addr, n: d.Number, name: d.Name})
		}
	}
	// Consoles that keep it and may no longer see it: it leaves their kept
	// list now, so its audio stops with this change (dispatch_shared.go).
	for key, dc := range s.dispatchConns {
		c := s.clients[key]
		if c == nil || c.DispatchDir[d.Number] != d.ID {
			continue
		}
		if !gone && s.agencySeesDirLocked(c.AgencyID, d) {
			continue
		}
		delete(c.DispatchDir, d.Number)
		mon := map[string]bool{}
		for k, on := range c.DispatchMonitor {
			if k != channelKey(c.AgencyID, d.Number) {
				mon[k] = on
			}
		}
		setConsoleMonitorLocked(c, mon)
		out = append(out, dirWithdrawal{n: d.Number, name: d.Name, console: dc, id: d.ID})
	}
	return out
}

func (s *Server) sendDirWithdrawals(ws []dirWithdrawal) {
	phones, consoles := 0, 0
	for _, w := range ws {
		if w.console != nil {
			data, _ := json.Marshal(map[string]interface{}{"type": "shared_removed", "id": w.id, "channel": w.n, "name": w.name})
			select {
			case w.console.Text <- data:
			default:
			}
			consoles++
			continue
		}
		s.sendPacket(SerializeChannelSwitch(&ChannelSwitchPacket{Channel: w.n, ChannelName: w.name, Active: false}), w.addr)
		phones++
	}
	if len(ws) > 0 {
		log.Printf("Shared channels: told %d phone(s) and %d console(s) a channel is no longer available", phones, consoles)
	}
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// dirAgenciesLocked is every agency the channel reaches: the explicit list,
// then (share-all) every other agency except guest events, sorted. Caller
// holds s.mu.
func (s *Server) dirAgenciesLocked(d *DirChannel) []string {
	out := append([]string(nil), d.Agencies...)
	if d.ShareAll {
		var extra []string
		for id := range s.agencies {
			if shareAllReaches(id) && !d.listsAgency(id) {
				extra = append(extra, id)
			}
		}
		sort.Strings(extra)
		out = append(out, extra...)
	}
	return out
}

// validDirName: the same rules as an agency's channel names.
func validDirName(name string) error {
	return checkNameText("channel name", name, maxChannelNameLen, "")
}

func dirAreaOK(area string) error {
	if area == "" {
		return nil
	}
	return checkNameText("area", area, dirMaxAreaLen, "")
}

func dirStamp() string { return time.Now().Format(time.RFC3339) }

// dirNameKey compares names for the "duplicate name" warning.
func dirNameKey(name, area string) string {
	return strings.ToLower(strings.TrimSpace(area)) + "\x00" + strings.ToLower(strings.TrimSpace(name))
}

// dirTextRefusalLocked: why a phone may not post channel text on the shared
// channel it is on, or "" when it may. The same rules as talking there:
// reached, allowed by who can talk, and a guest only where guests may talk.
// Caller holds s.mu.
func (s *Server) dirTextRefusalLocked(c *Client) string {
	if _, why := s.txRefusalLocked(c); why != "" {
		return why
	}
	if d := s.dirChannelForNumberLocked(c.Channel); d != nil && !d.AllowGuests && isGuestAccount(s.accountFor(c), c.AgencyID) {
		return "guests can't send on this channel"
	}
	return ""
}

// syncDirGrantsLocked keeps a channel's grant times in step with its lists:
// an agency newly on the list gets now, one that left loses its time (a
// re-add starts again), share-all gets now when turned on and loses it
// when turned off. Reports whether anything changed. Caller holds s.mu for
// writing.
func syncDirGrantsLocked(d *DirChannel, now string) bool {
	changed := false
	for _, a := range d.Agencies {
		if a == d.OwnerAgencyID {
			continue // the owner sees everything on its own channel
		}
		if _, ok := d.Grants[a]; !ok {
			if d.Grants == nil {
				d.Grants = map[string]string{}
			}
			d.Grants[a] = now
			changed = true
		}
	}
	for a := range d.Grants {
		if !d.listsAgency(a) || a == d.OwnerAgencyID {
			delete(d.Grants, a)
			changed = true
		}
	}
	if d.ShareAll && d.ShareAllSince == "" {
		d.ShareAllSince, changed = now, true
	} else if !d.ShareAll && d.ShareAllSince != "" {
		d.ShareAllSince, changed = "", true
	}
	return changed
}

// parseStampMs: an RFC 3339 time in unix ms; ok false when empty or bad.
func parseStampMs(v string) (int64, bool) {
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

// dirReachSinceLocked: since when (unix ms) agency has reached d, for its
// view of other agencies' recordings there. 0 for the owner (everything).
// An unknown or unparsable time is "now": nothing older is shown. ok false
// when the channel does not reach the agency. Caller holds s.mu.
func (s *Server) dirReachSinceLocked(d *DirChannel, agency string) (int64, bool) {
	if !d.servesAgency(agency) {
		return 0, false
	}
	if agency == d.OwnerAgencyID {
		return 0, true
	}
	nowMs := time.Now().UnixMilli()
	best := int64(-1)
	consider := func(ms int64) {
		if best < 0 || ms < best {
			best = ms
		}
	}
	if d.listsAgency(agency) {
		if ms, ok := parseStampMs(d.Grants[agency]); ok {
			consider(ms)
		} else {
			consider(nowMs)
		}
	}
	if d.ShareAll && shareAllReaches(agency) {
		ms, ok := parseStampMs(d.ShareAllSince)
		if !ok {
			ms = nowMs
		}
		if c := s.agencyCreatedMsLocked(agency); c > ms {
			ms = c // an agency created after share-all was turned on
		}
		consider(ms)
	}
	if best < 0 {
		best = nowMs
	}
	return best, true
}

// agencyCreatedMsLocked: the agency's creation time in unix ms, 0 when it
// has none (an agency from before creation times: everything, as before).
func (s *Server) agencyCreatedMsLocked(id string) int64 {
	if a := s.agencies[id]; a != nil {
		if ms, ok := parseStampMs(a.CreatedAt); ok {
			return ms - ms%1000 // stored to the second
		}
	}
	return 0
}
