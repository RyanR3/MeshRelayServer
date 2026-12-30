// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Handset management (docs/HANDSETS.md).
//
// An agency admin sets a handset profile on the dashboard: the settings of
// the agency's rugged handsets (Siyata SD7), which of them the user may not
// change, and the body camera stream setup. Every handset of the agency gets
// it, and the dashboard lists the agency's handsets with their last status.
//
//	HANDSET_REPORT  (0x49, phone -> server): UTF-8 JSON, at most 1024 bytes.
//	HANDSET_PROFILE (0x4A, server -> phone): u32 version | u16 len | UTF-8 JSON.
//	  version 0 with length 0 = the agency has no profile.
//
// Both travel only inside a phone's secure session, like every packet of a
// signed-in phone (handlePacket drops anything else, sendPacket never sends
// in plaintext). The profile is sent in answer to a report whose profile
// version differs from the agency's, and at once to every handset session
// that has reported when an admin saves or clears it; never to a session
// that has not reported.
//
// The profile is stored with the agency (agencies file, export/import). The
// body cam password and SRT passphrase are kept like the Zello bridge
// passwords: in the owner-only data file, never logged, never returned by
// the dashboard API (which says only whether one is set). The device list
// is memory only and rebuilds as handsets report.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	PacketTypeHandsetReport  byte = 0x49 // phone -> server
	PacketTypeHandsetProfile byte = 0x4A // server -> phone

	// handsetReportMax: the most JSON bytes a report may carry.
	handsetReportMax = 1024
	// handsetProfileMaxJSON: the most JSON bytes of a profile packet, so
	// the sealed datagram never fragments. A save that would be larger is
	// refused.
	handsetProfileMaxJSON = 1100
	// handsetReportEvery: reports closer together from one session are
	// dropped, unless the body cam state or address changed: up to
	// handsetChangesPer of those per handsetReportEvery are taken at once.
	handsetReportEvery = 10 * time.Second
	handsetChangesPer  = 6
	// handsetStrMax: report strings are cut to this many characters.
	handsetStrMax = 32
	// handsetMaxPerAgency: the device list keeps this many handsets per
	// agency (the oldest report goes first).
	handsetMaxPerAgency = 500
	// handsetMaxAge: a handset not heard from for this long leaves the list.
	handsetMaxAge = 30 * 24 * time.Hour

	handsetHostMax       = 253
	handsetPathMax       = 128
	handsetUserMax       = 64
	handsetPassMax       = 64
	handsetPassphraseMin = 10 // SRT's own limits
	handsetPassphraseMax = 79
)

// The setting ids of the SD7 profile and their types (docs/HANDSETS.md).
const (
	handsetBool   = 1
	handsetAction = 2
)

var handsetSettings = map[string]int{
	"top_display":       handsetBool,
	"night_mode":        handsetBool,
	"side_shortcuts":    handsetBool,
	"key_button1_press": handsetAction,
	"key_button1_hold":  handsetAction,
	"key_button2_press": handsetAction,
	"key_button2_hold":  handsetAction,
	"key_front_press":   handsetAction,
	"key_front_hold":    handsetAction,
	"key_knob_tap":      handsetAction,
	"channel_knob":      handsetBool,
	"sos_key":           handsetBool,
}

// handsetActions are the key actions an admin may assign. The handset's
// hidden handset_* actions are not among them.
var handsetActions = map[string]bool{
	"none": true, "night_mode": true, "speak_channel": true, "repeat_last": true,
	"out_of_service": true, "always_listen": true, "next_channel": true,
	"previous_channel": true, "flashlight": true, "body_cam": true,
	"contacts": true, // app V4.4.67; an older app ignores it
	"dual":     true, // newer than contacts; same
}

// handsetActionOn: may action be set on the key setting id? The lists of
// contacts and dual are worked with the channel knob, whose tap picks, so the
// tap cannot open them. With dual on, a hold of its key talks on channel B: it
// goes on a press only.
func handsetActionOn(id, action string) bool {
	switch action {
	case "contacts":
		return id != "key_knob_tap"
	case "dual":
		return strings.HasSuffix(id, "_press")
	}
	return handsetActions[action]
}

// fixDualHold turns dual on a hold, which an earlier build accepted, into none
// in a stored or imported profile, as the handset does. The version stays: the
// handset has it as none already.
func (p *HandsetProfile) fixDualHold() {
	if p == nil || p.SD7 == nil {
		return
	}
	for id, v := range p.SD7.Values {
		if v == "dual" && strings.HasSuffix(id, "_hold") {
			p.SD7.Values[id] = "none"
		}
	}
}

// handsetDefaultPorts: the port a protocol uses when none is given.
var handsetDefaultPorts = map[string]int{"rtsp": 8554, "rtsps": 8554, "rtmp": 1935, "srt": 8890}

var handsetQualities = map[string]bool{"low": true, "medium": true, "high": true}

// HandsetProfile is an agency's handset profile. Stored with the agency;
// replaced, never changed in place.
type HandsetProfile struct {
	SD7     *HandsetSD7     `json:"sd7,omitempty"`
	Bodycam *HandsetBodycam `json:"bodycam,omitempty"`
	// Viewer: where the dispatch console plays the body cam from and how the
	// stream is read back (handset_viewer.go). Server-side only: never in the 0x4A packet.
	Viewer *HandsetViewer `json:"viewer,omitempty"`
}

// HandsetSD7: setting values (bool or action id by setting) and the
// settings the user may not change.
type HandsetSD7 struct {
	Values map[string]interface{} `json:"values"`
	Locked []string               `json:"locked"`
}

// HandsetBodycam: the body camera stream setup. Pass and Passphrase are
// secrets: never logged, never returned by the dashboard API.
type HandsetBodycam struct {
	Enabled    bool   `json:"enabled"`
	Protocol   string `json:"protocol"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Path       string `json:"path"`
	User       string `json:"user"`
	Pass       string `json:"pass"`
	Passphrase string `json:"passphrase"`
	Quality    string `json:"quality"`
	KeepCopy   bool   `json:"keep_copy"`
	// Watermark: burn callsign, date/time and GPS position into the video;
	// nil = the handset keeps its own setting.
	Watermark *bool `json:"watermark,omitempty"`
	// Audio: include the handset microphone in the stream; nil = the handset
	// keeps its own setting.
	Audio *bool `json:"audio,omitempty"`
	// OnEmergency: start the body cam when the user raises an emergency;
	// nil = the handset keeps its own setting (on by default).
	OnEmergency *bool `json:"on_emergency,omitempty"`
	Locked      bool  `json:"locked"`
}

// --- validation -----------------------------------------------------------------

var (
	handsetHostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
	handsetPathRe = regexp.MustCompile(`^[A-Za-z0-9_.~/-]*$`)
	handsetUserRe = regexp.MustCompile(`^[A-Za-z0-9_.~-]*$`)
)

// validHandsetSecret: printable ASCII, no spaces (it goes into a stream URL).
func validHandsetSecret(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7E {
			return false
		}
	}
	return true
}

// normalizeHandsetProfile checks a profile and fills in its defaults. It
// returns the copy to store; p itself is not changed.
func normalizeHandsetProfile(p *HandsetProfile) (*HandsetProfile, error) {
	if p == nil {
		return nil, errors.New("no profile")
	}
	out := &HandsetProfile{}
	if p.SD7 != nil {
		sd7 := &HandsetSD7{Values: map[string]interface{}{}, Locked: []string{}}
		if len(p.SD7.Values) > len(handsetSettings) || len(p.SD7.Locked) > len(handsetSettings) {
			return nil, errors.New("too many settings")
		}
		for id, v := range p.SD7.Values {
			kind, ok := handsetSettings[id]
			if !ok {
				return nil, fmt.Errorf("unknown setting %q", printable(id, 40))
			}
			switch kind {
			case handsetBool:
				b, ok := v.(bool)
				if !ok {
					return nil, fmt.Errorf("setting %s must be on or off", id)
				}
				sd7.Values[id] = b
			case handsetAction:
				a, ok := v.(string)
				if !ok || !handsetActionOn(id, a) {
					return nil, fmt.Errorf("setting %s: %q is not a key action that can be set", id, printable(fmt.Sprint(v), 40))
				}
				sd7.Values[id] = a
			}
		}
		seen := map[string]bool{}
		for _, id := range p.SD7.Locked {
			if _, ok := handsetSettings[id]; !ok {
				return nil, fmt.Errorf("unknown setting %q", printable(id, 40))
			}
			if !seen[id] {
				seen[id] = true
				sd7.Locked = append(sd7.Locked, id)
			}
		}
		sort.Strings(sd7.Locked)
		if len(sd7.Values) > 0 || len(sd7.Locked) > 0 {
			out.SD7 = sd7
		}
	}
	if p.Bodycam != nil {
		b := *p.Bodycam
		b.Protocol = strings.ToLower(strings.TrimSpace(b.Protocol))
		if b.Protocol == "" {
			b.Protocol = "rtsp"
		}
		if _, ok := handsetDefaultPorts[b.Protocol]; !ok {
			return nil, errors.New("body cam protocol must be RTSP, RTSPS, RTMP or SRT")
		}
		b.Host = strings.TrimSpace(b.Host)
		if strings.HasPrefix(b.Host, "[") && strings.HasSuffix(b.Host, "]") {
			b.Host = b.Host[1 : len(b.Host)-1]
		}
		if len(b.Host) > handsetHostMax {
			return nil, fmt.Errorf("body cam server address is too long (max %d characters)", handsetHostMax)
		}
		if b.Host != "" && !handsetHostRe.MatchString(b.Host) && net.ParseIP(b.Host) == nil {
			return nil, errors.New("body cam server address must be a host name or IP address only (no scheme, port or path)")
		}
		if b.Enabled && b.Host == "" {
			return nil, errors.New("body cam server address is required")
		}
		if b.Port == 0 {
			b.Port = handsetDefaultPorts[b.Protocol]
		}
		if b.Port < 1 || b.Port > 65535 {
			return nil, errors.New("body cam port must be 1-65535")
		}
		b.Path = strings.TrimLeft(strings.TrimSpace(b.Path), "/")
		if b.Path == "" {
			b.Path = "{callsign}"
		}
		if len(b.Path) > handsetPathMax {
			return nil, fmt.Errorf("body cam stream path is too long (max %d characters)", handsetPathMax)
		}
		if !handsetPathRe.MatchString(strings.ReplaceAll(b.Path, "{callsign}", "x")) ||
			strings.Contains(b.Path, "..") || strings.Contains(b.Path, "//") {
			return nil, errors.New("body cam stream path may use letters, digits, _ . ~ - / and {callsign} only")
		}
		if len(b.User) > handsetUserMax || !handsetUserRe.MatchString(b.User) {
			return nil, fmt.Errorf("body cam username may use letters, digits and _ . ~ - only (max %d characters)", handsetUserMax)
		}
		if len(b.Pass) > handsetPassMax || !validHandsetSecret(b.Pass) {
			return nil, fmt.Errorf("body cam password must be at most %d characters, without spaces or accents", handsetPassMax)
		}
		if b.Passphrase != "" && (len(b.Passphrase) < handsetPassphraseMin || len(b.Passphrase) > handsetPassphraseMax ||
			!validHandsetSecret(b.Passphrase)) {
			return nil, fmt.Errorf("SRT passphrase must be %d-%d characters, without spaces or accents", handsetPassphraseMin, handsetPassphraseMax)
		}
		b.Quality = strings.ToLower(strings.TrimSpace(b.Quality))
		if b.Quality == "" {
			b.Quality = "low"
		}
		if !handsetQualities[b.Quality] {
			return nil, errors.New("body cam quality must be low, medium or high")
		}
		if b.Watermark != nil { // its own copy: nil, true or false
			wm := *b.Watermark
			b.Watermark = &wm
		}
		if b.Audio != nil {
			au := *b.Audio
			b.Audio = &au
		}
		if b.OnEmergency != nil {
			oe := *b.OnEmergency
			b.OnEmergency = &oe
		}
		out.Bodycam = &b
	}
	if p.Viewer != nil {
		v, err := normalizeHandsetViewer(p.Viewer)
		if err != nil {
			return nil, err
		}
		out.Viewer = v
	}
	// Only what the handset gets counts against the packet limit (the
	// viewer is not in it).
	if n := len(handsetWireJSON(out)); n > handsetProfileMaxJSON {
		return nil, handsetTooLarge(out, n)
	}
	return out, nil
}

// handsetTooLarge says how far over the limit a profile is and which of
// its text fields to shorten, longest first.
func handsetTooLarge(p *HandsetProfile, n int) error {
	msg := fmt.Sprintf("The profile is %d bytes; a handset takes at most %d.", n, handsetProfileMaxJSON)
	if b := p.Bodycam; b != nil && b.Enabled {
		type field struct {
			name string
			n    int
		}
		fs := []field{{"server address", len(b.Host)}, {"stream path", len(b.Path)}, {"username", len(b.User)}, {"password", len(b.Pass)}}
		if b.Protocol == "srt" {
			fs = append(fs, field{"SRT passphrase", len(b.Passphrase)})
		}
		sort.SliceStable(fs, func(i, j int) bool { return fs[i].n > fs[j].n })
		var names []string
		for _, f := range fs {
			if f.n > 0 {
				names = append(names, fmt.Sprintf("%s (%d)", f.name, f.n))
			}
		}
		if len(names) > 0 {
			return errors.New(msg + " Shorten the body cam " + strings.Join(names, ", ") + ", or manage fewer settings.")
		}
	}
	return errors.New(msg + " Manage fewer settings.")
}

// --- the wire -------------------------------------------------------------------

// handsetWireJSON is the profile as the handset gets it. Body cam setup is
// sent only when the server manages it (enabled); the passphrase only for
// SRT.
func handsetWireJSON(p *HandsetProfile) []byte {
	type wire struct {
		V       int             `json:"v"`
		SD7     *HandsetSD7     `json:"sd7,omitempty"`
		Bodycam *HandsetBodycam `json:"bodycam,omitempty"`
	}
	w := wire{V: 1}
	if p != nil {
		w.SD7 = p.SD7
		if p.Bodycam != nil && p.Bodycam.Enabled {
			b := *p.Bodycam
			if b.Protocol != "srt" {
				b.Passphrase = ""
			}
			w.Bodycam = &b
		}
	}
	buf := new(bytes.Buffer)
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	enc.Encode(w)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// buildHandsetProfile builds a 0x4A. js nil (or version 0) = no profile.
func buildHandsetProfile(version uint32, js []byte) []byte {
	if version == 0 {
		js = nil
	}
	b := make([]byte, 7, 7+len(js))
	b[0] = PacketTypeHandsetProfile
	binary.BigEndian.PutUint32(b[1:5], version)
	binary.BigEndian.PutUint16(b[5:7], uint16(len(js)))
	return append(b, js...)
}

// ParseHandsetProfile parses a whole 0x4A the way a handset does (tests).
func ParseHandsetProfile(data []byte) (uint32, []byte, error) {
	if len(data) < 7 || data[0] != PacketTypeHandsetProfile {
		return 0, nil, errors.New("not a handset profile packet")
	}
	v := binary.BigEndian.Uint32(data[1:5])
	n := int(binary.BigEndian.Uint16(data[5:7]))
	if n > len(data)-7 {
		return 0, nil, errLengthExceedsPacket
	}
	return v, data[7 : 7+n], nil
}

// HandsetReport is a parsed 0x49, with every string cut to handsetStrMax
// characters and every number clamped to its range.
type HandsetReport struct {
	V       int    `json:"v"`
	Make    string `json:"make"`
	Model   string `json:"model"`
	Android int    `json:"android"`
	App     string `json:"app"`
	VC      int    `json:"vc"`
	Batt    int    `json:"batt"`
	Chg     bool   `json:"chg"`
	Net     string `json:"net"`
	Sig     int    `json:"sig"`
	Cam     string `json:"cam"`
	Profile uint32 `json:"profile"`
	// URL: the address the body cam publishes to, login included
	// (handset_viewer.go). Kept only on the session's client record, never
	// in the device list, on disk or in a log; "" when absent or invalid.
	URL string `json:"url,omitempty"`
	// Video: the version of the video access packets the app knows
	// (docs/HANDSET_VIDEO.md); 0 = none, it is never asked.
	Video int `json:"video,omitempty"`
}

// ParseHandsetReport parses the body after the type byte. Unknown fields are
// ignored; v and make are required.
func ParseHandsetReport(data []byte) (*HandsetReport, error) {
	if len(data) > handsetReportMax {
		return nil, errors.New("handset report too large")
	}
	if !utf8.Valid(data) {
		return nil, errors.New("handset report is not UTF-8")
	}
	var raw struct {
		V       *float64 `json:"v"`
		Make    *string  `json:"make"`
		Model   string   `json:"model"`
		Android float64  `json:"android"`
		App     string   `json:"app"`
		VC      float64  `json:"vc"`
		Batt    float64  `json:"batt"`
		Chg     bool     `json:"chg"`
		Net     string   `json:"net"`
		Sig     float64  `json:"sig"`
		Cam     string   `json:"cam"`
		Profile float64  `json:"profile"`
		URL     string   `json:"url"`
		Video   float64  `json:"video"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, errors.New("handset report is not valid JSON")
	}
	if raw.V == nil || raw.Make == nil {
		return nil, errors.New("handset report lacks v or make")
	}
	clamp := func(f, lo, hi float64) float64 {
		if math.IsNaN(f) || f < lo {
			return lo
		}
		if f > hi {
			return hi
		}
		return f
	}
	str := func(v string) string { return printable(v, handsetStrMax) }
	return &HandsetReport{
		V:       int(clamp(*raw.V, 0, 255)),
		Make:    str(*raw.Make),
		Model:   str(raw.Model),
		Android: int(clamp(raw.Android, 0, 1000)),
		App:     str(raw.App),
		VC:      int(clamp(raw.VC, 0, math.MaxInt32)),
		Batt:    int(clamp(raw.Batt, 0, 100)),
		Chg:     raw.Chg,
		Net:     str(raw.Net),
		Sig:     int(clamp(raw.Sig, 0, 4)),
		Cam:     str(raw.Cam),
		Profile: uint32(clamp(raw.Profile, 0, math.MaxUint32)),
		URL:     validReportURL(raw.URL), // an invalid address is left out, the rest kept
		Video:   int(clamp(raw.Video, 0, 255)),
	}, nil
}

// SerializeHandsetReport builds a 0x49 (the phone's side; tests).
func SerializeHandsetReport(r *HandsetReport) []byte {
	js, _ := json.Marshal(r)
	return append([]byte{PacketTypeHandsetReport}, js...)
}

// --- the agency's current profile ---------------------------------------------

// handsetVersion is the profile version handsets should have applied: the
// agency's counter while it has a profile, 0 when it has none.
func (a *Agency) handsetVersion() uint32 {
	if a == nil || a.HandsetProfile == nil {
		return 0
	}
	return a.HandsetProfileVersion
}

// handsetPacket is the 0x4A for the agency's current profile.
func (a *Agency) handsetPacket() []byte {
	v := a.handsetVersion()
	if v == 0 {
		return buildHandsetProfile(0, nil)
	}
	return buildHandsetProfile(v, handsetWireJSON(a.HandsetProfile))
}

// nextHandsetVersion: the counter after one more save or clear (never 0).
func nextHandsetVersion(v uint32) uint32 {
	if v == math.MaxUint32 {
		return 1
	}
	return v + 1
}

// --- the device list ------------------------------------------------------------

// handsetEntry is the last report of one login of an agency.
type handsetEntry struct {
	Login    string
	Callsign string
	Report   HandsetReport
	At       time.Time
	addr     string // the session that sent it, or its next one (joined)
	joined   bool   // Callsign and addr are a later sign-in's (handset_rename.go)
}

type handsetStore struct {
	mu sync.Mutex
	// by agency, then login key (lower case)
	agencies map[string]map[string]*handsetEntry
}

// put records a report, dropping entries past handsetMaxAge and, when the
// agency is full, its oldest.
func (h *handsetStore) put(agency string, e *handsetEntry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.agencies == nil {
		h.agencies = map[string]map[string]*handsetEntry{}
	}
	h.pruneLocked(agency, e.At)
	m := h.agencies[agency]
	if m == nil {
		m = map[string]*handsetEntry{}
		h.agencies[agency] = m
	}
	key := strings.ToLower(e.Login)
	if _, ok := m[key]; !ok && len(m) >= handsetMaxPerAgency {
		var oldK string
		var oldAt time.Time
		for k, x := range m {
			if oldK == "" || x.At.Before(oldAt) {
				oldK, oldAt = k, x.At
			}
		}
		delete(m, oldK)
	}
	m[key] = e
}

// pruneLocked drops an agency's entries older than handsetMaxAge.
func (h *handsetStore) pruneLocked(agency string, now time.Time) {
	m := h.agencies[agency]
	for k, x := range m {
		if now.Sub(x.At) > handsetMaxAge {
			delete(m, k)
		}
	}
	if len(m) == 0 {
		delete(h.agencies, agency)
	}
}

// get returns a copy of login's entry.
func (h *handsetStore) get(agency, login string) (handsetEntry, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.agencies[agency][strings.ToLower(login)]; e != nil && e.Login == login {
		return *e, true
	}
	return handsetEntry{}, false
}

// moved: login's handset signed in as callsign at addr. Its last report stays.
func (h *handsetStore) moved(agency, login, callsign, addr string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.agencies[agency][strings.ToLower(login)]; e != nil && e.Login == login {
		cp := *e // list hands out copies; entries are replaced, not changed
		cp.Callsign, cp.addr, cp.joined = callsign, addr, true
		h.agencies[agency][strings.ToLower(login)] = &cp
	}
}

// has: login is in the agency's device list.
func (h *handsetStore) has(agency, login string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked(agency, now)
	e := h.agencies[agency][strings.ToLower(login)]
	return e != nil && e.Login == login
}

// list returns copies of an agency's entries.
func (h *handsetStore) list(agency string, now time.Time) []handsetEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked(agency, now)
	out := make([]handsetEntry, 0, len(h.agencies[agency]))
	for _, e := range h.agencies[agency] {
		out = append(out, *e)
	}
	return out
}

// --- the packets ----------------------------------------------------------------

// handleHandsetReport stores a handset's report and answers with the
// agency's profile when the handset has another version applied.
func (s *Server) handleHandsetReport(r *HandsetReport, addr *net.UDPAddr) {
	if r == nil || !s.isAuthenticated(addr) {
		return
	}
	now := time.Now()
	s.mu.Lock()
	c, _ := s.findClientByAddr(addr)
	if c == nil || c.AgencyID == "" || isConsoleAddr(addr) {
		s.mu.Unlock()
		return
	}
	// The stream address is kept only while the camera is on, and never for
	// a unit whose position is withheld (Out of service).
	newURL := ""
	if handsetCamOn(r.Cam) && !s.positionWithheld(c.AgencyID, c.Username) {
		newURL = r.URL
	}
	videoChanged := !c.HandsetReported || r.Cam != c.handsetCam || newURL != c.handsetURL
	if !c.handsetAt.IsZero() && now.Sub(c.handsetAt) < handsetReportEvery {
		// Too soon after the last one: taken only for a body cam change (the
		// console shows it at once), a few per period.
		if !videoChanged {
			s.mu.Unlock()
			return
		}
		if now.Sub(c.handsetChangesAt) >= handsetReportEvery {
			c.handsetChangesAt, c.handsetChanges = now, 0
		}
		if c.handsetChanges >= handsetChangesPer {
			s.mu.Unlock()
			return
		}
		c.handsetChanges++
	}
	c.handsetAt = now
	flagBefore := s.bodycamViewableLocked(c)
	c.HandsetReported = true
	if c.direct == nil {
		c.direct = &handsetTalk{}
	}
	c.handsetCam = r.Cam
	c.handsetURL = newURL
	if flag := s.bodycamViewableLocked(c); flag != flagBefore {
		s.consolesRefreshLocked(c.AgencyID) // the consoles' unit list now (handset_viewer.go)
		if flag == "" {
			s.bodycamRelays.endUnit(c.AgencyID, c.Username, bcErrStopped)
		}
	}
	agency, callsign := c.AgencyID, c.Username
	login := c.Username
	if u := s.accountFor(c); u != nil {
		login = u.Username
		s.handsetReportedAsLocked(u, callsign) // handset_assign.go
	}
	var pkt []byte
	if a := s.agencies[agency]; r.Profile != a.handsetVersion() {
		pkt = a.handsetPacket()
	}
	s.mu.Unlock()

	listed := *r
	listed.URL = "" // the device list never holds the stream address
	s.handsets.put(agency, &handsetEntry{Login: login, Callsign: callsign, Report: listed, At: now, addr: addr.String()})
	if videoChanged {
		s.takPositionsChanged() // the TAK position carries the video link (tak_positions.go)
	}
	if pkt != nil {
		s.sendPacket(pkt, addr) // inside the session only (sendPacket)
	}
}

// pushHandsetProfile sends the agency's current profile to every session of
// it that has sent a handset report. Returns how many got it.
func (s *Server) pushHandsetProfile(agencyID string) int {
	s.mu.RLock()
	a := s.agencies[agencyID]
	if a == nil {
		s.mu.RUnlock()
		return 0
	}
	pkt := a.handsetPacket()
	seen := map[string]bool{}
	var addrs []*net.UDPAddr
	s.eachClientOfLocked(map[string]bool{agencyID: true}, func(c *Client) {
		if c.HandsetReported && c.Addr != nil && !isConsoleAddr(c.Addr) && !seen[c.Addr.String()] {
			seen[c.Addr.String()] = true
			addrs = append(addrs, c.Addr)
		}
	})
	s.mu.RUnlock()
	for _, addr := range addrs {
		s.sendPacket(pkt, addr)
	}
	return len(addrs)
}

// --- dashboard API --------------------------------------------------------------
//
// GET  /api/my-agency/handset-profile        [{agency_id, agency_name, version, has_profile, sd7, bodycam, size, max_size}]
//      (an agency admin: its own agency; a super admin: every agency, or ?agency=)
// PUT  /api/my-agency/handset-profile        {agency_id (super admin), sd7, bodycam}
// POST /api/my-agency/handset-profile/clear  {agency_id (super admin)}
// GET  /api/my-agency/handsets/people        (handset_assign.go)
// POST /api/my-agency/handsets/assign        (handset_assign.go)
// GET  /api/my-agency/handsets               [{agency_id, agency_name, version, handsets[]}]
// .../handsets/video...                      (handset_video_web.go)
//
// The body cam password and SRT passphrase are write-only: a read says only
// whether one is set ("pass_set", "passphrase_set"); a save without the field
// keeps the stored one, an empty string clears it.

type handsetBodycamJSON struct {
	Enabled       bool   `json:"enabled"`
	Protocol      string `json:"protocol"`
	Host          string `json:"host"`
	Port          int    `json:"port"`
	Path          string `json:"path"`
	User          string `json:"user"`
	PassSet       bool   `json:"pass_set"`
	PassphraseSet bool   `json:"passphrase_set"`
	Quality       string `json:"quality"`
	KeepCopy      bool   `json:"keep_copy"`
	Watermark     *bool  `json:"watermark"`    // null = the handset decides
	Audio         *bool  `json:"audio"`        // null = the handset decides
	OnEmergency   *bool  `json:"on_emergency"` // null = the handset decides
	Locked        bool   `json:"locked"`
}

type handsetProfileJSON struct {
	AgencyID   string              `json:"agency_id"`
	AgencyName string              `json:"agency_name"`
	Version    uint32              `json:"version"` // what handsets should have applied (0 = none)
	HasProfile bool                `json:"has_profile"`
	SD7        *HandsetSD7         `json:"sd7"`
	Bodycam    *handsetBodycamJSON `json:"bodycam"`
	Viewer     *handsetViewerJSON  `json:"viewer"`
	Size       int                 `json:"size"`
	MaxSize    int                 `json:"max_size"`
}

// handsetProfileOf is the dashboard's view of an agency's profile: never
// the secrets. Caller holds s.mu.
func handsetProfileOf(a *Agency) handsetProfileJSON {
	out := handsetProfileJSON{AgencyID: a.ID, AgencyName: a.Name, Version: a.handsetVersion(),
		HasProfile: a.HandsetProfile != nil, MaxSize: handsetProfileMaxJSON}
	if p := a.HandsetProfile; p != nil {
		out.SD7 = p.SD7
		if b := p.Bodycam; b != nil {
			out.Bodycam = &handsetBodycamJSON{Enabled: b.Enabled, Protocol: b.Protocol, Host: b.Host, Port: b.Port,
				Path: b.Path, User: b.User, PassSet: b.Pass != "", PassphraseSet: b.Passphrase != "",
				Quality: b.Quality, KeepCopy: b.KeepCopy, Watermark: b.Watermark, Audio: b.Audio,
				OnEmergency: b.OnEmergency, Locked: b.Locked}
		}
		if v := p.Viewer; v != nil {
			proto, port := v.read()
			out.Viewer = &handsetViewerJSON{URL: v.URL, ReadProtocol: proto, ReadPort: port}
		}
		out.Size = len(handsetWireJSON(p))
	}
	return out
}

// handsetScope: the agencies the caller sees: its own (all false); a super
// admin all of them, or the one named in ?agency=. Takes s.mu.
func (s *Server) handsetScope(r *http.Request) (agencyID string, all bool) {
	agencyID, all = s.callerAgency(r)
	if all {
		if q := r.URL.Query().Get("agency"); q != "" {
			return q, false
		}
	}
	return agencyID, all
}

// handsetAgenciesLocked: the agencies of a handsetScope, by name (guest
// events only when named). Caller holds s.mu, so the scope is worked out
// before: a second RLock hangs when a writer came in between.
func (s *Server) handsetAgenciesLocked(agencyID string, isSuper bool) []*Agency {
	var out []*Agency
	for id, a := range s.agencies {
		if (isSuper && !strings.HasPrefix(id, "event-")) || (!isSuper && id == agencyID) {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

func (s *Server) handleGetHandsetProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, all := s.handsetScope(r)
	s.mu.RLock()
	out := []handsetProfileJSON{}
	for _, a := range s.handsetAgenciesLocked(agencyID, all) {
		out = append(out, handsetProfileOf(a))
	}
	s.mu.RUnlock()
	json.NewEncoder(w).Encode(out)
}

func (s *Server) handleUpdateHandsetProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	var req struct {
		AgencyID string      `json:"agency_id"` // super admin only
		SD7      *HandsetSD7 `json:"sd7"`
		Bodycam  *struct {
			Enabled     bool    `json:"enabled"`
			Protocol    string  `json:"protocol"`
			Host        string  `json:"host"`
			Port        int     `json:"port"`
			Path        string  `json:"path"`
			User        string  `json:"user"`
			Pass        *string `json:"pass"`       // nil = keep the stored one
			Passphrase  *string `json:"passphrase"` // nil = keep the stored one
			Quality     string  `json:"quality"`
			KeepCopy    bool    `json:"keep_copy"`
			Watermark   *bool   `json:"watermark"`    // nil = the handset decides
			Audio       *bool   `json:"audio"`        // nil = the handset decides
			OnEmergency *bool   `json:"on_emergency"` // nil = the handset decides
			Locked      bool    `json:"locked"`
		} `json:"bodycam"`
		Viewer *struct {
			URL          string `json:"url"`
			ReadProtocol string `json:"read_protocol"` // "" = rtsp
			ReadPort     int    `json:"read_port"`     // 0 = the protocol's default
		} `json:"viewer"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if isSuper && req.AgencyID != "" {
		agencyID = req.AgencyID
	}

	s.mu.Lock()
	a := s.agencies[agencyID]
	if a == nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "agency not found")
		return
	}
	in := &HandsetProfile{SD7: req.SD7}
	if rb := req.Bodycam; rb != nil {
		b := &HandsetBodycam{Enabled: rb.Enabled, Protocol: rb.Protocol, Host: rb.Host, Port: rb.Port, Path: rb.Path,
			User: rb.User, Quality: rb.Quality, KeepCopy: rb.KeepCopy, Watermark: rb.Watermark, Audio: rb.Audio,
			OnEmergency: rb.OnEmergency, Locked: rb.Locked}
		if old := a.HandsetProfile; old != nil && old.Bodycam != nil {
			b.Pass, b.Passphrase = old.Bodycam.Pass, old.Bodycam.Passphrase
		}
		if rb.Pass != nil {
			b.Pass = *rb.Pass
		}
		if rb.Passphrase != nil {
			b.Passphrase = *rb.Passphrase
		}
		in.Bodycam = b
	}
	if rv := req.Viewer; rv != nil {
		in.Viewer = &HandsetViewer{URL: rv.URL, ReadProtocol: rv.ReadProtocol, ReadPort: rv.ReadPort}
	}
	p, err := normalizeHandsetProfile(in)
	if err != nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	prevP, prevV := a.HandsetProfile, a.HandsetProfileVersion
	// A save that changes nothing a handset gets (only the console viewer,
	// or nothing at all) keeps the version and sends nothing.
	same := prevP != nil && bytes.Equal(handsetWireJSON(prevP), handsetWireJSON(p))
	a.HandsetProfile = p
	if !same {
		a.HandsetProfileVersion = nextHandsetVersion(prevV)
	}
	result := handsetProfileOf(a)
	s.mu.Unlock()

	if !s.saveHandsetProfile(w, agencyID, prevP, prevV) {
		return
	}
	s.takPositionsChanged() // the video link follows the read settings (tak_positions.go)
	if same {
		log.Printf("Handset profile for agency %s saved (version %d, unchanged for handsets: nothing sent)", agencyID, result.Version)
	} else {
		n := s.pushHandsetProfile(agencyID)
		log.Printf("Handset profile for agency %s saved (version %d), sent to %d handset(s)", agencyID, result.Version, n)
	}
	json.NewEncoder(w).Encode(result)
}

func (s *Server) handleClearHandsetProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	var req struct {
		AgencyID string `json:"agency_id"` // super admin only
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if isSuper && req.AgencyID != "" {
		agencyID = req.AgencyID
	}
	s.mu.Lock()
	a := s.agencies[agencyID]
	if a == nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "agency not found")
		return
	}
	prevP, prevV := a.HandsetProfile, a.HandsetProfileVersion
	a.HandsetProfile = nil
	a.HandsetProfileVersion = nextHandsetVersion(prevV) // the next save gets a new number
	result := handsetProfileOf(a)
	s.mu.Unlock()

	if !s.saveHandsetProfile(w, agencyID, prevP, prevV) {
		return
	}
	n := s.pushHandsetProfile(agencyID)
	log.Printf("Handset profile for agency %s removed, sent to %d handset(s)", agencyID, n)
	json.NewEncoder(w).Encode(result)
}

// saveHandsetProfile writes the agencies file; when that fails the agency's
// previous profile is put back and the error answered.
func (s *Server) saveHandsetProfile(w http.ResponseWriter, agencyID string, prevP *HandsetProfile, prevV uint32) bool {
	s.mu.RLock()
	err := s.saveAgencies()
	s.mu.RUnlock()
	if err == nil {
		return true
	}
	s.mu.Lock()
	if a := s.agencies[agencyID]; a != nil {
		a.HandsetProfile, a.HandsetProfileVersion = prevP, prevV
	}
	s.mu.Unlock()
	writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
	return false
}

type handsetJSON struct {
	Login    string `json:"login"`
	Callsign string `json:"callsign"`
	Make     string `json:"make"`
	Model    string `json:"model"`
	Android  int    `json:"android"`
	App      string `json:"app"`
	VC       int    `json:"vc"`
	Batt     int    `json:"batt"`
	Chg      bool   `json:"chg"`
	Net      string `json:"net"`
	Sig      int    `json:"sig"`
	Cam      string `json:"cam"`
	Profile  uint32 `json:"profile"`
	LastSeen string `json:"last_seen"`
	Online   bool   `json:"online"`
	// The person assigned (handset_assign.go; null none), the callsign the
	// server offers the handset ("" none: it keeps its own), and why the
	// person's name is not in it. NoReport: assigned, but not heard from
	// since the server started (the rest is empty).
	Assigned        *handsetPersonJSON `json:"assigned"`
	CallsignOffered string             `json:"callsign_offered"`
	AssignedWhy     string             `json:"assigned_why"`
	NoReport        bool               `json:"no_report,omitempty"`
	// The custom callsign (custom_callsign.go; "" none), the name without it,
	// and why it can't be used.
	Custom    string `json:"custom_callsign,omitempty"`
	Automatic string `json:"callsign_automatic,omitempty"`
	CustomWhy string `json:"custom_callsign_why,omitempty"`
	// Its body cam videos (handset_video.go).
	Video *handsetVideoSummary `json:"video,omitempty"`
}

type agencyHandsetsJSON struct {
	AgencyID   string        `json:"agency_id"`
	AgencyName string        `json:"agency_name"`
	Version    uint32        `json:"version"`
	Handsets   []handsetJSON `json:"handsets"`
}

func (s *Server) handleGetHandsets(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	now := time.Now()
	agencyID, all := s.handsetScope(r)
	s.mu.RLock()
	ags := s.handsetAgenciesLocked(agencyID, all)
	type view struct {
		id, name string
		version  uint32
	}
	views := make([]view, len(ags))
	for i, a := range ags {
		views[i] = view{a.ID, a.Name, a.handsetVersion()}
	}
	s.mu.RUnlock()

	out := []agencyHandsetsJSON{}
	for _, v := range views {
		entries := s.handsets.list(v.id, now)
		ah := agencyHandsetsJSON{AgencyID: v.id, AgencyName: v.name, Version: v.version, Handsets: []handsetJSON{}}
		videoOf := map[string]int{}
		s.mu.RLock()
		for _, e := range entries {
			videoOf[e.Login] = e.Report.Video
			ah.Handsets = append(ah.Handsets, handsetJSON{
				Login: e.Login, Callsign: e.Callsign, Make: e.Report.Make, Model: e.Report.Model,
				Android: e.Report.Android, App: e.Report.App, VC: e.Report.VC, Batt: e.Report.Batt,
				Chg: e.Report.Chg, Net: e.Report.Net, Sig: e.Report.Sig, Cam: e.Report.Cam,
				Profile: e.Report.Profile, LastSeen: e.At.UTC().Format(time.RFC3339),
				Online: s.handsetOnlineLocked(v.id, e),
			})
		}
		ah.Handsets = s.addAssignmentsLocked(v.id, ah.Handsets)
		s.mu.RUnlock()
		for i := range ah.Handsets {
			h := &ah.Handsets[i]
			h.Video = s.handsetVideoSummaryOf(v.id, h, videoOf[h.Login])
		}
		sort.Slice(ah.Handsets, func(i, j int) bool {
			return strings.ToLower(ah.Handsets[i].Login) < strings.ToLower(ah.Handsets[j].Login)
		})
		out = append(out, ah)
	}
	json.NewEncoder(w).Encode(out)
}

// handsetOnlineLocked: the session that sent the entry's report (or the
// handset's next one) is still signed in as the same callsign. Caller holds
// s.mu.
func (s *Server) handsetOnlineLocked(agency string, e handsetEntry) bool {
	if _, ok := s.authenticatedAddrs[e.addr]; !ok {
		return false
	}
	c := s.clients[userKey(agency, e.Callsign)]
	return c != nil && (c.HandsetReported || e.joined) && c.Addr != nil && c.Addr.String() == e.addr
}
