// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Small hardening of what the web server hands out.
//
//   - Static files: no folder listings, no dot-files ("/.git/config",
//     "/.env"), and nothing reached through a symbolic link that leads out of
//     the web folder. A folder is served only through its index.html.
//   - API answers: "Cache-Control: no-store" unless the handler says
//     otherwise (recordings and channel images do), so a shared computer's
//     browser cache keeps no user lists, settings or messages after sign-out.
//   - Sockets: one session holds at most sessionSocketsMax dashboard and
//     console sockets at once (each is a goroutine and buffers; a browser
//     opens one per tab), and one account at most accountSocketsMax over all
//     its sessions (150 sessions of one account held 2,400, retest S-C8).
//   - Sessions: one dashboard account has at most webSessionsPerAccount
//     sessions; signing in once more ends the least recently used one, and
//     that browser's sign-in page says why (endedSessionReason).

import (
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// sessionSocketsMax: sockets one session may hold open at once.
	sessionSocketsMax = 16
	// accountSocketsMax: sockets all sessions of one account may hold open
	// at once (a shared console login on several desks, a few tabs each).
	accountSocketsMax = 100
	// webSessionsPerAccount: sessions (browsers signed in) of one account.
	webSessionsPerAccount = 50
)

// staticFS serves the web folder without listings, dot-files or links out.
type staticFS struct{ root string }

func (f staticFS) Open(name string) (http.File, error) {
	clean := path.Clean("/" + name)
	for _, seg := range strings.Split(clean, "/") {
		if strings.HasPrefix(seg, ".") {
			return nil, os.ErrNotExist
		}
	}
	root, err := filepath.EvalSymlinks(f.root)
	if err != nil {
		return nil, os.ErrNotExist
	}
	full := filepath.Join(root, filepath.FromSlash(clean))
	real, err := filepath.EvalSymlinks(full)
	if err != nil {
		return nil, os.ErrNotExist
	}
	if real != root && !strings.HasPrefix(real, root+string(filepath.Separator)) {
		return nil, os.ErrNotExist // a link that leads out of the web folder
	}
	fi, err := os.Stat(real)
	if err != nil {
		return nil, os.ErrNotExist
	}
	if fi.IsDir() {
		// Only a folder with an index.html (http.FileServer then serves
		// that file); otherwise it would list the folder.
		if _, err := os.Stat(filepath.Join(real, "index.html")); err != nil {
			return nil, os.ErrNotExist
		}
	}
	return http.Dir(root).Open(clean)
}

// noStoreAPI marks every /api/ answer not to be stored by the browser; a
// handler that sets its own Cache-Control replaces it.
func noStoreAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// sessionSockets counts the sockets open per session token and per account.
var sessionSockets = struct {
	mu   sync.Mutex
	n    map[string]int
	acct map[string]int
}{n: map[string]int{}, acct: map[string]int{}}

// openSessionSocket reserves one of the session's sockets (account: the
// session's account key); release must be called when it closes. ok is
// false when the session already has sessionSocketsMax open, or the
// account accountSocketsMax; why says which.
func openSessionSocket(token, account string) (release func(), ok bool, why string) {
	sessionSockets.mu.Lock()
	defer sessionSockets.mu.Unlock()
	if sessionSockets.n[token] >= sessionSocketsMax {
		return nil, false, fmt.Sprintf("this browser already has %d dashboard and console tabs open", sessionSocketsMax)
	}
	if sessionSockets.acct[account] >= accountSocketsMax {
		return nil, false, fmt.Sprintf("this account already has %d dashboard and console tabs open on all its browsers", accountSocketsMax)
	}
	sessionSockets.n[token]++
	sessionSockets.acct[account]++
	var once sync.Once
	return func() {
		once.Do(func() {
			sessionSockets.mu.Lock()
			if sessionSockets.n[token]--; sessionSockets.n[token] <= 0 {
				delete(sessionSockets.n, token)
			}
			if sessionSockets.acct[account]--; sessionSockets.acct[account] <= 0 {
				delete(sessionSockets.acct, account)
			}
			sessionSockets.mu.Unlock()
		})
	}, true, ""
}

// endedSessions: why a session ended other than by sign-out or expiry,
// kept for an hour so its browser's sign-in page can say so.
var endedSessions = struct {
	mu sync.Mutex
	m  map[string]endedSession
}{m: map[string]endedSession{}}

type endedSession struct {
	why string
	at  time.Time
}

const endedSessionsMax = 10000

func noteEndedSession(token, why string) {
	now := time.Now()
	endedSessions.mu.Lock()
	defer endedSessions.mu.Unlock()
	if len(endedSessions.m) >= endedSessionsMax {
		for t, e := range endedSessions.m {
			if now.Sub(e.at) > time.Hour || len(endedSessions.m) >= endedSessionsMax {
				delete(endedSessions.m, t)
			}
		}
	}
	endedSessions.m[token] = endedSession{why, now}
}

// endedSessionReason: why the session with this token was ended, or "".
func endedSessionReason(token string) string {
	if token == "" {
		return ""
	}
	endedSessions.mu.Lock()
	defer endedSessions.mu.Unlock()
	e, ok := endedSessions.m[token]
	if !ok || time.Since(e.at) > time.Hour {
		return ""
	}
	return e.why
}

// makeRoomForWebSessionLocked ends the least recently used sessions of
// adminKey until it has room for one more. Caller holds s.mu for writing.
func (s *Server) makeRoomForWebSessionLocked(adminKey string) {
	for {
		n, oldest, oldestSeen := 0, "", int64(0)
		for t, sess := range s.webSessions {
			if sess.adminKey != adminKey {
				continue
			}
			n++
			if seen := sess.lastSeen.Load(); oldest == "" || seen < oldestSeen {
				oldest, oldestSeen = t, seen
			}
		}
		if n < webSessionsPerAccount {
			return
		}
		delete(s.webSessions, oldest)
		for _, dc := range s.dispatchConns {
			if dc.token == oldest {
				dc.end("session")
			}
		}
		noteEndedSession(oldest, fmt.Sprintf("You were signed out here because this account signed in on more than %d browsers; the one used least recently is signed out.", webSessionsPerAccount))
		s.logEvery("websess#"+adminKey, "Dashboard account %q: more than %d sessions, the least recently used one ended", adminKey, webSessionsPerAccount)
	}
}
