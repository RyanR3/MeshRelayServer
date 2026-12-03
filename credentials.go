// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// What the server stores for a phone credential (docs/CREDENTIALS.md).
//
// A phone signs in with a password, a device key (from a QR code) or a QR
// token. The encrypted sign-in (secure.go) starts from P = hex SHA-256 of
// that credential and checks a SCRAM proof against a verifier:
//
//	salt           = SHA-256("MRS1-salt" | server public key | login name)
//	SaltedPassword = PBKDF2-HMAC-SHA256(P, salt, 100000, 32)
//	StoredKey      = SHA-256(HMAC(SaltedPassword, "Client Key"))
//	ServerKey      = HMAC(SaltedPassword, "Server Key")
//
// The salt is fixed by the protocol (server key and login name), so the
// server needs only StoredKey and ServerKey, never P. users.json used to hold
// P itself ("password_hash", device "hash"): a copy of the file signed in as
// every account. Now it holds one verifier per (credential, login name), and
// P is converted at start-up (migrateCredentials) and never written again.
//
// What a verifier cannot do: sign in (the proof needs ClientKey, which
// StoredKey is a hash of). What it still allows: guessing the password
// offline at the cost of one PBKDF2 per guess and name, and answering as
// this server to a phone of that account (ServerKey) when the attacker also
// sits on the phone's path.
//
// Because the salt holds the login name and the server key, a verifier works
// only under that name, on a server with that identity key:
//   - A rename keeps the phones (device keys stay valid under the former
//     login, identity.go), but the password needs to be set again: the server
//     cannot make a verifier for the new name without the password.
//   - Moving accounts to a server with another identity key needs the key to
//     go with them (migration.go), or new passwords / QR codes.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"runtime"
	"sync"
	"time"
)

// Verifier is the server's copy of one credential for one login name.
// Replaced, never changed in place.
type Verifier struct {
	Name      string `json:"name"`       // the login name in its salt
	Server    string `json:"server"`     // serverKeyTag of the identity key in its salt
	StoredKey string `json:"stored_key"` // hex
	ServerKey string `json:"server_key"` // hex
}

// serverKeyTag names an identity public key in a Verifier: the first 8
// bytes of its SHA-256, hex (the start of the dashboard's fingerprint).
func serverKeyTag(pub []byte) string {
	if pub == nil {
		return ""
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// deriveVerifier makes the verifier of credential hash p (hex SHA-256) for
// name, salted with server public key pub. Deliberately slow (PBKDF2,
// 100,000 rounds): never call it with s.mu held where it can be avoided.
func deriveVerifier(p string, pub []byte, name string) *Verifier {
	_, v := scramDerive(p, pub, name)
	return &Verifier{Name: name, Server: serverKeyTag(pub),
		StoredKey: hex.EncodeToString(v.storedKey[:]), ServerKey: hex.EncodeToString(v.serverKey[:])}
}

// passwordVerifier is the verifier of a password (or a token used as one)
// for name on this server; nil when the server has no identity key.
func (s *Server) passwordVerifier(password, name string) *Verifier {
	pub := s.identityPublic()
	if pub == nil {
		return nil
	}
	return deriveVerifier(hashPassword(password), pub, name)
}

// scram decodes v for scramCheck.
func (v *Verifier) scram() (scramVerifier, bool) {
	var out scramVerifier
	if v == nil {
		return out, false
	}
	a, err1 := hex.DecodeString(v.StoredKey)
	b, err2 := hex.DecodeString(v.ServerKey)
	if err1 != nil || err2 != nil || len(a) != 32 || len(b) != 32 {
		return out, false
	}
	copy(out.storedKey[:], a)
	copy(out.serverKey[:], b)
	return out, true
}

// validVerifier: a well-formed record (an import is checked with it).
func validVerifier(v *Verifier) bool {
	if v == nil || v.Name == "" || len(v.Name) > 256 || len(v.Server) != 16 || !isHex(v.Server) {
		return false
	}
	_, ok := v.scram()
	return ok
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

// identityTag is serverKeyTag of the current identity key.
func (s *Server) identityTag() string { return serverKeyTag(s.identityPublic()) }

// usableFor: v can check a sign-in under name on a server whose identity
// key has tag.
func (v *Verifier) usableFor(name, tag string) bool {
	return v != nil && tag != "" && v.Name == name && v.Server == tag
}

// verifierFor returns the device key's verifier for login name (nil if it
// has none that this server can use).
func (d *DeviceKey) verifierFor(name, tag string) *Verifier {
	for _, v := range d.Verifiers {
		if v.usableFor(name, tag) {
			return v
		}
	}
	return nil
}

// hasVerifier: v is one of the device key's verifiers.
func (d *DeviceKey) hasVerifier(v *Verifier) bool {
	for _, x := range d.Verifiers {
		if x == v {
			return true
		}
	}
	return false
}

// passwordState is what the dashboard shows about an account's phone
// password: "set", "none", or "reset needed" (made for another login name
// or another server key, so it signs in nowhere).
func (s *Server) passwordState(u *UserAccount) string {
	switch {
	case u.Password == nil && u.PasswordHash == "":
		return "none"
	case u.Password.usableFor(u.Username, s.identityTag()), u.PasswordHash != "":
		return "set"
	default:
		return "reset needed"
	}
}

// ---- conversion of stored P values ---------------------------------------------

// legacyCredCount is how many P values (password, device keys) u still holds.
func legacyCredCount(u *UserAccount) int {
	n := 0
	if u.PasswordHash != "" {
		n++
	}
	for _, d := range u.Devices {
		if d.Hash != "" {
			n++
		}
	}
	return n
}

// deviceLoginNames: the login names a device key may sign in with: the
// account's current name, and each former login that lists the key.
func deviceLoginNames(u *UserAccount, d *DeviceKey) []string {
	names := []string{u.Username}
	for _, f := range u.FormerLogins {
		if containsString(f.Devices, d.ID) && !containsString(names, f.Name) {
			names = append(names, f.Name)
		}
	}
	return names
}

// convertJob is one verifier to derive.
type convertJob struct {
	p, name string
	out     **Verifier // the password's slot
	dev     *DeviceKey // or the device key it belongs to
}

// convertCredentials replaces every P value held by users with verifiers
// salted with pub, deriving them on all CPUs. It changes only the records
// it is given (copies, for an import). Returns how many it converted. An
// "sso:" placeholder password (single sign-on accounts, which never sign in
// to the phone with a password) is dropped.
func convertCredentials(users []*UserAccount, pub []byte) int {
	var jobs []convertJob
	for _, u := range users {
		if u.PasswordHash != "" {
			if hex64Pattern.MatchString(u.PasswordHash) {
				u.Password = nil
				jobs = append(jobs, convertJob{p: u.PasswordHash, name: u.Username, out: &u.Password})
			}
		}
		for _, d := range u.Devices {
			if d.Hash == "" {
				continue
			}
			if hex64Pattern.MatchString(d.Hash) {
				d.Verifiers = nil
				for _, n := range deviceLoginNames(u, d) {
					jobs = append(jobs, convertJob{p: d.Hash, name: n, dev: d})
				}
			}
		}
	}
	results := make([]*Verifier, len(jobs))
	workers := runtime.NumCPU()
	if workers > len(jobs) {
		workers = len(jobs)
	}
	var wg sync.WaitGroup
	next := make(chan int)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				results[i] = deriveVerifier(jobs[i].p, pub, jobs[i].name)
			}
		}()
	}
	for i := range jobs {
		next <- i
	}
	close(next)
	wg.Wait()
	for i, j := range jobs {
		if j.out != nil {
			*j.out = results[i]
		} else {
			j.dev.Verifiers = append(j.dev.Verifiers, results[i])
		}
	}
	n := 0
	for _, u := range users {
		if u.PasswordHash != "" {
			n++
			u.PasswordHash = ""
		}
		for _, d := range u.Devices {
			if d.Hash != "" {
				n++
				d.Hash = ""
			}
		}
	}
	return n
}

// migrateCredentials converts the P values of users.json to verifiers at
// start-up: a one-time backup of the file as it was (0600), then the
// converted file written atomically. A crash at any point leaves either the
// old file or the new one, and the next start finishes the job. Called by
// loadUsers, before anything else uses s.users.
func (s *Server) migrateCredentials() {
	var users []*UserAccount
	legacy := 0
	for _, u := range s.users {
		users = append(users, u)
		legacy += legacyCredCount(u)
	}
	if legacy == 0 {
		return
	}
	pub := s.identityPublic()
	if pub == nil {
		log.Printf("WARNING: %d stored credential(s) in %s are in the old format and cannot be converted without the server identity key", legacy, s.config.UsersFile)
		return
	}
	backup := fmt.Sprintf("%s.before-verifiers-%s", s.config.UsersFile, time.Now().Format("20060102-150405"))
	data, err := os.ReadFile(s.config.UsersFile)
	if err == nil {
		err = writeFileAtomic(backup, data)
	}
	if err != nil {
		// Without the backup nothing is changed: the old values stay (and
		// sign in) until the next start.
		log.Printf("WARNING: could not back up %s before converting its credentials (%v); they stay in the old format for now", s.config.UsersFile, err)
		return
	}
	start := time.Now()
	n := convertCredentials(users, pub)
	if err := s.saveUsers(); err != nil {
		log.Printf("WARNING: converted %d credential(s) in memory but could not save %s: %v (the next start converts them again)", n, s.config.UsersFile, err)
		return
	}
	log.Printf("Stored credentials converted: %d password/phone key value(s) of %d account(s) replaced by sign-in verifiers in %s (%.1f s). "+
		"%s holds the old values, and each of them signs in as its account: delete it once you have checked that phones sign in. "+
		"A MeshRelay server older than this version cannot use the converted file.",
		n, len(users), s.config.UsersFile, time.Since(start).Seconds(), backup)
}

// verifiersFor makes the verifiers of many (name, password) pairs on all
// CPUs (a bulk import); keyed name + "\x00" + password.
func (s *Server) verifiersFor(pairs [][2]string) map[string]*Verifier {
	out := make(map[string]*Verifier, len(pairs))
	pub := s.identityPublic()
	if pub == nil || len(pairs) == 0 {
		return out
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	next := make(chan [2]string)
	workers := runtime.NumCPU()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range next {
				v := deriveVerifier(hashPassword(p[1]), pub, p[0])
				mu.Lock()
				out[p[0]+"\x00"+p[1]] = v
				mu.Unlock()
			}
		}()
	}
	for _, p := range pairs {
		next <- p
	}
	close(next)
	wg.Wait()
	return out
}
