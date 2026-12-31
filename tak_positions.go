// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// MeshRelay positions in TAK: the server as a gateway for units that are not
// TAK clients themselves.
//
// An agency admin switches on "Send MeshRelay positions to TAK" in the
// agency's TAK settings (Agency.TakPositions, off by default). Every position
// the server holds for a unit of that agency, the same one its own console
// map shows (Client.Loc: an app's location reports, a web guest's browser
// GPS), then goes into TAK as a normal friendly ground unit, through the
// agency's TAK connection (tak.go) and through the master connection
// (tak_master.go) when the agency's items go out there, exactly as its 911
// alerts and markers do (takMasterOutbound: sharing, and not the same TAK
// server as its own connection).
//
// TAK users see a dot named with the unit's MeshRelay callsign ("medic",
// "Sam (Guest)"; on the master "medic (Alpha)", as the master's alerts are
// named), coloured with the agency's chosen team colour. With "Name units
// with their directory callsign" (TakPositions.DirCallsign) a unit with a
// usable directory callsign (tak_dir_callsign.go) is named with that
// instead; its uid does not change. Nothing is routed by the dot's name:
// TAK chat to a relayed dot never reaches MeshRelay (below), and our dots
// coming back are ignored by their uid prefix and detail. By default it is not
// a contact: no endpoint, so ATAK neither lists it nor offers chat to it; its
// remarks say it is relayed by MeshRelay.
//
// With "List these units in TAK contacts" (TakPositions.Contacts) the dot
// carries the server-routed endpoint (takPosEndpoint), which is what ATAK
// needs to list an item in its contacts (ContactListDetailHandler). ATAK then
// always offers chat to it, and there is no way round that: a contact is
// built with its chat connector. A message to it is not delivered: the TAK
// server routes direct chat to the connection that announced that callsign
// first, finds none (our connection announced its own contact), drops the
// message and sends the sender a delivery failure. Nothing reaches MeshRelay.
// The remarks say so. Switching the option off deletes each contact and sends
// it again as a plain dot, as ATAK removes a contact only with its map item;
// a contact-form dot is withdrawn when its fix ages too, not left stale.
//
// Which TAK groups ("channels") see it: a TAK streaming connection cannot
// address a group per event. TAK Server tags everything a connection sends
// with the groups its user is active in for the IN direction, and delivers to
// it from the groups active for OUT. The connection's "Send to" groups
// (TakConfig.SendGroups) are therefore where these dots go, and with them
// everything else the connection sends: its contact, chat, alerts, markers.
//
// Rules (each checked on every pass, so a change takes effect within a
// second):
//   - only units of the agency that switched it on (Client.AgencyID: a unit
//     of another agency met on a mutual-aid or shared channel stays out);
//   - only what the agency's console map shows: a unit (never a console)
//     with a valid fix (validFix) no older than takPosFresh;
//   - not a unit whose own TAK client already reports into that TAK server
//     under its callsign (a fresh TAK unit of the same callsignKey on the
//     agency's connections to that server, as takUnitOfNames finds it): no second
//     dot. When it appears by itself later, ours is withdrawn. A unit of an
//     account the directory manages is also matched by its directory radio
//     callsign, when that names nobody else in the agency
//     (tak_dir_callsign.go has the exact rules);
//   - a disabled account, a web guest whose event ended or who was taken off,
//     a unit that left, a unit set Out of service with no emergency of its
//     own (out_of_service.go): withdrawn at once (stale-now copy plus t-x-d-d delete,
//     as markers are withdrawn);
//   - nothing from TAK ever becomes a MeshRelay position here, and our dots
//     coming back from TAK are ignored by every connection
//     (isMeshRelayMarker: the <__meshrelay> detail and the uid prefix).
//
// Body cam: while a unit's camera streams (bodycamReadLocked: its address, in
// rtsp form when it is published over srt or rtmp) its dot also carries the video link and a <sensor> detail, which ATAK draws
// as a field-of-view cone on any marker. The cone points where the app says
// the camera faces, else along the course while the unit moves, else where it
// last pointed (camAzimuths). ATAK acts only on details that are present, so a
// dot sent without <sensor> would keep its cone: once a dot has carried one,
// every later copy carries a collapsed one instead (takSensorDetail), and the
// dot is withdrawn rather than left to go stale (takPosItem.lingers).
//
// Emergencies are untouched: the 911 alert path (takEmergency) runs as before
// and does not depend on this switch.
//
// Timing: a new fix goes out at most once every takPosMinGap per unit; while
// the fix stays fresh the dot is sent again every takPosKeepAlive with a
// stale time takPosStale ahead, so a unit that stops reporting fades from TAK
// maps. After a TAK reconnect every fresh position is sent once at once.
//
// Locking: the relay runs in its own goroutine (or a test calling pass). It
// snapshots units under s.mu (read lock), TAK units under each connection's
// lock, one at a time, and writes to TAK with none of them held. Nothing on
// the packet path waits for it: a location report only kicks it.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	takPosUIDPrefix = "MeshRelay-PLI-"
	// takPosMinGap: a unit's new fix goes out at most this often.
	takPosMinGap = 5 * time.Second
	// takPosKeepAlive: a fresh fix is sent again this often while unchanged.
	takPosKeepAlive = 60 * time.Second
	// takPosStale: stale = send time + this (2.5 keep-alives: one lost send
	// does not make the dot flicker).
	takPosStale = 150 * time.Second
	// takPosFresh: a fix older than this is not sent again (the console
	// marks a unit stale at the same age), so the dot fades by takPosStale.
	takPosFresh = 5 * time.Minute
	// takPosTick: a pass at least this often.
	takPosTick = time.Second
	// takPosMinPass: passes started by kicks are at least this far apart.
	takPosMinPass = 250 * time.Millisecond
	// takPosMaxPerPass: events per connection per pass (about 100 a second);
	// the rest go on the next pass, oldest first.
	takPosMaxPerPass = 100
	// takPosContactKeep: how long a contact-form withdraw waits for its link
	// to come back (a stale contact stays listed in ATAK until deleted).
	takPosContactKeep = 24 * time.Hour
	// takPosDefaultColor: ATAK's default team.
	takPosDefaultColor = "Cyan"
	takPosRole         = "Team Member"
	takPosRemarks      = "Position relayed by MeshRelay. Not a TAK user: reach this unit on MeshRelay."
	// takPosContactRemarks: the contact form's remarks. ATAK gives every
	// listed contact a chat button, and the TAK server has no connection for
	// this callsign to hand a message to, so the remarks say so.
	takPosContactRemarks = "Position relayed by MeshRelay. Listed as a contact but cannot be messaged from TAK: " +
		"messages to it are not delivered. Reach this unit on MeshRelay."
	// takPosEndpoint: the contact form's endpoint, "reach me through the TAK
	// server" (what ATAK itself announces over a streaming connection). ATAK
	// lists only items with an endpoint as contacts.
	takPosEndpoint = "*:-1:stcp"

	// takCamFOV: the body cam's horizontal field of view, degrees (the
	// handset's main camera, upright, as its stream is cropped).
	takCamFOV = 44
	// takCamRange: the length of the cone on the map, metres.
	takCamRange = 50
	// takCamMinGap: the dot of a unit whose camera is on is sent again at most
	// this often when it moved or turned.
	takCamMinGap = 2 * time.Second
	// takCamTurn: a turn smaller than this many degrees waits for the next
	// regular send.
	takCamTurn = 5
	// takCamCourseSpeed: above this speed (m/s) the GPS course is a direction.
	takCamCourseSpeed = 1
)

// takTeamColors: the team colours ATAK offers (its __group names).
var takTeamColors = []string{"White", "Yellow", "Orange", "Magenta", "Red", "Maroon", "Purple",
	"Dark Blue", "Blue", "Cyan", "Teal", "Green", "Dark Green", "Brown"}

func validTakTeamColor(c string) bool {
	for _, t := range takTeamColors {
		if t == c {
			return true
		}
	}
	return false
}

// TakPositions is an agency's "Send MeshRelay positions to TAK" setting.
// Replaced, never changed in place.
type TakPositions struct {
	Enabled bool `json:"enabled"`
	// NoGuests / NoApp leave out web guests / everyone else (app users and
	// any other unit with a position). Both default to included.
	NoGuests bool `json:"no_guests,omitempty"`
	NoApp    bool `json:"no_app,omitempty"`
	// Color: the TAK team colour ("" = takPosDefaultColor).
	Color string `json:"color,omitempty"`
	// Contacts: send the units in contact form (with an endpoint), so ATAK
	// lists them in its contacts. Off: plain dots, not listed.
	Contacts bool `json:"contacts,omitempty"`
	// DirCallsign: name the dot of a unit with a usable directory callsign
	// (tak_dir_callsign.go) with that callsign instead of its MeshRelay
	// callsign. The uid stays the same, so TAK renames the dot in place.
	DirCallsign bool `json:"dir_callsign,omitempty"`
}

func (p *TakPositions) color() string {
	if p == nil || p.Color == "" {
		return takPosDefaultColor
	}
	return p.Color
}

// takPosUID: the dot's uid for agency's unit user: stable across reconnects
// and restarts (the server's permanent identity, the agency, the callsign
// as compared everywhere), never the uid the unit's own TAK client uses, and
// a hash, so no callsign can be chosen to land on another unit's uid.
func takPosUID(server, agency, user string) string {
	// Each part length-prefixed: no two (agency, callsign) pairs hash the same input.
	user = callsignKey(user)
	sum := sha256.Sum256([]byte(fmt.Sprintf("meshrelay-pli:%d:%s:%d:%s:%d:%s", len(server), server, len(agency), agency, len(user), user)))
	return takPosUIDPrefix + hex.EncodeToString(sum[:12])
}

// takPosUIDOfLocked: the uid c's dot has on TAK maps when its agency sends
// positions of units like c, else "". It has one only while it reports a
// position, is in service and its own TAK client is not there. Caller holds
// s.mu.
func (s *Server) takPosUIDOfLocked(server string, c *Client) string {
	a := s.agencies[c.AgencyID]
	if a == nil || a.TakPositions == nil || !a.TakPositions.Enabled || c.Addr == nil || isConsoleAddr(c.Addr) {
		return ""
	}
	if guest := isWebGuestAddr(c.Addr); guest && a.TakPositions.NoGuests || !guest && a.TakPositions.NoApp {
		return ""
	}
	return takPosUID(server, c.AgencyID, c.Username)
}

// takPosItem is one dot as sent: everything the CoT needs.
type takPosItem struct {
	UID, Callsign, Color string
	Loc                  UnitLocation
	// Contact: the contact form (takPosEndpoint, takPosContactRemarks).
	Contact bool
	// Video: the rtsp/rtsps address of the unit's body cam while it streams
	// ("" none), sent as a <__video> link (takVideoDetail); VideoName: the
	// unit's callsign for it. Never logged.
	Video, VideoName string
	// Cone: carries a <sensor> detail, pointing to Azimuth when AzimuthKnown,
	// else collapsed (no direction known, or the camera is off again).
	Cone         bool
	Azimuth      float32
	AzimuthKnown bool
}

// lingers: ATAK keeps something of the item when it goes stale (a contact in
// its list, a cone on the map), so it is always withdrawn, even long after
// its link went down.
func (it *takPosItem) lingers() bool { return it.Contact || it.Cone }

// takSensorDetail is the cone: ATAK's whole attribute set (some clients ignore
// a shorter one) in the accent blue. Not known: collapsed (no range, no angle,
// transparent), which takes a cone drawn before off the map. Not ATAK's
// hideFov: it stays on the marker once set, so a cone could not come back.
func takSensorDetail(azimuth float32, known bool) string {
	az, fov, length, lines, alpha, stroke, lineStroke := 0, 0, 0, 0, "0.0", "0.0", "0.0"
	if known {
		az = int(azimuth+0.5) % 360
		fov, length, lines, alpha, stroke, lineStroke = takCamFOV, takCamRange, 25, "0.3", "0.55", "1.0"
	}
	return fmt.Sprintf(`<sensor azimuth="%d" fov="%d" range="%d" elevation="0" vfov="0" roll="0" displayMagneticReference="0" `+
		`fovRed="0.1216" fovGreen="0.4353" fovBlue="0.9216" fovAlpha="%s" strokeColor="-14716949" strokeWeight="%s" `+
		`rangeLines="%d" rangeLineStrokeColor="-14716949" rangeLineStrokeWeight="%s"/>`,
		az, fov, length, alpha, stroke, lines, lineStroke)
}

// takPositionCoT builds the dot's event (stale == 0: the withdraw copy).
func takPositionCoT(it takPosItem, now time.Time, stale time.Duration) string {
	ts := cotStamp(now)
	ce := "9999999.0"
	if it.Loc.Accuracy > 0 {
		ce = strconv.FormatFloat(float64(it.Loc.Accuracy), 'f', 1, 32)
	}
	extra := ""
	if it.Loc.Speed > 0 {
		extra += fmt.Sprintf(`<track course="%s" speed="%s"/>`,
			strconv.FormatFloat(float64(it.Loc.Heading), 'f', 1, 32), strconv.FormatFloat(float64(it.Loc.Speed), 'f', 1, 32))
	}
	if it.Loc.Battery >= 0 && it.Loc.Battery <= 100 {
		extra += fmt.Sprintf(`<status battery="%d"/>`, it.Loc.Battery)
	}
	if it.Cone {
		extra += takSensorDetail(it.Azimuth, it.AzimuthKnown)
	}
	if it.Video != "" {
		extra += takVideoDetail(it.Video, it.VideoName, it.UID)
	}
	endpoint, remarks := "", takPosRemarks
	if it.Contact {
		endpoint, remarks = ` endpoint="`+takPosEndpoint+`"`, takPosContactRemarks
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>`+
		`<event version="2.0" uid="%s" type="a-f-G-U-C" how="m-g" time="%s" start="%s" stale="%s">`+
		`<point lat="%s" lon="%s" hae="9999999.0" ce="%s" le="9999999.0"/>`+
		`<detail><contact callsign="%s"%s/><__group name="%s" role="%s"/>`+
		`<precisionlocation geopointsrc="GPS" altsrc="???"/>%s`+
		`<__meshrelay kind="position"/><remarks>%s</remarks></detail></event>`,
		xmlEsc(it.UID), ts, ts, cotStamp(now.Add(stale)),
		cotCoord(it.Loc.Lat), cotCoord(it.Loc.Lon), ce,
		xmlEsc(it.Callsign), endpoint, xmlEsc(it.Color), takPosRole, extra, xmlEsc(remarks))
}

// takPositionWithdrawCoT: the stale-now copy (so the TAK server's latest-copy
// cache stops handing it out) and the delete that takes it off maps now.
func takPositionWithdrawCoT(it takPosItem, now time.Time) string {
	it.Video, it.AzimuthKnown = "", false // no video link, no cone
	return takPositionCoT(it, now, 0) + cotDeleteCoT(it.UID, now)
}

// --- the relay -----------------------------------------------------------------

type takPosSent struct {
	item   takPosItem
	agency string
	fixAt  time.Time
	sentAt time.Time // zero: due now (never sent, or the link came back)
}

type takPosPending struct {
	item  takPosItem
	since time.Time
}

type takPosStat struct {
	units  map[string]bool // unit keys on TAK now, any connection
	lastAt time.Time
	events uint64
}

type takPosRelay struct {
	s    *Server
	kick chan struct{}
	// deliver and now are replaced by tests.
	deliver func(target, cot string) bool
	now     func() time.Time

	run     sync.Mutex                          // one pass (or withdrawal) at a time
	sent    map[string]map[string]*takPosSent   // target -> unit key -> last sent
	pending map[string]map[string]takPosPending // target -> uid -> withdrawal not yet delivered
	since   map[string]time.Time                // target -> connection's session start, last seen
	camDir  map[string]float32                  // unit key -> where its live camera last pointed

	statMu sync.Mutex
	stats  map[string]*takPosStat // agency -> counters
}

func (s *Server) takPositions() *takPosRelay {
	s.takPosOnce.Do(func() {
		s.takPos = &takPosRelay{s: s, kick: make(chan struct{}, 1), deliver: s.takDeliver, now: time.Now,
			sent: map[string]map[string]*takPosSent{}, pending: map[string]map[string]takPosPending{},
			since: map[string]time.Time{}, camDir: map[string]float32{}, stats: map[string]*takPosStat{}}
	})
	return s.takPos
}

// takPositionsChanged asks for a pass soon: a fix arrived, a setting changed.
// Never blocks; safe to call holding s.mu.
func (s *Server) takPositionsChanged() {
	select {
	case s.takPositions().kick <- struct{}{}:
	default:
	}
}

func (s *Server) startTakPositions() {
	p := s.takPositions()
	go func() {
		tick := time.NewTicker(takPosTick)
		defer tick.Stop()
		for {
			select {
			case <-s.shutdown:
				return
			case <-tick.C:
			case <-p.kick:
				time.Sleep(takPosMinPass) // coalesce a burst of fixes
			}
			p.pass()
		}
	}()
}

// takPosUnit: one unit's fix as the snapshot found it.
type takPosUnit struct {
	agency, user, agencyName string
	color                    string
	contact                  bool
	// dirName: the unit's usable directory callsign ("" none);
	// dirLabel: name the dot with it.
	dirName  string
	dirLabel bool
	loc      UnitLocation
	// aged: the fix is older than takPosFresh: nothing more is sent, but a
	// dot already out is left to go stale rather than deleted.
	aged bool
	// video: the rtsp/rtsps address of the body cam while it streams.
	video string
}

func takPosKey(agency, user string) string { return agency + "\x00" + callsignKey(user) }

// camAzimuths brings camDir up to date: where each live camera points (the
// reported facing, else the course while moving, else as before; no entry:
// not known). A camera no longer live is forgotten.
func (p *takPosRelay) camAzimuths(cands map[string][]takPosUnit) {
	live := map[string]bool{}
	for agency, units := range cands {
		for _, u := range units {
			if u.video == "" {
				continue
			}
			key := takPosKey(agency, u.user)
			live[key] = true
			if u.loc.FacingKnown {
				p.camDir[key] = u.loc.Facing
			} else if course, ok := validBearing(u.loc.Heading); ok && u.loc.Speed > takCamCourseSpeed {
				p.camDir[key] = course
			}
		}
	}
	for key := range p.camDir {
		if !live[key] {
			delete(p.camDir, key)
		}
	}
}

// takCamMoved: b shows the unit somewhere else than a, or its camera turned
// by takCamTurn or more.
func takCamMoved(a, b takPosItem) bool {
	turn := math.Abs(float64(a.Azimuth - b.Azimuth))
	return a.Loc.Lat != b.Loc.Lat || a.Loc.Lon != b.Loc.Lon || a.AzimuthKnown != b.AzimuthKnown ||
		math.Min(turn, 360-turn) >= takCamTurn
}

// takPosCandidates: the units whose positions may go to TAK now, by agency
// (rules in the header). Takes s.mu for reading.
func (s *Server) takPosCandidates(now time.Time) map[string][]takPosUnit {
	s.mu.RLock()
	defer s.mu.RUnlock()
	on := map[string]*TakPositions{}
	for id, a := range s.agencies {
		if a.TakPositions != nil && a.TakPositions.Enabled {
			on[id] = a.TakPositions
		}
	}
	if len(on) == 0 {
		return nil
	}
	out := map[string][]takPosUnit{}
	needDir := false // a candidate's account is the directory's
	for key, c := range s.clients {
		set := on[c.AgencyID]
		if set == nil || c.Loc == nil || c.Addr == nil || isConsoleAddr(c.Addr) {
			continue
		}
		if !validFix(c.Loc.Lat, c.Loc.Lon) {
			continue
		}
		if s.positionWithheld(c.AgencyID, c.Username) {
			continue // Out of service: withdrawn (out_of_service.go)
		}
		if isWebGuestAddr(c.Addr) {
			// The guest's own live record, its event still on.
			g := s.webGuests[key]
			if set.NoGuests || g == nil || g.client != c || s.webGuestCheckLocked(g, now) != "" {
				continue
			}
		} else {
			if set.NoApp {
				continue
			}
			u := s.users[s.authAccounts[c.Addr.String()]]
			if u != nil && s.userDisabledLocked(u) {
				continue
			}
			needDir = needDir || dirManaged(u) || dirManaged(s.users[c.Account])
		}
		video := ""
		if v := s.bodycamReadLocked(c); v != nil {
			video = v.Raw
		}
		out[c.AgencyID] = append(out[c.AgencyID], takPosUnit{agency: c.AgencyID, user: c.Username,
			agencyName: nonEmpty(s.agencies[c.AgencyID].Name, c.AgencyID), color: set.color(), contact: set.Contacts, loc: *c.Loc,
			aged: now.Sub(c.Loc.At) > takPosFresh, video: video})
	}
	if needDir {
		names := s.takDirNamesLocked(func(a string) bool { return on[a] != nil })
		for agency, units := range out {
			for i := range units {
				units[i].dirName = names.of(agency, units[i].user)
				units[i].dirLabel = on[agency].DirCallsign && units[i].dirName != ""
			}
		}
	}
	return out
}

// takPosRoute: where an agency's dots go: its own connection (target = the
// agency ID) and the master (takMasterTarget) when its items go out there.
func (s *Server) takPosRoute(agency string) map[string]*takConn {
	out := map[string]*takConn{}
	if tc := s.takConnFor(agency); tc != nil {
		out[agency] = tc
	}
	if mc := s.takMasterOutbound(agency); mc != nil {
		out[takMasterTarget] = mc
	}
	return out
}

// takSelfReported: callsign keys of the fresh TAK units an agency's consoles
// see (agencyTakConns, as takUnitOfNames) on the TAK server target goes to.
func (s *Server) takSelfReported(agency string, target *takConn, now time.Time) map[string]bool {
	seen := map[string]bool{}
	for _, tc := range s.agencyTakConns(agency) {
		if tc != target && !takSameServer(tc, target) {
			continue
		}
		tc.mu.Lock()
		for _, u := range tc.units {
			if now.Before(u.Stale) && validFix(u.Lat, u.Lon) {
				seen[callsignKey(u.Callsign)] = true
			}
		}
		tc.mu.Unlock()
	}
	return seen
}

// pass brings every TAK connection up to date: sends what is due, withdraws
// what is no longer wanted.
func (p *takPosRelay) pass() {
	p.run.Lock()
	defer p.run.Unlock()
	s := p.s
	now := p.now()
	server := s.lmrServerID()
	cands := s.takPosCandidates(now)
	p.camAzimuths(cands)

	// Wanted, per target: unit key -> item.
	type wantUnit struct {
		item   takPosItem
		agency string
		fixAt  time.Time
		aged   bool
	}
	want := map[string]map[string]wantUnit{}
	conns := map[string]*takConn{}
	agencies := make([]string, 0, len(cands))
	for a := range cands {
		agencies = append(agencies, a)
	}
	sort.Strings(agencies)
	for _, agency := range agencies {
		for target, tc := range s.takPosRoute(agency) {
			conns[target] = tc
			self := s.takSelfReported(agency, tc, now)
			for _, u := range cands[agency] {
				if self[callsignKey(u.user)] || (u.dirName != "" && self[callsignKey(u.dirName)]) {
					continue // its own TAK client is there: no second dot
				}
				label := u.user
				if u.dirLabel {
					label = u.dirName
				}
				if target == takMasterTarget {
					label += " (" + u.agencyName + ")"
				}
				if want[target] == nil {
					want[target] = map[string]wantUnit{}
				}
				key := takPosKey(agency, u.user)
				it := takPosItem{UID: takPosUID(server, agency, u.user), Callsign: label, Color: u.color, Loc: u.loc,
					Contact: u.contact, Video: u.video, VideoName: u.user}
				if u.video != "" {
					it.Cone = true
					it.Azimuth, it.AzimuthKnown = p.camDir[key]
				}
				want[target][key] = wantUnit{agency: agency, fixAt: u.loc.At, aged: u.aged, item: it}
			}
		}
	}

	// Targets: every one wanted or with something sent or pending.
	targets := map[string]bool{}
	for t := range want {
		targets[t] = true
	}
	for t := range p.sent {
		targets[t] = true
	}
	for t := range p.pending {
		targets[t] = true
	}
	for t := range targets {
		if conns[t] == nil {
			if t == takMasterTarget {
				conns[t] = s.takMasterConn()
			} else {
				conns[t] = s.takConnFor(t)
			}
		}
	}

	sentNow := map[string]int{} // agency -> events written this pass
	for target := range targets {
		tc := conns[target]
		up := false
		if tc != nil {
			tc.mu.Lock()
			up = tc.status == "connected" && tc.conn != nil
			since := tc.since
			tc.mu.Unlock()
			if up && !since.Equal(p.since[target]) {
				// A new session: the TAK server gets every dot again now.
				p.since[target] = since
				for _, st := range p.sent[target] {
					st.sentAt = time.Time{}
				}
			}
		}
		if !up {
			// Down or gone: what it carried is stale on every map after
			// takPosStale, so it is forgotten then (and sent afresh if the
			// link comes back). A contact stays in ATAK's list when stale,
			// so it (and a dot with a cone) waits to be withdrawn instead.
			for key, st := range p.sent[target] {
				if now.Sub(st.sentAt) > takPosStale {
					delete(p.sent[target], key)
					if st.item.lingers() {
						if p.pending[target] == nil {
							p.pending[target] = map[string]takPosPending{}
						}
						p.pending[target][st.item.UID] = takPosPending{item: st.item, since: now}
					}
				}
			}
		}
		// A dot that has carried a cone keeps a <sensor>, collapsed while its
		// camera is off: leaving it out would leave the cone on the map.
		for key, w := range want[target] {
			st := p.sent[target][key]
			if !w.item.Cone && ((st != nil && st.item.Cone) || p.pending[target][w.item.UID].item.Cone) {
				w.item.Cone = true
				want[target][key] = w
			}
		}
		var b strings.Builder
		var withdrawn []string

		// No longer wanted: withdraw (now, or when the link is back). A unit
		// whose fix only aged is left to go stale and then forgotten; in
		// contact form it is withdrawn then, as ATAK keeps a stale contact
		// (greyed) in its list rather than dropping it; so is a dot with a cone.
		for key, st := range p.sent[target] {
			if w, ok := want[target][key]; ok {
				if !w.aged || !(st.sentAt.IsZero() || now.Sub(st.sentAt) > takPosStale) {
					continue
				}
				if !st.item.lingers() {
					delete(p.sent[target], key)
					continue
				}
			}
			delete(p.sent[target], key)
			if p.pending[target] == nil {
				p.pending[target] = map[string]takPosPending{}
			}
			p.pending[target][st.item.UID] = takPosPending{item: st.item, since: now}
		}
		wantUID := make(map[string]bool, len(want[target]))
		for _, w := range want[target] {
			wantUID[w.item.UID] = !w.aged
		}
		for uid, pd := range p.pending[target] {
			switch {
			case now.Sub(pd.since) > takPosStale && (!pd.item.lingers() || now.Sub(pd.since) > takPosContactKeep):
				delete(p.pending[target], uid) // stale on every map by now (one that lingers: given up)
			case wantUID[uid]:
				// Wanted again: dropped once it is sent below, not before, so
				// it is still withdrawn if that never happens.
			case up:
				b.WriteString(takPositionWithdrawCoT(pd.item, now))
				withdrawn = append(withdrawn, uid)
			}
		}

		// Due: never sent, a new fix after the minimum gap, the keep-alive,
		// what is shown changed (name, colour, contact form), or the body
		// cam came on or went off (at once). While the camera is on also when
		// the unit moved, the camera turned or its link changed, after
		// takCamMinGap.
		type due struct {
			key    string
			sentAt time.Time
		}
		var dues []due
		if up {
			for key, w := range want[target] {
				st := p.sent[target][key]
				switch {
				case w.aged && (st == nil || st.item.Video == "" || w.item.Video != ""):
					// No fresh fix: nothing new (but a camera gone off is told).
				case st == nil, st.sentAt.IsZero(),
					w.fixAt.After(st.fixAt) && now.Sub(st.sentAt) >= takPosMinGap,
					now.Sub(st.sentAt) >= takPosKeepAlive,
					st.item.Callsign != w.item.Callsign || st.item.Color != w.item.Color,
					st.item.Contact != w.item.Contact,
					(st.item.Video == "") != (w.item.Video == ""),
					w.item.Video != "" && now.Sub(st.sentAt) >= takCamMinGap &&
						(st.item.Video != w.item.Video || takCamMoved(st.item, w.item)):
					d := due{key: key}
					if st != nil {
						d.sentAt = st.sentAt
					}
					dues = append(dues, d)
				}
			}
		}
		sort.Slice(dues, func(i, j int) bool {
			if !dues[i].sentAt.Equal(dues[j].sentAt) {
				return dues[i].sentAt.Before(dues[j].sentAt)
			}
			return dues[i].key < dues[j].key
		})
		if len(dues) > takPosMaxPerPass {
			dues = dues[:takPosMaxPerPass]
		}
		for _, d := range dues {
			w := want[target][d.key]
			if st := p.sent[target][d.key]; st != nil && st.item.Contact && !w.item.Contact {
				// Out of the contact list: ATAK removes a contact only with
				// its map item, so delete and send it again as a plain dot.
				b.WriteString(cotDeleteCoT(w.item.UID, now))
			}
			stale := takPosStale
			if w.aged { // the camera went off: the old fix is not made fresh
				stale = p.sent[target][d.key].sentAt.Add(takPosStale).Sub(now)
			}
			b.WriteString(takPositionCoT(w.item, now, stale))
		}
		if b.Len() == 0 || !p.deliver(target, b.String()) {
			continue // not connected: kept as is; a reconnect sends it all
		}
		for _, uid := range withdrawn {
			delete(p.pending[target], uid)
		}
		for _, d := range dues {
			delete(p.pending[target], want[target][d.key].item.UID)
		}
		if len(p.pending[target]) == 0 {
			delete(p.pending, target)
		}
		if len(withdrawn) > 0 {
			log.Printf("TAK positions: %d unit(s) withdrawn from %q", len(withdrawn), lmrTargetName(target))
		}
		for _, d := range dues {
			w := want[target][d.key]
			if p.sent[target] == nil {
				p.sent[target] = map[string]*takPosSent{}
			}
			if p.sent[target][d.key] == nil {
				log.Printf("TAK positions: %q [%q] now sent to %q", w.item.Callsign, w.agency, lmrTargetName(target))
			}
			sentAt := now
			if w.aged {
				sentAt = d.sentAt
			}
			p.sent[target][d.key] = &takPosSent{item: w.item, agency: w.agency, fixAt: w.fixAt, sentAt: sentAt}
			sentNow[w.agency]++
		}
	}
	for t, m := range p.sent {
		if len(m) == 0 {
			delete(p.sent, t)
		}
	}
	for t := range p.since {
		if !targets[t] {
			delete(p.since, t)
		}
	}

	// Counters for the dashboard.
	units := map[string]map[string]bool{}
	for _, m := range p.sent {
		for key, st := range m {
			if units[st.agency] == nil {
				units[st.agency] = map[string]bool{}
			}
			units[st.agency][key] = true
		}
	}
	p.statMu.Lock()
	for a, st := range p.stats {
		st.units = units[a]
		if st.units == nil && st.lastAt.IsZero() {
			delete(p.stats, a)
		}
	}
	for a, u := range units {
		if p.stats[a] == nil {
			p.stats[a] = &takPosStat{}
		}
		p.stats[a].units = u
	}
	for a, n := range sentNow {
		if p.stats[a] == nil {
			p.stats[a] = &takPosStat{}
		}
		p.stats[a].lastAt = now
		p.stats[a].events += uint64(n)
	}
	p.statMu.Unlock()
}

// withdrawTarget takes every dot off one connection now (the master being
// switched off or removed), while it can still write.
func (p *takPosRelay) withdrawTarget(target string, tc *takConn) {
	p.run.Lock()
	defer p.run.Unlock()
	now := p.now()
	var b strings.Builder
	for _, st := range p.sent[target] {
		b.WriteString(takPositionWithdrawCoT(st.item, now))
	}
	for _, pd := range p.pending[target] {
		b.WriteString(takPositionWithdrawCoT(pd.item, now))
	}
	n := len(p.sent[target]) + len(p.pending[target])
	delete(p.sent, target)
	delete(p.pending, target)
	delete(p.since, target)
	if n > 0 && tc.send(b.String()) {
		log.Printf("TAK positions: %d unit(s) withdrawn from %q", n, lmrTargetName(target))
	}
}

// status: what the dashboard shows for agency.
func (p *takPosRelay) status(agency string) (units int, lastAt time.Time, events uint64) {
	p.statMu.Lock()
	defer p.statMu.Unlock()
	if st := p.stats[agency]; st != nil {
		return len(st.units), st.lastAt, st.events
	}
	return 0, time.Time{}, 0
}

// --- dashboard -------------------------------------------------------------------

// takPositionsStatus: the agency's setting and counters, for takStatusJSON.
func (s *Server) takPositionsStatus(agency string) map[string]interface{} {
	s.mu.RLock()
	var set TakPositions
	if a := s.agencies[agency]; a != nil && a.TakPositions != nil {
		set = *a.TakPositions
	}
	s.mu.RUnlock()
	units, lastAt, events := s.takPositions().status(agency)
	out := map[string]interface{}{
		"enabled": set.Enabled, "include_guests": !set.NoGuests, "include_app": !set.NoApp,
		"color": (&set).color(), "colors": takTeamColors, "contacts": set.Contacts, "directory_callsign": set.DirCallsign,
		"units": units, "events": events, "last_sent": "",
	}
	if !lastAt.IsZero() {
		out["last_sent"] = lastAt.Format(time.RFC3339)
	}
	var via []string
	for t := range s.takPosRoute(agency) {
		if t == takMasterTarget {
			via = append(via, "master")
		} else {
			via = append(via, "own")
		}
	}
	sort.Strings(via)
	out["via"] = via
	return out
}

// handleUpdateTakPositions sets an agency's "Send MeshRelay positions to TAK":
// that agency's admin, or a super admin for any agency. Fields left out keep
// their value.
//
//	PUT {"enabled": true, "include_guests": true, "include_app": true, "color": "Cyan", "contacts": false,
//	     "directory_callsign": false}
//	PUT {"agency_id": "alpha", "enabled": false}   (super admin)
func (s *Server) handleUpdateTakPositions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	var req struct {
		AgencyID      string  `json:"agency_id"`
		Enabled       *bool   `json:"enabled"`
		IncludeGuests *bool   `json:"include_guests"`
		IncludeApp    *bool   `json:"include_app"`
		Color         *string `json:"color"`
		Contacts      *bool   `json:"contacts"`
		DirCallsign   *bool   `json:"directory_callsign"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.AgencyID != "" && req.AgencyID != agencyID {
		if !isSuper {
			writeJSONError(w, http.StatusForbidden, "you can only change your own agency's setting")
			return
		}
		agencyID = req.AgencyID
	}
	if req.Color != nil && *req.Color != "" && !validTakTeamColor(*req.Color) {
		writeJSONError(w, http.StatusBadRequest, "unknown TAK team colour")
		return
	}
	s.mu.Lock()
	a := s.agencies[agencyID]
	if a == nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "agency not found")
		return
	}
	var next TakPositions
	if a.TakPositions != nil {
		next = *a.TakPositions
	}
	was, wasDir := next.Enabled, next.DirCallsign
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}
	if req.IncludeGuests != nil {
		next.NoGuests = !*req.IncludeGuests
	}
	if req.IncludeApp != nil {
		next.NoApp = !*req.IncludeApp
	}
	if req.Color != nil {
		next.Color = *req.Color
	}
	if req.Contacts != nil {
		next.Contacts = *req.Contacts
	}
	if req.DirCallsign != nil {
		next.DirCallsign = *req.DirCallsign
	}
	a.TakPositions = &next
	if next == (TakPositions{}) {
		a.TakPositions = nil
	}
	err := s.saveAgencies()
	s.mu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	s.takPositionsChanged()
	who := ""
	if sess := s.getSession(r); sess != nil {
		who = sess.Username
	}
	if was != next.Enabled {
		state := map[bool]string{true: "on", false: "off"}[next.Enabled]
		log.Printf("TAK positions: agency %q switched %s (by %q)", agencyID, state, nonEmpty(who, "admin"))
		s.activityLog.Add("tak_positions", who, "Send MeshRelay positions to TAK switched "+state, agencyID)
	}
	if wasDir != next.DirCallsign {
		state := map[bool]string{true: "on", false: "off"}[next.DirCallsign]
		log.Printf("TAK positions: agency %q naming with the directory callsign switched %s (by %q)", agencyID, state, nonEmpty(who, "admin"))
		s.activityLog.Add("tak_positions", who, "Name MeshRelay positions in TAK with the directory callsign switched "+state, agencyID)
	}
	json.NewEncoder(w).Encode(s.takStatusJSON(agencyID))
}
