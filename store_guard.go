// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Account files that fail to load (users.json, web_admins.json,
// agencies.json: damaged by a full disk, an interrupted copy, a bad edit).
// The server used to start with what it could read (no users, say) and the
// next save replaced the damaged file with that, keeping no copy. Now:
//
//   - a copy of the file as it was is kept next to it as
//     <file>.damaged-<time> (0600; not again if an identical copy is there);
//   - the server starts, with a WARNING at start and every hour and a
//     notice for super admins;
//   - nothing is written over the file (writeFileAtomic refuses) until the
//     operator restores it and restarts, or a super admin confirms in the
//     notice that the server may write over it.
//
// A file is damaged only when its first JSON value does not parse. Bytes
// after that value (NULs, junk from a longer file written over) are ignored
// with a WARNING, as the server always read these files; the next save of
// the file drops them.
//
// A damaged web_admins.json leaves the dashboard with no login: the
// operator restores it and restarts, or moves it away to start over with a
// new 'admin' account (as for a fresh install).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// damagedStore is one account file that failed to load.
type damagedStore struct {
	Kind  string // "users", "web_admins", "agencies"
	Path  string // absolute
	Aside string // the copy kept, "" when none could be made
	Err   string
}

var (
	blockedWrites sync.Map // storeKey(path) -> *damagedStore
	blockedCount  atomic.Int32
)

// storeKey: the absolute path a write would really go to.
func storeKey(path string) string {
	p := absPath(path)
	if t, err := filepath.EvalSymlinks(p); err == nil {
		p = t
	}
	return filepath.Clean(p)
}

// writeBlockedErr: path is an account file that failed to load and must not
// be written over yet.
func writeBlockedErr(path string) error {
	if blockedCount.Load() == 0 {
		return nil
	}
	if v, ok := blockedWrites.Load(storeKey(path)); ok {
		d := v.(*damagedStore)
		return fmt.Errorf("%s could not be loaded at start (%s) and is not written over: restore it and restart the server, "+
			"or confirm in the dashboard notice that it may be replaced", d.Path, d.Err)
	}
	return nil
}

func unblockWrites(path string) bool {
	if _, ok := blockedWrites.LoadAndDelete(storeKey(path)); ok {
		blockedCount.Add(-1)
		return true
	}
	return false
}

// readAccountFile decodes an account file into v. exists is false for a
// missing file; an empty file is an empty list.
func readAccountFile(path string, v interface{}) (exists bool, err error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		log.Printf("WARNING: %s is empty; read as holding no entries", absPath(path))
		return true, nil
	}
	rest, err := decodeFirstJSON(b, v)
	if err != nil {
		return true, err
	}
	if rest > 0 {
		log.Printf("WARNING: %s has %d byte(s) after its content (left by a hand edit, a copy tool or a longer file written over); "+
			"they are ignored, the content before them is loaded, and the next save of the file drops them", absPath(path), rest)
	}
	return true, nil
}

// decodeFirstJSON decodes the first JSON value of b into v, as the server
// always read its account files (a streaming decoder). rest is how many
// bytes other than white space follow that value: they are not an error.
func decodeFirstJSON(b []byte, v interface{}) (rest int, err error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(v); err != nil {
		return 0, err
	}
	return len(bytes.TrimSpace(b[dec.InputOffset():])), nil
}

// keepDamagedAside copies path to path.damaged-<time> (0600), unless a copy
// with the same content is there already. Returns the copy's path.
func keepDamagedAside(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	matches, _ := filepath.Glob(path + ".damaged-*")
	for _, m := range matches {
		if old, err := os.ReadFile(m); err == nil && bytes.Equal(old, data) {
			return m
		}
	}
	aside := fmt.Sprintf("%s.damaged-%s", path, time.Now().Format("20060102-150405"))
	f, err := os.OpenFile(aside, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		log.Printf("WARNING: could not keep a copy of %s as %s: %v", absPath(path), absPath(aside), err)
		return ""
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(aside)
		log.Printf("WARNING: could not keep a copy of %s as %s: %v", absPath(path), absPath(aside), werr)
		return ""
	}
	return aside
}

// noteDamagedStore: the account file of kind at path failed to load.
func (s *Server) noteDamagedStore(kind, path string, loadErr error) {
	d := &damagedStore{Kind: kind, Path: absPath(path), Err: loadErr.Error()}
	if a := keepDamagedAside(path); a != "" {
		d.Aside = absPath(a)
	}
	if _, loaded := blockedWrites.LoadOrStore(storeKey(path), d); !loaded {
		blockedCount.Add(1)
	}
	log.Printf("WARNING: %s", d.explain())
}

func (d *damagedStore) explain() string {
	what := map[string]string{
		"users":      "the server runs with no phone accounts from it",
		"web_admins": "the dashboard has no logins from it (nobody can sign in to the dashboard)",
		"agencies":   "the server runs with no agencies from it",
	}[d.Kind]
	copyText := "No copy of it could be made."
	if d.Aside != "" {
		copyText = "A copy of it as it was is kept as " + d.Aside + "."
	}
	fix := "Restore it from a backup and restart the server, or confirm in the dashboard notice that the server may replace it."
	if d.Kind == "web_admins" {
		fix = "Restore it from a backup and restart the server, or move it away and restart to start over with a new 'admin' account (its password is written to initial_admin_password.txt)."
	}
	return fmt.Sprintf("%s could not be loaded (%s): %s. %s The server does not write over it until this is resolved. %s",
		d.Path, d.Err, what, copyText, fix)
}

// damagedStores: this server's account files that failed to load.
func (s *Server) damagedStores() []*damagedStore {
	var out []*damagedStore
	if blockedCount.Load() == 0 || s.config == nil {
		return nil
	}
	for _, p := range []string{s.config.UsersFile, s.config.WebAdminsFile, s.config.AgenciesFile} {
		if p == "" {
			continue
		}
		if v, ok := blockedWrites.Load(storeKey(p)); ok {
			out = append(out, v.(*damagedStore))
		}
	}
	return out
}

func (s *Server) storeLoadFailed(path string) bool {
	if blockedCount.Load() == 0 || path == "" {
		return false
	}
	_, ok := blockedWrites.Load(storeKey(path))
	return ok
}

func (s *Server) damagedStoreNotices() []securityNotice {
	var out []securityNotice
	for _, d := range s.damagedStores() {
		n := securityNotice{
			ID:    "damaged_" + d.Kind,
			Title: filepath.Base(d.Path) + " could not be loaded",
			Text:  d.explain(),
		}
		if d.Kind != "web_admins" {
			n.Action, n.Confirm = "replace_damaged_file", "REPLACE"
			n.File = d.Kind
		}
		out = append(out, n)
	}
	for _, u := range s.unsavedStores() {
		out = append(out, securityNotice{
			ID:    "unsaved_" + u.Kind,
			Title: "Changes to " + filepath.Base(u.Path) + " could not be saved",
			Text:  u.explain(),
		})
	}
	return out
}

func (s *Server) damagedStoreRemind() {
	for _, d := range s.damagedStores() {
		log.Printf("WARNING: %s", d.explain())
	}
	for _, u := range s.unsavedStores() {
		log.Printf("WARNING: %s", u.explain())
	}
}

// Account files whose last save failed (a full disk, a read-only folder).
// Most dashboard actions change the server's memory first and then save;
// an action whose save fails returns an error but its change stays in
// effect until the restart, which loses it. Undoing each change is done
// where it is simple (a password, a QR enrolment); for the rest the log
// and a notice for super admins say that changes are held in memory only,
// until a later save of the file succeeds (each save writes the whole file,
// so it writes them all) or the server restarts.
type unsavedStore struct {
	Kind  string
	Path  string // absolute
	Err   string
	Since time.Time
}

var unsavedWrites sync.Map // storeKey(path) -> *unsavedStore

// noteAccountSave records the result of writing an account file and returns
// err unchanged. A file that is not written over because it failed to load
// is explained by its own notice.
func noteAccountSave(kind, path string, err error) error {
	k := storeKey(path)
	if err == nil {
		if v, ok := unsavedWrites.LoadAndDelete(k); ok {
			log.Printf("%s was saved again: the changes held in memory since %s are on disk", absPath(path),
				v.(*unsavedStore).Since.Format(time.RFC3339))
		}
		return nil
	}
	if writeBlockedErr(path) != nil {
		return err
	}
	u := &unsavedStore{Kind: kind, Path: absPath(path), Err: err.Error(), Since: time.Now()}
	if _, loaded := unsavedWrites.LoadOrStore(k, u); !loaded {
		log.Printf("WARNING: %s", u.explain())
	}
	return err
}

func (u *unsavedStore) explain() string {
	return fmt.Sprintf("%s could not be saved (%s, first at %s). Changes made since then (%s) are in effect but held in memory only: "+
		"a restart loses them. Free disk space or fix the folder's owner and permissions; the next change that saves the file writes them all.",
		u.Path, u.Err, u.Since.Format(time.RFC3339), map[string]string{"users": "phone accounts", "web_admins": "dashboard logins",
			"agencies": "agencies and their settings"}[u.Kind])
}

func (s *Server) unsavedStores() []*unsavedStore {
	var out []*unsavedStore
	if s.config == nil {
		return nil
	}
	for _, p := range []string{s.config.UsersFile, s.config.WebAdminsFile, s.config.AgenciesFile} {
		if p == "" {
			continue
		}
		if v, ok := unsavedWrites.Load(storeKey(p)); ok {
			out = append(out, v.(*unsavedStore))
		}
	}
	return out
}

// handleReplaceDamagedFile: a super admin lets the server write over an
// account file that failed to load (the copy kept aside stays).
func (s *Server) handleReplaceDamagedFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		File    string `json:"file"`
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || strings.TrimSpace(req.Confirm) != "REPLACE" {
		writeJSONError(w, http.StatusBadRequest, "type REPLACE to confirm")
		return
	}
	var path string
	switch req.File {
	case "users":
		path = s.config.UsersFile
	case "agencies":
		path = s.config.AgenciesFile
	default:
		writeJSONError(w, http.StatusBadRequest, "unknown file")
		return
	}
	if !unblockWrites(path) {
		writeJSONError(w, http.StatusConflict, errors.New("that file is not waiting for a decision").Error())
		return
	}
	by := "super admin"
	if sess := s.getSession(r); sess != nil {
		by = sess.Username
	}
	log.Printf("WARNING: %q allowed the server to write over %s, which could not be loaded at start; the next change replaces it.", by, absPath(path))
	s.logActivity("damaged_file_replace_allowed", by, filepath.Base(path)+" (could not be loaded at start) may now be replaced")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
