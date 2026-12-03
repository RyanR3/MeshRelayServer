// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Cross-site request checks for state-changing API requests.
//
// The session cookie is SameSite=Strict, which stops other sites but not a
// page on the same host name (another web UI on another port of the same
// machine, a radio bridge's page) and not a sign-in to an attacker's
// account ("login CSRF": /api/login needs no cookie). So every POST, PUT,
// DELETE or PATCH to /api/ (sign-in included) is refused (403) when:
//
//   - Sec-Fetch-Site says cross-site or same-site (a browser sends it on
//     every request; "same-origin" and "none" are fine), or
//   - Origin is present and is not this server's own scheme-less host:port
//     (the Host header, or X-Forwarded-Host from a trusted proxy), or
//   - the body is of a type an HTML form or a no-preflight fetch can send
//     (text/plain, application/x-www-form-urlencoded, multipart/form-data),
//     except multipart on the upload routes. JSON bodies need
//     Content-Type: application/json, which a browser cannot send to another
//     site without a CORS preflight that this server never approves.
//
// Non-browser clients (scripts, curl, infra-TAK) send no Origin and no
// Sec-Fetch-Site and are unaffected, as long as they label JSON as JSON.
// /api/managed/tak is a bearer-token route with no cookie and is exempt
// from the body-type check.

import (
	"mime"
	"net/http"
	"net/url"
	"strings"
)

func (s *Server) csrfGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		if why := s.crossSiteReason(r); why != "" {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusForbidden, why)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// crossSiteReason says why a state-changing request is refused ("" = fine).
func (s *Server) crossSiteReason(r *http.Request) string {
	switch strings.ToLower(r.Header.Get("Sec-Fetch-Site")) {
	case "cross-site", "same-site":
		return "cross-site request refused"
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || !s.isOwnHost(r, u.Host) {
			return "cross-site request refused"
		}
	}
	if r.URL.Path == "/api/managed/tak" {
		return ""
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return "" // not a browser form; the handler decides what it accepts
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return "unreadable Content-Type"
	}
	switch mt {
	case "text/plain", "application/x-www-form-urlencoded":
		return "send JSON with Content-Type: application/json"
	case "multipart/form-data":
		if !multipartRoute(r.URL.Path) {
			return "send JSON with Content-Type: application/json"
		}
	}
	return ""
}

// multipartRoute: the routes that take a file upload.
func multipartRoute(p string) bool {
	return p == "/api/users/bulk" || uploadPath(p)
}

// isOwnHost: host (from Origin) is the address this request was made to.
func (s *Server) isOwnHost(r *http.Request, host string) bool {
	if strings.EqualFold(host, r.Host) {
		return true
	}
	if s.fromTrustedProxy(r) {
		if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
			parts := strings.Split(fh, ",")
			return strings.EqualFold(strings.TrimSpace(parts[len(parts)-1]), host)
		}
	}
	return false
}
