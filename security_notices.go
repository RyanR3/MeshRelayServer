// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Notices for super admins about the server's own set-up, shown as banners
// at the top of the dashboard (web/notices.js) for as long as the condition
// holds. They are what used to be a single log line at one start-up:
//
//   - old_credentials: an upgrade left users.json.before-verifiers-* or
//     web_admins.json.before-verifiers-* (or an old import its
//     *.before-import-* backups; old_credentials.go); the banner has a
//     button that deletes them.
//   - old_credential_copies: other files in the data folder hold old-format
//     values (a .bak, a renamed copy, a backup folder). The server did not
//     make them and never deletes them; the banner lists them (paths) and
//     has a button that checks again.
//   - plain_http: the dashboard is served over plain HTTP with no reverse
//     proxy configured in front of it (no tls_cert_file, tls_self_signed or
//     trust_proxy), so passwords and session cookies cross the network in
//     the clear. The server does not switch itself to HTTPS: a proxy it
//     cannot see may be in front.
//
// GET  /api/security-notices                         (super admin)
// POST /api/security-notices/old-credentials/delete  (super admin)
// POST /api/security-notices/old-credentials/rescan  (super admin)
// POST /api/security-notices/identity/accept         (super admin) {confirm}
// POST /api/security-notices/damaged-file/replace    (super admin) {file, confirm}
// POST /api/security-notices/tak-pin                 (super admin) {link, key, action}

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

type securityNotice struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Text   string `json:"text"`
	Action string `json:"action,omitempty"` // "delete_old_credentials", "accept_new_identity"
	// Confirm: the text an admin must type for the action (empty: none).
	Confirm string `json:"confirm,omitempty"`
	File    string `json:"file,omitempty"` // replace_damaged_file: which file
	Link    string `json:"link,omitempty"` // tak_pin_review: agency ID or "master"
	Key     string `json:"key,omitempty"`  // tak_pin_review: the key's SHA-256
	// Paths: files the notice is about, shown one per line as text
	// (old_credential_copies).
	Paths []string `json:"paths,omitempty"`
}

func (s *Server) registerSecurityNoticeRoutes(api *mux.Router) {
	api.HandleFunc("/security-notices", s.requireSuperAdmin(s.handleSecurityNotices)).Methods("GET")
	api.HandleFunc("/security-notices/old-credentials/delete", s.requireSuperAdmin(s.handleDeleteOldCredentials)).Methods("POST")
	api.HandleFunc("/security-notices/old-credentials/rescan", s.requireSuperAdmin(s.handleRescanOldCredentials)).Methods("POST")
	api.HandleFunc("/security-notices/identity/accept", s.requireSuperAdmin(s.handleAcceptIdentity)).Methods("POST")
	api.HandleFunc("/security-notices/damaged-file/replace", s.requireSuperAdmin(s.handleReplaceDamagedFile)).Methods("POST")
	api.HandleFunc("/security-notices/tak-pin", s.requireSuperAdmin(s.handleTakPinReview)).Methods("POST")
}

// dashboardPlainHTTP: nothing in the configuration makes the dashboard
// HTTPS, here or at a proxy.
func (c *Config) dashboardPlainHTTP() bool {
	return c.TLSCertFile == "" && !c.TLSSelfSigned && !c.TrustProxy
}

func (s *Server) securityNotices() []securityNotice {
	out := s.identityNotices()                     // identity_guard.go
	out = append(out, s.damagedStoreNotices()...)  // store_guard.go
	out = append(out, s.takPinNotices()...)        // tak_trust.go
	out = append(out, selfSignedNotices()...)      // selfsigned.go
	out = append(out, s.oidcProblemNotices()...)   // oidc_status.go
	out = append(out, s.directorySyncNotices()...) // directory_sync_api.go
	out = append(out, s.oldCredentialNotices()...) // old_credentials.go
	if s.config.dashboardPlainHTTP() {
		bind := "every network interface"
		if s.config.WebBind != "" {
			bind = s.config.WebBind
		}
		out = append(out, securityNotice{
			ID:    "plain_http",
			Title: "The dashboard is served over plain HTTP",
			Text: "Passwords and session cookies cross the network unencrypted, and the dashboard listens on " + bind + ". " +
				"To turn on HTTPS with the server's own certificate, add \"tls_self_signed\": true to config.json (or set tls_cert_file and tls_key_file " +
				"to a real certificate) and restart the server; the address becomes https://. Behind a reverse proxy that terminates HTTPS, set " +
				"\"web_bind\": \"127.0.0.1\" and \"trust_proxy\": true instead. See DEPLOYMENT.md.",
		})
	}
	return out
}

// oldCredentialNotices: one notice for the files the server made (it can
// delete them), one for other copies in the data folder (it cannot).
func (s *Server) oldCredentialNotices() []securityNotice {
	var out []securityNotice
	if files := s.oldCredentialFiles(); len(files) > 0 {
		var names []string
		var firstAuto *oldCredentialFile
		for i, f := range files {
			names = append(names, filepath.Base(f.Path))
			if f.Auto && firstAuto == nil {
				firstAuto = &files[i]
			}
		}
		text := "The upgrade (or a user import) kept the stored credentials as they were before it, in " + strings.Join(names, ", ") +
			". Each value in them still signs in as its account. Once you have checked that phones and dashboard logins work, delete them here. "
		if firstAuto != nil {
			if d := s.config.oldCredentialsDeleteDays(); d > 0 {
				text += fmt.Sprintf("The server deletes the upgrade's copies by itself %d days after the upgrade (from %s), once phones have signed in since; "+
					"import backups only when you delete them. ", d, firstAuto.Created.AddDate(0, 0, d).Format("2006-01-02"))
			} else {
				text += "Automatic deletion is off (old_credential_files_delete_days is 0). "
			}
		}
		text += "Copies may also exist elsewhere (backups, other folders): delete those as well."
		out = append(out, securityNotice{ID: "old_credentials", Title: "Old sign-in values left by the upgrade", Text: text, Action: "delete_old_credentials"})
	}
	if stray := s.strayOldCredentials(); len(stray) > 0 {
		count := "1 file in the data folder holds"
		if len(stray) != 1 {
			count = fmt.Sprintf("%d files in the data folder hold", len(stray))
		}
		out = append(out, securityNotice{
			ID:    "old_credential_copies",
			Title: "Copies of old sign-in values in your own files",
			Text: count + " stored credentials in the old format, and each value in them still signs in as its account. " +
				"The server did not make these files and will not delete them. Delete them, or move the backups off this machine, " +
				"then press Check again.",
			Action: "rescan_old_credentials",
			Paths:  stray,
		})
	}
	return out
}

func (s *Server) handleSecurityNotices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	notices := s.securityNotices()
	if notices == nil {
		notices = []securityNotice{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"notices": notices})
}

func (s *Server) handleDeleteOldCredentials(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	by := "super admin"
	if sess := s.getSession(r); sess != nil {
		by = sess.Username
	}
	gone, err := s.deleteOldCredentialFiles(by)
	names := []string{}
	for _, g := range gone {
		names = append(names, filepath.Base(g))
	}
	// The stray list is otherwise up to an hour old (rate-limited like
	// "Check again"; skipped within strayRescanInterval).
	s.rescanStrayOldCredentials(by, time.Now())
	notices := s.securityNotices()
	if notices == nil {
		notices = []securityNotice{}
	}
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"error": err.Error(), "deleted": names, "notices": notices})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "deleted": names, "notices": notices})
}

// handleRescanOldCredentials: "Check again" on the old_credential_copies
// notice. Scans the data folder now (at most once per strayRescanInterval)
// and answers with the fresh notices and how many copies were found.
func (s *Server) handleRescanOldCredentials(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	by := "super admin"
	if sess := s.getSession(r); sess != nil {
		by = sess.Username
	}
	if wait := s.rescanStrayOldCredentials(by, time.Now()); wait > 0 {
		secs := int((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", fmt.Sprint(secs))
		writeJSONError(w, http.StatusTooManyRequests, fmt.Sprintf("checked a moment ago: try again in %d seconds", secs))
		return
	}
	notices := s.securityNotices()
	if notices == nil {
		notices = []securityNotice{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "found": len(s.strayOldCredentials()), "notices": notices})
}

// handleAcceptIdentity: a super admin accepts a new server identity (the
// dashboard form of the accept-new-identity-key file, identity_guard.go).
// The body must carry the typed confirmation.
func (s *Server) handleAcceptIdentity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil ||
		strings.TrimSpace(req.Confirm) != identityAcceptPhrase {
		writeJSONError(w, http.StatusBadRequest, "type "+identityAcceptPhrase+" to confirm")
		return
	}
	by := "super admin"
	if sess := s.getSession(r); sess != nil {
		by = sess.Username
	}
	if err := s.acceptNewIdentity(by); err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "fingerprint": s.identityFingerprint()})
}
