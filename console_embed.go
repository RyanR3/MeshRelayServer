// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// A dispatch panel inside another web app (docs/CONSOLE_EMBED.md). Off unless
// console_origins (config.json) or MESHRELAY_CONSOLE_ORIGINS lists the app's
// exact origin. A listed origin may then, with the browser's own dashboard
// session:
//
//   - open the console's socket, /ws/dispatch, and
//   - read the answers of consoleCORSPaths, the recordings' list and their
//     audio (GET only), and
//   - open the body cam relay's socket, /api/dispatch/bodycam/stream.
//
// Nothing else changes: csrfGuard goes on refusing every POST, PUT, DELETE
// and PATCH from another origin, listed or not.

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	consoleOriginsMax = 8
	consoleWhoamiPath = "/api/console/whoami"
	// consoleSignedInPath: where a sign-in started by another web app ends.
	consoleSignedInPath = "/console-signed-in"
)

// consoleCORSPaths: what a listed origin may read, with the recordings' audio
// (consoleRecordingAudio). Everything the console shows at start comes over
// its socket. The body cam's answer leaves the stream login out for another
// origin (handleDispatchBodycam). Who may list and play which recording is
// the handlers' rule, the same for every page (consoleRecordingFilter).
var consoleCORSPaths = map[string]bool{
	consoleWhoamiPath:       true,
	"/api/dispatch/bodycam": true,
	"/api/recordings":       true,
}

// consoleRecordingAudio: the audio of one recording, and nothing else below
// /api/recordings/.
var consoleRecordingAudio = regexp.MustCompile(`^/api/recordings/[A-Za-z0-9-]+/audio$`)

var consoleOriginHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// parseConsoleOrigin checks one entry and returns it as browsers write it in
// the Origin header: lower case, without the scheme's default port.
func parseConsoleOrigin(v string) (string, error) {
	if strings.Contains(v, "*") {
		return "", fmt.Errorf("wildcards are not supported: list each origin")
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("not an origin like https://map.example.org")
	}
	// (Parse accepts a bare "?" and "#" without leaving a trace of the latter.)
	if u.Path != "" || u.User != nil || u.Opaque != "" || strings.ContainsAny(v, "?#") {
		return "", fmt.Errorf("only scheme, host and port: no path, not even a final /")
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	if ip == nil && !consoleOriginHost.MatchString(host) {
		return "", fmt.Errorf("not a host name (write an international name in its xn-- form)")
	}
	scheme := strings.ToLower(u.Scheme)
	switch {
	case scheme == "https":
	case scheme == "http" && (host == "localhost" || ip != nil && ip.IsLoopback()):
	default:
		return "", fmt.Errorf("must be https (http only for localhost)")
	}
	port := u.Port()
	if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("the port is missing")
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("not a port number")
		}
		port = strconv.Itoa(n)
	}
	if scheme == "https" && port == "443" || scheme == "http" && port == "80" {
		port = ""
	}
	if ip != nil {
		host = ip.String()
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host, nil
}

// loadConsoleOrigins works the list out once, when the routes are made. An
// entry that is not right is left out and logged; the others count.
func (s *Server) loadConsoleOrigins() {
	list := s.config.ConsoleOrigins
	if len(s.config.consoleOriginsEnv) > 0 {
		list = s.config.consoleOriginsEnv
	}
	origins := map[string]bool{}
	var names []string
	for _, v := range list {
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		o, err := parseConsoleOrigin(v)
		switch {
		case err != nil:
			log.Printf("WARNING: console_origins: %q ignored: %v", v, err)
		case origins[o]:
		case len(origins) == consoleOriginsMax:
			log.Printf("WARNING: console_origins: %q ignored: at most %d origins", v, consoleOriginsMax)
		default:
			origins[o] = true
			names = append(names, o)
		}
	}
	s.consoleOrigins = origins
	if len(names) > 0 {
		log.Printf("Console: web apps at these addresses may use it as whoever is signed in: %q (console_origins, docs/CONSOLE_EMBED.md)", names)
	}
}

// listedConsoleOrigin: the request's Origin when it is on the list, else "".
func (s *Server) listedConsoleOrigin(r *http.Request) string {
	if o := r.Header["Origin"]; len(o) == 1 && s.consoleOrigins[o[0]] {
		return o[0]
	}
	return ""
}

// embeddedConsole: the request comes from a listed web app, not from this
// server's own page.
func (s *Server) embeddedConsole(r *http.Request) bool {
	return s.listedConsoleOrigin(r) != "" && !upgrader.CheckOrigin(r)
}

// consoleCORS lets listed origins read consoleCORSPaths and recordings' audio,
// refusals included, so that the app can tell "not signed in" from "blocked".
// No request header is allowed: the app sends plain GETs, which need no
// preflight (a sign-on proxy in front would refuse one, as it comes without
// cookies). Only the audio takes Range, for browsers that ask first.
func (s *Server) consoleCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.consoleOrigins) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		audio := consoleRecordingAudio.MatchString(r.URL.Path)
		if !audio && !consoleCORSPaths[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Add("Vary", "Origin")
		origin := s.listedConsoleOrigin(r)
		preflight := r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
		if origin != "" && (r.Method == http.MethodGet || preflight) {
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Credentials", "true")
			if preflight {
				h.Set("Access-Control-Allow-Methods", "GET")
				if audio {
					h.Set("Access-Control-Allow-Headers", "Range")
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if audio {
				h.Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Length, Content-Range")
			}
		}
		next.ServeHTTP(w, r)
	})
}

type consoleWhoamiJSON struct {
	SignedIn       bool   `json:"signed_in"`
	Username       string `json:"username,omitempty"`
	Agency         string `json:"agency"` // "" = every agency (super admin)
	Role           string `json:"role,omitempty"`
	ConsoleAllowed bool   `json:"console_allowed"`
	Why            string `json:"why,omitempty"` // why the console is not allowed
	Version        string `json:"version,omitempty"`
}

// handleConsoleWhoami: who is signed in in this browser, and may they use the
// console. 401 with signed_in false when nobody is. Outside authMiddleware,
// like /api/session.
func (s *Server) handleConsoleWhoami(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	sess := s.sessionFor(sessionToken(r))
	if sess == nil {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]interface{}{"signed_in": false, "error": "not signed in"})
		return
	}
	out := consoleWhoamiJSON{SignedIn: true, Username: sess.Username, Agency: sess.AgencyID, Role: sess.Role, Version: Version}
	s.mu.RLock()
	admin := s.webAdmins[sess.adminKey]
	mustChange := admin != nil && admin.MustChangePassword
	s.mu.RUnlock()
	switch {
	case !consoleRole(sess.Role):
		out.Why = "this account may not use the console"
	case mustChange: // authMiddleware refuses the socket until then
		out.Why = "change the password on the dashboard first"
	default:
		out.ConsoleAllowed = true
	}
	json.NewEncoder(w).Encode(out)
}

// consoleSignedInHTML: a page that is only read and closed. It opens no
// console: that would be one more of the account's.
const consoleSignedInHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>MeshRelay</title>
<style>body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:#0d1117;color:#e6edf3;font:16px/1.5 system-ui,sans-serif;text-align:center}main{padding:24px}a{color:#58A6FF}</style>
</head><body><main>%s</main></body></html>
`

const consoleSignedInOK = `<p>You are signed in to MeshRelay. You can close this window.</p>
<script>setTimeout(function () { window.close(); }, 600);</script>`

const consoleSignedInPassword = `<p>You are signed in, but your password has to be changed first.</p>
<p><a href="/">Change it on the dashboard</a></p>`

// handleConsoleSignedIn: the end of a sign-in in a window that another web
// app opened (docs/CONSOLE_EMBED.md). Behind authMiddleware, which sends
// someone who is not signed in to the sign-in page and back here.
func (s *Server) handleConsoleSignedIn(w http.ResponseWriter, r *http.Request) {
	text := consoleSignedInOK
	if sess := s.sessionFor(sessionToken(r)); sess != nil {
		s.mu.RLock()
		if a := s.webAdmins[sess.adminKey]; a != nil && a.MustChangePassword {
			text = consoleSignedInPassword
		}
		s.mu.RUnlock()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, consoleSignedInHTML, text)
}

// consoleRole: the roles the console is for.
func consoleRole(role string) bool {
	return role == "dispatch" || role == "agency_admin" || role == "super_admin"
}
