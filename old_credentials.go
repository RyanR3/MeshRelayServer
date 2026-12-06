// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The files an upgrade from v4.14.0 or older leaves next to users.json and
// web_admins.json (credentials.go, server.go: wrapLegacyAdminHashes):
// users.json.before-verifiers-<time> and
// web_admins.json.before-verifiers-<time>. They hold the old unsalted
// values, and each of those still signs in as its account. While one
// exists:
//
//   - every start logs a WARNING naming it (not only the start that made it);
//   - super admins see a notice on the dashboard, with a button that deletes
//     them (security_notices.go);
//   - the server deletes it by itself old_credential_files_delete_days
//     (default 14; 0 = never) after it was made, once sign-ins have been
//     working: a phone has signed in after the file was made (the
//     converted users.json is in use), or, for the dashboard file, no
//     dashboard login still has a hash that waits for its first sign-in.
//
// Copies under other names hold the same values: the backups a user import
// makes (<file>.before-import-<time>, an import on v4.14.0 or older kept
// the old values there), and copies an operator made (users.json.bak, a
// renamed file, one in a sub-folder). So:
//
//   - <file>.before-import-<time> of users.json and web_admins.json that
//     still hold old-format values are listed with the files above and can
//     be deleted from the notice (the server made them); they are not
//     deleted automatically (an import's backup is its way back);
//   - any other file in the data folder tree (3 levels, files up to 32 MB)
//     that reads as an account file holding old-format values is named in
//     a notice of its own for the operator to remove; the server never
//     deletes it. That scan runs at start and every hour, and when a super
//     admin asks ("Check again", or after deleting the server's own files),
//     at most once per strayRescanInterval.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	oldCredentialsSuffix      = ".before-verifiers-"
	importBackupSuffix        = ".before-import-"
	defaultOldCredentialsDays = 14

	// Bounds of the data folder scan for stray copies.
	strayScanDepth   = 3
	strayScanEntries = 20000
	strayScanMaxSize = 32 << 20

	// strayRescanInterval: the least time between two scans a super admin
	// asks for (each is bounded, but walks up to strayScanEntries entries).
	strayRescanInterval = 10 * time.Second
)

// oldCredentialFile is one such file.
type oldCredentialFile struct {
	Path    string    `json:"path"`
	Kind    string    `json:"kind"` // "phone" (users.json) or "dashboard" (web_admins.json)
	Created time.Time `json:"created"`
	// Auto: deleted automatically when due (the upgrade's own backups only).
	Auto bool `json:"auto"`
}

// strayCredScan: other files found holding old-format values (refreshed at
// start, every hour and when a super admin asks; the notice reads the last
// result).
type strayCredScan struct {
	mu    sync.Mutex
	files []string
	// scanMu: one scan at a time, so an older result never replaces a
	// newer one. lastAsked: when the last scan a super admin asked for ran.
	scanMu    sync.Mutex
	lastAsked time.Time
}

// oldCredentialsDeleteDays is the configured delay (0 = never).
func (c *Config) oldCredentialsDeleteDays() int {
	if c == nil || c.OldCredentialFilesDeleteDays == nil {
		return defaultOldCredentialsDays
	}
	if d := *c.OldCredentialFilesDeleteDays; d > 0 {
		return d
	}
	return 0
}

// oldCredentialFiles lists the files that exist now, oldest first.
func (s *Server) oldCredentialFiles() []oldCredentialFile {
	var out []oldCredentialFile
	for _, src := range []struct{ file, kind string }{
		{s.config.UsersFile, "phone"},
		{s.config.WebAdminsFile, "dashboard"},
	} {
		if src.file == "" {
			continue
		}
		for _, suffix := range []string{oldCredentialsSuffix, importBackupSuffix} {
			matches, _ := filepath.Glob(src.file + suffix + "*")
			for _, m := range matches {
				fi, err := os.Lstat(m)
				if err != nil || !fi.Mode().IsRegular() {
					continue
				}
				// An import backup counts only while it holds old values
				// (one made by this version holds verifiers).
				if suffix == importBackupSuffix && oldFormatValuesInFile(m, fi) == 0 {
					continue
				}
				created := fi.ModTime()
				stamp := strings.TrimPrefix(m, src.file+suffix)
				if t, err := time.ParseInLocation("20060102-150405", stamp, time.Local); err == nil {
					created = t
				}
				out = append(out, oldCredentialFile{Path: m, Kind: src.kind, Created: created, Auto: suffix == oldCredentialsSuffix})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

// oldCredentialsInUse: sign-ins have worked since f was made, so it is no
// longer needed to undo the conversion.
func (s *Server) oldCredentialsInUse(f oldCredentialFile) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.users {
		if t, err := time.Parse(time.RFC3339, u.LastLogin); err == nil && t.After(f.Created) {
			return true
		}
	}
	if f.Kind != "dashboard" {
		return false
	}
	for _, a := range s.webAdmins {
		if a.PasswordHash != "" && !a.SSO && (strings.HasPrefix(a.PasswordHash, wrappedHashPrefix) || !isSlowHash(a.PasswordHash)) {
			return false
		}
	}
	return true
}

// warnOldCredentialFiles: at every start.
func (s *Server) warnOldCredentialFiles() {
	days := s.config.oldCredentialsDeleteDays()
	for _, f := range s.oldCredentialFiles() {
		when := "Automatic deletion is off (old_credential_files_delete_days is 0)."
		if !f.Auto {
			when = "It is a user import's backup and is not deleted automatically."
		} else if days > 0 {
			when = fmt.Sprintf("It is deleted automatically from %s, once phones have signed in since it was made (old_credential_files_delete_days = %d).",
				f.Created.AddDate(0, 0, days).Format("2006-01-02"), days)
		}
		log.Printf("WARNING: %s holds the stored credentials from before the upgrade to sign-in verifiers, and each value in it "+
			"still signs in as its account. Delete it (dashboard notice, or rm) once you have checked that sign-in works, "+
			"and delete every copy of it in your backups. %s", f.Path, when)
	}
}

// sweepOldCredentialFiles deletes the files that are due (see the top of
// this file). Returns the paths deleted.
func (s *Server) sweepOldCredentialFiles(now time.Time) []string {
	days := s.config.oldCredentialsDeleteDays()
	if days == 0 {
		return nil
	}
	var gone []string
	for _, f := range s.oldCredentialFiles() {
		if !f.Auto || now.Before(f.Created.AddDate(0, 0, days)) || !s.oldCredentialsInUse(f) {
			continue
		}
		if err := os.Remove(f.Path); err != nil {
			log.Printf("WARNING: could not delete %s: %v", f.Path, err)
			continue
		}
		log.Printf("Deleted %s (old credentials kept at the upgrade, %d days ago; sign-ins have worked since). Delete its copies in your backups too.",
			f.Path, int(now.Sub(f.Created).Hours()/24))
		s.activityLog.Add("old_credentials_deleted", "server", "Deleted "+filepath.Base(f.Path)+" (old credentials from before the upgrade)", "")
		gone = append(gone, f.Path)
	}
	return gone
}

// deleteOldCredentialFiles deletes every such file now (a super admin asked).
func (s *Server) deleteOldCredentialFiles(by string) ([]string, error) {
	var gone []string
	var errs []string
	for _, f := range s.oldCredentialFiles() {
		if err := os.Remove(f.Path); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", filepath.Base(f.Path), err))
			continue
		}
		gone = append(gone, f.Path)
		log.Printf("Deleted %s (old credentials from before the upgrade) at the request of %q. Delete its copies in your backups too.", f.Path, by)
		s.activityLog.Add("old_credentials_deleted", by, "Deleted "+filepath.Base(f.Path)+" (old credentials from before the upgrade)", "")
	}
	if len(errs) > 0 {
		return gone, fmt.Errorf("could not delete %s", strings.Join(errs, "; "))
	}
	return gone, nil
}

// oldCredentialsLoop: at start, then every hour.
func (s *Server) oldCredentialsLoop() {
	s.warnOldCredentialFiles()
	s.sweepOldCredentialFiles(time.Now())
	s.refreshStrayOldCredentials(true)
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-s.shutdown:
			return
		case now := <-t.C:
			s.sweepOldCredentialFiles(now)
			s.refreshStrayOldCredentials(false)
		}
	}
}

// oldFormatValues counts the old-format credential values (unsalted
// SHA-256 password hashes, device key hashes) in an account file's content;
// 0 when it is not an account file.
func oldFormatValues(b []byte) int {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '[' {
		return 0
	}
	var recs []struct {
		PasswordHash string `json:"password_hash"`
		Devices      []struct {
			Hash string `json:"hash"`
		} `json:"devices"`
	}
	if json.Unmarshal(b, &recs) != nil {
		return 0
	}
	n := 0
	for _, r := range recs {
		if hex64Pattern.MatchString(strings.ToLower(r.PasswordHash)) {
			n++
		}
		for _, d := range r.Devices {
			if hex64Pattern.MatchString(strings.ToLower(d.Hash)) {
				n++
			}
		}
	}
	return n
}

// oldFormatValuesInFile is oldFormatValues of a regular file of at most
// strayScanMaxSize bytes (fi from Lstat).
func oldFormatValuesInFile(path string, fi fs.FileInfo) int {
	if !fi.Mode().IsRegular() || fi.Size() < 2 || fi.Size() > strayScanMaxSize {
		return 0
	}
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	head := make([]byte, 64)
	n, _ := io.ReadFull(f, head)
	if t := bytes.TrimSpace(head[:n]); len(t) == 0 || t[0] != '[' {
		return 0
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0
	}
	b, err := io.ReadAll(io.LimitReader(f, strayScanMaxSize))
	if err != nil {
		return 0
	}
	return oldFormatValues(b)
}

// strayOldCredentialFiles scans the folders of users.json and
// web_admins.json (strayScanDepth levels, strayScanEntries entries) for
// other files holding old-format values. Symbolic links are not followed;
// the live account files and the files oldCredentialFiles lists are left
// out.
func (s *Server) strayOldCredentialFiles() []string {
	skip := map[string]bool{}
	for _, p := range []string{s.config.UsersFile, s.config.WebAdminsFile, s.config.AgenciesFile} {
		if p != "" {
			skip[absPath(p)] = true
		}
	}
	for _, f := range s.oldCredentialFiles() {
		skip[absPath(f.Path)] = true
	}
	roots := map[string]bool{}
	for _, p := range []string{s.config.UsersFile, s.config.WebAdminsFile} {
		if p != "" {
			roots[filepath.Dir(absPath(p))] = true
		}
	}
	// Folders that never hold account files and can be large.
	skipDirs := map[string]bool{".git": true, "recordings": true, "web": true, "tls": true, "node_modules": true, "transcripts": true}
	var out []string
	seen := 0
	for root := range roots {
		filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			seen++
			if seen > strayScanEntries {
				return fs.SkipAll
			}
			rel, _ := filepath.Rel(root, path)
			depth := 0
			if rel != "." {
				depth = strings.Count(rel, string(filepath.Separator)) + 1
			}
			if d.IsDir() {
				if path != root && (skipDirs[d.Name()] || depth > strayScanDepth) {
					return fs.SkipDir
				}
				return nil
			}
			if skip[path] || d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return nil
			}
			if oldFormatValuesInFile(path, fi) > 0 {
				out = append(out, path)
			}
			return nil
		})
	}
	sort.Strings(out)
	return out
}

// refreshStrayOldCredentials rescans; at start, each file found is logged.
func (s *Server) refreshStrayOldCredentials(logThem bool) {
	s.oldCredStray.scanMu.Lock()
	files := s.strayOldCredentialFiles()
	s.oldCredStray.mu.Lock()
	s.oldCredStray.files = files
	s.oldCredStray.mu.Unlock()
	s.oldCredStray.scanMu.Unlock()
	if logThem {
		for _, f := range files {
			log.Printf("WARNING: %s holds stored credentials in the old format (from before the upgrade to sign-in verifiers), and each "+
				"value in it still signs in as its account. The server does not delete it: remove it yourself (and its copies in backups) "+
				"once sign-in works.", f)
		}
	}
}

// rescanStrayOldCredentials scans now because a super admin asked (by).
// Within strayRescanInterval of the last such scan it does nothing and
// returns how long to wait.
func (s *Server) rescanStrayOldCredentials(by string, now time.Time) (wait time.Duration) {
	s.oldCredStray.scanMu.Lock()
	defer s.oldCredStray.scanMu.Unlock()
	if last := s.oldCredStray.lastAsked; !last.IsZero() && now.Sub(last) < strayRescanInterval && !now.Before(last) {
		return strayRescanInterval - now.Sub(last)
	}
	s.oldCredStray.lastAsked = now
	files := s.strayOldCredentialFiles()
	s.oldCredStray.mu.Lock()
	s.oldCredStray.files = files
	s.oldCredStray.mu.Unlock()
	log.Printf("Checked the data folder for other files with old-format stored credentials at the request of %q: %d found.", by, len(files))
	return 0
}

// strayOldCredentials is the last scan's result.
func (s *Server) strayOldCredentials() []string {
	s.oldCredStray.mu.Lock()
	defer s.oldCredStray.mu.Unlock()
	return append([]string(nil), s.oldCredStray.files...)
}
