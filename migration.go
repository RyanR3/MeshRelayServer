// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Moving users to another MeshRelay server (Settings -> Move users).
//
// Export (super admin): the accounts of every agency or of one, in one file,
// encrypted with a passphrase the admin types:
//   - the agencies (their settings),
//   - the phone accounts of users.json, with the verifiers of their password
//     and phone (device) keys,
//   - the dashboard accounts of web_admins.json (a separate password store,
//     kept separate on import),
//   - optionally the server's identity key.
//
// What still works after the move:
//   - Phone credentials are stored as sign-in verifiers (credentials.go),
//     salted with the server's identity key and the login name. They work on
//     the new server only when it has the same identity key: export with the
//     key and import it ("use the file's identity key"). Otherwise the
//     imported accounts need a new password or QR code (the preview says how
//     many), and a server whose key is replaced by the file's makes its own
//     accounts' credentials useless the same way (the preview counts those
//     too).
//   - Files from servers before the verifiers (format version 1) carry the
//     old password hashes; they are converted on import, with the identity
//     key the server will have, and work either way.
//   - Dashboard hashes are bcrypt and work as they are.
// What can also stop a phone is the server key it pinned (from the QR or its
// first secure sign-in), keyed by the server address it uses:
//   - A phone that keeps using the same address refuses a server with a
//     different key ("server key changed").
//   - Exporting with the identity key and importing it gives the new server
//     the old identity, so those phones connect without noticing.
//   - Without the key, they need a new QR code (or their saved server key
//     cleared).
//   - A phone pointed at a new address has no pin for it and pins the new
//     server on first contact.
//
// File format (JSON):
//
//	{"format":"meshrelay-user-export","version":1,"server_version":"v4.8.0",
//	 "created_at":"...","kdf":{"name":"scrypt","n":131072,"r":8,"p":1,"salt":"<b64>"},
//	 "cipher":"AES-256-GCM","nonce":"<b64>","data":"<b64 ciphertext>"}
//
//   - key = scrypt(passphrase, salt, n, r, p, 32).
//   - The additional data is the same JSON with "data" empty, so every header
//     field is authenticated.
//   - The plaintext is exportPayload as JSON.
//   - The passphrase and the plaintext are never written to disk or to the
//     log. The upload is read into memory, never into a temporary file.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/scrypt"
)

const (
	exportFormat = "meshrelay-user-export"
	// 2: phone credentials as verifiers (credentials.go); 1 (read only):
	// the old unsalted password hashes, converted on import.
	exportVersion = 2
	exportCipher  = "AES-256-GCM"

	migrationMaxFile   = 32 << 20 // bytes of upload accepted
	migrationMaxAgency = 10000
	migrationMaxUsers  = 200000
	migrationMaxAdmins = 10000
	migrationMaxDevice = 100

	exportScryptR = 8
	exportScryptP = 1
)

// exportScryptN is the scrypt cost of new exports (128 MiB, about half a
// second on a Raspberry Pi 5). Tests lower it. Imports accept 2^14 to
// importScryptNMax with r 8 and p 1, the only values any export has used: a
// crafted file with cost 2^20 and p 4 made the server allocate over 2 GB.
var exportScryptN = 1 << 17

const importScryptNMax = 1 << 17

// scryptParamsOK: the cost parameters an export file may ask for (checked on
// import and again where the key is derived).
func scryptParamsOK(n, r, p int) bool {
	return n >= 1<<14 && n <= importScryptNMax && n&(n-1) == 0 && r == exportScryptR && p == exportScryptP
}

// One export or import at a time: each holds the scrypt work area.
var migrationSlot = make(chan struct{}, 1)

type exportKDF struct {
	Name string `json:"name"`
	N    int    `json:"n"`
	R    int    `json:"r"`
	P    int    `json:"p"`
	Salt string `json:"salt"`
}

type exportEnvelope struct {
	Format        string    `json:"format"`
	Version       int       `json:"version"`
	ServerVersion string    `json:"server_version"`
	CreatedAt     string    `json:"created_at"`
	KDF           exportKDF `json:"kdf"`
	Cipher        string    `json:"cipher"`
	Nonce         string    `json:"nonce"`
	Data          string    `json:"data"`
}

// aad: the envelope without its ciphertext.
func (e exportEnvelope) aad() []byte {
	e.Data = ""
	b, _ := json.Marshal(e)
	return b
}

type exportPayload struct {
	FormatVersion       int            `json:"format_version"`
	ServerVersion       string         `json:"server_version"`
	ExportedAt          string         `json:"exported_at"`
	ExportedBy          string         `json:"exported_by"`
	Scope               string         `json:"scope"` // "" = every agency
	IdentityFingerprint string         `json:"identity_fingerprint,omitempty"`
	IdentityKey         string         `json:"identity_key,omitempty"` // hex X25519 private key, only when chosen
	Agencies            []*Agency      `json:"agencies"`
	Users               []*UserAccount `json:"users"`
	WebAdmins           []*WebAdmin    `json:"web_admins"`
}

// ---- export ------------------------------------------------------------------

// buildExport collects the accounts of scope ("" = all agencies).
func (s *Server) buildExport(scope string, withIdentity bool, by string) (*exportPayload, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if scope != "" && s.agencies[scope] == nil {
		return nil, fmt.Errorf("agency %s not found", scope)
	}
	p := &exportPayload{
		FormatVersion:       exportVersion,
		ServerVersion:       Version,
		ExportedAt:          time.Now().UTC().Format(time.RFC3339),
		ExportedBy:          by,
		Scope:               scope,
		IdentityFingerprint: s.identityFingerprint(),
	}
	for _, a := range s.agencies {
		if scope == "" || a.ID == scope {
			cp := *a
			p.Agencies = append(p.Agencies, &cp)
		}
	}
	for _, u := range s.users {
		if scope == "" || u.AgencyID == scope {
			cp := *u
			cp.Devices = nil
			for _, d := range u.Devices {
				dc := *d
				cp.Devices = append(cp.Devices, &dc)
			}
			// Former logins (and the disabled state, external ID) go with
			// the account: its phones keep signing in on the new server.
			cp.FormerLogins = nil
			for _, f := range u.FormerLogins {
				fc := *f
				fc.Devices = append([]string(nil), f.Devices...)
				cp.FormerLogins = append(cp.FormerLogins, &fc)
			}
			// A pending setup invite stays on this server (setup_invites.go).
			cp.SetupInvite = nil
			cp.SSODispatch = nil
			p.Users = append(p.Users, &cp)
		}
	}
	for _, w := range s.webAdmins {
		if w.RoleSource == roleSourceChosen {
			continue // goes with the mark on the account (sso_dispatch.go)
		}
		if scope == "" || w.AgencyID == scope {
			cp := *w
			p.WebAdmins = append(p.WebAdmins, &cp)
		}
	}
	sort.Slice(p.Agencies, func(i, j int) bool { return p.Agencies[i].ID < p.Agencies[j].ID })
	sort.Slice(p.Users, func(i, j int) bool {
		return userKey(p.Users[i].AgencyID, p.Users[i].Username) < userKey(p.Users[j].AgencyID, p.Users[j].Username)
	})
	sort.Slice(p.WebAdmins, func(i, j int) bool {
		return userKey(p.WebAdmins[i].AgencyID, p.WebAdmins[i].Username) < userKey(p.WebAdmins[j].AgencyID, p.WebAdmins[j].Username)
	})
	if withIdentity {
		k := s.identityKey()
		if k == nil {
			return nil, errors.New("this server has no identity key")
		}
		p.IdentityKey = hex.EncodeToString(k.Bytes())
	}
	return p, nil
}

func exportAEAD(passphrase string, salt []byte, n, r, p int) (cipher.AEAD, error) {
	if !scryptParamsOK(n, r, p) && !(n == exportScryptN && r == exportScryptR && p == exportScryptP) {
		return nil, errors.New("the file's encryption header is not valid")
	}
	key, err := scrypt.Key([]byte(passphrase), salt, n, r, p, 32)
	if err != nil {
		return nil, err
	}
	defer zero(key)
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// sealExport encrypts the payload into the file's bytes.
func sealExport(p *exportPayload, passphrase string) ([]byte, error) {
	plain, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	defer zero(plain)
	salt := make([]byte, 16)
	nonce := make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	env := exportEnvelope{
		Format:        exportFormat,
		Version:       p.FormatVersion,
		ServerVersion: p.ServerVersion,
		CreatedAt:     p.ExportedAt,
		KDF:           exportKDF{Name: "scrypt", N: exportScryptN, R: exportScryptR, P: exportScryptP, Salt: base64.StdEncoding.EncodeToString(salt)},
		Cipher:        exportCipher,
		Nonce:         base64.StdEncoding.EncodeToString(nonce),
	}
	aead, err := exportAEAD(passphrase, salt, env.KDF.N, env.KDF.R, env.KDF.P)
	if err != nil {
		return nil, err
	}
	env.Data = base64.StdEncoding.EncodeToString(aead.Seal(nil, nonce, plain, env.aad()))
	return json.MarshalIndent(env, "", "  ")
}

var errExportPassphrase = errors.New("wrong passphrase, or the file was changed or damaged")

// openExport checks and decrypts an export file. Everything in it is
// untrusted: the header is checked before any work, and the cost of the key
// derivation is bounded.
func openExport(file []byte, passphrase string) (*exportPayload, *exportEnvelope, error) {
	var env exportEnvelope
	if err := json.Unmarshal(file, &env); err != nil || env.Format != exportFormat {
		return nil, nil, errors.New("not a MeshRelay user export file")
	}
	if env.Version > exportVersion {
		return nil, nil, fmt.Errorf("this file was made by a newer MeshRelay server (%s, file format %d); update this server first",
			printable(env.ServerVersion, 40), env.Version)
	}
	if env.Version < 1 {
		return nil, nil, errors.New("unknown file format version")
	}
	k := env.KDF
	salt, err1 := base64.StdEncoding.DecodeString(k.Salt)
	nonce, err2 := base64.StdEncoding.DecodeString(env.Nonce)
	ct, err3 := base64.StdEncoding.DecodeString(env.Data)
	if k.Name != "scrypt" || !scryptParamsOK(k.N, k.R, k.P) ||
		err1 != nil || len(salt) < 16 || len(salt) > 64 || env.Cipher != exportCipher ||
		err2 != nil || len(nonce) != 12 || err3 != nil || len(ct) < 16 {
		return nil, nil, errors.New("the file's encryption header is not valid")
	}
	aead, err := exportAEAD(passphrase, salt, k.N, k.R, k.P)
	if err != nil {
		return nil, nil, err
	}
	plain, err := aead.Open(nil, nonce, ct, env.aad())
	if err != nil {
		return nil, nil, errExportPassphrase
	}
	defer zero(plain)
	var p exportPayload
	if err := json.Unmarshal(plain, &p); err != nil {
		return nil, nil, errors.New("the file's contents are not valid")
	}
	if p.FormatVersion != env.Version {
		return nil, nil, errors.New("the file's contents do not match its header")
	}
	if len(p.Agencies) > migrationMaxAgency || len(p.Users) > migrationMaxUsers || len(p.WebAdmins) > migrationMaxAdmins {
		return nil, nil, errors.New("the file holds more accounts than one import takes")
	}
	env.Data = ""
	return &p, &env, nil
}

// printable trims untrusted text for display: valid UTF-8, no control
// characters, at most max runes.
func printable(v string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range strings.ToValidUTF8(v, "?") {
		if n >= max {
			break
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			r = '?'
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// ---- validation of what the file holds --------------------------------------

var (
	hex64Pattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	deviceIDRe    = regexp.MustCompile(`^[0-9a-f]{1,64}$`)
	bcryptPattern = regexp.MustCompile(`^\$2[ab]\$[0-9]{2}\$[./A-Za-z0-9]{53}$`)
)

func validTime(v string) bool {
	if v == "" {
		return true
	}
	_, err := time.Parse(time.RFC3339, v)
	return err == nil && len(v) <= 40
}

func validFreeText(v string, maxBytes int) bool {
	if len(v) > maxBytes || !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || strings.ContainsRune("<>\"`\\", r) {
			return false
		}
	}
	return true
}

// checkImportAgency validates an agency from a file and returns the copy to
// store (its LMR bridge link and its master TAK sharing switch are cleared:
// bridges and TAK connections are not moved).
func checkImportAgency(a *Agency) (*Agency, error) {
	if a == nil {
		return nil, errors.New("empty record")
	}
	if err := validateAgencyID(a.ID); err != nil {
		return nil, err
	}
	if a.Name == "" {
		return nil, errors.New("agency name is required")
	}
	if err := validateDisplayName("agency name", a.Name); err != nil {
		return nil, err
	}
	if a.MaxUsers < 0 || a.MaxUsers > 1000000 || a.MaxChannels < 0 || a.MaxChannels > MaxAgencyTalkgroups ||
		a.ChannelCount < 0 || a.ChannelCount > MaxAgencyTalkgroups ||
		a.RecordingRetentionDays < 0 || a.RecordingRetentionDays > 3650 {
		return nil, errors.New("a number is out of range")
	}
	if len(a.ChannelNames) > MaxAgencyTalkgroups {
		return nil, errors.New("too many channel names")
	}
	for ch, name := range a.ChannelNames {
		if !isTalkgroupChannel(ch) {
			return nil, fmt.Errorf("channel %d is not a talkgroup", ch)
		}
		if err := validateChannelName(ch, name); err != nil {
			return nil, err
		}
	}
	if err := validateChannelName(EmergencyChannel, a.EmergencyChannelName); err != nil {
		return nil, err
	}
	if !validFreeText(a.TranscribeWords, 400) {
		return nil, errors.New("transcription words are not valid")
	}
	if len(a.AutoAcceptFrom) > migrationMaxAgency {
		return nil, errors.New("too many trusted agencies")
	}
	cp := *a
	// The handset profile goes with the agency (handsets.go), checked like
	// a save from the dashboard.
	if a.HandsetProfile != nil {
		a.HandsetProfile.fixDualHold()
		p, err := normalizeHandsetProfile(a.HandsetProfile)
		if err != nil {
			return nil, fmt.Errorf("handset profile: %v", err)
		}
		cp.HandsetProfile = p
		if cp.HandsetProfileVersion == 0 {
			cp.HandsetProfileVersion = 1
		}
	}
	// Sharing with the master TAK server is this server's setting, like the
	// TAK connections (not moved): an imported agency starts with it off.
	cp.ShareMasterTAK = false
	cp.TakPositions = nil // sending positions to TAK too: switched on here, by this server's admins
	cp.AutoAcceptFrom = nil
	for _, id := range a.AutoAcceptFrom {
		if validateAgencyID(id) == nil {
			cp.AutoAcceptFrom = append(cp.AutoAcceptFrom, id)
		}
	}
	if len(a.ChannelNames) > 0 {
		cp.ChannelNames = make(map[int]string, len(a.ChannelNames))
		for k, v := range a.ChannelNames {
			cp.ChannelNames[k] = v
		}
	}
	if !validTime(cp.CreatedAt) {
		cp.CreatedAt = ""
	}
	if cp.CreatedAt == "" {
		cp.CreatedAt = time.Now().Format(time.RFC3339)
	}
	if cp.MaxUsers == 0 {
		cp.MaxUsers = 100
	}
	if cp.MaxChannels == 0 {
		cp.MaxChannels = MaxAgencyTalkgroups
	}
	cp.EmergencyLMRBridge = "" // LMR bridges are not part of the move
	cp.ExternalSource, cp.ExternalID = normalizeExternalRef(a.ExternalSource, a.ExternalID)
	if err := validateExternalRef(cp.ExternalSource, cp.ExternalID); err != nil {
		return nil, err
	}
	return &cp, nil
}

func checkImportUser(u *UserAccount) (*UserAccount, error) {
	if u == nil {
		return nil, errors.New("empty record")
	}
	if err := validateAccountName(u.Username); err != nil {
		return nil, err
	}
	if err := validateAgencyID(u.AgencyID); err != nil {
		return nil, err
	}
	if err := validateDisplayName("name", u.Name); err != nil {
		return nil, err
	}
	switch u.Role {
	case "", "user", "admin", "super_admin":
	default:
		return nil, errors.New("unknown role")
	}
	if u.PasswordHash != "" && !hex64Pattern.MatchString(u.PasswordHash) {
		return nil, errors.New("password hash is not valid")
	}
	if u.Password != nil && !validVerifier(u.Password) {
		return nil, errors.New("password verifier is not valid")
	}
	if u.Priority < 0 || u.Priority > PriorityMonitor {
		return nil, errors.New("priority is out of range")
	}
	if u.InvitedBy != "" && !validFreeText(u.InvitedBy, 200) {
		return nil, errors.New("invited-by is not valid")
	}
	if u.InvitedByAgency != "" && validateAgencyID(u.InvitedByAgency) != nil {
		return nil, errors.New("invited-by agency is not valid")
	}
	if u.HandsetUser != "" && !validFreeText(u.HandsetUser, 200) {
		return nil, errors.New("the person assigned to the handset is not valid")
	}
	if u.HandsetUserAgency != "" && (u.HandsetUser == "" || validateAgencyID(u.HandsetUserAgency) != nil) {
		return nil, errors.New("the agency of the person assigned to the handset is not valid")
	}
	if len(u.HandsetNames) > handsetNamesMax {
		return nil, errors.New("too many former handset callsigns")
	}
	for _, n := range u.HandsetNames {
		if !validHandsetCallsign(n) {
			return nil, errors.New("a former handset callsign is not valid")
		}
	}
	if u.CustomCallsign != "" && !validHandsetCallsign(u.CustomCallsign) {
		return nil, errors.New("the custom callsign is not valid")
	}
	if len(u.Devices) > migrationMaxDevice {
		return nil, errors.New("too many phone keys")
	}
	cp := *u
	cp.SSODispatch = nil // chosen again on the new server (sso_dispatch.go)
	cp.SetupInvite = nil // never imported: an invite is made on the server it is used on (setup_invites.go)
	if cp.Role == "" {
		cp.Role = "user"
	}
	if !validTime(cp.CreatedAt) {
		cp.CreatedAt = ""
	}
	if !validTime(cp.LastLogin) {
		cp.LastLogin = ""
	}
	cp.Devices = nil
	seen := map[string]bool{}
	for _, d := range u.Devices {
		if d == nil || !deviceIDRe.MatchString(d.ID) || seen[d.ID] || len(d.Verifiers) > 2*maxFormerLogins+2 ||
			(d.Hash != "" && !hex64Pattern.MatchString(d.Hash)) || (d.Hash == "" && len(d.Verifiers) == 0) {
			return nil, errors.New("a phone key is not valid")
		}
		for _, v := range d.Verifiers {
			if !validVerifier(v) {
				return nil, errors.New("a phone key is not valid")
			}
		}
		seen[d.ID] = true
		dc := *d
		dc.Verifiers = append([]*Verifier(nil), d.Verifiers...)
		if !validTime(dc.CreatedAt) {
			dc.CreatedAt = ""
		}
		if !validTime(dc.LastUsed) {
			dc.LastUsed = ""
		}
		if dc.EnrolledFrom != "" && net.ParseIP(dc.EnrolledFrom) == nil {
			dc.EnrolledFrom = ""
		}
		cp.Devices = append(cp.Devices, &dc)
	}
	if u.PasswordHash == "" && u.Password == nil && len(cp.Devices) == 0 {
		return nil, errors.New("the account has no password and no phone key")
	}
	// Identity (identity.go).
	cp.ExternalSource, cp.ExternalID = normalizeExternalRef(u.ExternalSource, u.ExternalID)
	if err := validateExternalRef(cp.ExternalSource, cp.ExternalID); err != nil {
		return nil, err
	}
	// The directory sync's mark goes with its external ID only (an import
	// is a super admin's: the route is theirs alone).
	cp.DirectoryManaged = u.DirectoryManaged && dirSyncSourced(&cp)
	if u.Disabled != nil {
		d := *u.Disabled
		if !validTime(d.At) || !validFreeText(d.Reason, maxDisableReason) || !validFreeText(d.By, 200) || !validFreeText(d.ByAgency, 200) {
			return nil, errors.New("the disabled record is not valid")
		}
		cp.Disabled = &d
	}
	if len(u.FormerLogins) > maxFormerLogins {
		return nil, errors.New("too many former login names")
	}
	cp.FormerLogins = nil
	for _, f := range u.FormerLogins {
		if f == nil || validateAccountName(f.Name) != nil || validateAgencyID(f.AgencyID) != nil ||
			!validFreeText(f.ChangedBy, 200) || len(f.Devices) > migrationMaxDevice {
			return nil, errors.New("a former login name is not valid")
		}
		fc := *f
		fc.Devices = nil
		for _, id := range f.Devices {
			if seen[id] && !containsString(fc.Devices, id) {
				fc.Devices = append(fc.Devices, id)
			}
		}
		if !validTime(fc.ChangedAt) {
			fc.ChangedAt = ""
		}
		cp.FormerLogins = append(cp.FormerLogins, &fc)
	}
	pruneFormerLogins(&cp)
	return &cp, nil
}

func checkImportWebAdmin(w *WebAdmin) (*WebAdmin, error) {
	if w == nil {
		return nil, errors.New("empty record")
	}
	if err := validateAccountName(w.Username); err != nil {
		return nil, err
	}
	switch w.Role {
	case "super_admin":
		if w.AgencyID != "" {
			if err := validateAgencyID(w.AgencyID); err != nil {
				return nil, err
			}
		}
	case "agency_admin", "dispatch":
		if err := validateAgencyID(w.AgencyID); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("unknown role")
	}
	switch {
	case w.PasswordHash == "" && w.SSO:
	case bcryptPattern.MatchString(w.PasswordHash), hex64Pattern.MatchString(w.PasswordHash),
		strings.HasPrefix(w.PasswordHash, wrappedHashPrefix) && bcryptPattern.MatchString(w.PasswordHash[len(wrappedHashPrefix):]):
	default:
		return nil, errors.New("password hash is not valid")
	}
	if !validFreeText(w.Subject, 256) {
		return nil, errors.New("single sign-on subject is not valid")
	}
	cp := *w
	// tak_portal_admins.go: a role from TAK Portal is worked out again at the
	// person's next sign-in, from this server's own directory.
	if cp.RoleSource != roleSourcePortal || !cp.SSO {
		cp.RoleSource = ""
	}
	cp.Agencies = nil
	// The disabled state (identity.go) is kept only where it can be
	// managed: on a dispatch-only login. Any other login's state lives on
	// its phone account, so a record here could never be cleared.
	cp.Disabled = nil
	if w.Disabled != nil && w.Role == "dispatch" {
		d := *w.Disabled
		if !validTime(d.At) || !validFreeText(d.Reason, maxDisableReason) || !validFreeText(d.By, 200) || !validFreeText(d.ByAgency, 200) {
			return nil, errors.New("the disabled record is not valid")
		}
		cp.Disabled = &d
	}
	// The phone-account link (identity.go); agencyHere maps its agency.
	if ag, name, ok := strings.Cut(w.PhoneAccount, ":"); !ok || validateAgencyID(ag) != nil || validateAccountName(name) != nil {
		cp.PhoneAccount = ""
	}
	return &cp, nil
}

// ---- the plan (preview) ----------------------------------------------------

type migrationOptions struct {
	Replace         bool // replace accounts that already exist (default: skip them)
	CreateAgencies  bool // create agencies that do not exist here
	IncludeGuests   bool // import guest accounts that have not expired
	ImportWebAdmins bool // import dashboard accounts too
	UseIdentityKey  bool // take the file's server identity key
}

type planItem struct {
	Kind    string `json:"kind"` // agency, user, dashboard
	Agency  string `json:"agency"`
	Name    string `json:"name"`
	Display string `json:"display,omitempty"`
	Role    string `json:"role,omitempty"`
	Phones  int    `json:"phones,omitempty"`
	Guest   bool   `json:"guest,omitempty"`
	Action  string `json:"action"` // create, exists, new, replace, skip
	Reason  string `json:"reason,omitempty"`

	key     string // userKey to store under
	oldKey  string // existing key being replaced (case may differ)
	agency  *Agency
	user    *UserAccount
	webUser *WebAdmin
}

type migrationPlan struct {
	Items    []*planItem    `json:"items"`
	Counts   map[string]int `json:"counts"`
	Identity struct {
		InFile      bool   `json:"in_file"`
		Fingerprint string `json:"fingerprint,omitempty"`
		Current     string `json:"current"`
		Replace     bool   `json:"replace"`
		Same        bool   `json:"same"`
		// Phone accounts whose credentials would sign in nowhere after the
		// import: imported ones made for another server key, and (when the
		// key is replaced) this server's own that the import keeps.
		StaleImported int `json:"stale_imported"`
		StaleHere     int `json:"stale_here"`
	} `json:"identity"`
	identity *ecdh.PrivateKey
}

// findKeyFold returns the key in m equal to key ignoring case, or "".
func findKeyFold[V any](m map[string]V, key string) string {
	if _, ok := m[key]; ok {
		return key
	}
	for k := range m {
		if strings.EqualFold(k, key) {
			return k
		}
	}
	return ""
}

// planImportLocked works out what an import would do. It changes nothing.
// importer is the webAdmins key of the admin doing it. Caller holds s.mu.
func (s *Server) planImportLocked(p *exportPayload, opt migrationOptions, importer string, now time.Time) (*migrationPlan, error) {
	plan := &migrationPlan{Counts: map[string]int{}}
	add := func(it *planItem) {
		plan.Items = append(plan.Items, it)
		plan.Counts[it.Kind+"_"+it.Action]++
	}
	skip := func(it *planItem, why string) {
		it.Action, it.Reason = "skip", why
		add(it)
	}

	// Agencies.
	willExist := map[string]bool{}
	for id := range s.agencies {
		willExist[strings.ToLower(id)] = true
	}
	seenAg := map[string]bool{}
	seenAgExt := map[string]bool{}
	for _, raw := range p.Agencies {
		it := &planItem{Kind: "agency"}
		if raw != nil {
			it.Agency, it.Name = printable(raw.ID, 64), printable(raw.Name, 100)
		}
		a, err := checkImportAgency(raw)
		switch {
		case err != nil:
			skip(it, "not valid: "+err.Error())
		case seenAg[strings.ToLower(a.ID)]:
			skip(it, "listed twice in the file")
		case findKeyFold(s.agencies, a.ID) != "":
			seenAg[strings.ToLower(a.ID)] = true
			it.Action, it.Reason = "exists", "already on this server; its settings are kept"
			add(it)
		case !opt.CreateAgencies:
			seenAg[strings.ToLower(a.ID)] = true
			skip(it, "not on this server (creating agencies is off)")
		case a.ExternalID != "" && s.agencyByExternalIDLocked(a.ExternalSource, a.ExternalID) != nil:
			seenAg[strings.ToLower(a.ID)] = true
			skip(it, "its external ID "+a.ExternalSource+"/"+a.ExternalID+" already belongs to agency "+
				s.agencyByExternalIDLocked(a.ExternalSource, a.ExternalID).ID+" here")
		case a.ExternalID != "" && seenAgExt[a.ExternalSource+"\x00"+a.ExternalID]:
			seenAg[strings.ToLower(a.ID)] = true
			skip(it, "its external ID is listed twice in the file")
		default:
			seenAg[strings.ToLower(a.ID)] = true
			if a.ExternalID != "" {
				seenAgExt[a.ExternalSource+"\x00"+a.ExternalID] = true
			}
			it.Action, it.agency, it.key = "create", a, a.ID
			willExist[strings.ToLower(a.ID)] = true
			add(it)
		}
	}
	agencyHere := func(id string) string {
		if k := findKeyFold(s.agencies, id); k != "" {
			return k
		}
		for _, it := range plan.Items {
			if it.Kind == "agency" && it.Action == "create" && strings.EqualFold(it.key, id) {
				return it.key
			}
		}
		return ""
	}

	// The importer's own phone account (identity.go: a super admin's
	// dashboard key is ":name", its phone account's "agency:name").
	var importerUser *UserAccount
	if a := s.webAdmins[importer]; a != nil {
		importerUser = s.linkedUserLocked(a)
	}

	// Phone accounts (users.json).
	seenUser := map[string]bool{}
	seenUserExt := map[string]bool{}
	// Login names the file's accounts have now, and former login names
	// already planned (identity.go): a former login never takes a name an
	// account in the file or on this server uses.
	fileCurrent := map[string]bool{}
	for _, raw := range p.Users {
		if raw != nil {
			ag := agencyHere(raw.AgencyID)
			if ag == "" {
				ag = raw.AgencyID
			}
			fileCurrent[strings.ToLower(userKey(ag, raw.Username))] = true
		}
	}
	// Super admin logins here that the file's own replace.
	fileLogin := map[string]bool{}
	if opt.ImportWebAdmins && opt.Replace {
		for _, raw := range p.WebAdmins {
			if w, err := checkImportWebAdmin(raw); err == nil && w.AgencyID == "" && !strings.EqualFold(userKey("", w.Username), importer) {
				fileLogin[strings.ToLower(w.Username)] = true
			}
		}
	}
	fileFormer := map[string]bool{}
	for _, raw := range p.Users {
		it := &planItem{Kind: "user"}
		if raw != nil {
			it.Agency, it.Name, it.Display, it.Role = printable(raw.AgencyID, 64), printable(raw.Username, 64), printable(raw.Name, 100), printable(raw.Role, 20)
			it.Phones, it.Guest = len(raw.Devices), raw.GuestExpiresAt != nil
		}
		u, err := checkImportUser(raw)
		if err != nil {
			skip(it, "not valid: "+err.Error())
			continue
		}
		ag := agencyHere(u.AgencyID)
		if ag == "" {
			skip(it, "its agency is not on this server")
			continue
		}
		u.AgencyID = ag
		// A guest whose inviter moved names the inviter's agency: the same
		// agency here (identity.go: the guest follows its inviter's state).
		if u.InvitedByAgency != "" {
			if ia := agencyHere(u.InvitedByAgency); ia != "" {
				u.InvitedByAgency = ia
			}
			if u.InvitedByAgency == ag {
				u.InvitedByAgency = ""
			}
		}
		key := userKey(ag, u.Username)
		lk := strings.ToLower(key)
		switch {
		case seenUser[lk]:
			skip(it, "listed twice in the file")
			continue
		case u.GuestExpiresAt != nil && !u.GuestExpiresAt.After(now):
			skip(it, "guest access has expired")
			continue
		case u.GuestExpiresAt != nil && !opt.IncludeGuests:
			skip(it, "guest account (import guests is off)")
			continue
		case strings.EqualFold(key, importer),
			importerUser != nil && s.users[findKeyFold(s.users, key)] == importerUser:
			skip(it, "your own account is never changed by an import")
			continue
		}
		seenUser[lk] = true
		it.key, it.user = key, u
		if old := findKeyFold(s.users, key); old != "" {
			if !opt.Replace {
				skip(it, "already exists here (kept as it is)")
				continue
			}
			it.Action, it.oldKey = "replace", old
			it.Reason = "replaces the account on this server"
		} else {
			it.Action = "new"
		}
		replacing := s.users[it.oldKey] // nil for a new account
		if u.Role == "super_admin" && !fileLogin[strings.ToLower(u.Username)] {
			// A super admin login of that name that stays here with no
			// stored link would count as this account's (identity.go).
			if o := s.superPasswordLoginOfOtherLocked(u.Username, replacing); o != nil && o.PhoneAccount == "" {
				skip(it, "a super admin dashboard login of that name is on this server and not linked to this account (rename the account on the other server first)")
				continue
			}
		}
		if u.ExternalID != "" {
			ek := u.ExternalSource + "\x00" + u.ExternalID
			if o := s.userByExternalIDLocked(u.ExternalSource, u.ExternalID); o != nil && o != replacing {
				skip(it, "its external ID "+u.ExternalSource+"/"+u.ExternalID+" already belongs to "+o.Username+" ["+o.AgencyID+"] here")
				continue
			}
			if seenUserExt[ek] {
				skip(it, "its external ID is listed twice in the file")
				continue
			}
			seenUserExt[ek] = true
		}
		if s.formerLoginOwnerLocked(ag, u.Username, replacing) != nil {
			skip(it, "that name is kept here as a former login name of another account (release it first)")
			continue
		}
		// Its former login names: one that is a name in use here or in the
		// file is not kept (the phones still using it need a new QR code).
		var keptFormer []*FormerLogin
		dropped := 0
		for _, f := range u.FormerLogins {
			fa := agencyHere(f.AgencyID)
			if fa == "" {
				fa = f.AgencyID
			}
			fk := strings.ToLower(userKey(fa, f.Name))
			if (fileCurrent[fk] && fk != lk) || fileFormer[fk] || s.accountNameTakenLocked(fa, f.Name, it.oldKey) {
				dropped++
				continue
			}
			fileFormer[fk] = true
			fc := *f
			fc.AgencyID = fa
			keptFormer = append(keptFormer, &fc)
		}
		u.FormerLogins = keptFormer
		if dropped > 0 {
			note := fmt.Sprintf("%d former login name(s) not kept: in use on this server", dropped)
			if it.Reason != "" {
				it.Reason += "; " + note
			} else {
				it.Reason = note
			}
		}
		add(it)
	}
	// A guest invited from the app comes only with its inviter (identity.go):
	// one whose inviter is neither on this server nor imported with it would
	// have nobody responsible for it.
	after := map[string]bool{}
	for k := range s.users {
		after[k] = true
	}
	for _, it := range plan.Items {
		if it.Kind == "user" && (it.Action == "new" || it.Action == "replace") {
			delete(after, it.oldKey)
			after[it.key] = true
		}
	}
	for _, it := range plan.Items {
		if it.Kind != "user" || (it.Action != "new" && it.Action != "replace") {
			continue
		}
		if k := guestInviterKey(it.user); k != "" && !after[k] {
			plan.Counts[it.Kind+"_"+it.Action]--
			it.Action, it.Reason = "skip", "the account that invited this guest is not on this server or in the import"
			plan.Counts[it.Kind+"_skip"]++
		}
	}

	// Dashboard accounts (web_admins.json): only when chosen.
	seenAdmin := map[string]bool{}
	for _, raw := range p.WebAdmins {
		it := &planItem{Kind: "dashboard"}
		if raw != nil {
			it.Agency, it.Name, it.Role = printable(raw.AgencyID, 64), printable(raw.Username, 64), printable(raw.Role, 20)
		}
		if !opt.ImportWebAdmins {
			skip(it, "dashboard accounts are not imported (option off)")
			continue
		}
		w, err := checkImportWebAdmin(raw)
		if err != nil {
			skip(it, "not valid: "+err.Error())
			continue
		}
		if w.AgencyID != "" {
			ag := agencyHere(w.AgencyID)
			if ag == "" {
				skip(it, "its agency is not on this server")
				continue
			}
			w.AgencyID = ag
		}
		if ag, name, ok := strings.Cut(w.PhoneAccount, ":"); ok {
			w.PhoneAccount = "" // its agency is not here: linked by key or name
			if a := agencyHere(ag); a != "" {
				w.PhoneAccount = userKey(a, name)
			}
		}
		key := userKey(w.AgencyID, w.Username)
		switch {
		case seenAdmin[strings.ToLower(key)]:
			skip(it, "listed twice in the file")
			continue
		case strings.EqualFold(key, importer):
			skip(it, "your own account is never changed by an import")
			continue
		}
		seenAdmin[strings.ToLower(key)] = true
		it.key, it.webUser = key, w
		if old := findKeyFold(s.webAdmins, key); old != "" {
			if !opt.Replace {
				skip(it, "already exists here (kept as it is)")
				continue
			}
			it.Action, it.oldKey = "replace", old
			it.Reason = "replaces the dashboard account on this server"
		} else {
			it.Action = "new"
		}
		add(it)
	}

	// Never lock out the importer, and never leave no super admin who can
	// sign in with a password (the rules of a Disable, identity.go): the
	// accounts as they would be after the import are checked.
	if err := s.checkImportKeepsAdminsLocked(plan, importer); err != nil {
		return nil, err
	}

	// The identity key.
	plan.Identity.Current = s.identityFingerprint()
	plan.Identity.Fingerprint = printable(p.IdentityFingerprint, 64)
	if p.IdentityKey != "" {
		raw, err := hex.DecodeString(p.IdentityKey)
		if err != nil || len(raw) != 32 {
			return nil, errors.New("the identity key in the file is not valid")
		}
		k, err := ecdh.X25519().NewPrivateKey(raw)
		zero(raw)
		if err != nil {
			return nil, errors.New("the identity key in the file is not valid")
		}
		plan.Identity.InFile = true
		pub := k.PublicKey().Bytes()
		fp := fingerprintOf(pub)
		plan.Identity.Fingerprint = fp
		plan.Identity.Same = fp == plan.Identity.Current
		if opt.UseIdentityKey && !plan.Identity.Same {
			plan.Identity.Replace = true
			plan.identity = k
		}
	} else if opt.UseIdentityKey {
		return nil, errors.New("this file does not include a server identity key")
	}
	// Credentials that would sign in nowhere (credentials.go).
	tag := s.identityTag()
	if plan.identity != nil {
		tag = serverKeyTag(plan.identity.PublicKey().Bytes())
	}
	replaced := map[string]bool{}
	for _, it := range plan.Items {
		if it.Kind != "user" || (it.Action != "new" && it.Action != "replace") || it.user == nil {
			continue
		}
		if it.oldKey != "" {
			replaced[it.oldKey] = true
		}
		if credentialsStale(it.user, tag) {
			plan.Identity.StaleImported++
		}
	}
	if plan.identity != nil {
		for k, u := range s.users {
			if !replaced[k] && !credentialsStale(u, s.identityTag()) && credentialsStale(u, tag) {
				plan.Identity.StaleHere++
			}
		}
	}
	return plan, nil
}

// credentialsStale: the account has a password or phone key, and none of
// them can sign in on a server whose identity key has tag. An old-format
// value (converted on import) is not stale.
func credentialsStale(u *UserAccount, tag string) bool {
	if u.PasswordHash != "" {
		return false
	}
	has := u.Password != nil
	if u.Password != nil && u.Password.Server == tag {
		return false
	}
	for _, d := range u.Devices {
		if d.Hash != "" {
			return false
		}
		for _, v := range d.Verifiers {
			has = true
			if v.Server == tag {
				return false
			}
		}
	}
	return has
}

// convertImportCredentials turns the old-format password hashes in an
// import file into verifiers, salted with the identity key the server will
// have after the import (the file's when it is to be used, else this
// server's), and wraps old dashboard hashes.
func (s *Server) convertImportCredentials(p *exportPayload, opt migrationOptions) error {
	// Old unsalted dashboard hashes: wrapped in bcrypt (server.go).
	for _, w := range p.WebAdmins {
		if w != nil && !w.SSO && hex64Pattern.MatchString(w.PasswordHash) {
			if h, err := wrapLegacyHash(w.PasswordHash); err == nil {
				w.PasswordHash = h
			}
		}
	}
	n := 0
	for _, u := range p.Users {
		if u != nil {
			n += legacyCredCount(u)
		}
	}
	if n == 0 {
		return nil
	}
	pub := s.identityPublic()
	if opt.UseIdentityKey && p.IdentityKey != "" {
		raw, err := hex.DecodeString(p.IdentityKey)
		if err != nil || len(raw) != 32 {
			return errors.New("the identity key in the file is not valid")
		}
		k, err := ecdh.X25519().NewPrivateKey(raw)
		zero(raw)
		if err != nil {
			return errors.New("the identity key in the file is not valid")
		}
		pub = k.PublicKey().Bytes()
	}
	if pub == nil {
		return errNoIdentity
	}
	var users []*UserAccount
	for _, u := range p.Users {
		if u == nil || (u.PasswordHash != "" && !hex64Pattern.MatchString(u.PasswordHash)) {
			continue // refused as not valid by the plan
		}
		bad := false
		for _, d := range u.Devices {
			if d == nil || (d.Hash != "" && !hex64Pattern.MatchString(d.Hash)) {
				bad = true
			}
		}
		if !bad {
			users = append(users, u)
		}
	}
	convertCredentials(users, pub)
	return nil
}

// sameVerifier: a and b are the same credential for the same name and key.
func sameVerifier(a, b *Verifier) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameVerifiers: the two lists hold the same verifiers.
func sameVerifiers(a, b []*Verifier) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !sameVerifier(a[i], b[i]) {
			return false
		}
	}
	return true
}

// checkImportKeepsAdminsLocked refuses a plan after which the importer's
// own dashboard login could not sign in, or no super admin could sign in
// with a password while one can now. Caller holds s.mu.
func (s *Server) checkImportKeepsAdminsLocked(plan *migrationPlan, importer string) error {
	after := &Server{users: make(map[string]*UserAccount, len(s.users)), webAdmins: make(map[string]*WebAdmin, len(s.webAdmins))}
	for k, v := range s.users {
		after.users[k] = v
	}
	for k, v := range s.webAdmins {
		after.webAdmins[k] = v
	}
	var touched []string
	for _, it := range plan.Items {
		if it.Action != "new" && it.Action != "replace" {
			continue
		}
		switch it.Kind {
		case "user":
			delete(after.users, it.oldKey)
			after.users[it.key] = it.user
			if it.user.Role == "super_admin" {
				touched = append(touched, it.Name+" ["+it.Agency+"]")
			}
		case "dashboard":
			delete(after.webAdmins, it.oldKey)
			after.webAdmins[it.key] = it.webUser
			if old := s.webAdmins[it.oldKey]; it.webUser.Role == "super_admin" || (old != nil && old.Role == "super_admin") {
				touched = append(touched, it.Name+" (dashboard)")
			}
		}
	}
	if s.webAdmins[importer] != nil && !s.accountDisabledLocked(importer) &&
		(after.webAdmins[importer] == nil || after.accountDisabledLocked(importer)) {
		return errors.New("this import would disable your own account; turn off \"replace\" or remove your account from the file")
	}
	if s.activeSuperAdminsLocked("", nil) > 0 && after.activeSuperAdminsLocked("", nil) == 0 {
		return fmt.Errorf("this import would leave no super admin who can sign in with a password (it disables or replaces %s); "+
			"turn off \"replace\", or add or enable another super admin first", strings.Join(touched, ", "))
	}
	return nil
}

func fingerprintOf(pub []byte) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

// ---- apply ---------------------------------------------------------------

type migrationResult struct {
	Agencies, Users, WebAdmins, Replaced, Skipped int
	SessionsEnded                                 int
	IdentityReplaced                              bool
	Backups                                       []string
}

// backupForImport copies a data file next to itself before the import.
func backupForImport(path, stamp string) (string, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	bak := path + ".before-import-" + stamp
	return bak, writeFileAtomic(bak, data)
}

// applyImport carries out the plan for p, all or nothing: the current
// agencies.json, users.json and web_admins.json (and the identity key when
// it is replaced) are copied next to themselves first, and if writing any
// new file fails every file is put back and nothing changes in memory.
func (s *Server) applyImport(p *exportPayload, opt migrationOptions, importer, by string) (*migrationResult, *migrationPlan, error) {
	now := time.Now()
	// A file of the old format carries the unsalted password hashes: they
	// become verifiers now, before the lock (slow), salted with the identity
	// key this server will have (credentials.go). The file's records are
	// this request's own copies.
	if err := s.convertImportCredentials(p, opt); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	plan, err := s.planImportLocked(p, opt, importer, now)
	if err != nil {
		s.mu.Unlock()
		return nil, nil, err
	}
	res := &migrationResult{}
	for _, it := range plan.Items {
		switch {
		case it.Action == "skip":
			res.Skipped++
		case it.Kind == "agency" && it.Action == "create":
			res.Agencies++
		case it.Kind == "user" && (it.Action == "new" || it.Action == "replace"):
			res.Users++
		case it.Kind == "dashboard" && (it.Action == "new" || it.Action == "replace"):
			res.WebAdmins++
		}
		if it.Action == "replace" {
			res.Replaced++
		}
	}
	if res.Agencies+res.Users+res.WebAdmins == 0 && !plan.Identity.Replace {
		s.mu.Unlock()
		return res, plan, nil
	}

	// New contents, built beside the live maps.
	newAgencies := make(map[string]*Agency, len(s.agencies))
	for k, v := range s.agencies {
		newAgencies[k] = v
	}
	newUsers := make(map[string]*UserAccount, len(s.users))
	for k, v := range s.users {
		newUsers[k] = v
	}
	newAdmins := make(map[string]*WebAdmin, len(s.webAdmins))
	for k, v := range s.webAdmins {
		newAdmins[k] = v
	}
	type replaced struct {
		oldKey, newKey string
		old, new       *UserAccount
	}
	var replacedUsers []replaced
	for _, it := range plan.Items {
		switch {
		case it.Kind == "agency" && it.Action == "create":
			newAgencies[it.key] = it.agency
		case it.Kind == "user" && (it.Action == "new" || it.Action == "replace"):
			if it.oldKey != "" {
				replacedUsers = append(replacedUsers, replaced{it.oldKey, it.key, newUsers[it.oldKey], it.user})
				delete(newUsers, it.oldKey)
			}
			newUsers[it.key] = it.user
		case it.Kind == "dashboard" && (it.Action == "new" || it.Action == "replace"):
			if it.oldKey != "" {
				delete(newAdmins, it.oldKey)
			}
			newAdmins[it.key] = it.webUser
		}
	}

	// An account replaced under another letter case is re-keyed: the guests
	// it invited from the app follow it (identity.go), as on a rename.
	// Copies, so nothing changes in memory if a write below fails.
	for _, r := range replacedUsers {
		if r.oldKey == r.newKey || r.new == nil {
			continue
		}
		for k, g := range newUsers {
			if guestInviterKey(g) == r.oldKey {
				gc := *g
				gc.InvitedBy = r.new.Username
				newUsers[k] = &gc
			}
		}
	}

	unassigned := importHandsetLinks(newUsers) // handset_assign.go

	// Backups, then the writes.
	stamp := now.Format("20060102-150405")
	files := []string{s.config.AgenciesFile, s.config.UsersFile, s.config.WebAdminsFile}
	if plan.Identity.Replace {
		files = append(files, s.identityFile())
	}
	old := map[string][]byte{}
	for _, f := range files {
		bak, err := backupForImport(f, stamp)
		if err != nil {
			s.mu.Unlock()
			return nil, plan, fmt.Errorf("could not back up %s: %v", f, err)
		}
		if bak != "" {
			res.Backups = append(res.Backups, bak)
			data, _ := os.ReadFile(f)
			old[f] = data
		}
	}
	restore := func() {
		for _, f := range files {
			if data, ok := old[f]; ok {
				writeFileAtomic(f, data)
			} else {
				os.Remove(f)
			}
		}
	}
	agList := make([]*Agency, 0, len(newAgencies))
	for _, a := range newAgencies {
		agList = append(agList, a)
	}
	userList := make([]*UserAccount, 0, len(newUsers))
	for _, u := range newUsers {
		userList = append(userList, u)
	}
	adminList := make([]WebAdmin, 0, len(newAdmins))
	for _, w := range newAdmins {
		adminList = append(adminList, *w)
	}
	writeErr := writeJSONFileAtomic(s.config.AgenciesFile, agList)
	if writeErr == nil {
		writeErr = writeJSONFileAtomic(s.config.UsersFile, userList)
	}
	if writeErr == nil {
		writeErr = writeJSONFileAtomic(s.config.WebAdminsFile, adminList)
	}
	if writeErr == nil && plan.Identity.Replace {
		writeErr = writeFileAtomic(s.identityFile(), []byte(hex.EncodeToString(plan.identity.Bytes())+"\n"))
		if writeErr == nil { // the next start must recognise it (identity_guard.go)
			writeErr = writeFileAtomic(s.identitySidePath(identityRecordFile), []byte(fingerprintOf(plan.identity.PublicKey().Bytes())+"\n"))
		}
	}
	if writeErr != nil {
		restore()
		s.mu.Unlock()
		return nil, plan, fmt.Errorf("could not save the import (nothing was changed): %v", writeErr)
	}

	// Saved: switch the live state over.
	s.agencies, s.users, s.webAdmins = newAgencies, newUsers, newAdmins
	for _, it := range plan.Items {
		if it.Kind == "agency" && it.Action == "create" {
			s.ensureAgencyChannels(it.key)
			if m := it.agency.floorMode(); m != floorModeOff {
				s.floorOn.Store(it.key, m)
			}
		}
	}
	for _, h := range unassigned {
		s.activityLog.Add("handset_unassigned", h.login, h.person+" is no longer assigned to this handset: the account is not on this server (user import)", h.agency)
	}
	// Phones of a replaced account: a session whose credential (the password,
	// or its phone key) is no longer valid in the imported account ends, as
	// for a password reset; the others keep going.
	var kicks []expiredGuestKick
	for _, r := range replacedUsers {
		if r.oldKey != r.newKey || r.old == nil || (r.new != nil && s.userDisabledLocked(r.new)) {
			kicks = append(kicks, s.takeAccountSessionsLocked(r.oldKey)...)
			continue
		}
		old, nu := r.old, r.new
		kicks = append(kicks, s.takeSessionsLocked(r.oldKey, func(cred string) bool {
			if cred == credPassword {
				return !sameVerifier(old.Password, nu.Password)
			}
			if id, ok := strings.CutPrefix(cred, "dev:"); ok {
				for _, d := range nu.Devices {
					if d.ID == id {
						for _, od := range old.Devices {
							if od.ID == id {
								return !sameVerifiers(od.Verifiers, d.Verifiers)
							}
						}
						return true
					}
				}
			}
			return true
		})...)
	}
	// A guest whose inviter the import disabled is cut off with it.
	var cutOff []expiredGuestKick
	for k, u := range s.users {
		if u.Disabled == nil && s.disabledInviterLocked(u) != nil {
			cutOff = append(cutOff, s.takeAccountSessionsLocked(k)...)
		}
	}
	s.mu.Unlock()

	res.SessionsEnded = len(kicks) + len(cutOff)
	s.finishSessionKicks(kicks, "Your account was changed by an administrator: sign in again")
	s.finishSessionKicks(cutOff, disabledNotice)
	if plan.Identity.Replace {
		s.setIdentity(plan.identity)
		res.IdentityReplaced = true
	}
	// Stored credentials that fit no key in use are reported (identity_guard.go).
	s.identityCheckAccounts("after the user import")
	log.Printf("User import by %q: %d agencies created, %d phone accounts, %d dashboard accounts (%d replaced), %d skipped, %d sessions ended, identity key replaced: %v",
		by, res.Agencies, res.Users, res.WebAdmins, res.Replaced, res.Skipped, res.SessionsEnded, res.IdentityReplaced)
	s.activityLog.Add("users_imported", by, fmt.Sprintf("Imported from a file exported by %s on %s: %d agencies created, %d phone accounts, %d dashboard accounts (%d replaced), %d skipped%s",
		printable(p.ExportedBy, 64), printable(p.ExportedAt, 40), res.Agencies, res.Users, res.WebAdmins, res.Replaced, res.Skipped,
		map[bool]string{true: ", server identity key replaced", false: ""}[res.IdentityReplaced]), "")
	return res, plan, nil
}

// ---- HTTP -------------------------------------------------------------------

func takeMigrationSlot(w http.ResponseWriter) bool {
	select {
	case migrationSlot <- struct{}{}:
		return true
	default:
		writeJSONError(w, http.StatusTooManyRequests, "another export or import is running; try again in a moment")
		return false
	}
}

func releaseMigrationSlot() { <-migrationSlot }

func checkPassphrase(p string) error {
	if utf8.RuneCountInString(p) < MinPasswordLength {
		return fmt.Errorf("the passphrase must be at least %d characters", MinPasswordLength)
	}
	if len(p) > 1024 {
		return errors.New("the passphrase is too long")
	}
	return nil
}

// handleUserExport: POST {agency, include_identity_key, passphrase} -> the
// encrypted file as a download. Super admin only.
func (s *Server) handleUserExport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	session := s.getSession(r)
	if !isSuperAdmin(session) {
		writeJSONError(w, http.StatusForbidden, "super admin access required")
		return
	}
	var req struct {
		Agency             string `json:"agency"`
		IncludeIdentityKey bool   `json:"include_identity_key"`
		Passphrase         string `json:"passphrase"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if err := checkPassphrase(req.Passphrase); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Agency != "" {
		if err := validateAgencyID(req.Agency); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if !takeMigrationSlot(w) {
		return
	}
	defer releaseMigrationSlot()
	p, err := s.buildExport(req.Agency, req.IncludeIdentityKey, session.Username)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	file, err := sealExport(p, req.Passphrase)
	if p.IdentityKey != "" {
		p.IdentityKey = ""
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not encrypt the export")
		return
	}
	scope := req.Agency
	if scope == "" {
		scope = "all"
	}
	name := fmt.Sprintf("meshrelay-users-%s-%s.mrusers", scope, time.Now().Format("20060102-1504"))
	log.Printf("User export by %q: %d agencies, %d phone accounts, %d dashboard accounts, scope %s, identity key included: %v",
		session.Username, len(p.Agencies), len(p.Users), len(p.WebAdmins), scope, req.IncludeIdentityKey)
	s.activityLog.Add("users_exported", session.Username, fmt.Sprintf("Exported %d phone accounts, %d dashboard accounts and %d agencies (%s)%s",
		len(p.Users), len(p.WebAdmins), len(p.Agencies), map[bool]string{true: "all agencies", false: "agency " + req.Agency}[req.Agency == ""],
		map[bool]string{true: ", with the server identity key", false: ""}[req.IncludeIdentityKey]), req.Agency)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Write(file)
}

// readImportForm reads the upload (multipart: file, passphrase, options)
// into memory only, with a size limit.
func readImportForm(w http.ResponseWriter, r *http.Request) (file []byte, passphrase string, opt migrationOptions, err error) {
	r.Body = http.MaxBytesReader(w, r.Body, migrationMaxFile+64<<10)
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, "", opt, errors.New("expected a file upload")
	}
	fields := map[string]string{}
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			return nil, "", opt, errors.New("the upload is too large or damaged")
		}
		name := part.FormName()
		limit := int64(4 << 10)
		if name == "file" {
			limit = migrationMaxFile
		}
		data, rerr := io.ReadAll(io.LimitReader(part, limit+1))
		part.Close()
		if rerr != nil || int64(len(data)) > limit {
			return nil, "", opt, errors.New("the upload is too large")
		}
		if name == "file" {
			file = data
		} else {
			fields[name] = string(data)
		}
	}
	if len(file) == 0 {
		return nil, "", opt, errors.New("choose an export file")
	}
	on := func(k string) bool { v := fields[k]; return v == "1" || v == "true" || v == "on" }
	opt = migrationOptions{
		Replace:         fields["mode"] == "replace",
		CreateAgencies:  on("create_agencies"),
		IncludeGuests:   on("include_guests"),
		ImportWebAdmins: on("import_web_admins"),
		UseIdentityKey:  on("use_identity_key"),
	}
	if m := fields["mode"]; m != "" && m != "skip" && m != "replace" {
		return nil, "", opt, errors.New("mode must be skip or replace")
	}
	return file, fields["passphrase"], opt, nil
}

func (s *Server) migrationRequest(w http.ResponseWriter, r *http.Request) (*WebSession, *exportPayload, *exportEnvelope, migrationOptions, bool) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	session := s.getSession(r)
	if !isSuperAdmin(session) {
		writeJSONError(w, http.StatusForbidden, "super admin access required")
		return nil, nil, nil, migrationOptions{}, false
	}
	file, pass, opt, err := readImportForm(w, r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return nil, nil, nil, opt, false
	}
	if pass == "" {
		writeJSONError(w, http.StatusBadRequest, "type the file's passphrase")
		return nil, nil, nil, opt, false
	}
	if !takeMigrationSlot(w) {
		return nil, nil, nil, opt, false
	}
	p, env, err := openExport(file, pass)
	releaseMigrationSlot()
	if err != nil {
		if errors.Is(err, errExportPassphrase) {
			log.Printf("User import by %q refused: wrong passphrase or changed file", session.Username)
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return nil, nil, nil, opt, false
	}
	return session, p, env, opt, true
}

func importSource(p *exportPayload, env *exportEnvelope) map[string]interface{} {
	return map[string]interface{}{
		"server_version":   printable(env.ServerVersion, 40),
		"format_version":   env.Version,
		"exported_at":      printable(p.ExportedAt, 40),
		"exported_by":      printable(p.ExportedBy, 64),
		"scope":            printable(p.Scope, 64),
		"agencies":         len(p.Agencies),
		"users":            len(p.Users),
		"dashboard":        len(p.WebAdmins),
		"has_identity_key": p.IdentityKey != "",
	}
}

// handleUserImportPreview: the dry run. Nothing is changed.
func (s *Server) handleUserImportPreview(w http.ResponseWriter, r *http.Request) {
	session, p, env, opt, ok := s.migrationRequest(w, r)
	if !ok {
		return
	}
	defer func() { p.IdentityKey = "" }()
	s.mu.RLock()
	plan, err := s.planImportLocked(p, opt, session.adminKey, time.Now())
	s.mu.RUnlock()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"source": importSource(p, env), "plan": plan})
}

// handleUserImport applies the import.
func (s *Server) handleUserImport(w http.ResponseWriter, r *http.Request) {
	session, p, env, opt, ok := s.migrationRequest(w, r)
	if !ok {
		return
	}
	defer func() { p.IdentityKey = "" }()
	res, plan, err := s.applyImport(p, opt, session.adminKey, session.Username)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok", "source": importSource(p, env), "plan": plan,
		"agencies_created": res.Agencies, "users": res.Users, "dashboard": res.WebAdmins,
		"replaced": res.Replaced, "skipped": res.Skipped, "sessions_ended": res.SessionsEnded,
		"identity_replaced": res.IdentityReplaced, "backups": res.Backups,
	})
}
