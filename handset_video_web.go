// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Handset video access over HTTPS (docs/HANDSET_VIDEO.md): the dashboard's
// API, the handset's upload and the admin's download.
//
// GET  /api/my-agency/handsets/video?login=&agency=   handsetVideoJSON
// POST /api/my-agency/handsets/video/request  {agency_id, login}
// POST /api/my-agency/handsets/video/end      {agency_id, login}
// POST /api/my-agency/handsets/video/list     {agency_id, login}
// POST /api/my-agency/handsets/video/fetch    {agency_id, login, files: [id]}
// POST /api/my-agency/handsets/video/remove   {agency_id, login, item}
// GET  /api/my-agency/handsets/video/file/{id}
// PUT  /handset-upload                        the handset, with its token
//
// agency_id and agency are for super admins only; an agency admin always gets
// its own agency. The upload is outside /api: it has no session, only a live
// one-time token lets it in, and a proxy with single sign-on in front must
// let that one path through.

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

const (
	handsetUploadPath = "/handset-upload"
	// hvStall: an upload or download without a byte for this long is broken
	// off. A phone may pause its upload while the user talks.
	hvStall = 90 * time.Second
	// hvPausedAfter: without a byte this long the page says it is paused.
	hvPausedAfter = 5 * time.Second
	// hvUploadMax: the longest one upload may take, however it trickles.
	hvUploadMax  = 4 * time.Hour
	hvCopyBuffer = 256 << 10
)

func (s *Server) registerHandsetVideoRoutes(r, api *mux.Router) {
	r.HandleFunc(handsetUploadPath, s.handleHandsetUpload)
	const p = "/my-agency/handsets/video"
	api.HandleFunc(p, s.requireAdmin(s.handleGetHandsetVideo)).Methods("GET")
	api.HandleFunc(p+"/request", s.requireAdmin(s.handleHandsetVideoRequest)).Methods("POST")
	api.HandleFunc(p+"/end", s.requireAdmin(s.handleHandsetVideoEnd)).Methods("POST")
	api.HandleFunc(p+"/list", s.requireAdmin(s.handleHandsetVideoList)).Methods("POST")
	api.HandleFunc(p+"/fetch", s.requireAdmin(s.handleHandsetVideoFetch)).Methods("POST")
	api.HandleFunc(p+"/remove", s.requireAdmin(s.handleHandsetVideoRemove)).Methods("POST")
	api.HandleFunc(p+"/file/{id}", s.requireAdmin(s.handleHandsetVideoFile)).Methods("GET")
}

// --- the dashboard's view ---------------------------------------------------------

// handsetVideoSummary is the device list's line about a handset's videos.
type handsetVideoSummary struct {
	State string `json:"state"`         // "", "asking", "open"
	Items int    `json:"items"`         // uploads the page holds
	Why   string `json:"why,omitempty"` // it can't be asked now, because
}

type handsetVideoFileJSON struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Start    string `json:"start,omitempty"` // UTC; none = unknown
	Duration uint32 `json:"duration,omitempty"`
	Size     uint64 `json:"size"`
	Why      string `json:"why,omitempty"` // it can't be fetched, because
}

type handsetVideoItemJSON struct {
	Item       string `json:"item"`
	File       string `json:"file"` // its id on the handset
	Name       string `json:"name"`
	Size       uint64 `json:"size"`
	State      string `json:"state"`
	Got        int64  `json:"got"`
	Why        string `json:"why,omitempty"` // failed, or why it waits
	By         string `json:"by"`
	Downloaded string `json:"downloaded,omitempty"` // by whom
	Until      string `json:"until,omitempty"`      // ready: deleted then
}

type handsetVideoJSON struct {
	AgencyID  string                 `json:"agency_id"`
	Login     string                 `json:"login"`
	Callsign  string                 `json:"callsign"`
	Online    bool                   `json:"online"`
	Net       string                 `json:"net"`
	State     string                 `json:"state"` // "", "asking", "open"
	Shown     bool                   `json:"shown"` // asking: the question is on the screen
	By        string                 `json:"by,omitempty"`
	Seconds   int                    `json:"seconds,omitempty"` // left to answer, or of the access
	Last      string                 `json:"last,omitempty"`    // how the last one ended
	Why       string                 `json:"why,omitempty"`     // it can't be asked now, because
	List      string                 `json:"list"`              // "", "loading", "ready", "failed"
	Cut       bool                   `json:"cut,omitempty"`     // the handset has older ones too
	Files     []handsetVideoFileJSON `json:"files"`
	Items     []handsetVideoItemJSON `json:"items"`
	FileMax   int64                  `json:"file_max"`
	AskedWait int                    `json:"wait,omitempty"` // seconds until it may be asked again
}

const (
	hvWhyOld     = "The app on this handset is too old: update MeshRelay on it."
	hvWhyOffline = "The handset is offline."
	hvWhySignIn  = "The handset has just signed in: try again in a moment."
)

func (s *Server) handsetVideoSummaryOf(agency string, h *handsetJSON, video int) *handsetVideoSummary {
	out := &handsetVideoSummary{}
	switch {
	case !h.Online:
		out.Why = hvWhyOffline
	case video < 1:
		out.Why = hvWhyOld
	}
	s.hv.mu.Lock()
	defer s.hv.mu.Unlock()
	if d := s.hv.devs[userKey(agency, h.Login)]; d != nil {
		out.State, out.Items = d.state(), len(d.items)
	}
	return out
}

func (d *hvDev) state() string {
	switch {
	case d.access == nil:
		return ""
	case d.access.open:
		return "open"
	}
	return "asking"
}

// hvWhyNot: why the handset l can't be asked now ("" it can).
func (s *Server) hvWhyNot(agency, login string, l hvLook) string {
	e, ok := s.handsets.get(agency, login)
	switch {
	case ok && e.Report.Video < 1:
		return hvWhyOld
	case ok && l.signedIn && !l.online:
		return hvWhySignIn
	case !ok || !l.online:
		return hvWhyOffline
	}
	return ""
}

// hvTarget resolves the handset a request names, in the caller's scope:
// another agency's is "not found", like one that does not exist. It writes
// the error itself.
func (s *Server) hvTarget(w http.ResponseWriter, r *http.Request, agency, login string) (string, bool) {
	own, isSuper := s.callerAgency(r)
	if !isSuper {
		agency = own
	}
	s.hv.mu.Lock()
	_, known := s.hv.devs[userKey(agency, login)]
	s.hv.mu.Unlock()
	if agency == "" || login == "" || !(known || s.handsets.has(agency, login, time.Now())) {
		writeJSONError(w, http.StatusNotFound, "no such handset")
		return "", false
	}
	return agency, true
}

type hvRequest struct {
	AgencyID string   `json:"agency_id"` // super admin only
	Login    string   `json:"login"`
	Files    []string `json:"files"`
	Item     string   `json:"item"`
}

// hvBody reads a POST's body and resolves its handset.
func (s *Server) hvBody(w http.ResponseWriter, r *http.Request) (req hvRequest, ok bool) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return req, false
	}
	req.AgencyID, ok = s.hvTarget(w, r, req.AgencyID, req.Login)
	return req, ok
}

func (s *Server) handleGetHandsetVideo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	login := r.URL.Query().Get("login")
	agency, ok := s.hvTarget(w, r, r.URL.Query().Get("agency"), login)
	if !ok {
		return
	}
	s.writeHandsetVideo(w, agency, login)
}

func (s *Server) writeHandsetVideo(w http.ResponseWriter, agency, login string) {
	now := time.Now()
	e, _ := s.handsets.get(agency, login)
	l := s.hvSession(agency, login, "")
	fileMax, _ := s.hvLimits()
	out := handsetVideoJSON{AgencyID: agency, Login: login, Callsign: e.Callsign, Online: l.online, Net: e.Report.Net,
		Why: s.hvWhyNot(agency, login, l), FileMax: fileMax, Files: []handsetVideoFileJSON{}, Items: []handsetVideoItemJSON{}}
	s.hv.mu.Lock()
	if d := s.hv.devs[userKey(agency, login)]; d != nil {
		out.State, out.Last = d.state(), d.last
		if a := d.access; a != nil {
			out.Shown, out.By, out.Seconds = a.shown, a.by, max(0, int(a.until.Sub(now)/time.Second))
		} else if left := hvAskEvery - now.Sub(d.askedAt); left > 0 {
			out.AskedWait = int(left/time.Second) + 1
		}
		if li := d.list; li != nil {
			out.List, out.Cut = li.state, li.cut
			for _, f := range li.files {
				j := handsetVideoFileJSON{ID: f.ID, Name: hvShown(f), Duration: f.Duration, Size: f.Size, Why: hvFileWhy(f, fileMax)}
				if f.Start > 0 && f.Start < 1<<43 {
					j.Start = time.UnixMilli(int64(f.Start)).UTC().Format(time.RFC3339)
				}
				out.Files = append(out.Files, j)
			}
		}
		for _, it := range d.items {
			j := handsetVideoItemJSON{Item: it.id, File: it.file.ID, Name: hvShown(it.file), Size: it.file.Size, State: it.state,
				Got: it.got, Why: it.why, By: it.by, Downloaded: it.downloadBy}
			switch {
			case it.state == hvUploading && now.Sub(it.gotAt) > hvPausedAfter:
				j.Why = "paused: radio traffic on the handset, or a weak connection"
			case it.state == hvQueued && d.access != nil && hvEmergency(d.agency, d.access.callsign):
				j.Why = "waiting for the end of the emergency on the handset"
			}
			if it.state == hvReady {
				until := it.doneAt.Add(hvKeep)
				if !it.downloaded.IsZero() && it.downloaded.Add(hvKeepAfter).Before(until) {
					until = it.downloaded.Add(hvKeepAfter)
				}
				j.Until = until.UTC().Format(time.RFC3339)
			}
			out.Items = append(out.Items, j)
		}
	}
	s.hv.mu.Unlock()
	json.NewEncoder(w).Encode(out)
}

func hvFileWhy(f HandsetVideoFile, fileMax int64) string {
	switch {
	case f.Size == 0:
		return "The recording is empty."
	case f.Size > uint64(fileMax):
		return "Larger than the " + hvSize(fileMax) + " this server takes."
	}
	return ""
}

// hvAsker: how the admin of the request is named on the handset.
func (s *Server) hvAsker(r *http.Request) (by, who, whoOf string) {
	sess := s.getSession(r)
	if sess == nil {
		return "?", "?", ""
	}
	by, who = sess.Username, sess.Username
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := sess.adminKey
	if a := s.webAdmins[key]; a != nil && a.PhoneAccount != "" {
		key = a.PhoneAccount
	}
	if u := s.users[key]; u != nil && u.Name != "" {
		who = u.Name
	}
	if isSuperAdmin(sess) {
		whoOf = "Server administrator"
	} else if a := s.agencies[sess.AgencyID]; a != nil {
		whoOf = a.Name
	}
	return by, printable(who, 60), printable(whoOf, 60)
}

func (s *Server) handleHandsetVideoRequest(w http.ResponseWriter, r *http.Request) {
	req, ok := s.hvBody(w, r)
	if !ok {
		return
	}
	// Said now, not after the user has answered.
	if _, _, err := s.hvUploadAddress(r); err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	l := s.hvSession(req.AgencyID, req.Login, "")
	if why := s.hvWhyNot(req.AgencyID, req.Login, l); why != "" {
		writeJSONError(w, http.StatusConflict, why)
		return
	}
	by, who, whoOf := s.hvAsker(r)
	if err := s.hvAsk(req.AgencyID, req.Login, l, by, who, whoOf, time.Now()); err != nil {
		code := http.StatusConflict
		if errors.Is(err, errHvSpacing) {
			code = http.StatusTooManyRequests
		}
		writeJSONError(w, code, err.Error())
		return
	}
	s.writeHandsetVideo(w, req.AgencyID, req.Login)
}

// hvDevStep runs fn on the handset's record under the lock, then moves the
// handset on. fn's error is answered.
func (s *Server) hvDevStep(w http.ResponseWriter, agency, login string, fn func(d *hvDev, now time.Time) ([]byte, error)) {
	s.hv.mu.Lock()
	d := s.hv.devs[userKey(agency, login)]
	cred := ""
	if d != nil && d.access != nil {
		cred = d.access.cred
	}
	s.hv.mu.Unlock()
	l := s.hvSession(agency, login, cred)
	now := time.Now()
	s.hv.mu.Lock()
	d = s.hv.devs[userKey(agency, login)]
	var out []hvOut
	err := errHvNone
	if d != nil && (d.access == nil || d.access.cred == cred) {
		out = s.hvStepLocked(d, l, now) // what is over by now ends first
		var pkt []byte
		if pkt, err = fn(d, now); err == nil {
			if pkt != nil && l.online {
				out = append(out, hvOut{pkt, l.addr})
			}
			out = append(out, s.hvStepLocked(d, l, now)...)
		}
	}
	s.hv.mu.Unlock()
	s.hvSend(out)
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	s.writeHandsetVideo(w, agency, login)
}

func (s *Server) handleHandsetVideoEnd(w http.ResponseWriter, r *http.Request) {
	req, ok := s.hvBody(w, r)
	if !ok {
		return
	}
	by := s.sessionUser(r)
	s.hvDevStep(w, req.AgencyID, req.Login, func(d *hvDev, now time.Time) ([]byte, error) {
		if d.access == nil {
			return nil, errHvNone
		}
		last := "the request was withdrawn by " + by
		if d.access.open {
			last = "the access was ended by " + by
		}
		s.hvEndLocked(d, hvOverAdmin, last, now)
		return nil, nil
	})
}

func (s *Server) handleHandsetVideoList(w http.ResponseWriter, r *http.Request) {
	req, ok := s.hvBody(w, r)
	if !ok {
		return
	}
	by := s.sessionUser(r)
	s.hvDevStep(w, req.AgencyID, req.Login, func(d *hvDev, now time.Time) ([]byte, error) {
		if d.access == nil || !d.access.open {
			return nil, errHvNone
		}
		if li := d.list; li == nil || (li.state != "loading" && now.Sub(li.at) >= hvListEvery) {
			d.list = &hvList{id: hvRandom(), state: "loading", by: by}
		}
		return nil, nil
	})
}

func (s *Server) handleHandsetVideoFetch(w http.ResponseWriter, r *http.Request) {
	req, ok := s.hvBody(w, r)
	if !ok {
		return
	}
	base, pin, err := s.hvUploadAddress(r)
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	fileMax, spoolMax := s.hvLimits()
	s.mu.RLock()
	agencies := 0
	for id := range s.agencies {
		if !strings.HasPrefix(id, "event-") {
			agencies++
		}
	}
	s.mu.RUnlock()
	by := s.sessionUser(r)
	s.hvDevStep(w, req.AgencyID, req.Login, func(d *hvDev, now time.Time) ([]byte, error) {
		if d.access == nil || !d.access.open || d.list == nil || d.list.state != "ready" {
			return nil, errHvNone
		}
		listed := map[string]HandsetVideoFile{}
		for _, f := range d.list.files {
			listed[f.ID] = f
		}
		have := map[string]bool{} // on its way or here already
		for _, it := range d.items {
			if it.state != hvFailed {
				have[it.file.ID] = true
			}
		}
		var add []HandsetVideoFile
		var sum int64
		for _, id := range req.Files {
			f, ok := listed[id]
			if !ok {
				return nil, errors.New("one of these recordings is not on the handset's list: refresh the list")
			}
			if have[id] {
				continue
			}
			if why := hvFileWhy(f, fileMax); why != "" {
				return nil, fmt.Errorf("%s: %s", hvShown(f), why)
			}
			have[id] = true
			add = append(add, f)
			sum += int64(f.Size)
		}
		if len(add) == 0 {
			return nil, errors.New("nothing to get: choose recordings that are not here yet")
		}
		kept := 0
		for _, it := range d.items {
			if it.state != hvFailed {
				kept++
			}
		}
		if kept+len(add) > hvItemsPerDev {
			return nil, fmt.Errorf("at most %d recordings of one handset at a time", hvItemsPerDev)
		}
		held, toWrite := s.hvSpoolLocked("")
		if held+sum > spoolMax {
			return nil, fmt.Errorf("the server has room for %s more of recordings (%s chosen): download or remove finished ones first",
				hvSize(max(0, spoolMax-held)), hvSize(sum))
		}
		// With more agencies on the server none may take all of the room.
		if own, _ := s.hvSpoolLocked(d.agency); agencies > 1 && own+sum > max(spoolMax/2, fileMax) {
			return nil, fmt.Errorf("your agency has room for %s more of recordings (%s chosen): download or remove finished ones first",
				hvSize(max(0, max(spoolMax/2, fileMax)-own)), hvSize(sum))
		}
		if why := s.hvDiskShort(toWrite + sum); why != "" {
			return nil, errors.New(why)
		}
		fresh := make([]*hvItem, 0, len(add))
		for _, f := range add {
			id, err := hvNewID()
			if err != nil {
				return nil, errors.New("no random numbers")
			}
			fresh = append(fresh, &hvItem{id: id, access: d.access.id, agency: d.agency, login: d.login, callsign: d.access.callsign,
				file: f, by: by, url: base + handsetUploadPath, pin: pin, state: hvQueued, at: now})
		}
		// A new try takes a failed one's place.
		left := d.items[:0]
		for _, it := range d.items {
			again := false
			for _, f := range add {
				again = again || (it.state == hvFailed && it.file.ID == f.ID)
			}
			if again {
				s.hvDropLocked(it)
				continue
			}
			left = append(left, it)
		}
		d.items = left
		for _, it := range fresh {
			d.items = append(d.items, it)
			s.hv.items[it.id] = it
			hvNote(s, "handset_video_fetch", d.login, d.agency, "Video %q (%s) asked for by %s", hvShown(it.file), hvSize(int64(it.file.Size)), by)
		}
		return nil, nil
	})
}

// handleHandsetVideoRemove cancels an item that has not arrived, or deletes
// the server's copy. The recording stays on the handset.
func (s *Server) handleHandsetVideoRemove(w http.ResponseWriter, r *http.Request) {
	req, ok := s.hvBody(w, r)
	if !ok {
		return
	}
	by := s.sessionUser(r)
	s.hvDevStep(w, req.AgencyID, req.Login, func(d *hvDev, now time.Time) ([]byte, error) {
		for i, it := range d.items {
			if it.id != req.Item {
				continue
			}
			var pkt []byte
			switch {
			case it.pending():
				if it.active() {
					pkt = buildHandsetVideoCancel(it.access, it.order)
				}
				s.hvFailLocked(it, "cancelled by "+by, now)
			case it.state == hvReady:
				hvNote(s, "handset_video_upload", d.login, d.agency, "Video %q deleted from the server by %s", hvShown(it.file), by)
			}
			s.hvDropLocked(it)
			d.items = append(d.items[:i], d.items[i+1:]...)
			return pkt, nil
		}
		return nil, errors.New("this recording is not here any more")
	})
}

// --- where the handset uploads to ---------------------------------------------------

var hvHostRe = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9._-]+)(:[0-9]{1,5})?$`)

// hvUploadAddress is the dashboard's address as handsets should reach it,
// "https://host[:port]", and the SHA-256 of the public key of this server's
// own certificate (nil when it has none: a proxy does HTTPS). The address is
// handset_upload_url, else the one the admin's browser is using.
func (s *Server) hvUploadAddress(r *http.Request) (base string, pin []byte, err error) {
	pin = s.webCertPin()
	if v := strings.TrimSpace(s.config.HandsetUploadURL); v != "" {
		u, e := url.Parse(v)
		if e != nil || u.Scheme != "https" || !hvHostRe.MatchString(u.Host) || u.User != nil || strings.Trim(u.Path, "/") != "" ||
			u.RawQuery != "" || u.Fragment != "" || len(v) > 255 {
			return "", nil, errors.New("handset_upload_url in the server's config.json is not an address like https://dashboard.example.org")
		}
		return "https://" + u.Host, pin, nil
	}
	if !s.requestIsHTTPS(r) {
		return "", nil, errors.New("handsets upload over HTTPS only: open the dashboard over HTTPS, or set handset_upload_url")
	}
	host := r.Host
	if s.fromTrustedProxy(r) {
		if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
			parts := strings.Split(fh, ",")
			host = strings.TrimSpace(parts[len(parts)-1])
		}
	}
	name := host
	if h, _, e := net.SplitHostPort(host); e == nil {
		name = h
	}
	ip := net.ParseIP(strings.Trim(name, "[]"))
	if len(host) > 255 || !hvHostRe.MatchString(host) || strings.EqualFold(name, "localhost") ||
		(ip != nil && (ip.IsLoopback() || ip.IsUnspecified())) {
		return "", nil, errors.New("handsets can't reach the address this dashboard is open at: open it by its network address, or set handset_upload_url")
	}
	return "https://" + host, pin, nil
}

// webCertPin: the SHA-256 of the public key of the certificate this server
// itself serves, nil when it serves none.
func (s *Server) webCertPin() []byte {
	if s.webCerts == nil {
		return nil
	}
	c, err := s.webCerts.get(nil)
	if err != nil || c == nil || len(c.Certificate) == 0 {
		return nil
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return sum[:]
}

// --- the upload -----------------------------------------------------------------

// hvClaim takes the item of a live token: the token is used up by it.
func (s *Server) hvClaim(r *http.Request, abort func()) *hvItem {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(tok) != 43 {
		return nil
	}
	sum := sha256.Sum256([]byte(tok))
	now := time.Now()
	s.hv.mu.Lock()
	defer s.hv.mu.Unlock()
	it := s.hv.tokens[sum]
	if it == nil || it.state != hvSent || now.Sub(it.firstAt) > hvTokenTime {
		return nil
	}
	d := s.hv.devs[userKey(it.agency, it.login)]
	if d == nil || d.access == nil || d.access.id != it.access || !d.access.open || !now.Before(d.access.until) {
		return nil
	}
	delete(s.hv.tokens, sum)
	it.state, it.pkt, it.abort, it.got, it.gotAt = hvUploading, nil, abort, 0, now
	return it
}

func (s *Server) handleHandsetUpload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	refuse := func(code int, msg string) {
		w.Header().Set("Connection", "close") // the rest of the body is not read
		writeJSONError(w, code, msg)
	}
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", "PUT")
		refuse(http.StatusMethodNotAllowed, "use PUT")
		return
	}
	rc := http.NewResponseController(w)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	it := s.hvClaim(r, func() {
		cancel()
		_ = rc.SetReadDeadline(time.Now()) // a read that waits returns
	})
	if it == nil {
		refuse(http.StatusUnauthorized, "this upload token is not valid (any more)")
		return
	}
	path, code, why := s.hvReceive(ctx, rc, r, it)

	now := time.Now()
	_ = rc.SetWriteDeadline(now.Add(30 * time.Second))
	s.hv.mu.Lock()
	it.abort = nil
	if it.state != hvUploading { // cancelled meanwhile, and noted then
		code, why = http.StatusGone, "the upload was cancelled"
	} else if code != http.StatusCreated {
		if why == hvWhyBroken && hvEmergency(it.agency, it.callsign) {
			why = hvWhyEmergency
		}
		s.hvFailLocked(it, why, now)
	} else {
		it.state, it.path, it.doneAt = hvReady, path, now
		hvNote(s, "handset_video_upload", it.login, it.agency, "Video %q (%s) arrived for %s", hvShown(it.file), hvSize(int64(it.file.Size)), it.by)
	}
	s.hv.mu.Unlock()
	if code != http.StatusCreated {
		if path != "" {
			os.Remove(path)
		}
		refuse(code, why)
		return
	}
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "size": it.file.Size})
}

// hvReceive writes the body to a new file of the spool. path is set as soon
// as that file exists; the caller deletes it when code is not 201.
func (s *Server) hvReceive(ctx context.Context, rc *http.ResponseController, r *http.Request, it *hvItem) (path string, code int, why string) {
	size := int64(it.file.Size)
	switch {
	case r.ContentLength < 0:
		return "", http.StatusLengthRequired, "the upload came without its length"
	case r.ContentLength != size:
		return "", http.StatusBadRequest, "the recording is not the size the handset listed"
	}
	const noDisk = "the server could not store the recording"
	id, err := hvNewID()
	if err != nil {
		return "", http.StatusInternalServerError, noDisk
	}
	path = filepath.Join(s.hvDir(), "hv-"+id+".part")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("Handset videos: %v", err)
		return "", http.StatusInternalServerError, noDisk
	}
	defer f.Close()
	buf := make([]byte, hvCopyBuffer)
	started, checked := time.Now(), int64(0)
	for got := int64(0); got < size; {
		if time.Since(started) > hvUploadMax {
			return path, http.StatusRequestTimeout, "the upload took too long"
		}
		_ = rc.SetReadDeadline(time.Now().Add(hvStall))
		// Over HTTP/2 the write time-out resets the whole request.
		_ = rc.SetWriteDeadline(time.Now().Add(2 * hvStall))
		if ctx.Err() != nil { // after the deadline, so an abort is never undone
			return path, http.StatusGone, hvWhyBroken
		}
		n, err := r.Body.Read(buf[:min(int64(len(buf)), size-got)])
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				log.Printf("Handset videos: %v", werr)
				return path, http.StatusInsufficientStorage, noDisk
			}
			got += int64(n)
			s.hv.mu.Lock()
			it.got, it.gotAt = got, time.Now()
			s.hv.mu.Unlock()
			if got-checked >= 64<<20 {
				checked = got
				if free, ok := hvDiskFree(s.hvDir()); ok && free < hvDiskMargin/2 {
					return path, http.StatusInsufficientStorage, "the server's disk is too full"
				}
			}
		}
		if err != nil && got < size {
			return path, http.StatusBadRequest, hvWhyBroken
		}
	}
	if err := f.Close(); err != nil {
		log.Printf("Handset videos: %v", err)
		return path, http.StatusInsufficientStorage, noDisk
	}
	return path, http.StatusCreated, ""
}

// --- the download -----------------------------------------------------------------

var hvNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// hvDownloadName: the file name the browser saves, of plain letters only.
func hvDownloadName(it *hvItem) string {
	n := strings.TrimSuffix(strings.TrimSuffix(it.file.Name, ".mp4"), ".MP4")
	n = strings.Trim(hvNameUnsafe.ReplaceAllString(n, "_"), "._-")
	if len(n) > 100 {
		n = n[:100]
	}
	if n == "" {
		n = "recording_" + it.file.ID
	}
	return n + ".mp4"
}

func (s *Server) handleHandsetVideoFile(w http.ResponseWriter, r *http.Request) {
	agency, isSuper := s.callerAgency(r)
	by := s.sessionUser(r)
	s.hv.mu.Lock()
	it := s.hv.items[mux.Vars(r)["id"]]
	if it == nil || it.state != hvReady || (!isSuper && it.agency != agency) {
		s.hv.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusNotFound, "this recording is not here any more")
		return
	}
	f, err := os.Open(it.path)
	if err != nil {
		s.hv.mu.Unlock()
		log.Printf("Handset videos: %v", err)
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusInternalServerError, "the server could not read the recording")
		return
	}
	it.downloads++
	size := int64(it.file.Size)
	name := hvDownloadName(it)
	s.hv.mu.Unlock()
	defer f.Close()

	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("Content-Length", fmt.Sprint(size))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Accept-Ranges", "none")
	rc := http.NewResponseController(w)
	var sent int64
	buf := make([]byte, hvCopyBuffer)
	for sent < size {
		n, rerr := f.Read(buf)
		if n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(hvStall))
			m, werr := w.Write(buf[:n])
			sent += int64(m)
			if werr != nil {
				break
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				log.Printf("Handset videos: %v", rerr)
			}
			break
		}
	}
	whole := sent == size && rc.Flush() == nil

	s.hv.mu.Lock()
	it.downloads--
	if whole {
		it.downloaded, it.downloadBy = time.Now(), by
	}
	s.hv.mu.Unlock()
	if whole {
		hvNote(s, "handset_video_download", it.login, it.agency, "Video %q (%s) downloaded by %s", hvShown(it.file), hvSize(size), by)
	} else {
		hvNote(s, "handset_video_download", it.login, it.agency, "Video %q: the download by %s broke off after %s", hvShown(it.file), by, hvSize(sent))
	}
}
