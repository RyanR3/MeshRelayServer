// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Every stored phone credential is salted with the server identity key
// (credentials.go), and every QR-enrolled phone has pinned that key. A new
// key therefore makes every password and every phone key useless and makes
// every enrolled phone show "server key changed". The server used to create
// a new key silently whenever server_identity.key was missing (a restore
// without it, a deleted file).
//
// The check never stops the server: the dashboard, the TAK links and the
// recordings keep running, and the operator repairs the identity from the
// dashboard or by restoring files. At start:
//
//   - The key file is there and valid: it is used, exactly as before this
//     check existed. If stored phone credentials exist and none of them was
//     made for it (users.json restored without its key, a key from another
//     server), the server says so: a WARNING at start and every hour, and a
//     standing notice for super admins. The same check runs whenever
//     users.json is loaded or imported.
//   - The key file is missing and there is account content (users.json
//     holds accounts, or cannot be read), or it is damaged or unreadable: no
//     key is created and phone sign-in stays off (phones get no answer, so
//     they cannot pin a new key) until the operator restores the key and
//     restarts, or accepts a new identity.
//   - Except: the key file is missing, there is no fingerprint record, and
//     users.json can be read and holds no verifier and no phone key (only
//     old-format passwords, as servers older than v4.7.0 wrote, which had
//     no key): nothing depends on a previous key, so the key is created
//     (with a WARNING) and the old values are converted for it.
//   - The key file is missing, there is no account content but
//     server_identity.fingerprint names a key: a new key is created (no
//     phone account depends on it), with a WARNING and a notice.
//   - Nothing at all (no key, no fingerprint record, no account content): a
//     fresh install, the key is created silently.
//
// The fingerprint record (server_identity.fingerprint, public) holds the
// key's fingerprint and the identity tags of stored credentials an operator
// accepted as no longer usable. A stale, empty, damaged or unreadable record
// only gives a warning and is rewritten.
//
// Accepting a new identity: the dashboard notice's action (typed
// confirmation, logged with the admin's name), or an empty regular file
// named accept-new-identity-key next to the key at start. The override file
// is deleted after use; if it cannot be deleted it is honoured for that
// start only, and a WARNING and a notice say so for as long as it is there.

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	identityRecordFile   = "server_identity.fingerprint"
	identityOverrideFile = "accept-new-identity-key"
	// identityAcceptPhrase is what a super admin types to accept a new
	// identity from the dashboard.
	identityAcceptPhrase = "NEW IDENTITY"
)

// Identity problems (identityGuard.problem).
const (
	idProblemMissing  = "missing"  // no key file, accounts exist: sign-in off
	idProblemDamaged  = "damaged"  // key file damaged or unreadable: sign-in off
	idProblemForeign  = "foreign"  // key in use, no stored credential made for it
	idProblemReplaced = "replaced" // key file was missing, no accounts: new key made
)

// identityGuard is the state the dashboard notice and the hourly log show.
type identityGuard struct {
	mu       sync.Mutex
	problem  string
	text     string          // operator-facing explanation (absolute paths)
	accepted map[string]bool // credential tags accepted as unusable
	leftover string          // override file that could not be deleted
}

func (s *Server) identitySidePath(name string) string {
	return filepath.Join(filepath.Dir(s.identityFile()), name)
}

// absPath: p as an absolute path for messages (an operator under systemd
// does not see the working folder).
func absPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// storedVerifierTags counts the verifiers in a users file by the identity
// key tag they were made for (credentials.go). A missing or unreadable file
// counts as none.
func storedVerifierTags(usersFile string) map[string]int {
	b, err := os.ReadFile(usersFile)
	if err != nil {
		return map[string]int{}
	}
	var users []*UserAccount
	if _, err := decodeFirstJSON(b, &users); err != nil {
		return map[string]int{}
	}
	return verifierTagsOf(users)
}

// verifierTagsOf counts the accounts' verifiers by identity key tag.
func verifierTagsOf(users []*UserAccount) map[string]int {
	out := map[string]int{}
	for _, u := range users {
		if u == nil {
			continue
		}
		if u.Password != nil && u.Password.Server != "" {
			out[u.Password.Server]++
		}
		for _, d := range u.Devices {
			if d == nil {
				continue
			}
			for _, v := range d.Verifiers {
				if v != nil && v.Server != "" {
					out[v.Server]++
				}
			}
		}
	}
	return out
}

// accountFileHasContent: path holds at least one account, or cannot be read
// or parsed (a damaged file is content: a new key would not fit it once it
// is repaired). Absent, empty and "[]" are no content.
func accountFileHasContent(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return !os.IsNotExist(err)
	}
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return false
	}
	var list []json.RawMessage
	rest, err := decodeFirstJSON(b, &list)
	if err != nil {
		return true
	}
	if rest > 0 {
		// Said before the key is decided on: "[]" followed by the real
		// content reads as no accounts.
		log.Printf("WARNING: %s has %d byte(s) after its content (left by a hand edit, a copy tool or a longer file written over); "+
			"they are ignored, the content before them is loaded, and the next save of the file drops them", absPath(path), rest)
	}
	return len(list) > 0
}

// usersTiedToAKey reads a users file: parsed is false when it cannot be read
// or parsed; tied is true when any account holds a verifier (made for a key)
// or a phone key (QR enrolment came with the identity key, and the phone
// pinned it).
func usersTiedToAKey(path string) (parsed, tied bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	var users []*UserAccount
	if _, err := decodeFirstJSON(b, &users); err != nil {
		return false, false
	}
	if len(verifierTagsOf(users)) > 0 {
		return true, true
	}
	for _, u := range users {
		if u != nil && len(u.Devices) > 0 {
			return true, true
		}
	}
	return true, false
}

// identityRecord is the content of server_identity.fingerprint.
type identityRecord struct {
	fingerprint string
	accepted    map[string]bool
}

// readIdentityRecordFile reads the record. problem is "" for a good record
// or an absent file; otherwise a description for a warning (the record is
// then treated as absent).
func readIdentityRecordFile(path string) (identityRecord, string) {
	rec := identityRecord{accepted: map[string]bool{}}
	fi, err := os.Stat(path)
	if os.IsNotExist(err) {
		return rec, ""
	}
	if err != nil {
		return rec, err.Error()
	}
	if !fi.Mode().IsRegular() {
		return rec, "it is not a regular file"
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return rec, err.Error()
	}
	lines := strings.Split(strings.ReplaceAll(string(b), "\r", ""), "\n")
	fp := strings.ToLower(strings.TrimSpace(lines[0]))
	if len(fp) != 64 || !isHex(fp) {
		if fp == "" {
			return rec, "it is empty"
		}
		return rec, "its content is not a key fingerprint"
	}
	rec.fingerprint = fp
	for _, l := range lines[1:] {
		if t, ok := strings.CutPrefix(strings.TrimSpace(l), "accepted "); ok {
			t = strings.ToLower(strings.TrimSpace(t))
			if len(t) == 16 && isHex(t) {
				rec.accepted[t] = true
			}
		}
	}
	return rec, ""
}

// readIdentityRecord is the recorded fingerprint ("" when none).
func readIdentityRecord(path string) string {
	r, _ := readIdentityRecordFile(path)
	return r.fingerprint
}

// recordIdentity writes the fingerprint of the key in use and the accepted
// tags (no key in use: nothing is written).
func (s *Server) recordIdentity() {
	fp := s.identityFingerprint()
	if fp == "" {
		return
	}
	s.idGuard.mu.Lock()
	var tags []string
	for t := range s.idGuard.accepted {
		tags = append(tags, t)
	}
	s.idGuard.mu.Unlock()
	sort.Strings(tags)
	var b strings.Builder
	b.WriteString(fp + "\n")
	for _, t := range tags {
		b.WriteString("accepted " + t + "\n")
	}
	path := s.identitySidePath(identityRecordFile)
	if old, err := os.ReadFile(path); err == nil && string(old) == b.String() {
		return
	}
	if fi, err := os.Lstat(path); err == nil && fi.IsDir() {
		log.Printf("WARNING: %s is a folder, not the record of the server identity key's fingerprint: remove it so the server can record the fingerprint there", absPath(path))
		return
	}
	if err := writeFileAtomic(path, []byte(b.String())); err != nil {
		log.Printf("WARNING: could not record the server identity key's fingerprint in %s: %v", absPath(path), err)
	}
}

// parseIdentityKey reads a key file's content.
func parseIdentityKey(b []byte) (*ecdh.PrivateKey, bool) {
	raw, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(raw) != 32 {
		return nil, false
	}
	k, err := ecdh.X25519().NewPrivateKey(raw)
	zero(raw)
	return k, err == nil
}

// createIdentityKey makes and stores a new key and puts it in use. A file
// already at the key's path (damaged, unreadable) is kept aside first.
func (s *Server) createIdentityKey() error {
	path := s.identityFile()
	if fi, err := os.Lstat(path); err == nil {
		if fi.IsDir() {
			return fmt.Errorf("%s is a folder: move it away first", absPath(path))
		}
		aside := fmt.Sprintf("%s.damaged-%s", path, time.Now().Format("20060102-150405"))
		if err := os.Rename(path, aside); err != nil {
			return fmt.Errorf("could not keep the old key file aside as %s: %v", absPath(aside), err)
		}
		os.Chmod(aside, 0o600)
		log.Printf("The previous server identity key file was kept as %s", absPath(aside))
	}
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(hex.EncodeToString(k.Bytes())+"\n")); err != nil { // 0600
		return err
	}
	s.setIdentity(k)
	log.Printf("Created the server identity key (%s). Fingerprint %s", absPath(path), s.identityFingerprint())
	return nil
}

func (s *Server) setIdentityProblem(problem, text string) {
	s.idGuard.mu.Lock()
	s.idGuard.problem, s.idGuard.text = problem, text
	s.idGuard.mu.Unlock()
	if problem != "" {
		log.Printf("WARNING: %s", text)
	}
}

// identityProblem is the current problem and its explanation.
func (s *Server) identityProblem() (string, string) {
	s.idGuard.mu.Lock()
	defer s.idGuard.mu.Unlock()
	return s.idGuard.problem, s.idGuard.text
}

func (s *Server) identityRestoreHow() string {
	return fmt.Sprintf("To keep this server's identity, stop the server, restore %s together with the %s it belongs to (from the same backup) "+
		"and start the server again. To give the server a new identity instead (every phone password must then be set again and every phone "+
		"enrolled again with a new QR code), a super admin can accept it in the dashboard notice, or create an empty file %s and restart the server.",
		absPath(s.identityFile()), absPath(s.config.UsersFile), absPath(s.identitySidePath(identityOverrideFile)))
}

// overridePresent: a regular file named accept-new-identity-key is next to
// the key. Anything else of that name is reported and ignored.
func (s *Server) overridePresent() bool {
	p := s.identitySidePath(identityOverrideFile)
	fi, err := os.Lstat(p)
	if err != nil {
		return false
	}
	if !fi.Mode().IsRegular() {
		log.Printf("WARNING: %s is not a regular file and is ignored. To accept a new server identity, remove it and create an empty file of that name.", absPath(p))
		return false
	}
	return true
}

// consumeOverride deletes the override file before it is acted on, so it
// works for one start only. An override that cannot be deleted is not used:
// left in place it would accept whatever key is found at every later start.
func (s *Server) consumeOverride() bool {
	p := s.identitySidePath(identityOverrideFile)
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		s.idGuard.mu.Lock()
		s.idGuard.leftover = absPath(p)
		s.idGuard.mu.Unlock()
		log.Printf("WARNING: %s could not be deleted (%v), so it was NOT used: it must work for one start only. "+
			"Make its folder writable for the server, or accept the new identity in the dashboard notice instead.", absPath(p), err)
		return false
	}
	return true
}

// loadIdentityChecked loads the identity key with the checks at the top of
// this file. It never stops the server.
func (s *Server) loadIdentityChecked() {
	keyPath := s.identityFile()
	recPath := s.identitySidePath(identityRecordFile)
	rec, recProblem := readIdentityRecordFile(recPath)
	if recProblem != "" {
		log.Printf("WARNING: %s cannot be used (%s); it is only a record of the identity key's fingerprint and is written again.",
			absPath(recPath), recProblem)
	}
	// A record file that exists but cannot be used (empty, damaged) still
	// shows that this server had a key: it counts as a record.
	recorded := rec.fingerprint != "" || recProblem != ""
	recFP := rec.fingerprint
	if recFP == "" {
		recFP = "none readable"
	}
	s.idGuard.mu.Lock()
	s.idGuard.accepted = rec.accepted
	s.idGuard.mu.Unlock()
	content := accountFileHasContent(s.config.UsersFile)
	override := s.overridePresent() && s.consumeOverride()

	state, readErr := "loaded", error(nil)
	if b, err := os.ReadFile(keyPath); err == nil {
		if k, ok := parseIdentityKey(b); ok {
			s.setIdentity(k)
		} else {
			state = "damaged"
		}
	} else if os.IsNotExist(err) {
		state = "missing"
	} else {
		state, readErr = "unreadable", err
	}

	if override {
		ov := absPath(s.identitySidePath(identityOverrideFile))
		if state != "loaded" {
			if err := s.createIdentityKey(); err != nil {
				s.setIdentityProblem(idProblemDamaged, fmt.Sprintf("%s was present but no new server identity key could be made: %v. "+
					"Phone sign-in is off.", ov, err))
				return
			}
		}
		tags := storedVerifierTags(s.config.UsersFile)
		s.acceptForeignTags(tags)
		foreign := 0
		for t, n := range tags {
			if t != s.identityTag() {
				foreign += n
			}
		}
		log.Printf("WARNING: %s was present: this server now uses identity key %s, fingerprint %s.%s", ov, absPath(keyPath), s.identityFingerprint(),
			map[bool]string{true: fmt.Sprintf(" %d stored phone credential(s) made for another key no longer sign in: set those passwords again "+
				"and enrol those phones again with new QR codes.", foreign), false: ""}[foreign > 0])
		s.logActivity("identity_accepted", "server", "New server identity accepted by the override file "+identityOverrideFile+
			"; fingerprint "+s.identityFingerprint())
		s.recordIdentity()
		return
	}

	switch state {
	case "loaded":
		if rec.fingerprint != "" && rec.fingerprint != s.identityFingerprint() {
			log.Printf("WARNING: %s named identity key fingerprint %s, but %s has fingerprint %s. The key file is used; the record is rewritten.",
				absPath(recPath), rec.fingerprint, absPath(keyPath), s.identityFingerprint())
		}
		s.recordIdentity()
		// Whether stored credentials belong to it: identityCheckAccounts,
		// once the accounts are loaded.
	case "missing":
		if !content && !recorded {
			if err := s.createIdentityKey(); err != nil { // a fresh install
				s.setIdentityProblem(idProblemMissing, fmt.Sprintf("the server identity key %s could not be created: %v. Phone sign-in is off "+
					"until the server can write it (check the folder's owner and permissions) and is restarted.", absPath(keyPath), err))
				return
			}
			s.recordIdentity()
			return
		}
		if !content {
			// No phone account depends on it: a new key, said loudly.
			if err := s.createIdentityKey(); err != nil {
				s.setIdentityProblem(idProblemMissing, fmt.Sprintf("the server identity key %s is missing and could not be created: %v. Phone sign-in is off.",
					absPath(keyPath), err))
				return
			}
			s.recordIdentity()
			s.setIdentityProblem(idProblemReplaced, fmt.Sprintf("the server identity key %s was missing (%s recorded fingerprint %s). No phone account "+
				"was stored, so a new key was created (fingerprint %s). Phones enrolled with the old key will report that the server key changed. "+
				"If the old key still exists, stop the server, put it back as %s and restart.",
				absPath(keyPath), absPath(recPath), recFP, s.identityFingerprint(), absPath(keyPath)))
			return
		}
		if !recorded {
			if parsed, tied := usersTiedToAKey(s.config.UsersFile); parsed && !tied {
				// Accounts from a server that never had a key (older than
				// v4.7.0): no record, and every stored value is in the old
				// form, which no key is part of. A new key loses nothing,
				// and the old values are converted for it at load.
				if err := s.createIdentityKey(); err != nil {
					s.setIdentityProblem(idProblemMissing, fmt.Sprintf("the server identity key %s could not be created: %v. Phone sign-in is off "+
						"until the server can write it (check the folder's owner and permissions) and is restarted.", absPath(keyPath), err))
					return
				}
				s.recordIdentity()
				s.setIdentityProblem(idProblemReplaced, fmt.Sprintf("a new server identity key was created at upgrade (fingerprint %s): "+
					"there was no server identity key, no record of one (%s) and no stored phone credential made for one in %s (only old-format values, "+
					"as written by servers older than v4.7.0, or by v4.7.0 to v4.14.0 for passwords), so the stored values are converted "+
					"for it and phones sign in as before. Phones that pinned an older key will report a mismatch: if this server had a "+
					"key before, stop it, restore that key as %s from a backup and restart.",
					s.identityFingerprint(), absPath(recPath), absPath(s.config.UsersFile), absPath(keyPath)))
				return
			}
		}
		s.setIdentityProblem(idProblemMissing, fmt.Sprintf("the server identity key %s is missing, but %s holds accounts whose phone credentials "+
			"depend on it. A new key would make every phone password and phone key useless, and every enrolled phone would refuse the server, so the "+
			"server did NOT create one: phone sign-in is OFF until this is resolved; the dashboard works. %s",
			absPath(keyPath), absPath(s.config.UsersFile), s.identityRestoreHow()))
	default:
		why := "is damaged"
		if readErr != nil {
			why = fmt.Sprintf("cannot be read (%v)", readErr)
		}
		s.setIdentityProblem(idProblemDamaged, fmt.Sprintf("the server identity key %s %s. The server did not replace it: phone sign-in is OFF "+
			"until this is resolved; the dashboard works. %s", absPath(keyPath), why, s.identityRestoreHow()))
	}
}

// acceptForeignTags records every credential tag in tags other than the
// current key's as accepted (no notice for them any more).
func (s *Server) acceptForeignTags(tags map[string]int) {
	cur := s.identityTag()
	s.idGuard.mu.Lock()
	if s.idGuard.accepted == nil {
		s.idGuard.accepted = map[string]bool{}
	}
	for t := range tags {
		if t != cur {
			s.idGuard.accepted[t] = true
		}
	}
	s.idGuard.mu.Unlock()
}

// identityCheckAccounts: after users.json is loaded (start) or imported. If
// stored credentials exist, none was made for the key in use, and their
// keys were not accepted by an operator, the identity notice is raised; a
// notice of that kind that no longer applies is cleared.
func (s *Server) identityCheckAccounts(when string) {
	s.mu.RLock()
	users := make([]*UserAccount, 0, len(s.users))
	for _, u := range s.users {
		users = append(users, u)
	}
	tags := verifierTagsOf(users)
	s.mu.RUnlock()

	if s.identityKey() == nil {
		return // missing or damaged: already raised
	}
	cur := s.identityTag()
	total := 0
	var unaccepted []string
	s.idGuard.mu.Lock()
	for t, n := range tags {
		total += n
		if t != cur && !s.idGuard.accepted[t] {
			unaccepted = append(unaccepted, t)
		}
	}
	problem := s.idGuard.problem
	s.idGuard.mu.Unlock()

	if total > 0 && tags[cur] == 0 && len(unaccepted) > 0 {
		s.setIdentityProblem(idProblemForeign, fmt.Sprintf("the server identity key in use does not fit the stored accounts: none of the %d stored "+
			"phone credential(s) in %s (checked %s) was made for %s (fingerprint %s), so phones cannot sign in with their passwords or QR-enrolled keys. This happens when %s is "+
			"restored or imported without the key it belongs to, or the key was replaced. The key in use was kept, as before; the dashboard "+
			"works, and passwords set again from now on work. %s",
			total, absPath(s.config.UsersFile), when, absPath(s.identityFile()), s.identityFingerprint(), filepath.Base(s.config.UsersFile),
			s.identityRestoreHow()))
		return
	}
	if problem == idProblemForeign || problem == idProblemMissing || problem == idProblemDamaged {
		s.setIdentityProblem("", "")
		log.Printf("Server identity: the stored phone credentials now fit the key in use (%s)", when)
	}
}

// acceptNewIdentity is the dashboard's "accept a new identity": a key is
// created if none is in use (a damaged file is kept aside), the stored
// credentials' keys are accepted, the record is written. by is the admin.
func (s *Server) acceptNewIdentity(by string) error {
	problem, _ := s.identityProblem()
	if problem == "" {
		return errors.New("there is no identity problem to accept")
	}
	created := false
	if s.identityKey() == nil {
		if err := s.createIdentityKey(); err != nil {
			return err
		}
		created = true
	}
	s.mu.RLock()
	users := make([]*UserAccount, 0, len(s.users))
	for _, u := range s.users {
		users = append(users, u)
	}
	tags := verifierTagsOf(users)
	s.mu.RUnlock()
	s.acceptForeignTags(tags)
	s.recordIdentity()
	s.setIdentityProblem("", "")
	if created {
		// Old-format values (a folder from v4.14.0 or older) are converted
		// now that there is a key (credentials.go).
		s.mu.Lock()
		s.migrateCredentials()
		s.mu.Unlock()
	}
	log.Printf("WARNING: %q accepted a new server identity in the dashboard: identity key %s, fingerprint %s. Stored phone credentials made "+
		"for another key no longer sign in: set those passwords again and enrol those phones again with new QR codes.",
		by, absPath(s.identityFile()), s.identityFingerprint())
	s.logActivity("identity_accepted", by, "New server identity accepted in the dashboard; fingerprint "+s.identityFingerprint())
	return nil
}

// identityNotices are the dashboard notices of this file.
func (s *Server) identityNotices() []securityNotice {
	var out []securityNotice
	s.idGuard.mu.Lock()
	problem, text, leftover := s.idGuard.problem, s.idGuard.text, s.idGuard.leftover
	s.idGuard.mu.Unlock()
	if problem != "" {
		title := map[string]string{
			idProblemMissing:  "Phone sign-in is off: the server identity key is missing",
			idProblemDamaged:  "Phone sign-in is off: the server identity key cannot be used",
			idProblemForeign:  "Stored phone credentials do not belong to this server's identity key",
			idProblemReplaced: "The server identity key was missing and has been replaced",
		}[problem]
		out = append(out, securityNotice{
			ID:      "identity",
			Title:   title,
			Text:    strings.ToUpper(text[:1]) + text[1:],
			Action:  "accept_new_identity",
			Confirm: identityAcceptPhrase,
		})
	}
	if leftover != "" {
		out = append(out, securityNotice{
			ID:    "identity_override_left",
			Title: "The new-identity override file was not used",
			Text: leftover + " could not be deleted, so it was not used (it must work for one start only). Delete it by hand; to accept a new " +
				"identity, use the identity notice in this dashboard or make the folder writable for the server and restart.",
		})
	}
	return out
}

// identityLoop repeats the identity WARNING every hour while it applies.
func (s *Server) identityLoop() {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-s.shutdown:
			return
		case <-t.C:
			s.identityRemind()
			s.damagedStoreRemind() // store_guard.go
		}
	}
}

func (s *Server) identityRemind() {
	problem, text := s.identityProblem()
	if problem != "" && problem != idProblemReplaced {
		log.Printf("WARNING: %s", text)
	}
	s.idGuard.mu.Lock()
	leftover := s.idGuard.leftover
	s.idGuard.mu.Unlock()
	if leftover != "" {
		if _, err := os.Lstat(leftover); err == nil {
			log.Printf("WARNING: %s is still there: delete it by hand (it could not be deleted, so it was not used).", leftover)
		}
	}
}

// logActivity adds an activity entry (no activity log in some tests).
func (s *Server) logActivity(kind, by, details string) {
	if s.activityLog != nil {
		s.activityLog.Add(kind, by, details, "")
	}
}
