// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Viewing a handset's body cam (docs/HANDSETS.md).
//
// While its camera is on, a handset's report carries the address it publishes
// to ("url", login included). The server keeps it only on the session's
// client record: never in the device list, on disk or in a log (a masked
// form, password and passphrase as XX, is all that is ever shown). It is
// forgotten when a report says the camera is off or failed, when the session
// ends, and when the unit goes Out of service (no position, no video).
//
// Who may watch: exactly whoever may see the unit's position. The console's
// unit list (GetClients) and this file use the one rule, consoleSeesUnit,
// and a unit whose position is withheld has no viewable video.
//
// A browser cannot play RTSP, RTMP or SRT. The media server re-serves every
// stream on all its protocols, whichever it was published with, so a stream
// published over srt or rtmp is read back over RTSP from the same host, path
// and login (readURL; port and TLS from the agency's handset profile). This
// server reads that address, or the reported one when it is rtsp/rtsps
// already, and plays it to the console (bodycam_relay.go). The TAK position
// of the unit carries the same address as a video link (tak_positions.go).
//
// With a "Viewer address" in the agency's handset profile the console plays
// the stream over WebRTC (WHEP) from there instead: the video then goes
// straight from the media server to the browser. A stream with no read
// address (too long once rewritten) falls back to the console trying
// https://<host of the reported address> and then https://<host>:8889
// (MediaMTX's own port). The login is the one in the reported address.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	handsetViewerURLMax = 200
	reportURLMax        = 400
	// whepDefaultPort: MediaMTX's own WebRTC port, the second address
	// tried when the agency sets no viewer address.
	whepDefaultPort = 8889
)

// readDefaultPorts: the port a stream is read back on when none is set
// (MediaMTX's own).
var readDefaultPorts = map[string]int{"rtsp": 8554, "rtsps": 8322}

// HandsetViewer: how this server and TAK clients get the agency's body cam
// streams. Server-side only: never in the 0x4A packet.
type HandsetViewer struct {
	// URL: the media server's WebRTC base URL (https); "" = the console
	// plays through this server.
	URL string `json:"url"`
	// ReadProtocol and ReadPort: how a stream published over srt or rtmp is
	// read back: "" = plain rtsp, "rtsps" = with TLS; 0 = its default port.
	ReadProtocol string `json:"read_protocol,omitempty"`
	ReadPort     int    `json:"read_port,omitempty"`
}

// handsetViewerJSON: the dashboard's view, defaults filled in.
type handsetViewerJSON struct {
	URL          string `json:"url"`
	ReadProtocol string `json:"read_protocol"`
	ReadPort     int    `json:"read_port"`
}

// read: the protocol and port streams are read back with. A value a save
// would refuse (a damaged file) counts as the default.
func (v *HandsetViewer) read() (string, int) {
	proto, port := "rtsp", 0
	if v != nil {
		if v.ReadProtocol == "rtsps" {
			proto = "rtsps"
		}
		port = v.ReadPort
	}
	if port < 1 || port > 65535 {
		port = readDefaultPorts[proto]
	}
	return proto, port
}

// hostPort joins a host name or IP address and a port (0 = none).
func hostPort(host string, port int) string {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port > 0 {
		return host + ":" + strconv.Itoa(port)
	}
	return host
}

// validHost: a host name or an IP address (no zone).
func validHost(h string) bool {
	return h != "" && len(h) <= handsetHostMax &&
		(handsetHostRe.MatchString(h) || (net.ParseIP(h) != nil && !strings.Contains(h, "%")))
}

// validStreamPath: a media server path, letters, digits and _ . ~ - / only.
func validStreamPath(p string) bool {
	return p != "" && len(p) <= handsetPathMax && handsetPathRe.MatchString(p) &&
		!strings.Contains(p, "..") && !strings.Contains(p, "//") && !strings.HasPrefix(p, "/")
}

// parseViewerURL checks a viewer base URL and returns it normalized
// (lower-case host, no trailing slash) and its origin.
func parseViewerURL(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	bad := errors.New("viewer address must be https://host[:port][/path], without a login, query or #")
	if len(raw) > handsetViewerURLMax {
		return "", "", fmt.Errorf("viewer address is too long (max %d characters)", handsetViewerURLMax)
	}
	if strings.ContainsAny(raw, "?#@\\ ") {
		return "", "", bad
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || u.RawPath != "" || u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return "", "", bad
	}
	host := strings.ToLower(u.Hostname())
	if !validHost(host) {
		return "", "", bad
	}
	port := 0
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", "", errors.New("viewer address port must be 1-65535")
		}
		port = n
	}
	path := strings.TrimRight(u.Path, "/")
	if path != "" && !validStreamPath(strings.TrimPrefix(path, "/")) {
		return "", "", errors.New("viewer address path may use letters, digits and _ . ~ - / only")
	}
	origin := "https://" + hostPort(host, port)
	return origin + path, origin, nil
}

// normalizeHandsetViewer checks the viewer settings; nil when they are all
// at their defaults.
func normalizeHandsetViewer(v *HandsetViewer) (*HandsetViewer, error) {
	out := HandsetViewer{}
	if strings.TrimSpace(v.URL) != "" {
		u, _, err := parseViewerURL(v.URL)
		if err != nil {
			return nil, err
		}
		out.URL = u
	}
	proto := strings.ToLower(strings.TrimSpace(v.ReadProtocol))
	if proto == "" {
		proto = "rtsp"
	}
	def, ok := readDefaultPorts[proto]
	if !ok {
		return nil, errors.New("read security must be RTSP or RTSPS")
	}
	if v.ReadPort < 0 || v.ReadPort > 65535 {
		return nil, errors.New("read port must be 1-65535")
	}
	if proto != "rtsp" {
		out.ReadProtocol = proto
	}
	if v.ReadPort != def {
		out.ReadPort = v.ReadPort
	}
	if out == (HandsetViewer{}) {
		return nil, nil
	}
	return &out, nil
}

// --- the reported stream address ------------------------------------------------

// streamURL is a reported body cam address taken apart. The three formats
// (the body cam QR code's):
//
//	rtsp/rtsps: scheme://[user:pass@]host[:port]/path[?query]
//	rtmp:       rtmp://host[:port]/path[?user=&pass=]
//	srt:        srt://host[:port]?streamid=publish:path[:user:pass][&passphrase=]
type streamURL struct {
	Raw        string
	Scheme     string // lower case
	Host       string // no brackets
	Port       int    // 0 = none given
	Path       string // no leading slash
	User, Pass string
	Passphrase string // srt
	Query      string // rtsp/rtsps: the raw query
	userinfo   string // rtsp/rtsps: "user[:pass]" exactly as reported (still percent-encoded)
	rawPath    string // the path as reported, leading slash included (rtsp/rtsps/rtmp)
}

// rawQueryValue: the still-encoded value of key in a raw query ("" none).
func rawQueryValue(rawQuery, key string) string {
	for _, kv := range strings.Split(rawQuery, "&") {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// unescapeValue decodes a percent-encoded login part ("+" stays "+": the
// handset encodes a space as %20).
func unescapeValue(v string) (string, error) {
	return url.PathUnescape(v)
}

var errStreamURL = errors.New("not a body cam stream address")

// parseStreamURL takes a reported address apart; anything else is refused.
func parseStreamURL(raw string) (*streamURL, error) {
	if raw == "" || len(raw) > reportURLMax || !utf8.ValidString(raw) {
		return nil, errStreamURL
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7F || r > 0x7E {
			return nil, errStreamURL // no spaces, control characters or non-ASCII
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errStreamURL
	}
	su := &streamURL{Raw: raw, Scheme: strings.ToLower(u.Scheme), Host: strings.ToLower(u.Hostname())}
	if !validHost(su.Host) || strings.HasSuffix(u.Host, ":") {
		return nil, errStreamURL
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, errStreamURL
		}
		su.Port = n
	}
	// Logins are percent-encoded: the raw query is split first, each value
	// decoded on its own (an encoded ":" or "&" stays inside its value).
	qv := func(key string) (string, error) { return unescapeValue(rawQueryValue(u.RawQuery, key)) }
	switch su.Scheme {
	case "rtsp", "rtsps":
		su.Path = strings.TrimPrefix(u.Path, "/")
		su.rawPath = u.EscapedPath()
		su.Query = u.RawQuery
		if u.User != nil {
			su.User = u.User.Username()
			su.Pass, _ = u.User.Password()
			rest := raw[len(u.Scheme)+3:]
			end := strings.IndexAny(rest, "/?")
			if end < 0 {
				end = len(rest)
			}
			su.userinfo = rest[:strings.LastIndex(rest[:end], "@")]
		}
	case "rtmp":
		if u.User != nil {
			return nil, errStreamURL
		}
		su.Path = strings.TrimPrefix(u.Path, "/")
		su.rawPath = u.EscapedPath()
		var e1, e2 error
		su.User, e1 = qv("user")
		su.Pass, e2 = qv("pass")
		if e1 != nil || e2 != nil {
			return nil, errStreamURL
		}
	case "srt":
		if u.User != nil || (u.Path != "" && u.Path != "/") {
			return nil, errStreamURL
		}
		sid, ok := strings.CutPrefix(rawQueryValue(u.RawQuery, "streamid"), "publish:")
		if !ok {
			return nil, errStreamURL
		}
		parts := strings.Split(sid, ":") // path[:user:pass], each still encoded
		if len(parts) != 1 && len(parts) != 3 {
			return nil, errStreamURL
		}
		for i := range parts {
			v, err := unescapeValue(parts[i])
			if err != nil {
				return nil, errStreamURL
			}
			parts[i] = v
		}
		su.Path = parts[0]
		if len(parts) == 3 {
			su.User, su.Pass = parts[1], parts[2]
		}
		var err error
		if su.Passphrase, err = qv("passphrase"); err != nil {
			return nil, errStreamURL
		}
	default:
		return nil, errStreamURL
	}
	if !validStreamPath(su.Path) || strings.ContainsAny(su.User, ":\r\n") || strings.ContainsAny(su.Pass, "\r\n") {
		return nil, errStreamURL
	}
	return su, nil
}

// validReportURL: the address when it is a valid body cam address, else "".
func validReportURL(raw string) string {
	if _, err := parseStreamURL(raw); err != nil {
		return ""
	}
	return raw
}

// escapeLogin percent-encodes a login part for a URL's userinfo: everything
// but letters, digits and - . _ ~ (as the handset does).
func escapeLogin(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// readURL: the address to read the stream from. An rtsp/rtsps stream is read
// where it is published. One published over srt or rtmp is read over proto
// ("rtsp" or "rtsps") on port of the same media server: same path, same
// login, never the srt passphrase (it protects only the srt link). nil when
// that is not a valid stream address (too long).
func (u *streamURL) readURL(proto string, port int) *streamURL {
	if u.Scheme != "srt" && u.Scheme != "rtmp" {
		return u
	}
	login := ""
	if u.User != "" || u.Pass != "" {
		login = escapeLogin(u.User)
		if u.Pass != "" {
			login += ":" + escapeLogin(u.Pass)
		}
		login += "@"
	}
	r, err := parseStreamURL(proto + "://" + login + hostPort(u.Host, port) + "/" + u.Path)
	if err != nil {
		return nil
	}
	return r
}

// masked is the address as shown and logged: password and passphrase XX.
func (u *streamURL) masked() string {
	hp := hostPort(u.Host, u.Port)
	switch u.Scheme {
	case "rtmp":
		out := "rtmp://" + hp + "/" + u.Path
		if u.User != "" || u.Pass != "" {
			out += "?user=" + url.PathEscape(u.User)
			if u.Pass != "" {
				out += "&pass=XX"
			}
		}
		return out
	case "srt":
		sid := "publish:" + u.Path
		if u.User != "" || u.Pass != "" {
			sid += ":" + url.PathEscape(u.User) + ":XX"
		}
		out := "srt://" + hp + "?streamid=" + sid
		if u.Passphrase != "" {
			out += "&passphrase=XX"
		}
		return out
	default:
		login := ""
		if u.User != "" || u.Pass != "" {
			login = url.PathEscape(u.User)
			if u.Pass != "" {
				login += ":XX"
			}
			login += "@"
		}
		out := u.Scheme + "://" + login + hp + "/" + u.Path
		if u.Query != "" {
			out += "?" + u.Query
		}
		return out
	}
}

// maskStreamURL masks a raw reported address (for any log line or error).
func maskStreamURL(raw string) string {
	if u, err := parseStreamURL(raw); err == nil {
		return u.masked()
	}
	return "(an address)"
}

// escapedPath: the path with each segment URL-encoded.
func escapedPath(p string) string {
	var segs []string
	for _, seg := range strings.Split(p, "/") {
		if seg != "" {
			segs = append(segs, url.PathEscape(seg))
		}
	}
	return strings.Join(segs, "/")
}

// --- who may watch ------------------------------------------------------------

// consoleSeesUnit is THE rule for which units a console (or dashboard) scope
// sees, with their positions: scope "" (a super admin) sees every agency,
// any other scope its own agency only. GetClients and the body cam viewer
// both use it, so the video can never reach anyone the position does not.
func consoleSeesUnit(scope string, c *Client) bool {
	return c != nil && (scope == "" || c.AgencyID == scope)
}

func handsetCamOn(cam string) bool {
	return cam == "starting" || cam == "live" || cam == "reconnecting"
}

// bodycamStreamLocked: the unit's reported stream while it is viewable (its
// session still signed in, the camera live or reconnecting, an address
// reported, its position not withheld); nil otherwise. Caller holds s.mu.
func (s *Server) bodycamStreamLocked(c *Client) *streamURL {
	if c == nil || !c.HandsetReported || c.Addr == nil || c.handsetURL == "" ||
		(c.handsetCam != "live" && c.handsetCam != "reconnecting") {
		return nil
	}
	if _, ok := s.authenticatedAddrs[c.Addr.String()]; !ok {
		return nil
	}
	if s.positionWithheld(c.AgencyID, c.Username) {
		return nil
	}
	u, err := parseStreamURL(c.handsetURL)
	if err != nil {
		return nil
	}
	return u
}

// bodycamReadLocked: the address this server and TAK clients read the unit's
// stream from (readURL with its agency's settings) while it is viewable; nil
// otherwise. Caller holds s.mu.
func (s *Server) bodycamReadLocked(c *Client) *streamURL {
	u := s.bodycamStreamLocked(c)
	if u == nil {
		return nil
	}
	var v *HandsetViewer
	if a := s.agencies[c.AgencyID]; a != nil && a.HandsetProfile != nil {
		v = a.HandsetProfile.Viewer
	}
	return u.readURL(v.read())
}

// bodycamViewableLocked: the unit's camera state for the console's unit
// list ("" = nothing to watch). Caller holds s.mu.
func (s *Server) bodycamViewableLocked(c *Client) string {
	if s.bodycamStreamLocked(c) == nil {
		return ""
	}
	return c.handsetCam
}

// bodycamFlagged: the unit may carry a body cam flag in the consoles' unit
// list (a cheap over-estimate of bodycamViewableLocked, for removals).
func bodycamFlagged(c *Client) bool {
	return c != nil && c.handsetURL != "" && (c.handsetCam == "live" || c.handsetCam == "reconnecting")
}

// bodycamGoneLocked: the unit's body cam is no longer watchable (its session
// ended, it went Out of service, a new sign-in): its reported state and
// address are forgotten, consoles get their unit list now, a relay of it
// ends, and the cone and link leave its TAK dot. Caller holds s.mu.
func (s *Server) bodycamGoneLocked(c *Client) {
	if c == nil {
		return
	}
	if bodycamFlagged(c) {
		s.consolesRefreshLocked(c.AgencyID)
		s.bodycamRelays.endUnit(c.AgencyID, c.Username, bcErrStopped)
		s.takPositionsChanged() // its TAK dot loses the cone and link (tak_positions.go)
	}
	c.handsetCam, c.handsetURL = "", ""
}

// consolesRefreshLocked: every open console that sees the agency's units
// (consoleSeesUnit) sends its unit list at once instead of at the next
// periodic update, so a body cam flag appears and goes without delay. A
// request already pending is enough. Caller holds s.mu.
func (s *Server) consolesRefreshLocked(agency string) {
	for _, dc := range s.dispatchConns {
		if dc.refresh == nil || (dc.scope != "" && dc.scope != agency) {
			continue
		}
		select {
		case dc.refresh <- struct{}{}:
		default:
		}
	}
}

// viewerBase: a WebRTC base URL to try, and its origin.
type viewerBase struct{ base, origin string }

// viewerBasesLocked: the WebRTC base URLs to try for a unit's stream, in
// order: the agency's viewer address alone when it sets one, else
// https://<reported host> (443) then https://<reported host>:8889. The
// reported port is never used (it is the publish port). Caller holds s.mu.
func (s *Server) viewerBasesLocked(agency string, u *streamURL) []viewerBase {
	if a := s.agencies[agency]; a != nil && a.HandsetProfile != nil && a.HandsetProfile.Viewer != nil {
		if base, origin, err := parseViewerURL(a.HandsetProfile.Viewer.URL); err == nil {
			return []viewerBase{{base, origin}}
		}
	}
	var out []viewerBase
	for _, port := range []int{0, whepDefaultPort} {
		o := "https://" + hostPort(u.Host, port)
		out = append(out, viewerBase{o, o})
	}
	return out
}

// GET /api/dispatch/bodycam?agency=<id>&unit=<callsign>
//
//	{agency_id, callsign, cam, protocol, mode, stream_url, display_url,
//	 read_protocol, read_url, whep_url, page_url, candidates: [{whep_url, page_url}], user, pass}
//
// protocol: what the handset publishes over. mode "relay": this server plays
// it to the console (bodycam_relay.go: no viewer address); the WebRTC fields
// and the login are then left out, and read_protocol and read_url (masked)
// say how this server reads it. mode "whep": the console plays it by WebRTC
// from the media server.
//
// candidates: the WebRTC addresses to try, in order (viewerBasesLocked);
// whep_url and page_url are the first.
//
// For whoever may see the unit's position on the console (consoleSeesUnit),
// only while its camera is on. stream_url is the address as reported (login
// included, for Copy); display_url is it masked. Never cached.
//
// A listed web app (console_embed.go) always gets mode "relay", without
// stream_url: the login never leaves for another origin.
func (s *Server) handleDispatchBodycam(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	session := s.getSession(r)
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	agency := r.URL.Query().Get("agency")
	unit := r.URL.Query().Get("unit")
	if agency == "" {
		agency = session.AgencyID
	}
	if unit == "" {
		writeJSONError(w, http.StatusBadRequest, "unit is required")
		return
	}
	s.mu.RLock()
	c := s.clients[userKey(agency, unit)]
	if !consoleSeesUnit(session.AgencyID, c) {
		s.mu.RUnlock()
		writeJSONError(w, http.StatusNotFound, "unit not found")
		return
	}
	u := s.bodycamStreamLocked(c)
	if u == nil {
		s.mu.RUnlock()
		writeJSONError(w, http.StatusNotFound, "the unit's body cam is not on")
		return
	}
	embedded := s.embeddedConsole(r)
	if read := s.bodycamRelayedFor(c, embedded); read != nil {
		out := map[string]interface{}{"agency_id": c.AgencyID, "callsign": c.Username, "cam": c.handsetCam,
			"protocol": strings.ToUpper(u.Scheme), "mode": "relay", "stream_url": u.Raw, "display_url": u.masked(),
			"read_protocol": strings.ToUpper(read.Scheme), "read_url": read.masked()}
		where := ""
		if embedded {
			delete(out, "stream_url")
			where = " (in another web app)"
		}
		callsign := c.Username
		s.mu.RUnlock()
		log.Printf("Body cam of %q [%s] opened on the console by %q%s", callsign, agency, session.Username, where)
		json.NewEncoder(w).Encode(out)
		return
	}
	if embedded { // no address to read it from (too long): only WebRTC with the login is left
		s.mu.RUnlock()
		writeJSONError(w, http.StatusConflict, "this stream can only be played on the Command page")
		return
	}
	p := escapedPath(u.Path)
	var cands []map[string]string
	for _, b := range s.viewerBasesLocked(c.AgencyID, u) {
		cands = append(cands, map[string]string{"whep_url": b.base + "/" + p + "/whep", "page_url": b.base + "/" + p + "/"})
	}
	out := map[string]interface{}{"agency_id": c.AgencyID, "callsign": c.Username, "cam": c.handsetCam,
		"protocol": strings.ToUpper(u.Scheme), "stream_url": u.Raw, "display_url": u.masked(), "mode": "whep",
		"whep_url": cands[0]["whep_url"], "page_url": cands[0]["page_url"], "candidates": cands, "user": u.User}
	if u.Pass != "" {
		out["pass"] = u.Pass
	}
	callsign := c.Username
	s.mu.RUnlock()
	log.Printf("Body cam of %q [%s] opened on the console by %q", callsign, agency, session.Username)
	json.NewEncoder(w).Encode(out)
}

// consoleViewerOrigins: the media server origins a console session may play
// from, for the /command page's connect-src: the viewer addresses its
// agencies set, and the derived origins (443 and 8889) of every unit it
// sees whose body cam is on now and is not played through this server. Exact https origins from validated values only, sorted, no
// duplicates. A unit that starts streaming from a new host later needs the
// console reloaded (the page says so).
func (s *Server) consoleViewerOrigins(session *WebSession) []string {
	if session == nil || (session.Role != "dispatch" && session.Role != "agency_admin" && session.Role != "super_admin") {
		return nil
	}
	scope := session.AgencyID
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := map[string]bool{}
	var out []string
	add := func(o string) {
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	for id, a := range s.agencies {
		if (scope == "" || id == scope) && a.HandsetProfile != nil && a.HandsetProfile.Viewer != nil {
			if _, origin, err := parseViewerURL(a.HandsetProfile.Viewer.URL); err == nil {
				add(origin)
			}
		}
	}
	for _, c := range s.clients {
		if !consoleSeesUnit(scope, c) {
			continue
		}
		if u := s.bodycamStreamLocked(c); u != nil && s.bodycamRelayed(c) == nil {
			for _, b := range s.viewerBasesLocked(c.AgencyID, u) {
				add(b.origin)
			}
		}
	}
	sort.Strings(out)
	return out
}

// --- the TAK video link -----------------------------------------------------

// takVideoDetail is the <__video> child of a unit's TAK position while its
// body cam is on (raw: the read address, always rtsp or rtsps), the shape ATAK plays from a marker.
// Every value is XML-escaped. sensor: the uid of the position event.
func takVideoDetail(raw, callsign, sensor string) string {
	u, err := parseStreamURL(raw)
	if err != nil || (u.Scheme != "rtsp" && u.Scheme != "rtsps") {
		return ""
	}
	port := u.Port
	if port == 0 {
		port = 8554
	}
	address := hostPort(u.Host, 0)
	if u.userinfo != "" {
		address = u.userinfo + "@" + address
	}
	reliable := "0"
	if u.Query == "tcp" {
		reliable = "1"
	}
	uid := "MR-" + callsign
	return fmt.Sprintf(`<__video uid="%s" url="%s" sensor="%s">`+
		`<ConnectionEntry uid="%s" alias="%s" address="%s" port="%d" roverPort="-1" path="%s" protocol="%s" `+
		`networkTimeout="5000" bufferTime="-1" rtspReliable="%s" ignoreEmbeddedKLV="false"/></__video>`,
		xmlEsc(uid), xmlEsc(u.Raw), xmlEsc(sensor),
		xmlEsc(uid), xmlEsc(callsign), xmlEsc(address), port, xmlEsc(u.rawPath), xmlEsc(u.Scheme), reliable)
}
