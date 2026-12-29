// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Directory sync (docs/DIRECTORY_SYNC.md): a READ-ONLY copy of the users and
// agencies that TAK Portal keeps in Authentik.
//
// Every interval_s (and on "Sync now") the server reads every user from
// Authentik's API with a view-only token and brings the MeshRelay accounts
// it created (external source "authentik") in step with it:
//
//   - users are keyed on the Authentik user's permanent identifier (uuid),
//     never on the username; a username change is a rename (enrolled phones
//     keep signing in through the former login); an agency change is a move
//     that waits for a super admin's approval (until then the account stays
//     where it is, enabled);
//   - agencies are keyed on TAK Portal's permanent agency_id (a UUID); an
//     agency_id not linked to a MeshRelay agency waits for a super admin
//     (approve, link to an existing agency, or ignore) and nothing is created
//     for it; an agency's name, abbreviation and colour are taken only when
//     all its users in the directory agree on them;
//   - is_active=false disables the account (marked as the sync's own
//     disable, which is the only kind it ever undoes, and which an admin
//     cannot undo here); a user gone from the directory, or out of scope
//     now, is disabled, and deleted after delete_after_days.
//
// Ownership: an account is the sync's when it carries the source
// "authentik" AND the directory_managed mark (users.json), both written in
// the save that creates it or hands it over; directory_sync.json is
// bookkeeping. When that file is missing while such accounts exist, the
// state starts again (agency links found again from the agencies' external
// IDs) and every pass holds its changes until a super admin confirms one.
//
// Safeguards: a failed, partial or inconsistent read changes nothing; a read
// with no user in scope of a linked agency while accounts are synced is a
// failed read; accounts without the "authentik" source and the mark are
// never touched (a name collision skips the directory user); the sync never
// creates dashboard logins or grants a role (with the switch
// takportal_agency_admins on it tells single sign-on who TAK Portal's agency
// admins are, tak_portal_admins.go), and never disables, deletes,
// renames or moves an account with a dashboard role (it lists it and raises
// a notice); when the
// disables, moves and renames of the last 24 hours, or the deletes of the
// delete period, would pass max(mass_change_min, mass_change_percent% of the
// synced accounts), a pass applies none of its own, pauses and asks a super
// admin; new accounts per agency per pass are capped (except on an agency's
// first day); agency limits are respected; passes never overlap and stop at
// shutdown; every change goes through the server's own paths (activity log,
// guarded saves), checked again under the server lock when it is made, and a
// failed save stops the pass. Turning the sync off leaves every account as
// it is.
//
// The token is never logged, never returned by an API and never written to
// config.json: it comes from MESHRELAY_DIRECTORY_TOKEN, a token_file, or the
// dashboard (written to directory_sync_token, 0600, in the data folder, with
// the address it was entered for: it is never sent to another). A pass
// against another address than the one the sync last read waits for a super
// admin's confirmation.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gorilla/mux"
)

const (
	// The external sources the sync owns: accounts (Authentik user uuid)
	// and agencies (TAK Portal agency_id).
	dirSyncUserSource   = "authentik"
	dirSyncAgencySource = "takportal"
	// dirSyncActor is who the activity log and the disabled records name.
	dirSyncActor = "directory sync"

	dirSyncDefaultIntervalS  = 60
	dirSyncMinIntervalS      = 30
	dirSyncMaxIntervalS      = 86400
	dirSyncDefaultPercent    = 10
	dirSyncDefaultMin        = 5
	dirSyncDefaultDeleteDays = 7
	dirSyncMaxDeleteDays     = 3650

	// The reader's limits: users read (a larger directory is refused, with
	// the reason), bytes per page, page size asked for (Authentik caps it
	// at the tenant's pagination_max_page_size, 100 by default), time per
	// request and per whole read.
	dirSyncMaxUsers      = 200000
	dirSyncPageBytes     = 32 << 20
	dirSyncReadBytes     = 256 << 20 // all pages of one read together
	dirSyncPageSize      = 100
	dirSyncRequestTime   = 60 * time.Second
	dirSyncReadTime      = 20 * time.Minute
	dirSyncTokenMaxBytes = 4096

	dirSyncStateFile = "directory_sync.json"
	dirSyncTokenFile = "directory_sync_token"

	// How many skipped users and paused changes are kept for the dashboard.
	dirSyncMaxListed = 20000

	// The longest values a directory record may carry (longer: the user is
	// skipped and listed). Text is cut at dirSyncMaxText while it is parsed.
	dirSyncMaxText       = 1024
	dirSyncMaxIDLen      = 128 // uuid, uid, pk
	dirSyncMaxUsername   = 150 // Authentik's own limit
	dirSyncMaxPersonName = 256
	dirSyncMaxPath       = 512
	dirSyncMaxAgencyName = 128
	dirSyncMaxAgencyAbbr = 32
	dirSyncMaxAgencyTok  = 64
	dirSyncMaxColor      = 32
	dirSyncMaxCallsign   = 64

	// Agencies waiting for a decision: at most this many are kept; a
	// pending record not seen for dirSyncPendingPrune is dropped.
	dirSyncMaxPendingAgencies = 200
	dirSyncPendingPrune       = 30 * 24 * time.Hour

	// The mass-change guard counts disables, moves, renames and agency
	// renames over dirSyncGuardWindow, deletes over the larger of that and
	// delete_after_days.
	dirSyncGuardWindow = 24 * time.Hour

	// New accounts per agency per pass: the larger of these, except in the
	// first day after the agency was approved or linked (the first load).
	dirSyncCreateMin     = 50
	dirSyncCreatePercent = 20
	dirSyncFirstLoad     = 24 * time.Hour

	// A synced account the directory puts in an agency that waits for a
	// super admin's decision stays as it is this long, then it is disabled.
	dirSyncPendingDisable = 7 * 24 * time.Hour

	// handLinkSource: the external ID source of an account linked by hand to
	// a person's single sign-on subject (the self-service page). The sync
	// never changes such an account.
	handLinkSource = "sso"
)

// DirectorySyncConfig is the "directory_sync" block of config.json.
type DirectorySyncConfig struct {
	Enabled      bool   `json:"enabled"`
	AuthentikURL string `json:"authentik_url,omitempty"`
	// TokenFile: a file holding the view-only API token, readable by the
	// service only (a file others can read is not used). The token itself is never in config.json.
	TokenFile string `json:"token_file,omitempty"`
	IntervalS int    `json:"interval_s,omitempty"`
	// The mass-change guard: when the disables, moves and renames of the
	// last 24 hours (deletes: of the delete period) would pass
	// max(MassChangeMin, MassChangePercent% of the synced accounts), the
	// pass pauses. 0 = the defaults (10 %, 5).
	MassChangePercent int `json:"mass_change_percent,omitempty"`
	MassChangeMin     int `json:"mass_change_min,omitempty"`
	// DeleteAfterDays: an account missing from the directory this long is
	// deleted (it is disabled at once). Unset = 7; 0 = never deleted.
	DeleteAfterDays *int `json:"delete_after_days,omitempty"`
	// CAFile: PEM certificates of a private CA, trusted besides the
	// system's. TLS verification is always on.
	CAFile string `json:"ca_file,omitempty"`
	// UserPath: read only users in this Authentik path (and below it).
	UserPath string `json:"user_path,omitempty"`
	// PhoneCallsigns: the callsign offered to the phones of the accounts
	// the directory manages (phone_callsign.go). "" or "login": none, the
	// phone keeps its login as before; "agency_name": ABBR-NAME.
	PhoneCallsigns string `json:"phone_callsigns,omitempty"`
	// PortalAdmins: TAK Portal's agency admins get the agency_admin role at
	// single sign-on (tak_portal_admins.go). Off unless a super admin
	// switches it on.
	PortalAdmins bool `json:"takportal_agency_admins,omitempty"`

	token     string          // MESHRELAY_DIRECTORY_TOKEN (never saved)
	envFields map[string]bool // fields set from the environment
	// file: the block as config.json had it before the environment was
	// applied (set with envFields). A save writes these values for the
	// fields the environment sets (forSave): the environment's values are
	// never written into config.json, so MESHRELAY_DIRECTORY_SYNC=0 does
	// not leave the sync off once it is removed, and an environment that
	// does not name a field never changes what is saved for it.
	file *DirectorySyncConfig
}

// forSave: the block to write to config.json: the environment's fields
// carry config.json's own values.
func (c *DirectorySyncConfig) forSave() *DirectorySyncConfig {
	if c == nil || len(c.envFields) == 0 {
		return c
	}
	n := c.clone()
	f := c.file
	if f == nil {
		f = &DirectorySyncConfig{}
	}
	if n.envFields["enabled"] {
		n.Enabled = f.Enabled
	}
	if n.envFields["authentik_url"] {
		n.AuthentikURL = f.AuthentikURL
	}
	if n.envFields["token_file"] {
		n.TokenFile = f.TokenFile
	}
	if n.envFields["ca_file"] {
		n.CAFile = f.CAFile
	}
	return n
}

func (c *DirectorySyncConfig) interval() time.Duration {
	n := dirSyncDefaultIntervalS
	if c != nil && c.IntervalS > 0 {
		n = c.IntervalS
	}
	if n < dirSyncMinIntervalS {
		n = dirSyncMinIntervalS
	}
	if n > dirSyncMaxIntervalS {
		n = dirSyncMaxIntervalS
	}
	return time.Duration(n) * time.Second
}

func (c *DirectorySyncConfig) percent() int {
	if c == nil || c.MassChangePercent <= 0 {
		return dirSyncDefaultPercent
	}
	return min(c.MassChangePercent, 100)
}

func (c *DirectorySyncConfig) minChanges() int {
	if c == nil || c.MassChangeMin <= 0 {
		return dirSyncDefaultMin
	}
	return c.MassChangeMin
}

func (c *DirectorySyncConfig) deleteAfterDays() int {
	if c == nil || c.DeleteAfterDays == nil {
		return dirSyncDefaultDeleteDays
	}
	return max(0, min(*c.DeleteAfterDays, dirSyncMaxDeleteDays))
}

// clone copies the block (the server's copy is replaced, never changed in
// place: other goroutines read it).
func (c *DirectorySyncConfig) clone() *DirectorySyncConfig {
	if c == nil {
		return nil
	}
	n := *c
	if c.DeleteAfterDays != nil {
		d := *c.DeleteAfterDays
		n.DeleteAfterDays = &d
	}
	if c.envFields != nil {
		n.envFields = make(map[string]bool, len(c.envFields))
		for k, v := range c.envFields {
			n.envFields[k] = v
		}
	}
	return &n
}

// applyDirectorySyncEnv reads the MESHRELAY_DIRECTORY_* variables (infratak.go
// lists them). The token variable is removed from the environment once read.
func applyDirectorySyncEnv(c *Config) {
	get := func(name string) (string, bool) {
		v, ok := os.LookupEnv(name)
		v = strings.TrimSpace(v)
		return v, ok && v != ""
	}
	file := c.DirectorySync.clone() // as config.json has it
	if file == nil {
		file = &DirectorySyncConfig{}
	}
	ensure := func(field string) *DirectorySyncConfig {
		if c.DirectorySync == nil {
			c.DirectorySync = &DirectorySyncConfig{}
		}
		if c.DirectorySync.envFields == nil {
			c.DirectorySync.envFields = map[string]bool{}
			c.DirectorySync.file = file
		}
		c.DirectorySync.envFields[field] = true
		return c.DirectorySync
	}
	if v, ok := get("MESHRELAY_DIRECTORY_SYNC"); ok {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			ensure("enabled").Enabled = true
		case "0", "false", "no", "off":
			ensure("enabled").Enabled = false
		default:
			log.Printf("Ignoring MESHRELAY_DIRECTORY_SYNC=%q: use 1 or 0", v)
		}
	}
	if v, ok := get("MESHRELAY_DIRECTORY_URL"); ok {
		ensure("authentik_url").AuthentikURL = v
	}
	if v, ok := get("MESHRELAY_DIRECTORY_TOKEN_FILE"); ok {
		ensure("token_file").TokenFile = v
	}
	if v, ok := get("MESHRELAY_DIRECTORY_CA_FILE"); ok {
		ensure("ca_file").CAFile = v
	}
	if v, ok := get("MESHRELAY_DIRECTORY_TOKEN"); ok {
		ensure("token").token = v
		os.Unsetenv("MESHRELAY_DIRECTORY_TOKEN")
	}
}

// --- state ---------------------------------------------------------------------

// dirAgencyRec is a TAK Portal agency seen in the directory.
type dirAgencyRec struct {
	AgencyID string `json:"agency_id"` // TAK Portal's permanent agency id
	Token    string `json:"token,omitempty"`
	Name     string `json:"name,omitempty"`
	Abbr     string `json:"abbreviation,omitempty"`
	Color    string `json:"color,omitempty"`
	// State: "pending" (waits for a super admin), "linked" (a MeshRelay
	// agency carries takportal/<agency_id>) or "ignored".
	State string `json:"state"`
	// FollowName: the linked agency's name follows the directory's.
	FollowName bool   `json:"follow_name,omitempty"`
	Users      int    `json:"users"`
	FirstSeen  string `json:"first_seen,omitempty"`
	LastSeen   string `json:"last_seen,omitempty"`
	DecidedBy  string `json:"decided_by,omitempty"`
	DecidedAt  string `json:"decided_at,omitempty"`
}

// dirUserRec is what the sync keeps about a synced account, keyed by its
// external ID: the identifiers a single sign-on can name it by, and the
// directory fields MeshRelay accounts have no place for. Bookkeeping only:
// whether the sync owns the account is the account's own directory_managed
// mark (users.json); a managed account without a record gets one again from
// the next directory read.
type dirUserRec struct {
	UUID     string `json:"uuid,omitempty"`
	UID      string `json:"uid,omitempty"`
	PK       string `json:"pk,omitempty"`
	Username string `json:"username,omitempty"`
	Name     string `json:"name,omitempty"`
	Callsign string `json:"callsign,omitempty"`
	AgencyID string `json:"agency_id,omitempty"`
	// DisabledAt: the "at" of the disabled record the sync itself wrote. The
	// sync enables an account again only while that record is still there.
	DisabledAt   string `json:"disabled_at,omitempty"`
	MissingSince string `json:"missing_since,omitempty"`
	// PendingSince: since when the directory puts the account in an agency
	// that waits for a super admin's decision. The account stays as it is
	// for dirSyncPendingDisable, then it is disabled.
	PendingSince string `json:"pending_since,omitempty"`
}

// dirPaused is a mass change waiting for a super admin.
type dirPaused struct {
	Since     string `json:"since"`
	Hash      string `json:"hash"`
	Count     int    `json:"count"`
	Threshold int    `json:"threshold"`
	Base      int    `json:"base"`
	// Recent / RecentDeletes: guarded changes already made in the guard's
	// window, which this pass would have added to.
	Recent        int      `json:"recent,omitempty"`
	RecentDeletes int      `json:"recent_deletes,omitempty"`
	Changes       []string `json:"changes"`
	KeptBy        string   `json:"kept_by,omitempty"`
	KeptAt        string   `json:"kept_at,omitempty"`
	// Reason "restarted": the sync's own file was missing and was started
	// again; the first pass holds all of its changes (not only the guarded
	// ones) for a super admin. Unlinked: managed accounts the directory puts
	// in an agency not linked here (yet).
	Reason   string `json:"reason,omitempty"`
	Unlinked int    `json:"unlinked,omitempty"`
}

// dirGuardEntry is what one pass changed under the guard: the window the
// guard counts over is made of these.
type dirGuardEntry struct {
	At      string `json:"at"`
	Changes int    `json:"changes,omitempty"` // disables, moves, renames, agency renames
	Deletes int    `json:"deletes,omitempty"`
	Synced  int    `json:"synced"` // synced accounts before the pass
	// Approved: made by a super admin's "Apply this once", not counted.
	Approved bool `json:"approved,omitempty"`
}

// dirPendingMove is a synced account the directory puts in another agency:
// never moved until a super admin approves it.
type dirPendingMove struct {
	Ext         string `json:"ext"`
	Username    string `json:"username"`     // the account now
	From        string `json:"from"`         // its MeshRelay agency now
	To          string `json:"to"`           // the MeshRelay agency the directory puts it in
	ToPortal    string `json:"to_portal"`    // the directory's agency_id
	ToName      string `json:"to_name"`      // that agency's name in the directory
	NewUsername string `json:"new_username"` // its directory username
	Since       string `json:"since"`
	State       string `json:"state"` // "pending", "approved", "refused"
	DecidedBy   string `json:"decided_by,omitempty"`
	DecidedAt   string `json:"decided_at,omitempty"`
	// ApprovedUsername: the directory username shown when the move was
	// approved. A move is applied only under that name: when the directory
	// changes it before the move is made, the move waits for approval again.
	ApprovedUsername string `json:"approved_username,omitempty"`
}

// dirPassResult is what one pass did.
type dirPassResult struct {
	Trigger    string         `json:"trigger"`
	Started    string         `json:"started"`
	Finished   string         `json:"finished,omitempty"`
	DurationMS int64          `json:"duration_ms"`
	Result     string         `json:"result"` // "ok", "paused", "held" (the address changed: nothing read), "failed"
	Error      string         `json:"error,omitempty"`
	Note       string         `json:"note,omitempty"`
	Counts     map[string]int `json:"counts"`
	OutOfScope map[string]int `json:"out_of_scope,omitempty"`
}

type dirSyncState struct {
	Agencies     map[string]*dirAgencyRec   `json:"agencies"`
	Users        map[string]*dirUserRec     `json:"users"`
	Moves        map[string]*dirPendingMove `json:"moves,omitempty"`
	Guard        []dirGuardEntry            `json:"guard,omitempty"`
	Paused       *dirPaused                 `json:"paused,omitempty"`
	ApprovedHash string                     `json:"approved_hash,omitempty"`
	ApprovedBy   string                     `json:"approved_by,omitempty"`
	Last         *dirPassResult             `json:"last,omitempty"`
	LastOK       string                     `json:"last_ok,omitempty"`
	FailingSince string                     `json:"failing_since,omitempty"`
	// Restarted: when the file was found missing while (as the first pass
	// then sees) accounts are managed by the directory: agency decisions,
	// pending moves and the guard's window were lost. Every pass holds its
	// changes until a super admin confirms one (Apply this once).
	Restarted string `json:"restarted,omitempty"`
	// OwnershipMarked: the accounts this file had records of got the
	// directory_managed mark in users.json (done once).
	OwnershipMarked bool `json:"ownership_marked,omitempty"`
	// LastURL: the directory address the sync last read. A pass against
	// another address waits until a super admin confirms it.
	LastURL string `json:"last_url,omitempty"`
	// PortalAdmins: TAK Portal's agency admins as last read, while that
	// switch is on (tak_portal_admins.go).
	PortalAdmins *portalAdmins `json:"portal_admins,omitempty"`
}

// dirSkip is a directory user the last pass did not (fully) sync, and why.
type dirSkip struct {
	Kind     string `json:"kind"` // "out_of_scope", "waiting", "skipped"
	Username string `json:"username"`
	Name     string `json:"name,omitempty"`
	Agency   string `json:"agency,omitempty"`
	Reason   string `json:"reason"`
}

// dirHandLink is a directory user whose identifier an account here carries
// as an external ID set by hand (source "sso", or the sync's own source
// without a record of the sync): the sync does not adopt that account
// unless a super admin hands it over (handleDirSyncHandOver).
type dirHandLink struct {
	Ext         string `json:"ext"` // the directory user's key for the sync
	DirUsername string `json:"dir_username"`
	DirName     string `json:"dir_name,omitempty"`
	DirAgency   string `json:"dir_agency,omitempty"`
	Agency      string `json:"agency"`   // the account here
	Username    string `json:"username"` // the account here
	Source      string `json:"external_source"`
	ID          string `json:"external_id"`
	// The directory user's identifiers the pass matched the link against
	// (its key, uuid and uid): a hand-over is for one of these only.
	ids       []string
	uuid, uid string
}

// directorySync is the server's sync state. mu is a leaf lock: s.mu may be
// held when it is taken, never the other way round.
type directorySync struct {
	runMu sync.Mutex // one pass at a time (TryLock)
	// approveMu: one agency approval at a time (Approve, Approve all), so
	// that an ID checked as free is still free when it is created. Taken
	// before mu and s.mu, never while either is held.
	approveMu sync.Mutex

	mu       sync.Mutex
	loaded   bool
	loadErr  error
	state    dirSyncState
	subjects map[string]string // uuid and uid -> external ID
	people   *dirPeople        // who the last good pass read (sso_dispatch.go)
	skipped  []dirSkip
	skippedN int
	// localNameN: directory users the last pass did not create because a
	// local account has their login name (a notice counts them).
	localNameN int
	// handLinks: directory users the last pass found linked by hand to an
	// account here (dirHandLink); the sync leaves those accounts alone.
	handLinks []dirHandLink
	// roleHeld: accounts with a dashboard role the directory disabled or
	// dropped in the last pass (left enabled here, a notice asks an admin).
	roleHeld int
	// The state file is written outside mu (saveMu keeps the writes in
	// order): saveGen numbers each snapshot, savedGen is the last written.
	saveMu    sync.Mutex
	saveGen   uint64
	savedGen  uint64
	running   bool
	runSince  time.Time
	nextRun   time.Time
	kick      chan struct{}
	failLog   string
	failLogAt time.Time
	// tak_portal_admins.go: the last log line about missing groups, and the
	// last pass asked for by a refused sign-in.
	portalLogAt  time.Time
	portalKickAt time.Time
	// now is the clock (tests replace it).
	now func() time.Time
}

func (d *directorySync) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (s *Server) dirSyncDataDir() string {
	if s.config == nil || s.config.UsersFile == "" {
		return "."
	}
	return filepath.Dir(s.config.UsersFile)
}

func (s *Server) dirSyncStatePath() string {
	return filepath.Join(s.dirSyncDataDir(), dirSyncStateFile)
}

// dirSyncLoadLocked reads directory_sync.json once. A file that does not
// parse is not written over: every pass fails until it is fixed. A missing
// (or empty) file starts the state again, marked Restarted: if accounts are
// managed by the directory, the first pass then waits for a super admin.
// Caller holds d.mu.
func (s *Server) dirSyncLoadLocked() error {
	d := &s.dsync
	if d.loaded {
		return d.loadErr
	}
	d.loaded = true
	d.state = dirSyncState{Agencies: map[string]*dirAgencyRec{}, Users: map[string]*dirUserRec{}}
	b, err := os.ReadFile(s.dirSyncStatePath())
	if err == nil && len(bytes.TrimSpace(b)) > 0 {
		var st dirSyncState
		if _, err := decodeFirstJSON(b, &st); err != nil {
			d.loadErr = fmt.Errorf("%s could not be read (%v): %s", absPath(s.dirSyncStatePath()), err, dirStateRemedy)
			log.Printf("WARNING: directory sync: %v", d.loadErr)
			return d.loadErr
		}
		if err := checkDirSyncState(&st); err != nil {
			d.loadErr = fmt.Errorf("%s could not be read (%v): %s", absPath(s.dirSyncStatePath()), err, dirStateRemedy)
			log.Printf("WARNING: directory sync: %v", d.loadErr)
			return d.loadErr
		}
		d.state = st
	} else if err != nil && !os.IsNotExist(err) {
		d.loadErr = fmt.Errorf("%s could not be read: %v", absPath(s.dirSyncStatePath()), err)
		return d.loadErr
	} else {
		// Missing or empty: started again. Nothing to mark (no records).
		d.state.Restarted = d.clock().Format(time.RFC3339)
		d.state.OwnershipMarked = true
	}
	d.reindexLocked()
	s.phoneCallsignAbbrsLocked(&d.state) // phone_callsign.go
	return nil
}

// dirStateRemedy: what to do about a state file that does not load.
const dirStateRemedy = "fix it, or move it away. Moving it away is safe for the accounts: the ones the directory manages stay " +
	"its own (users.json marks them). But agency approvals and links (links are found again from the agencies' external IDs), " +
	"ignored agencies, pending moves, names that follow the directory and the mass-change guard's window start again: " +
	"the first pass then waits for a super admin (Apply this once), and ignored agencies and pending moves must be decided again"

// checkDirSyncState: a state file with a null record (or one in the wrong
// place) is not used: it is treated like a file that does not parse.
func checkDirSyncState(st *dirSyncState) error {
	if st.Agencies == nil {
		st.Agencies = map[string]*dirAgencyRec{}
	}
	if st.Users == nil {
		st.Users = map[string]*dirUserRec{}
	}
	if st.Moves == nil {
		st.Moves = map[string]*dirPendingMove{}
	}
	for id, a := range st.Agencies {
		if a == nil {
			return fmt.Errorf("agency %q has no record", id)
		}
		if a.AgencyID == "" {
			a.AgencyID = id
		}
		if a.AgencyID != id {
			return fmt.Errorf("agency %q is filed under %q", a.AgencyID, id)
		}
	}
	for ext, u := range st.Users {
		if u == nil {
			return fmt.Errorf("user %q has no record", ext)
		}
	}
	for ext, m := range st.Moves {
		if m == nil {
			return fmt.Errorf("the move of %q has no record", ext)
		}
		m.Ext = ext
	}
	return nil
}

// reindexLocked: the identifiers LookupUserByDirectorySubject matches, the
// uuid and the uid of each synced user (never the pk).
func (d *directorySync) reindexLocked() {
	d.subjects = make(map[string]string, len(d.state.Users)*2)
	for ext, r := range d.state.Users {
		if r == nil {
			continue
		}
		for _, k := range []string{r.UUID, r.UID} {
			if k != "" && !strings.HasPrefix(k, "pk:") {
				d.subjects[k] = ext
			}
		}
	}
}

// dirSyncSnapshotLocked takes a copy of the state for directory_sync.json
// and returns the function that writes it (0600). Caller holds d.mu and
// calls the function after releasing it: the disk write never holds d.mu,
// which the Users page waits on while it holds the server lock. Writes keep
// their order; an older snapshot is not written over a newer one.
func (s *Server) dirSyncSnapshotLocked() func() error {
	d := &s.dsync
	s.phoneCallsignAbbrsLocked(&d.state) // the abbreviations, for phone_callsign.go
	b, err := json.MarshalIndent(&d.state, "", "  ")
	d.saveGen++
	gen := d.saveGen
	path := s.dirSyncStatePath()
	return func() error {
		if err != nil {
			return err
		}
		d.saveMu.Lock()
		defer d.saveMu.Unlock()
		if gen <= d.savedGen {
			return nil // a newer copy is on disk already
		}
		if err := writeFileAtomic(path, append(b, '\n')); err != nil {
			return err
		}
		d.savedGen = gen
		return nil
	}
}

// dirSyncUpdate runs fn on the loaded state under d.mu and saves it after.
func (s *Server) dirSyncUpdate(fn func(st *dirSyncState) error) error {
	d := &s.dsync
	save, err := func() (func() error, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if err := s.dirSyncLoadLocked(); err != nil {
			return nil, err
		}
		if err := fn(&d.state); err != nil {
			return nil, err
		}
		return s.dirSyncSnapshotLocked(), nil
	}()
	if err != nil {
		return err
	}
	return save()
}

// LookupUserByDirectorySubject returns the synced account of a directory
// user named by sub, the "sub" claim of an OIDC sign-in through Authentik.
// For the self-service enrolment page.
//
// What Authentik puts in "sub" depends on the provider's subject mode: by
// default the hashed user ID (the user's "uid", a SHA-256 hex string);
// otherwise the user's uuid ("user_uuid"), the numeric pk ("user_id"), the
// username, the e-mail or the UPN. Only the uid and the uuid are matched:
// they are permanent and cannot be chosen. A pk (bare or as "pk:<n>"), a
// username or an e-mail never finds an account.
func (s *Server) LookupUserByDirectorySubject(sub string) (agencyID, username string, ok bool) {
	sub = strings.TrimSpace(sub)
	if sub == "" || strings.HasPrefix(sub, "pk:") {
		return "", "", false
	}
	d := &s.dsync
	ext := func() string {
		d.mu.Lock()
		defer d.mu.Unlock()
		if s.dirSyncLoadLocked() != nil {
			return ""
		}
		return d.subjects[sub]
	}()
	if ext == "" {
		// Not in the records (the state file was started again, and no
		// pass has read the directory since): a managed account's
		// external ID is the directory user's uuid.
		ext = sub
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.userByExternalIDLocked(dirSyncUserSource, ext); dirManaged(u) {
		return u.AgencyID, u.Username, true
	}
	return "", "", false
}

// dirSyncMigrateOwnership: once, every account with the sync's source that
// the state file has a record of gets the directory_managed mark (state
// files written before the mark existed). An account with the source but
// no record stays a hand link. Call without s.mu or d.mu held.
func (s *Server) dirSyncMigrateOwnership() error {
	d := &s.dsync
	var exts map[string]bool
	func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if s.dirSyncLoadLocked() != nil || d.state.OwnershipMarked {
			return
		}
		exts = make(map[string]bool, len(d.state.Users))
		for ext := range d.state.Users {
			exts[ext] = true
		}
	}()
	if exts == nil {
		return nil
	}
	if why := s.dirSyncStoresBlocked(); why != "" {
		return errors.New(why)
	}
	s.mu.Lock()
	var marked []*UserAccount
	for _, u := range s.users {
		if dirSyncSourced(u) && !u.DirectoryManaged && exts[u.ExternalID] {
			u.DirectoryManaged = true
			marked = append(marked, u)
		}
	}
	if len(marked) > 0 {
		if err := s.saveUsers(); err != nil {
			for _, u := range marked {
				u.DirectoryManaged = false
			}
			s.mu.Unlock()
			return fmt.Errorf("the accounts it manages could not be marked in users.json: %v", err)
		}
	}
	s.mu.Unlock()
	if len(marked) > 0 {
		log.Printf("Directory sync: %d accounts marked as managed by the directory in users.json (from %s)", len(marked), absPath(s.dirSyncStatePath()))
	}
	return s.dirSyncUpdate(func(st *dirSyncState) error {
		st.OwnershipMarked = true
		return nil
	})
}

// --- the token -----------------------------------------------------------------

func (s *Server) dirSyncDashboardTokenPath() string {
	return filepath.Join(s.dirSyncDataDir(), dirSyncTokenFile)
}

var errNoDirectoryToken = errors.New("no API token is set (MESHRELAY_DIRECTORY_TOKEN, token_file, or enter one on the Directory sync page)")

// dirSyncToken returns the token and where it came from: the environment,
// the configured token_file, or the dashboard's file.
func (s *Server) dirSyncToken(c *DirectorySyncConfig) (string, string, error) {
	if c != nil && c.token != "" {
		return c.token, "environment", checkDirToken(c.token)
	}
	path, source := s.dirSyncDashboardTokenPath(), "dashboard"
	if c != nil && c.TokenFile != "" {
		path, source = c.TokenFile, "token_file"
	}
	b, err := readPrivateFile(path, "token file", dirSyncTokenMaxBytes+dirSyncMaxPath+64, false)
	if errors.Is(err, fs.ErrNotExist) && source == "dashboard" {
		return "", "", errNoDirectoryToken
	}
	var modeErr *privateFileModeError
	if errors.As(err, &modeErr) {
		s.logEvery("dsync:tokenperm", "WARNING: directory sync: %v", err)
	}
	if err != nil {
		return "", "", err
	}
	tok := strings.TrimSpace(string(b))
	if source == "dashboard" {
		var addr string
		var bound bool
		tok, addr, bound = parseDashboardToken(b)
		if tok != "" && bound {
			if cur := dirNormURL(c.address()); addr != cur {
				return "", "", fmt.Errorf("the API token on the Directory sync page was entered for %s, not for the address in effect now (%s): enter the token again for this address",
					dirAddrLabel(addr), dirAddrLabel(cur))
			}
		}
	}
	if tok == "" {
		return "", "", fmt.Errorf("the token file %s is empty", absPath(path))
	}
	return tok, source, checkDirToken(tok)
}

// privateFileModeError: a secret file others on the machine can read.
type privateFileModeError struct {
	what, path string
	mode       os.FileMode
}

func (e *privateFileModeError) Error() string {
	return fmt.Sprintf("the %s %s can be read by other users (mode %o): it is not used until it is readable by the service only (chmod 600)",
		e.what, absPath(e.path), e.mode)
}

// readPrivateFile reads at most max bytes of a file holding a secret: a
// regular file that only its owner can read (mode 0600 or stricter; not
// checked on Windows). With noSymlink the path must not be a symbolic link
// either. what names the file in errors, which never carry its contents.
func readPrivateFile(path, what string, max int64, noSymlink bool) ([]byte, error) {
	var lfi os.FileInfo
	if noSymlink {
		var err error
		if lfi, err = os.Lstat(path); err != nil {
			return nil, fmt.Errorf("the %s %s cannot be read: %w", what, absPath(path), errors.Unwrap(err))
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("the %s %s is a symbolic link: name the file itself", what, absPath(path))
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the %s %s cannot be read: %w", what, absPath(path), errors.Unwrap(err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("the %s %s cannot be read", what, absPath(path))
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("the %s %s is not a regular file", what, absPath(path))
	}
	if lfi != nil && !os.SameFile(lfi, fi) {
		return nil, fmt.Errorf("the %s %s changed while it was read", what, absPath(path))
	}
	if fi.Mode().Perm()&0o077 != 0 && runtime.GOOS != "windows" {
		return nil, &privateFileModeError{what: what, path: path, mode: fi.Mode().Perm()}
	}
	b, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		return nil, fmt.Errorf("the %s %s cannot be read", what, absPath(path))
	}
	return b, nil
}

// The dashboard's token file: the token on the first line, then
// "address <url>": the directory address in effect when the token was
// entered. The token is used for that address only. (A file without the
// address line, written by an older version, is used for any address.)
const dirTokenAddrPrefix = "address "

func dashboardTokenFile(tok, addr string) []byte {
	return []byte(tok + "\n" + dirTokenAddrPrefix + dirNormURL(addr) + "\n")
}

func parseDashboardToken(b []byte) (tok, addr string, bound bool) {
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	tok = strings.TrimSpace(lines[0])
	for _, l := range lines[1:] {
		if a, ok := strings.CutPrefix(strings.TrimSpace(l)+" ", dirTokenAddrPrefix); ok {
			addr, bound = strings.TrimSpace(a), true
		}
	}
	return tok, addr, bound
}

// address: the directory address in effect ("" when none).
func (c *DirectorySyncConfig) address() string {
	if c == nil {
		return ""
	}
	return c.AuthentikURL
}

// dirNormURL: the address as the sync uses it (the form a token is bound to).
func dirNormURL(raw string) string {
	if u, err := validateDirectoryURL(raw); err == nil {
		return u.String()
	}
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func dirAddrLabel(a string) string {
	if a == "" {
		return "no address"
	}
	return a
}

// checkDirToken: printable ASCII without spaces, at most 4 KiB. (The error
// never repeats the token.)
func checkDirToken(tok string) error {
	if len(tok) > dirSyncTokenMaxBytes {
		return errors.New("the API token is longer than 4096 characters")
	}
	for _, r := range tok {
		if r <= ' ' || r > '~' {
			return errors.New("the API token holds characters a token cannot have (spaces, line breaks or non-ASCII)")
		}
	}
	return nil
}

// --- the reader ------------------------------------------------------------------

// validateDirectoryURL: https://host[:port][/path], or http:// for a
// loopback host only. No user info, query or fragment.
func validateDirectoryURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("the Authentik address is not set")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return nil, errors.New("the Authentik address must look like https://auth.example.org")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("the Authentik address must not hold a user name, a query or a fragment")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return nil, errors.New("http:// is allowed only for an address on this machine (127.0.0.1, ::1 or localhost); use https://")
		}
	default:
		return nil, errors.New("the Authentik address must start with https://")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

// dirSuggestedURL: the scheme and host of the single sign-on issuer
// (https://host/application/o/<slug>/ -> https://host), offered as the
// Authentik address when none is set. "" when the issuer does not pass
// validateDirectoryURL's rules.
func dirSuggestedURL(issuer string) string {
	u, err := url.Parse(strings.TrimSpace(issuer))
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	v, err := validateDirectoryURL(u.Scheme + "://" + u.Host)
	if err != nil {
		return ""
	}
	return v.String()
}

// dirConnectionSource: where the address and the token came from:
// "installer" (both from the environment: MESHRELAY_DIRECTORY_URL with
// MESHRELAY_DIRECTORY_TOKEN_FILE or MESHRELAY_DIRECTORY_TOKEN), "dashboard"
// (the address entered on the Directory sync page), "server" (config.json,
// or the two from different places), "" (no address).
func dirConnectionSource(c *DirectorySyncConfig) string {
	switch {
	case c == nil || c.AuthentikURL == "":
		return ""
	case c.envFields["authentik_url"] && (c.envFields["token_file"] || c.envFields["token"]):
		return "installer"
	case !c.envFields["authentik_url"] && c.TokenFile == "" && c.token == "":
		return "dashboard"
	}
	return "server"
}

// dirSyncConnectionReady: an address that passes the rules and a usable
// token (the sync may be on or off). err: why not.
func (s *Server) dirSyncConnectionReady(c *DirectorySyncConfig) error {
	if c == nil {
		c = &DirectorySyncConfig{}
	}
	if _, err := validateDirectoryURL(c.AuthentikURL); err != nil {
		return err
	}
	_, _, err := s.dirSyncToken(c)
	return err
}

// dirSyncLogStart: one line at start when the sync is on (where it reads,
// how often), or when the connection is set up and the sync is off (an
// installer sets it up and leaves the switch to a super admin).
func (s *Server) dirSyncLogStart() {
	c := s.dirSyncConfigCopy()
	if c != nil && c.Enabled {
		// One line saying it is on: the host only (never the token, the
		// token file or the address's path).
		host := "no address"
		if u, err := url.Parse(c.AuthentikURL); err == nil && u.Host != "" {
			host = u.Host
		}
		log.Printf("Directory sync: on, reading %q every %d s", host, int(c.interval()/time.Second))
		return
	}
	if c == nil || c.AuthentikURL == "" {
		return
	}
	if err := s.dirSyncConnectionReady(c); err != nil {
		if dirConnectionSource(c) == "installer" {
			log.Printf("Directory sync: connection set up by the installer, but it cannot be used: %v", err)
		}
		return
	}
	if c.envFields["enabled"] {
		log.Printf("Directory sync: connection set up, switched off by MESHRELAY_DIRECTORY_SYNC")
		return
	}
	log.Printf("Directory sync: connection set up, not switched on (Directory sync page)")
}

func isLoopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

type dirReader struct {
	base     *url.URL
	token    string
	client   *http.Client
	userPath string
	groups   bool // ask for each user's groups (tak_portal_admins.go)
	pageSize int
	maxUsers int
	maxBytes int // all pages of one read together
	read     int // bytes read so far
}

func newDirReader(c *DirectorySyncConfig, token string) (*dirReader, error) {
	base, err := validateDirectoryURL(c.AuthentikURL)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("ca_file %s cannot be read: %v", absPath(c.CAFile), errors.Unwrap(err))
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ca_file %s holds no PEM certificate", absPath(c.CAFile))
		}
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: dirSyncRequestTime,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       30 * time.Second,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   dirSyncRequestTime,
		// A redirect is refused, not followed: the token goes to the
		// configured address only.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("the directory answered with a redirect: set the address it redirects to")
		},
	}
	return &dirReader{base: base, token: token, client: client, userPath: strings.Trim(strings.TrimSpace(c.UserPath), "/"),
		groups: c.PortalAdmins, pageSize: dirSyncPageSize, maxUsers: dirSyncMaxUsers, maxBytes: dirSyncReadBytes}, nil
}

func (rd *dirReader) close() {
	if tr, ok := rd.client.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

// akText is a text value from the directory, cut while it is parsed: a
// value longer than dirSyncMaxText is not kept (Long is set instead), so a
// huge record costs no memory past its page. A JSON string, or (lenient,
// for attributes) a number; anything else is empty, and an error when
// strict.
type akText struct {
	V    string
	Long bool
}

func (t *akText) parse(b []byte, strict bool) error {
	b = bytes.TrimSpace(b)
	t.V, t.Long = "", false
	switch {
	case len(b) == 0 || string(b) == "null":
		return nil
	case b[0] == '"':
		if len(b) > 6*dirSyncMaxText+2 { // \uXXXX is 6 bytes for one character
			t.Long = true
			return nil
		}
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if len(s) > dirSyncMaxText {
			t.Long = true
			return nil
		}
		t.V = strings.TrimSpace(s)
	case (b[0] == '-' || (b[0] >= '0' && b[0] <= '9')) && !strict:
		if len(b) > 64 {
			t.Long = true
			return nil
		}
		var n json.Number
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		t.V = n.String()
	case strict:
		return errors.New("a text field holds something else")
	}
	return nil
}

// akStr: strictly a JSON string (or null).
type akStr struct{ akText }

func (t *akStr) UnmarshalJSON(b []byte) error { return t.parse(b, true) }

// akAttr: a string or a number (attributes are free-form).
type akAttr struct{ akText }

func (t *akAttr) UnmarshalJSON(b []byte) error { return t.parse(b, false) }

// akFlag: an attribute read as yes/no (true, "true", "1", "yes", "on", 1).
type akFlag bool

func (f *akFlag) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	*f = false
	switch {
	case string(b) == "true":
		*f = true
	case string(b) == "1":
		*f = true
	case len(b) > 0 && b[0] == '"' && len(b) <= 16:
		var s string
		if json.Unmarshal(b, &s) == nil {
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "true", "1", "yes", "on":
				*f = true
			}
		}
	}
	return nil
}

// akAttrs: the attributes the sync uses (TAK Portal's). Every other key is
// skipped while parsing, never kept.
type akAttrs struct {
	AgencyID        akAttr `json:"agency_id"`
	Agency          akAttr `json:"agency"`
	AgencyName      akAttr `json:"agency_name"`
	AgencyAbbr      akAttr `json:"agency_abbreviation"`
	AgencyColor     akAttr `json:"agency_color"`
	Callsign        akAttr `json:"radio_callsign"`
	IntegrationType akAttr `json:"integration_type"`
	MutualAid       akFlag `json:"mutual_aid"`
}

// akUser is a user as Authentik's /api/v3/core/users/ returns it (only the
// fields used).
type akUser struct {
	PK         akAttr   `json:"pk"`
	UUID       akStr    `json:"uuid"`
	UID        akStr    `json:"uid"`
	Username   akStr    `json:"username"`
	Name       akStr    `json:"name"`
	IsActive   *bool    `json:"is_active"`
	Type       akStr    `json:"type"`
	Path       akStr    `json:"path"`
	Attributes *akAttrs `json:"attributes"`
	Groups     akGroups `json:"groups_obj"` // tak_portal_admins.go; sent only when asked for
}

type akPage struct {
	Pagination *struct {
		Next       *int `json:"next"`
		Count      *int `json:"count"`
		Current    *int `json:"current"`
		TotalPages *int `json:"total_pages"`
	} `json:"pagination"`
	Results *[]akUser `json:"results"`
}

func (rd *dirReader) pageURL(n int) string {
	u := *rd.base
	u.Path = rd.base.Path + "/api/v3/core/users/"
	q := url.Values{}
	q.Set("page", strconv.Itoa(n))
	q.Set("page_size", strconv.Itoa(rd.pageSize))
	q.Set("ordering", "date_joined")
	q.Set("include_groups", strconv.FormatBool(rd.groups))
	q.Set("include_roles", "false")
	if rd.userPath != "" {
		q.Set("path_startswith", rd.userPath)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// readPage fetches and checks one page.
func (rd *dirReader) readPage(ctx context.Context, n int) (*akPage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rd.pageURL(n), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+rd.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "MeshRelay-Server directory-sync")
	resp, err := rd.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("cancelled")
		}
		return nil, fmt.Errorf("page %d: %s", n, dirNetError(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, dirSyncPageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("page %d: the answer could not be read: %s", n, dirNetError(err))
	}
	if len(body) > dirSyncPageBytes {
		return nil, fmt.Errorf("page %d is larger than %d MiB", n, dirSyncPageBytes>>20)
	}
	if rd.read += len(body); rd.maxBytes > 0 && rd.read > rd.maxBytes {
		return nil, fmt.Errorf("the directory's pages add up to more than %d MiB: set user_path to the folder TAK Portal's users are in", rd.maxBytes>>20)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("page %d: HTTP %d%s", n, resp.StatusCode, akDetail(resp.StatusCode, body))
	}
	var p akPage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("page %d is not the JSON Authentik sends (%v): is this the Authentik address?", n, err)
	}
	if p.Pagination == nil || p.Results == nil || p.Pagination.Count == nil || p.Pagination.TotalPages == nil || p.Pagination.Next == nil {
		return nil, fmt.Errorf("page %d has no pagination or results: is this the Authentik address?", n)
	}
	return &p, nil
}

// The two reasons Authentik answers 403: the token's account lacks the view
// permission, or (with a detail naming the token) the token itself is refused.
const (
	akForbiddenHint = " (the token's account may not view users: give it a role with the Can view User permission, and check the account is in the group that has the role)"
	akBadTokenHint  = " (Authentik does not accept this token: use a token with intent API, not the app password made with the service account; check it has not expired and was pasted whole)"
)

// akDetail is a short, printable reason from an error answer (Authentik's
// "detail"), never the whole body.
func akDetail(code int, body []byte) string {
	hint := ""
	switch code {
	case http.StatusUnauthorized:
		hint = " (the token is not valid: check it, or whether it expired)"
	case http.StatusForbidden:
		hint = akForbiddenHint
	case http.StatusNotFound:
		hint = " (no Authentik API at this address)"
	}
	var e struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &e) == nil && e.Detail != "" {
		d := strings.Map(func(r rune) rune {
			if unicode.IsPrint(r) {
				return r
			}
			return ' '
		}, e.Detail)
		if len(d) > 160 {
			d = d[:160] + "..."
		}
		// Authentik answers 403, not 401, to a token it does not accept.
		if code == http.StatusForbidden && strings.Contains(strings.ToLower(d), "token") {
			hint = akBadTokenHint
		}
		return ": " + d + hint
	}
	return hint
}

// dirNetError: a network error without the URL (it is in the settings).
func dirNetError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}

// readAll reads every page. Any error, an answer that is not a page, or a
// list that does not add up (count changed between pages, a page out of
// order, duplicates, fewer or more users than counted) fails the whole read:
// the sync never compares against an incomplete list.
func (rd *dirReader) readAll(ctx context.Context) ([]akUser, error) {
	ctx, cancel := context.WithTimeout(ctx, dirSyncReadTime)
	defer cancel()
	first, err := rd.readPage(ctx, 1)
	if err != nil {
		return nil, err
	}
	count, pages := *first.Pagination.Count, *first.Pagination.TotalPages
	if count < 0 || pages < 0 {
		return nil, errors.New("the directory's page counts are negative")
	}
	if count > rd.maxUsers {
		return nil, fmt.Errorf("the directory holds %d users, more than the %d the sync reads: set user_path to the folder TAK Portal's users are in", count, rd.maxUsers)
	}
	// The page size is the directory's (it may cap the one asked for): what
	// page 1 holds when there is more than one page. No more pages than
	// that size needs (and one spare), and no page larger than page 1.
	per := len(*first.Results)
	switch {
	case count == 0 && pages > 1:
		return nil, fmt.Errorf("the directory reports %d pages for no users", pages)
	case count > 0 && per == 0:
		return nil, fmt.Errorf("the directory counts %d users but its first page is empty: read again later", count)
	case count > 0 && pages > (count+per-1)/per+1:
		return nil, fmt.Errorf("the directory reports %d pages for %d users at %d per page", pages, count, per)
	}
	out := make([]akUser, 0, count)
	seen := make(map[string]bool, count)
	p := first
	for n := 1; ; n++ {
		if n > 1 {
			if p, err = rd.readPage(ctx, n); err != nil {
				return nil, err
			}
		}
		pg := p.Pagination
		if *pg.Count != count || *pg.TotalPages != pages {
			return nil, fmt.Errorf("the directory changed during the read (page %d counts %d users in %d pages, page 1 counted %d in %d): read again later",
				n, *pg.Count, *pg.TotalPages, count, pages)
		}
		if pg.Current != nil && *pg.Current != n {
			return nil, fmt.Errorf("asked for page %d, got page %d", n, *pg.Current)
		}
		if len(*p.Results) > max(per, 1) {
			return nil, fmt.Errorf("page %d holds %d users, more than page 1 (%d)", n, len(*p.Results), per)
		}
		for _, u := range *p.Results {
			id, err := akIdentity(u)
			if err != nil {
				return nil, fmt.Errorf("page %d: %v", n, err)
			}
			if seen[id] {
				return nil, fmt.Errorf("the directory listed user %s twice (it changed during the read): read again later", id)
			}
			seen[id] = true
			out = append(out, u)
			if len(out) > count {
				return nil, fmt.Errorf("the directory returned more users than it counted (%d)", count)
			}
		}
		if *pg.Next == 0 {
			if n < pages {
				return nil, fmt.Errorf("the directory stopped at page %d of %d", n, pages)
			}
			break
		}
		if *pg.Next != n+1 || n >= pages {
			return nil, fmt.Errorf("the directory's page %d points to page %d of %d", n, *pg.Next, pages)
		}
		if ctx.Err() != nil {
			return nil, errors.New("cancelled")
		}
	}
	if len(out) != count {
		return nil, fmt.Errorf("the directory counted %d users but returned %d: read again later", count, len(out))
	}
	return out, nil
}

// akPK is the user's pk as text ("" when missing).
func akPK(u akUser) string {
	return u.PK.V
}

// akIdentity is the permanent key the sync stores for a directory user:
// its uuid (Authentik 2023 and later return it), else "pk:<pk>".
func akIdentity(u akUser) (string, error) {
	if u.UUID.Long {
		return "", errors.New("a user's uuid is not plain text")
	}
	if id := u.UUID.V; id != "" {
		if len(id) > dirSyncMaxIDLen || !validFreeText(id, dirSyncMaxIDLen) {
			return "", errors.New("a user's uuid is not plain text")
		}
		return id, nil
	}
	pk := akPK(u)
	if pk == "" || len(pk) > 64 || !validFreeText(pk, 64) {
		return "", errors.New("a user has neither a uuid nor a pk")
	}
	return "pk:" + pk, nil
}

// --- what a directory user is -----------------------------------------------------

type dirUser struct {
	ExtID, UUID, UID, PK      string
	Username, Name, Callsign  string
	Active                    bool
	AgencyID, AgencyToken     string
	AgencyName, AgencyAbbr    string
	AgencyColor               string
	OutOfScope, OutOfScopeWhy string
}

// Reasons a directory user is out of scope (counted, never created; an
// account already synced is disabled as if missing).
var dirScopeReasons = map[string]string{
	"not_internal":  "not an ordinary user (a service account or an external user)",
	"integration":   "a TAK Portal integration account",
	"mutual_aid":    "a mutual-aid user",
	"no_agency_id":  "no agency_id attribute (not a TAK Portal agency user, or not backfilled yet)",
	"bad_agency_id": "bad agency_id (not a TAK Portal agency identifier)",
	"outside_path":  "outside the configured user path",
	"bad_record":    "the record lacks a username or an is_active value",
	"too_long":      "a field of the record is longer than the sync accepts",
}

// dirAgencyIDRe: TAK Portal's agency_id is a UUID.
var dirAgencyIDRe = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

func toDirUser(u akUser, userPath string) dirUser {
	a := u.Attributes
	if a == nil {
		a = &akAttrs{}
	}
	id, _ := akIdentity(u)
	du := dirUser{
		ExtID: id, UUID: u.UUID.V, UID: u.UID.V, PK: akPK(u),
		Username: u.Username.V, Name: u.Name.V,
		Callsign: a.Callsign.V, AgencyID: a.AgencyID.V, AgencyToken: a.Agency.V,
		AgencyName: a.AgencyName.V, AgencyAbbr: a.AgencyAbbr.V, AgencyColor: a.AgencyColor.V,
	}
	if u.IsActive != nil {
		du.Active = *u.IsActive
	}
	// Every field the sync keeps or compares, with its limit.
	tooLong := ""
	for _, f := range []struct {
		name string
		t    akText
		max  int
	}{
		{"uuid", u.UUID.akText, dirSyncMaxIDLen}, {"uid", u.UID.akText, dirSyncMaxIDLen}, {"pk", u.PK.akText, 64},
		{"username", u.Username.akText, dirSyncMaxUsername}, {"name", u.Name.akText, dirSyncMaxPersonName},
		{"type", u.Type.akText, 64}, {"path", u.Path.akText, dirSyncMaxPath},
		{"agency_id", a.AgencyID.akText, 64}, {"agency", a.Agency.akText, dirSyncMaxAgencyTok},
		{"agency_name", a.AgencyName.akText, dirSyncMaxAgencyName}, {"agency_abbreviation", a.AgencyAbbr.akText, dirSyncMaxAgencyAbbr},
		{"agency_color", a.AgencyColor.akText, dirSyncMaxColor}, {"radio_callsign", a.Callsign.akText, dirSyncMaxCallsign},
		{"integration_type", a.IntegrationType.akText, 256},
	} {
		if f.t.Long || len(f.t.V) > f.max {
			tooLong = f.name
			break
		}
	}
	switch {
	case tooLong != "":
		du.OutOfScope = "too_long"
	case du.Username == "" || u.IsActive == nil:
		du.OutOfScope = "bad_record"
	case u.Type.V != "" && u.Type.V != "internal":
		du.OutOfScope = "not_internal"
	case a.IntegrationType.V != "" || strings.HasPrefix(strings.ToLower(du.Username), "nodered-"):
		du.OutOfScope = "integration"
	case bool(a.MutualAid):
		du.OutOfScope = "mutual_aid"
	case du.AgencyID == "":
		du.OutOfScope = "no_agency_id"
	case !dirAgencyIDRe.MatchString(du.AgencyID):
		du.OutOfScope = "bad_agency_id"
	case userPath != "" && u.Path.V != userPath && !strings.HasPrefix(u.Path.V, userPath+"/"):
		du.OutOfScope = "outside_path"
	}
	if du.OutOfScope != "" {
		du.OutOfScopeWhy = dirScopeReasons[du.OutOfScope]
		if tooLong != "" {
			du.OutOfScopeWhy += " (" + tooLong + ")"
			// Not shown or kept: it may be anything.
			switch tooLong {
			case "username":
				du.Username = "(too long)"
			case "name":
				du.Name = ""
			case "agency_name":
				du.AgencyName = ""
			}
		}
	}
	return du
}

// --- the pass ------------------------------------------------------------------

var errDirSyncBusy = errors.New("a directory sync pass is running already")

// dirChange is one change a pass would make to an account (or, for
// agency_name, to a linked agency).
type dirChange struct {
	Kind        string // create, relink, rename, move, name, enable, disable, delete, agency_name
	Ext         string
	Agency      string // the account's agency and name now
	Username    string
	NewAgency   string
	NewUsername string
	NewExt      string // relink: the identifier the account is linked to from now on
	Name        string
	Why         string
	du          *dirUser
}

// guarded: the changes the mass-change guard counts and can hold.
func (c dirChange) guarded() bool {
	switch c.Kind {
	case "move", "disable", "delete", "rename", "agency_name":
		return true
	}
	return false
}

// describe is the plain line a super admin reads for a paused change.
func (c dirChange) describe() string {
	switch c.Kind {
	case "move":
		if c.NewUsername != c.Username {
			return fmt.Sprintf("move %s [%s] to agency %s as %s", c.Username, c.Agency, c.NewAgency, c.NewUsername)
		}
		return fmt.Sprintf("move %s [%s] to agency %s", c.Username, c.Agency, c.NewAgency)
	case "rename":
		return fmt.Sprintf("rename %s [%s] to %s", c.Username, c.Agency, c.NewUsername)
	case "disable":
		return fmt.Sprintf("disable %s [%s] (%s)", c.Username, c.Agency, c.Why)
	case "delete":
		return fmt.Sprintf("delete %s [%s] (%s)", c.Username, c.Agency, c.Why)
	case "agency_name":
		return fmt.Sprintf("rename agency %s from %q to %q", c.Agency, c.Why, c.Name)
	}
	return c.Kind + " " + c.Username + " [" + c.Agency + "]"
}

// dirPlan is what one pass would do.
type dirPlan struct {
	changes      []dirChange
	skipped      []dirSkip
	counts       map[string]int
	outOfScope   map[string]int
	synced       int               // synced accounts before the pass (before its creations)
	inScope      int               // in-scope users of linked agencies
	roleHeld     int               // dashboard-role accounts not disabled or deleted
	newlyMissing map[string]string // ext -> missing since
}

func (p *dirPlan) skip(kind string, du *dirUser, agency, reason string) {
	p.counts[kind]++
	if len(p.skipped) < dirSyncMaxListed {
		e := dirSkip{Kind: kind, Reason: reason, Agency: agency}
		if du != nil {
			e.Username, e.Name = du.Username, du.Name
		}
		p.skipped = append(p.skipped, e)
	}
}

// syncedAccount is what the plan needs of a synced account.
type syncedAccount struct {
	key, agency, username, name, role string
	disabled                          *AccountDisabled
	// dashboard: it has a dashboard role (agency admin, dispatcher, super
	// admin) or a dashboard login linked to it. The sync never disables,
	// deletes, renames or moves such an account.
	dashboard bool
}

// hasDashboardRoleLocked: the account is an admin, or has a dashboard login
// (identity.go). Caller holds s.mu.
func (s *Server) hasDashboardRoleLocked(u *UserAccount) bool {
	if u == nil {
		return false
	}
	if u.Role != "" && u.Role != "user" {
		return true
	}
	// A single sign-on super admin's own phone account (sso_switch.go):
	// the sync never disables, deletes, renames or moves it either.
	if s.ssoSuperAdminOfLocked(u) != nil {
		return true
	}
	_, a := s.dashboardLoginLocked(u)
	return a != nil
}

func (a *syncedAccount) roleName() string {
	if a.role != "" && a.role != "user" {
		return a.role
	}
	return "dashboard"
}

// runDirectorySync runs one pass. It never overlaps another; it stops when
// the server shuts down. A panic in the pass is caught: the pass fails and
// the server keeps running.
func (s *Server) runDirectorySync(trigger string) (*dirPassResult, error) {
	d := &s.dsync
	if !d.runMu.TryLock() {
		return nil, errDirSyncBusy
	}
	defer d.runMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.shutdown:
			cancel()
		case <-ctx.Done():
		}
	}()

	start := d.clock()
	runSince := time.Now()
	func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.running, d.runSince = true, runSince
	}()
	res := &dirPassResult{Trigger: trigger, Started: start.Format(time.RFC3339), Counts: map[string]int{}}
	var skipped []dirSkip
	roleHeld := -1
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("Directory sync: internal error in a pass (nothing more was changed): %v\n%s", r, debug.Stack())
				err = fmt.Errorf("internal error (see the server log): %v", r)
			}
		}()
		return s.dirSyncPass(ctx, res, &skipped, &roleHeld)
	}()
	if err != nil {
		res.Result, res.Error = "failed", err.Error()
	} else if res.Result == "" {
		res.Result = "ok"
	}
	res.Finished = d.clock().Format(time.RFC3339)
	res.DurationMS = time.Since(runSince).Milliseconds()

	// The state keeps its own copy of the result (the status page reads it
	// under d.mu while res is still being finished here).
	record := func() {
		last := *res
		d.state.Last = &last
		switch res.Result {
		case "failed":
			if d.state.FailingSince == "" {
				d.state.FailingSince = res.Started
			}
		case "held": // nothing was read
		default:
			d.state.FailingSince, d.state.LastOK = "", res.Finished
		}
	}
	var save func() error
	func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if (err == nil && res.Result != "held") || len(skipped) > 0 {
			d.skipped, d.skippedN = skipped, res.Counts["skipped"]+res.Counts["waiting"]+res.Counts["out_of_scope"]
			d.localNameN = res.Counts["local_name"]
		}
		if roleHeld >= 0 {
			d.roleHeld = roleHeld
		}
		// Loaded before the state is touched: a pass that failed early has
		// not loaded it, and a state file that does not load is not written.
		if s.dirSyncLoadLocked() == nil {
			record()
			save = s.dirSyncSnapshotLocked()
		}
	}()
	var saveErr error
	if save != nil {
		saveErr = save()
	}
	var logFail bool
	func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.running = false
		if saveErr != nil && res.Result != "failed" {
			res.Result, res.Error = "failed", "the sync's own state could not be saved: "+saveErr.Error()
			record() // in memory: the file could not be written
		}
		logFail = res.Result == "failed" && (res.Error != d.failLog || time.Since(d.failLogAt) > 15*time.Minute)
		if logFail {
			d.failLog, d.failLogAt = res.Error, time.Now()
		} else if res.Result != "failed" {
			d.failLog = ""
		}
	}()
	if saveErr != nil {
		log.Printf("Directory sync: %s could not be saved: %v", absPath(s.dirSyncStatePath()), saveErr)
	}
	switch {
	case logFail:
		log.Printf("Directory sync (%s) failed, nothing more was changed: %s", trigger, res.Error)
	case res.Result != "failed" && dirChanged(res.Counts):
		log.Printf("Directory sync (%s): %s", trigger, dirCountsLine(res.Counts))
	}
	return res, nil
}

func dirChanged(c map[string]int) bool {
	for _, k := range []string{"created", "renamed", "moved", "names", "enabled", "disabled", "deleted", "agency_names", "relinked"} {
		if c[k] > 0 {
			return true
		}
	}
	return false
}

func dirCountsLine(c map[string]int) string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if c[k] != 0 {
			parts = append(parts, fmt.Sprintf("%s %d", k, c[k]))
		}
	}
	return strings.Join(parts, ", ")
}

// dirSyncConfigCopy is the configuration in effect (a copy).
func (s *Server) dirSyncConfigCopy() *DirectorySyncConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.config == nil {
		return nil
	}
	return s.config.DirectorySync.clone()
}

// dirSyncAddressChanged: the address in effect is not the one the sync
// last read (kept in the state file): the sync is held until a super admin
// confirms it. A state file that does not load says nothing (the pass fails
// on it anyway).
func (s *Server) dirSyncAddressChanged(cfg *DirectorySyncConfig) (from, to string, changed bool) {
	to = dirNormURL(cfg.address())
	s.dirSyncLocked(func(d *directorySync) {
		if s.dirSyncLoadLocked() == nil {
			from = d.state.LastURL
		}
	})
	return from, to, from != "" && from != to
}

// dirSyncStoresBlocked: why the account files may not be changed now ("" =
// they may): one failed to load, or a save failed and its changes are held
// in memory only.
func (s *Server) dirSyncStoresBlocked() string {
	if d := s.damagedStores(); len(d) > 0 {
		return d[0].Path + " could not be loaded at start: the sync changes nothing until it is restored"
	}
	if u := s.unsavedStores(); len(u) > 0 {
		return u[0].Path + " could not be saved (" + u[0].Err + "): the sync changes nothing until it can be"
	}
	return ""
}

// dirGuard is the mass-change guard's reading for one pass.
type dirGuard struct {
	threshold, base          int
	changes, deletes         int // this pass's guarded changes
	recentChanges, recentDel int // already made in the windows
}

func (g dirGuard) over() bool {
	return g.changes+g.deletes > g.threshold || g.recentChanges+g.changes > g.threshold || g.recentDel+g.deletes > g.threshold
}

// dirSyncGuardLocked works out the guard for this pass's guarded changes:
// disables, moves and renames over the last 24 hours, deletes over the
// larger of that and delete_after_days, against max(mass_change_min,
// mass_change_percent% of the synced accounts). The base is the synced
// accounts before this pass (its creations do not count), or the most in
// the last 24 hours if that is more. Changes a super admin applied with
// "Apply this once" are not counted again. Caller holds d.mu.
func (s *Server) dirSyncGuardLocked(cfg *DirectorySyncConfig, plan *dirPlan, guarded []dirChange, now time.Time) dirGuard {
	d := &s.dsync
	delWindow := max(dirSyncGuardWindow, time.Duration(cfg.deleteAfterDays())*24*time.Hour)
	g := dirGuard{base: plan.synced}
	kept := d.state.Guard[:0]
	for _, e := range d.state.Guard {
		t, err := time.Parse(time.RFC3339, e.At)
		if err != nil {
			continue
		}
		age := now.Sub(t)
		if age >= delWindow {
			continue // dropped
		}
		kept = append(kept, e)
		if age < dirSyncGuardWindow {
			g.base = max(g.base, e.Synced)
		}
		if e.Approved {
			continue
		}
		if age < dirSyncGuardWindow {
			g.recentChanges += e.Changes
		}
		if age < delWindow {
			g.recentDel += e.Deletes
		}
	}
	d.state.Guard = kept
	for _, c := range guarded {
		if c.Kind == "delete" {
			g.deletes++
		} else {
			g.changes++
		}
	}
	g.threshold = max(cfg.minChanges(), int(math.Ceil(float64(cfg.percent())*float64(g.base)/100)))
	return g
}

func (s *Server) dirSyncPass(ctx context.Context, res *dirPassResult, skipped *[]dirSkip, roleHeld *int) error {
	d := &s.dsync
	cfg := s.dirSyncConfigCopy()
	if cfg == nil || !cfg.Enabled {
		return errors.New("the directory sync is off")
	}
	err := func() error {
		d.mu.Lock()
		defer d.mu.Unlock()
		return s.dirSyncLoadLocked()
	}()
	if err != nil {
		return err
	}
	if why := s.dirSyncStoresBlocked(); why != "" {
		return errors.New(why)
	}
	if err := s.dirSyncMigrateOwnership(); err != nil {
		return err
	}
	// Another address than the one the sync last read (the environment's
	// address removed, config.json changed by hand): nothing is read until
	// a super admin confirms it.
	if from, to, changed := s.dirSyncAddressChanged(cfg); changed {
		res.Result = "held"
		res.Note = fmt.Sprintf("the directory address is now %s, not %s as when the sync last read it: nothing was read or changed until a super admin confirms the new address on the Directory sync page",
			dirAddrLabel(to), dirAddrLabel(from))
		return nil
	}
	token, _, err := s.dirSyncToken(cfg)
	if err != nil {
		return err
	}
	rd, err := newDirReader(cfg, token)
	if err != nil {
		return err
	}
	defer rd.close()
	raw, err := rd.readAll(ctx)
	if err != nil {
		return fmt.Errorf("reading the directory: %v", err)
	}
	func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.state.LastURL = dirNormURL(cfg.AuthentikURL)
	}()
	users := make([]dirUser, len(raw))
	for i, u := range raw {
		users[i] = toDirUser(u, rd.userPath)
	}
	portal, portalOK := portalAdminsFrom(raw)
	raw = nil
	res.Counts["read"] = len(users)

	plan, err := s.dirSyncPlan(cfg, users)
	if err != nil {
		return err
	}
	*skipped = plan.skipped
	*roleHeld = plan.roleHeld
	for k, v := range plan.counts {
		res.Counts[k] = v
	}
	res.OutOfScope = plan.outOfScope
	if plan.inScope == 0 && plan.synced > 0 {
		why := ""
		if n := plan.counts["pending_agency"]; n > 0 {
			why = fmt.Sprintf(" (%d of them are in directory agencies not linked here: link those agencies on the Directory sync page)", n)
		}
		return fmt.Errorf("the directory returned no user in scope of a linked agency while %d accounts are synced%s: treated as a failed read, nothing was changed", plan.synced, why)
	}

	// The mass-change guard. After the state file was started again
	// (Restarted) every change of the pass is held, whatever the guard says,
	// until a super admin confirms it.
	var guarded []dirChange
	for _, c := range plan.changes {
		if c.guarded() {
			guarded = append(guarded, c)
		}
	}
	hold, approved, restarted := false, false, false
	var g dirGuard
	var save func() error
	func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		g = s.dirSyncGuardLocked(cfg, plan, guarded, d.clock())
		restarted = d.state.Restarted != ""
		if restarted && len(plan.changes) == 0 && plan.counts["pending_agency"] == 0 {
			// Started again, and the first pass has nothing to hold: no
			// change, no managed account in an agency not linked here.
			// Nothing waits for a confirmation; the decisions the lost file
			// held are made again on the Directory sync page.
			d.state.Restarted = ""
			restarted = false
			if d.state.Paused != nil && d.state.Paused.Reason == "restarted" {
				d.state.Paused, d.state.ApprovedHash, d.state.ApprovedBy = nil, "", ""
			}
			res.Note = "started again after its own file was missing: nothing to change, nothing to confirm"
			log.Printf("Directory sync: started again after its own file was missing; the first pass had nothing to change, so nothing waits for a confirmation " +
				"(agencies waiting for a decision, ignored agencies and pending moves are decided again on the Directory sync page)")
			s.activityLog.Add("directory_sync_restarted", "", "Directory sync started again (its own file was missing): nothing to change, nothing to confirm; "+
				"agencies waiting for a decision, ignored agencies and pending moves are decided again on the Directory sync page", "")
		}
		held := guarded
		if restarted {
			held = plan.changes
		}
		if restarted || (len(guarded) > 0 && g.over()) {
			hash := dirPlanHash(held)
			if restarted {
				hash = "restarted:" + hash
			}
			if d.state.ApprovedHash != "" && d.state.ApprovedHash == hash {
				approved = true
				res.Note = fmt.Sprintf("%d changes applied once, as approved by %s", len(held), d.state.ApprovedBy)
				s.activityLog.Add("directory_sync_applied", "", fmt.Sprintf("Directory sync: %d changes applied once, approved by %s",
					len(held), d.state.ApprovedBy), "")
				if restarted {
					log.Printf("Directory sync: started again after its own file was missing; confirmed by %s", d.state.ApprovedBy)
					d.state.Restarted = ""
				}
				d.state.Paused, d.state.ApprovedHash, d.state.ApprovedBy = nil, "", ""
			} else if restarted {
				hold = true
				if d.state.ApprovedHash != "" {
					res.Note = "the changes differ from the ones approved: review them again"
				}
				d.state.ApprovedHash, d.state.ApprovedBy = "", ""
				if d.state.Paused == nil || d.state.Paused.Hash != hash {
					lines := make([]string, 0, min(len(held), dirSyncMaxListed))
					for _, c := range held {
						if len(lines) < dirSyncMaxListed {
							lines = append(lines, c.describe())
						}
					}
					d.state.Paused = &dirPaused{Since: d.clock().Format(time.RFC3339), Hash: hash, Count: len(held),
						Threshold: g.threshold, Base: g.base, Changes: lines, Reason: "restarted", Unlinked: plan.counts["pending_agency"]}
					log.Printf("Directory sync: its own file %s was missing and was started again: the pass holds its %d changes until a super admin confirms them on the Directory sync page",
						absPath(s.dirSyncStatePath()), len(held))
					s.activityLog.Add("directory_sync_paused", "", fmt.Sprintf("Directory sync started again (its own file was missing): %d changes wait for review", len(held)), "")
				}
				d.state.Paused.Unlinked = plan.counts["pending_agency"]
			} else {
				hold = true
				if d.state.ApprovedHash != "" {
					res.Note = "the changes differ from the ones approved: review them again"
				}
				d.state.ApprovedHash, d.state.ApprovedBy = "", ""
				if d.state.Paused == nil || d.state.Paused.Hash != hash {
					lines := make([]string, 0, min(len(guarded), dirSyncMaxListed))
					for _, c := range guarded {
						if len(lines) < dirSyncMaxListed {
							lines = append(lines, c.describe())
						}
					}
					d.state.Paused = &dirPaused{Since: d.clock().Format(time.RFC3339), Hash: hash, Count: len(guarded),
						Threshold: g.threshold, Base: g.base, Recent: g.recentChanges, RecentDeletes: g.recentDel, Changes: lines}
					log.Printf("Directory sync paused: %d disable/delete/move/rename changes (with %d made in the last 24 hours and %d deletes in the delete window), more than the guard allows (%d of %d synced accounts); a super admin reviews them on the Directory sync page",
						len(guarded), g.recentChanges, g.recentDel, g.threshold, g.base)
					s.activityLog.Add("directory_sync_paused", "", fmt.Sprintf("Directory sync paused: %d disable/delete/move/rename changes wait for review (guard: %d)",
						len(guarded), g.threshold), "")
				}
			}
		} else if d.state.Paused != nil {
			log.Printf("Directory sync: the paused mass change is no longer pending (%d guarded changes now, guard %d)", len(guarded), g.threshold)
			d.state.Paused, d.state.ApprovedHash, d.state.ApprovedBy = nil, "", ""
		}
		// Missing-since clocks start whether or not the change is held.
		for ext, since := range plan.newlyMissing {
			if r := d.state.Users[ext]; r != nil {
				r.MissingSince = since
			}
		}
		d.portalLearnLocked(cfg, portal, portalOK)
		d.people = dirPeopleFrom(users, dirNormURL(cfg.address()), d.clock()) // sso_dispatch.go
		save = s.dirSyncSnapshotLocked()
	}()
	// The plan's bookkeeping (records, the missing-since clocks, the paused
	// change) is on disk before anything is applied.
	if err := save(); err != nil {
		return fmt.Errorf("the sync's own state could not be saved, nothing was changed: %v", err)
	}
	// Dashboard roles that came from TAK Portal and are gone there: no
	// account changes, so not a matter for the guard.
	s.endLostPortalRoles("no longer in the agency's admin group in TAK Portal, or the agency is no longer linked")
	s.endLostSSODispatch("the directory no longer has the person as an active user of the agency, or the agency is no longer linked")
	if hold {
		res.Result = "paused"
		res.Counts["held"] = len(guarded)
		if restarted {
			res.Counts["held"] = len(plan.changes)
		}
	}
	// What the guard counts is recorded as it is applied, so a pass stopped
	// half-way still counts what it did.
	entry := dirGuardEntry{At: d.clock().Format(time.RFC3339), Synced: plan.synced, Approved: approved}
	defer func() {
		if entry.Changes+entry.Deletes == 0 {
			return
		}
		func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.state.Guard = append(d.state.Guard, entry)
		}()
	}()
	for _, c := range dirOrdered(plan.changes) {
		if hold && (restarted || c.guarded()) {
			continue
		}
		if ctx.Err() != nil {
			return errors.New("stopped: the server is shutting down")
		}
		done, why, err := s.dirSyncApply(ctx, c)
		if err != nil {
			return fmt.Errorf("%s %s [%s]: %v (the pass stopped here; the changes before it are in effect)", c.Kind, c.Username, c.Agency, err)
		}
		if !done {
			res.Counts["skipped"]++
			if strings.HasPrefix(why, "over the limit") || strings.Contains(why, "user limit") {
				res.Counts["over_limit"]++
			}
			if strings.HasPrefix(why, dirLocalNameReason) {
				res.Counts["local_name"]++
			}
			if len(*skipped) < dirSyncMaxListed {
				e := dirSkip{Kind: "skipped", Username: c.Username, Agency: c.Agency, Reason: why}
				if c.du != nil {
					e.Username, e.Name, e.Agency = c.du.Username, c.du.Name, c.du.AgencyName
				}
				*skipped = append(*skipped, e)
			}
			continue
		}
		if c.guarded() {
			if c.Kind == "delete" {
				entry.Deletes++
			} else {
				entry.Changes++
			}
		}
		res.Counts[map[string]string{"create": "created", "relink": "relinked", "rename": "renamed", "move": "moved", "name": "names",
			"enable": "enabled", "disable": "disabled", "delete": "deleted", "agency_name": "agency_names"}[c.Kind]]++
	}
	return nil
}

// dirOrdered: relinks, creations, agency names, renames, moves, names,
// enables, then disables and deletes.
func dirOrdered(in []dirChange) []dirChange {
	rank := map[string]int{"relink": 0, "create": 1, "agency_name": 2, "rename": 3, "move": 4, "name": 5, "enable": 6, "disable": 7, "delete": 8}
	out := append([]dirChange(nil), in...)
	sort.SliceStable(out, func(i, j int) bool { return rank[out[i].Kind] < rank[out[j].Kind] })
	return out
}

func dirPlanHash(changes []dirChange) string {
	lines := make([]string, 0, len(changes))
	for _, c := range changes {
		lines = append(lines, strings.Join([]string{c.Kind, c.Ext, c.Agency, c.Username, c.NewAgency, c.NewUsername, c.Name}, "\x1f"))
	}
	sort.Strings(lines)
	h := sha256.Sum256([]byte(strings.Join(lines, "\x1e")))
	return hex.EncodeToString(h[:16])
}

// dirAgencyValues: what the in-scope users of one directory agency say
// about it. A value is taken only when every one of them carries the same
// (agree stays true); one user cannot rename an agency.
type dirAgencyValues struct {
	n                                int
	name, abbr, token, color         string
	nameOK, abbrOK, tokenOK, colorOK bool
}

func (v *dirAgencyValues) add(du *dirUser) {
	if v.n == 0 {
		v.name, v.abbr, v.token, v.color = du.AgencyName, du.AgencyAbbr, du.AgencyToken, du.AgencyColor
		v.nameOK, v.abbrOK, v.tokenOK, v.colorOK = true, true, true, true
	} else {
		v.nameOK = v.nameOK && v.name == du.AgencyName
		v.abbrOK = v.abbrOK && v.abbr == du.AgencyAbbr
		v.tokenOK = v.tokenOK && v.token == du.AgencyToken
		v.colorOK = v.colorOK && v.color == du.AgencyColor
	}
	v.n++
}

// dirFirstLoad: the agency was approved or linked within the last day: its
// first load is not held back by the cap on new accounts per pass.
func dirFirstLoad(r *dirAgencyRec, now time.Time) bool {
	if r == nil {
		return false
	}
	t, err := time.Parse(time.RFC3339, r.DecidedAt)
	return err == nil && now.Sub(t) < dirSyncFirstLoad
}

// dirSyncPlan works out what the pass would change, from the directory's
// users and the accounts now. Nothing is changed here except the sync's own
// bookkeeping (agencies seen, user records, pending moves).
func (s *Server) dirSyncPlan(cfg *DirectorySyncConfig, users []dirUser) (*dirPlan, error) {
	d := &s.dsync
	now := d.clock()
	nowS := now.Format(time.RFC3339)
	p := &dirPlan{counts: map[string]int{}, outOfScope: map[string]int{}, newlyMissing: map[string]string{}}

	s.mu.RLock()
	defer s.mu.RUnlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.Moves == nil {
		d.state.Moves = map[string]*dirPendingMove{}
	}

	// The accounts the sync owns: its source AND the account's own
	// directory_managed mark (never the state file: an account keeps being
	// the sync's when the file is lost). An account linked by hand (source
	// "sso", or the sync's source without the mark) is never the sync's: it
	// is never disabled, deleted, renamed or moved.
	synced := map[string]*syncedAccount{}
	handLinked := map[string]*UserAccount{} // external ID -> account linked by hand
	perAgency := map[string]int{}
	for k, u := range s.users {
		switch {
		case dirManaged(u):
			synced[u.ExternalID] = &syncedAccount{key: k, agency: u.AgencyID, username: u.Username, name: u.Name, role: u.Role,
				disabled: u.Disabled, dashboard: s.hasDashboardRoleLocked(u)}
			perAgency[u.AgencyID]++
		case u.ExternalID != "" && (u.ExternalSource == handLinkSource || u.ExternalSource == dirSyncUserSource):
			handLinked[u.ExternalID] = u
		}
	}
	p.synced = len(synced)
	d.handLinks = nil
	if d.state.Restarted != "" && len(synced) == 0 {
		// Started again with no account the directory manages (a new
		// server): nothing was lost, nothing to confirm.
		d.state.Restarted = ""
		if d.state.Paused != nil && d.state.Paused.Reason == "restarted" {
			d.state.Paused, d.state.ApprovedHash, d.state.ApprovedBy = nil, "", ""
		}
	}

	// Agencies seen: what all their in-scope users agree on.
	values := map[string]*dirAgencyValues{}
	for i := range users {
		du := &users[i]
		if du.OutOfScope != "" {
			continue
		}
		v := values[du.AgencyID]
		if v == nil {
			v = &dirAgencyValues{}
			values[du.AgencyID] = v
		}
		v.add(du)
	}
	pendingN := 0
	for _, r := range d.state.Agencies {
		if r.State == "pending" {
			pendingN++
		}
	}
	ids := make([]string, 0, len(values))
	for id := range values {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	tooMany := map[string]bool{}
	var newAgencies []string
	for _, id := range ids {
		v := values[id]
		r := d.state.Agencies[id]
		if r == nil && s.agencyByExternalIDLocked(dirSyncAgencySource, id) != nil {
			// Linked here already (its MeshRelay agency carries its
			// agency_id), but not in the state: the state file was started
			// again. The link is found again, not asked for again.
			r = &dirAgencyRec{AgencyID: id, State: "linked", FirstSeen: nowS, DecidedBy: dirSyncActor, DecidedAt: nowS}
			d.state.Agencies[id] = r
		}
		if r == nil {
			if pendingN >= dirSyncMaxPendingAgencies {
				tooMany[id] = true
				continue
			}
			r = &dirAgencyRec{AgencyID: id, State: "pending", FirstSeen: nowS}
			d.state.Agencies[id] = r
			pendingN++
			newAgencies = append(newAgencies, id)
		}
		if v.nameOK && v.name != "" && validateDisplayName("agency name", v.name) == nil {
			r.Name = v.name
		}
		if v.abbrOK && v.abbr != "" && validFreeText(v.abbr, dirSyncMaxAgencyAbbr) {
			r.Abbr = v.abbr
		}
		if v.tokenOK && v.token != "" && validFreeText(v.token, dirSyncMaxAgencyTok) {
			r.Token = v.token
		}
		if v.colorOK && v.color != "" && validFreeText(v.color, dirSyncMaxColor) {
			r.Color = v.color
		}
		r.LastSeen = nowS
	}
	if len(newAgencies) > 0 {
		log.Printf("Directory sync: %d new agencies wait for a super admin's approval (Directory sync page)", len(newAgencies))
	}
	if len(tooMany) > 0 {
		p.counts["agencies_not_recorded"] = len(tooMany)
		log.Printf("Directory sync: %d more agencies were not recorded: %d wait for a decision already (decide on those first)",
			len(tooMany), dirSyncMaxPendingAgencies)
	}
	linked := map[string]string{} // portal agency_id -> MeshRelay agency
	linkedRec := map[string]*dirAgencyRec{}
	for id, r := range d.state.Agencies {
		r.Users = 0
		if v := values[id]; v != nil {
			r.Users = v.n
		}
		a := s.agencyByExternalIDLocked(dirSyncAgencySource, id)
		switch {
		case a != nil:
			if r.State != "linked" {
				r.State, r.DecidedAt = "linked", nowS
			}
			linked[id] = a.ID
			linkedRec[a.ID] = r
			if r.FollowName && r.Name != "" && a.Name != r.Name && validateDisplayName("agency name", r.Name) == nil {
				p.changes = append(p.changes, dirChange{Kind: "agency_name", Agency: a.ID, Name: r.Name, Why: a.Name})
			}
		case r.State == "linked":
			// Its MeshRelay agency was deleted or unlinked: ask again.
			r.State = "pending"
		case r.State == "pending" && values[id] == nil:
			// Not seen for a month and never decided on: dropped.
			last, err := time.Parse(time.RFC3339, r.LastSeen)
			if err != nil {
				last, err = time.Parse(time.RFC3339, r.FirstSeen)
			}
			if err != nil || now.Sub(last) > dirSyncPendingPrune {
				delete(d.state.Agencies, id)
			}
		}
	}

	seen := map[string]bool{}
	outOfScope := map[string]string{}  // synced ext -> why it is out of scope now
	ignoredMove := map[string]string{} // synced ext -> moved to an ignored agency
	inactive := map[string]bool{}      // synced ext -> is_active false in the directory
	created := map[string]int{}        // MeshRelay agency -> creations planned
	for i := range users {
		du := &users[i]
		ext := du.ExtID
		acct := synced[ext]
		if acct == nil && du.PK != "" && synced["pk:"+du.PK] != nil {
			ext = "pk:" + du.PK
			acct = synced[ext]
		}
		if du.OutOfScope != "" {
			p.outOfScope[du.OutOfScope]++
			p.skip("out_of_scope", du, du.AgencyName, du.OutOfScopeWhy)
			if acct != nil {
				// A synced account out of scope now: disabled and deleted
				// like a missing one (below), so not marked seen.
				outOfScope[ext] = du.OutOfScopeWhy
				if du.OutOfScope != "bad_record" && !du.Active {
					inactive[ext] = true
				}
				continue
			}
			seen[du.ExtID] = true
			continue
		}
		target := linked[du.AgencyID]
		ar := d.state.Agencies[du.AgencyID]
		if acct != nil && target == "" && ar != nil && ar.State == "ignored" {
			// Moved in the directory to an agency this server ignores: out
			// of scope (disabled, deleted after the delete period), so not
			// marked seen.
			ignoredMove[ext] = "moved to an agency this server ignores"
			if !du.Active {
				inactive[ext] = true
			}
			if !acct.dashboard { // a dashboard account is listed below
				p.skip("out_of_scope", du, du.AgencyName, "moved to an agency this server ignores ("+dirAgencyLabel(ar)+"): disabled here, and deleted after the delete period")
			}
			continue
		}
		seen[du.ExtID] = true
		if du.PK != "" {
			seen["pk:"+du.PK] = true
		}
		if target != "" {
			p.inScope++
		}
		if acct == nil {
			// Linked by hand to an account here: never adopted silently.
			var hl *UserAccount
			for _, k := range []string{du.ExtID, du.UUID, du.UID} {
				if k != "" && handLinked[k] != nil {
					hl = handLinked[k]
					break
				}
			}
			if hl != nil {
				p.counts["hand_linked"]++
				p.skip("skipped", du, du.AgencyName, fmt.Sprintf("already linked by hand to %s [%s] (external ID %s): the sync leaves that account alone; "+
					"a super admin can let the directory manage it (Directory sync page)", hl.Username, hl.AgencyID, hl.ExternalSource))
				if len(d.handLinks) < dirSyncMaxListed {
					d.handLinks = append(d.handLinks, dirHandLink{Ext: du.ExtID, DirUsername: du.Username, DirName: du.Name, DirAgency: du.AgencyName,
						Agency: hl.AgencyID, Username: hl.Username, Source: hl.ExternalSource, ID: hl.ExternalID,
						ids: []string{du.ExtID, du.UUID, du.UID}, uuid: du.UUID, uid: du.UID})
				}
				continue
			}
		}
		if acct != nil && ext != du.ExtID {
			// Linked by pk by an older directory without uuids: keep it.
			p.changes = append(p.changes, dirChange{Kind: "relink", Ext: ext, Agency: acct.agency, Username: acct.username, NewExt: du.ExtID, du: du})
		}
		if acct == nil {
			if target == "" {
				why := "its agency " + dirAgencyLabel(ar) + " waits for a super admin's approval"
				switch {
				case tooMany[du.AgencyID]:
					why = fmt.Sprintf("its agency was not recorded: %d agencies wait for a decision already", dirSyncMaxPendingAgencies)
				case ar != nil && ar.State == "ignored":
					why = "its agency " + dirAgencyLabel(ar) + " is ignored"
				}
				p.skip("waiting", du, du.AgencyName, why)
				continue
			}
			created[target]++
			if limit := max(dirSyncCreateMin, (perAgency[target]*dirSyncCreatePercent+99)/100); created[target] > limit && !dirFirstLoad(linkedRec[target], now) {
				p.counts["create_deferred"]++
				p.skip("waiting", du, du.AgencyName, fmt.Sprintf("a new account: waits for the next pass (at most %d new accounts in agency %s per pass)", limit, target))
				continue
			}
			// The account carries the directory_managed mark from the save
			// that creates it: it is the sync's even if the server stops
			// before its record is written.
			p.changes = append(p.changes, dirChange{Kind: "create", Ext: du.ExtID, Agency: target, Username: du.Username,
				NewAgency: target, NewUsername: du.Username, Name: du.Name, du: du})
			continue
		}
		// A synced account.
		known := d.state.Users[ext] != nil
		rec := dirRecFor(&d.state, ext, acct)
		if known && rec.Callsign != du.Callsign {
			// Shown on the Users page (read-only): the change is in the
			// activity log. The phone's callsign is not changed by it.
			s.activityLog.Add("user_updated", acct.username, fmt.Sprintf("Radio callsign in the directory changed from %s to %s by %s (the callsign the phone uses is not changed)",
				dirQuoteOrNone(rec.Callsign), dirQuoteOrNone(du.Callsign), dirSyncActor), acct.agency)
		}
		rec.UUID, rec.UID, rec.PK, rec.Username, rec.Callsign, rec.AgencyID = du.UUID, du.UID, du.PK, du.Username, du.Callsign, du.AgencyID
		rec.Name = du.Name
		if rec.MissingSince != "" {
			rec.MissingSince = ""
		}
		pm := d.state.Moves[ext]
		if pm != nil && (target == "" || target == acct.agency || pm.ToPortal != du.AgencyID || pm.To != target || pm.From != acct.agency) {
			// The directory changed its mind (or the move was made): the
			// decision is for that move only.
			delete(d.state.Moves, ext)
			pm = nil
		}
		if target != "" {
			rec.PendingSince = ""
		}
		renameHere := acct.username != du.Username
		holdEnable := false
		switch {
		case target == "":
			// Its agency in the directory waits for a super admin (or was not
			// recorded): the account stays as it is, and the sync neither
			// renames nor enables it; after dirSyncPendingDisable it is
			// disabled.
			renameHere, holdEnable = false, true
			if rec.PendingSince == "" {
				rec.PendingSince = nowS
			}
			since, err := time.Parse(time.RFC3339, rec.PendingSince)
			if err != nil {
				since, rec.PendingSince = now, nowS
			}
			deadline := since.Add(dirSyncPendingDisable)
			label := "agency " + dirAgencyLabel(ar)
			if ar == nil {
				label = "an agency that was not recorded (too many wait for a decision)"
			}
			p.counts["pending_agency"]++
			switch {
			case now.Before(deadline):
				p.skip("waiting", du, du.AgencyName, fmt.Sprintf("moved in the directory to %s, which waits for a super admin's decision: the account stays in %s as it is; "+
					"it is disabled if that agency still waits on %s", label, acct.agency, deadline.Format("2006-01-02")))
			case acct.dashboard:
				p.skip("skipped", du, du.AgencyName, fmt.Sprintf("moved in the directory to %s, which has waited for a super admin's decision since %s, but has the %s role (a dashboard login): "+
					"the sync does not disable it; do it on the Users page", label, since.Format("2006-01-02"), acct.roleName()))
			default:
				p.skip("waiting", du, du.AgencyName, fmt.Sprintf("moved in the directory to %s, which has waited for a super admin's decision since %s: disabled here until it is decided",
					label, since.Format("2006-01-02")))
				if du.Active && acct.disabled == nil {
					p.changes = append(p.changes, dirChange{Kind: "disable", Ext: ext, Agency: acct.agency, Username: acct.username,
						Why: "its new agency in the directory has waited for a decision since " + since.Format("2006-01-02"), du: du})
				}
			}
		case acct.agency != target:
			if acct.dashboard {
				p.skip("skipped", du, du.AgencyName, fmt.Sprintf("has the %s role (a dashboard login): the sync does not move it; do it on the Users page", acct.roleName()))
				renameHere = false
				break
			}
			if pm == nil {
				pm = &dirPendingMove{Ext: ext, From: acct.agency, To: target, ToPortal: du.AgencyID, Since: nowS, State: "pending"}
				d.state.Moves[ext] = pm
				log.Printf("Directory sync: %q [%s] is in agency %q in the directory: the move waits for a super admin's approval", acct.username, acct.agency, target)
			}
			pm.Username, pm.NewUsername, pm.ToName = acct.username, du.Username, du.AgencyName
			if pm.State == "approved" && pm.ApprovedUsername != du.Username {
				// Approved under another directory username: asked again.
				log.Printf("Directory sync: the approved move of %q [%q] to agency %q waits for approval again: its directory username is now %q (approved as %q)",
					acct.username, acct.agency, target, du.Username, pm.ApprovedUsername)
				pm.State, pm.DecidedBy, pm.DecidedAt, pm.ApprovedUsername = "pending", "", "", ""
				pm.Since = nowS
			}
			switch pm.State {
			case "approved":
				p.changes = append(p.changes, dirChange{Kind: "move", Ext: ext, Agency: acct.agency, Username: acct.username,
					NewAgency: target, NewUsername: du.Username, du: du})
				renameHere = false
			case "refused":
				p.skip("skipped", du, du.AgencyName, fmt.Sprintf("the move to agency %s was refused by %s: it stays in %s until its agency changes in the directory again",
					target, pm.DecidedBy, acct.agency))
			default:
				p.counts["moves_pending"]++
				p.skip("waiting", du, du.AgencyName, fmt.Sprintf("moved to agency %s in the directory: the move waits for a super admin's approval (Directory sync page); it stays in %s",
					target, acct.agency))
			}
		}
		if renameHere {
			if acct.dashboard {
				p.skip("skipped", du, du.AgencyName, fmt.Sprintf("has the %s role (a dashboard login): the sync does not rename it; do it on the Users page", acct.roleName()))
			} else {
				p.changes = append(p.changes, dirChange{Kind: "rename", Ext: ext, Agency: acct.agency, Username: acct.username,
					NewAgency: acct.agency, NewUsername: du.Username, du: du})
			}
		}
		if du.Name != acct.name && validateDisplayName("name", du.Name) == nil {
			p.changes = append(p.changes, dirChange{Kind: "name", Ext: ext, Agency: acct.agency, Username: acct.username, Name: du.Name, du: du})
		}
		switch {
		case !du.Active && acct.disabled == nil:
			if acct.dashboard {
				p.roleHeld++
				p.skip("skipped", du, du.AgencyName, fmt.Sprintf("disabled in the directory, but has the %s role (a dashboard login): the sync does not disable it; do it on the Users page",
					acct.roleName()))
				break
			}
			p.changes = append(p.changes, dirChange{Kind: "disable", Ext: ext, Agency: acct.agency, Username: acct.username,
				Why: "disabled in the directory", du: du})
		case du.Active && !holdEnable && dirDisabledBySync(acct.disabled, rec):
			p.changes = append(p.changes, dirChange{Kind: "enable", Ext: ext, Agency: acct.agency, Username: acct.username, du: du})
		}
		if !dirDisabledBySync(acct.disabled, rec) {
			// The sync's disable is gone (an admin enabled the account, or
			// disabled it again in its own name): never the sync's to undo.
			rec.DisabledAt = ""
		}
	}

	// Synced accounts the directory no longer lists, or lists out of scope.
	deleteAfter := cfg.deleteAfterDays()
	var gone []string
	for ext := range synced {
		gone = append(gone, ext)
	}
	sort.Strings(gone)
	for _, ext := range gone {
		acct := synced[ext]
		if seen[ext] {
			continue
		}
		why := "missing from the directory"
		if w, ok := outOfScope[ext]; ok {
			why = "out of scope in the directory: " + w
			p.counts["out_of_scope_synced"]++
		} else if w, ok := ignoredMove[ext]; ok {
			why = w
			p.counts["out_of_scope_synced"]++
		}
		disableWhy := why
		if inactive[ext] {
			disableWhy = "disabled in the directory"
		}
		rec := dirRecFor(&d.state, ext, acct)
		delete(d.state.Moves, ext)
		rec.PendingSince = ""
		since := rec.MissingSince
		if since == "" {
			since = nowS
			p.newlyMissing[ext] = nowS
			p.counts["missing_new"]++
		}
		p.counts["missing"]++
		if acct.dashboard {
			if acct.disabled == nil {
				p.roleHeld++
			}
			p.skip("skipped", &dirUser{Username: acct.username}, acct.agency, fmt.Sprintf("%s, but has the %s role (a dashboard login): the sync does not disable or delete it; do it on the Users page",
				why, acct.roleName()))
			continue
		}
		if acct.disabled == nil {
			p.changes = append(p.changes, dirChange{Kind: "disable", Ext: ext, Agency: acct.agency, Username: acct.username, Why: disableWhy})
		}
		t, _ := time.Parse(time.RFC3339, since)
		if deleteAfter > 0 && !t.IsZero() && now.Sub(t) >= time.Duration(deleteAfter)*24*time.Hour {
			p.changes = append(p.changes, dirChange{Kind: "delete", Ext: ext, Agency: acct.agency, Username: acct.username,
				Why: fmt.Sprintf("%s since %s", why, t.Format("2006-01-02"))})
		}
	}
	// Records of accounts that no longer exist (or are no longer the
	// sync's) are dropped, and so are the moves of accounts gone.
	for ext := range d.state.Users {
		if synced[ext] == nil {
			delete(d.state.Users, ext)
		}
	}
	for ext := range d.state.Moves {
		if synced[ext] == nil {
			delete(d.state.Moves, ext)
		}
	}
	d.reindexLocked()
	return p, nil
}

func dirAgencyLabel(r *dirAgencyRec) string {
	if r == nil {
		return "(unknown)"
	}
	if r.Name != "" {
		return fmt.Sprintf("%q", r.Name)
	}
	return r.AgencyID
}

// dirRecFor: the record of a synced account, made again when the state has
// none (the state file was started again): the account's own disabled
// record in the sync's name is the evidence that the sync disabled it.
func dirRecFor(st *dirSyncState, ext string, acct *syncedAccount) *dirUserRec {
	if r := st.Users[ext]; r != nil {
		return r
	}
	r := &dirUserRec{Username: acct.username}
	if dirDisabledInSyncName(acct.disabled) {
		r.DisabledAt = acct.disabled.At
	}
	st.Users[ext] = r
	return r
}

// dirDisabledInSyncName: the disabled record names the sync (no admin can
// use that name: it is reserved).
func dirDisabledInSyncName(dis *AccountDisabled) bool {
	return dis != nil && dis.By == dirSyncActor && dis.ByAgency == ""
}

// dirDisabledBySync: the account's disabled record is the one the sync wrote.
func dirDisabledBySync(dis *AccountDisabled, rec *dirUserRec) bool {
	return dis != nil && rec != nil && rec.DisabledAt != "" && dis.At == rec.DisabledAt && dis.By == dirSyncActor && dis.ByAgency == ""
}

// --- applying a change ------------------------------------------------------------

// dirSyncCtxKey marks a request the sync makes to the server's own handlers:
// it carries the sync's session. Only code in this process can set it.
type dirSyncCtxKey struct{}

// internalSession returns the session of a request the sync made to the
// server's own handlers, or nil (web.go getSession asks first).
func internalSession(r *http.Request) *WebSession {
	if r == nil {
		return nil
	}
	if sess, ok := r.Context().Value(dirSyncCtxKey{}).(*WebSession); ok {
		return sess
	}
	return nil
}

// dirSyncExpectKey carries, on a request the sync makes, the external ID
// the target account must still have: the handler checks it under the
// server lock, with the change (directoryEditRefusalLocked).
type dirSyncExpectKey struct{}

func dirSyncExpectedExt(r *http.Request) string {
	if r == nil {
		return ""
	}
	ext, _ := r.Context().Value(dirSyncExpectKey{}).(string)
	return ext
}

// dirSyncSourced: the account carries the sync's external ID source. That
// alone does not make it the sync's (dirManaged): a super admin may have
// set it by hand.
func dirSyncSourced(u *UserAccount) bool {
	return u != nil && u.ExternalSource == dirSyncUserSource && u.ExternalID != ""
}

// dirManaged: the sync owns the account: it carries the sync's source and
// the directory_managed mark, both written in the save that made it the
// sync's (the sync created it, or a super admin handed it over). The sync's
// state file is not asked: losing it changes no account's owner.
func dirManaged(u *UserAccount) bool {
	return dirSyncSourced(u) && u.DirectoryManaged
}

// dirOwnership: whether the directory sync owns the account (its login name,
// agency, deletion, password and role are the directory's). May be called
// with or without s.mu held (the caller found u under it).
func (s *Server) dirOwnership(u *UserAccount) bool {
	return dirManaged(u)
}

// dirSyncHasRecord: the sync keeps a record for external ID ext (of its own
// source). err: its state cannot be read.
func (s *Server) dirSyncHasRecord(ext string) (has bool, err error) {
	s.dirSyncLocked(func(d *directorySync) {
		if err = s.dirSyncLoadLocked(); err == nil {
			has = d.state.Users[ext] != nil
		}
	})
	return has, err
}

// httpRefusal is an error a handler answers with its own code and text.
type httpRefusal struct {
	code int
	msg  string
}

func (e *httpRefusal) Error() string { return e.msg }

// directoryOwnedMessage: why an admin may not do what (on the Users page)
// to an account the directory owns.
func directoryOwnedMessage(what string) string {
	if what == "given a password" {
		return "This account is managed by the directory and has no password: its phones sign in with the device key from a one-time QR code (QR Code button). " +
			"To give it a password, a super admin first clears its external ID (Edit), which makes it a local account."
	}
	return "This account is managed by the directory (TAK Portal through Authentik): it cannot be " + what +
		". Change it in TAK Portal and the sync follows. To manage it here instead, a super admin clears its external ID (Edit)."
}

// directoryEditRefusalLocked is the one check of the Users page routes that
// rename, move, delete or set the password of an account (handleUpdateUser,
// handleDeleteUser, handleUpdatePassword), made under s.mu with the change:
//
//   - a request of an admin: refused (409) when the directory owns the
//     account and the request does what (a rename, a move, a delete, a
//     password; "" = nothing the directory owns);
//   - a request of the sync itself: refused unless the account is still the
//     one it read (same external ID) and has no dashboard role.
//
// Returns nil when allowed. Caller holds s.mu.
func (s *Server) directoryEditRefusalLocked(r *http.Request, u *UserAccount, what string) *httpRefusal {
	if internalSession(r) != nil {
		exp := dirSyncExpectedExt(r)
		if exp == "" {
			return nil
		}
		if !dirManaged(u) || u.ExternalID != exp {
			return &httpRefusal{http.StatusConflict, "the account changed since the directory was read"}
		}
		if s.hasDashboardRoleLocked(u) {
			return &httpRefusal{http.StatusConflict, "the account has a dashboard role now: the sync leaves it to the admins"}
		}
		return nil
	}
	if what == "" || !s.dirOwnership(u) {
		return nil
	}
	return &httpRefusal{http.StatusConflict, directoryOwnedMessage(what)}
}

// dirSyncCall runs a dashboard handler as the sync: the same checks, saves,
// session endings and activity log entries as an admin's edit, with
// "directory sync" as the actor. expectExt (when set): the account the
// handler changes must still be linked to it (checked under the lock).
func (s *Server) dirSyncCall(ctx context.Context, h http.HandlerFunc, method, path string, query url.Values, vars map[string]string, body interface{}, expectExt string) (int, string) {
	var rdr io.Reader = http.NoBody
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	u := &url.URL{Path: path, RawQuery: query.Encode()}
	sess := &WebSession{Username: dirSyncActor, Role: "super_admin"}
	ctx = context.WithValue(ctx, dirSyncCtxKey{}, sess)
	if expectExt != "" {
		ctx = context.WithValue(ctx, dirSyncExpectKey{}, expectExt)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rdr)
	if err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	req = mux.SetURLVars(req, vars)
	rec := httptest.NewRecorder()
	h(rec, req)
	var out struct {
		Error string `json:"error"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.Error
}

// dirSyncState runs fn under d.mu (panic-safe).
func (s *Server) dirSyncLocked(fn func(d *directorySync)) {
	d := &s.dsync
	d.mu.Lock()
	defer d.mu.Unlock()
	fn(d)
}

// dirSyncDisableRefusalLocked is SetAccountDisabled's check for the
// directory sync, under s.mu with the change:
//
//   - an admin may not enable an account the sync disabled (the directory
//     deactivated or dropped the person): it is enabled in TAK Portal, or a
//     super admin first clears its external ID;
//   - the sync's own request (req.syncExt) applies only to the account it
//     read, never disables one with a dashboard role, and enables only its
//     own disable.
//
// Caller holds s.mu (d.mu is taken inside: it is a leaf lock).
func (s *Server) dirSyncDisableRefusalLocked(req disableRequest, u *UserAccount, disable bool) error {
	if req.syncExt == "" {
		// The account's own disabled record says whether the sync disabled
		// it (the name "directory sync" is reserved): that holds without
		// the sync's state file too.
		if disable || !dirManaged(u) || !dirDisabledInSyncName(u.Disabled) {
			return nil
		}
		var loadErr error
		s.dirSyncLocked(func(d *directorySync) { loadErr = s.dirSyncLoadLocked() })
		if loadErr != nil {
			// The sync cannot check whether the directory still has the
			// person deactivated: a super admin may enable the account (the
			// way out while the file is broken), an agency admin may not.
			if req.callerSuper {
				return nil
			}
			return &httpRefusal{http.StatusConflict, "This account was disabled in the name of the directory sync, and the sync's state file (directory_sync.json) " +
				"cannot be read now, so it cannot be checked whether the directory still has the person deactivated or removed. " +
				"A super admin can enable it, or fix the file (Directory sync page)."}
		}
		return &httpRefusal{http.StatusConflict, "This account was disabled by the directory sync: the directory (TAK Portal) deactivated the person, removed them " +
			"or no longer lists them for a MeshRelay agency. Enable the person in TAK Portal and the sync enables the account here. " +
			"To manage it here instead, a super admin first clears its external ID (Edit)."}
	}
	switch {
	case !dirManaged(u) || u.ExternalID != req.syncExt:
		return &httpRefusal{http.StatusConflict, "the account changed since the directory was read"}
	case disable && s.hasDashboardRoleLocked(u):
		return &httpRefusal{http.StatusConflict, "the account has a dashboard role now: the sync does not disable it"}
	case !disable && !dirDisabledBySync(u.Disabled, req.syncRec):
		return &httpRefusal{http.StatusConflict, "disabled by an admin, not by the sync: left disabled"}
	}
	return nil
}

// dirSyncRelink links the account from external ID c.Ext to c.NewExt,
// checked and changed under s.mu: still the synced account of c.Ext, and
// c.NewExt not linked to another. The account keeps its directory_managed
// mark (same save). Its record is moved so that a stop at any point leaves
// it on disk under the identifier the account has: first a copy under the
// new one (both kept), then the account, then the old one is dropped.
func (s *Server) dirSyncRelink(c dirChange) (bool, string, error) {
	if err := validateExternalRef(dirSyncUserSource, c.NewExt); err != nil {
		return false, "its directory identifier cannot be stored: " + err.Error(), nil
	}
	var save func() error
	copied := false
	s.dirSyncLocked(func(d *directorySync) {
		if r := d.state.Users[c.Ext]; r != nil && d.state.Users[c.NewExt] == nil {
			cp := *r
			d.state.Users[c.NewExt] = &cp
			copied = true
			save = s.dirSyncSnapshotLocked()
		}
	})
	dropCopy := func() {
		if copied {
			s.dirSyncLocked(func(d *directorySync) { delete(d.state.Users, c.NewExt) })
		}
	}
	if save != nil {
		if err := save(); err != nil {
			dropCopy()
			return false, "", fmt.Errorf("the sync's own state could not be saved: %v", err)
		}
	}
	s.mu.Lock()
	u := s.users[userKey(c.Agency, c.Username)]
	switch {
	case !dirManaged(u) || u.ExternalID != c.Ext:
		s.mu.Unlock()
		dropCopy()
		return false, "the account changed since the directory was read", nil
	case s.userByExternalIDLocked(dirSyncUserSource, c.NewExt) != nil:
		s.mu.Unlock()
		dropCopy()
		return false, dirSyncUserSource + "/" + c.NewExt + " is already linked to another account", nil
	}
	dispatch := u.SSODispatch
	if ssoDispatchOf(u) != nil { // the same person under the new identifier
		g := *dispatch
		g.Ext = c.NewExt
		u.SSODispatch = &g
	}
	u.ExternalID = c.NewExt
	if err := s.saveUsers(); err != nil {
		u.ExternalID, u.SSODispatch = c.Ext, dispatch
		s.mu.Unlock()
		dropCopy()
		return false, "", err
	}
	s.mu.Unlock()
	s.activityLog.Add("user_external_id", c.Username, "External ID set to "+dirSyncUserSource+"/"+c.NewExt+" by "+dirSyncActor, c.Agency)
	save = nil
	s.dirSyncLocked(func(d *directorySync) {
		if r := d.state.Users[c.Ext]; r != nil {
			if d.state.Users[c.NewExt] == nil {
				d.state.Users[c.NewExt] = r
			}
			delete(d.state.Users, c.Ext)
		}
		if m := d.state.Moves[c.Ext]; m != nil {
			m.Ext = c.NewExt
			d.state.Moves[c.NewExt] = m
			delete(d.state.Moves, c.Ext)
		}
		d.reindexLocked()
		save = s.dirSyncSnapshotLocked()
	})
	if err := save(); err != nil {
		return false, "", fmt.Errorf("relinked, but the sync's own state could not be saved: %v", err)
	}
	return true, "", nil
}

// dirSyncApply makes one change. done=false with why: skipped (listed);
// err: the pass stops (a save failed).
func (s *Server) dirSyncApply(ctx context.Context, c dirChange) (done bool, why string, err error) {
	switch c.Kind {
	case "create":
		return s.dirSyncCreate(c)
	case "relink":
		return s.dirSyncRelink(c)
	case "agency_name":
		return s.dirSyncRenameAgency(ctx, c.Agency, c.Name)
	case "rename", "move":
		if why := s.dirSyncNameRefusal(c.NewAgency, c.NewUsername, !strings.EqualFold(c.NewUsername, c.Username) || c.NewAgency != c.Agency); why != "" {
			return false, why, nil
		}
		body := map[string]string{}
		if c.NewUsername != c.Username {
			body["new_username"] = c.NewUsername
		}
		if c.NewAgency != c.Agency {
			body["new_agency_id"] = c.NewAgency
		}
		code, msg := s.dirSyncCall(ctx, s.handleUpdateUser, http.MethodPut, "/api/users/"+c.Username,
			url.Values{"agency": {c.Agency}}, map[string]string{"username": c.Username}, body, c.Ext)
		switch {
		case code == http.StatusOK:
			if c.Kind == "move" {
				s.dirSyncLocked(func(d *directorySync) { delete(d.state.Moves, c.Ext) })
				s.activityLog.Add("directory_sync_moved", c.NewUsername, fmt.Sprintf("Moved from agency %s to %s by %s (approved on the Directory sync page)",
					c.Agency, c.NewAgency, dirSyncActor), c.NewAgency)
			}
			s.logEvery("dsync:"+c.Kind, "Directory sync: %s %q [%s] -> %q [%s]", c.Kind, c.Username, c.Agency, c.NewUsername, c.NewAgency)
			return true, "", nil
		case code >= 500:
			return false, "", errors.New(msg)
		default:
			return false, fmt.Sprintf("%s to %s [%s] refused: %s", c.Kind, c.NewUsername, c.NewAgency, msg), nil
		}
	case "name":
		s.mu.Lock()
		u := s.users[userKey(c.Agency, c.Username)]
		if !dirManaged(u) || u.ExternalID != c.Ext {
			s.mu.Unlock()
			return false, "the account changed since the directory was read", nil
		}
		old := u.Name
		u.Name = c.Name
		if err := s.saveUsers(); err != nil {
			u.Name = old
			s.mu.Unlock()
			return false, "", err
		}
		s.mu.Unlock()
		s.activityLog.Add("user_updated", c.Username, "Display name set from the directory by "+dirSyncActor, c.Agency)
		return true, "", nil
	case "disable", "enable":
		disable := c.Kind == "disable"
		// Checked again under the server lock, with the change: still the
		// synced account, no dashboard role (disable), and for an enable
		// still the sync's own disable.
		var rec dirUserRec
		s.dirSyncLocked(func(d *directorySync) {
			if r := d.state.Users[c.Ext]; r != nil {
				rec = *r
			}
		})
		req := disableRequest{agencyID: c.Agency, username: c.Username, callerName: dirSyncActor, callerSuper: true,
			syncExt: c.Ext, syncRec: &rec}
		r, err := s.SetAccountDisabled(req, disable, map[bool]string{true: c.Why, false: ""}[disable])
		if err != nil {
			var hr *httpRefusal
			if errors.As(err, &hr) || errors.Is(err, errLastSuperAdmin) || errors.Is(err, errNotFound) || errors.Is(err, errDisableForbidden) ||
				errors.Is(err, errDisableSelf) || errors.Is(err, errInviterDisabled) {
				return false, err.Error(), nil
			}
			return false, "", err
		}
		s.mu.RLock()
		var at string
		if u := s.users[userKey(c.Agency, c.Username)]; u != nil && u.Disabled != nil {
			at = u.Disabled.At
		}
		s.mu.RUnlock()
		var save func() error
		s.dirSyncLocked(func(d *directorySync) {
			rec := d.state.Users[c.Ext]
			if rec == nil {
				rec = &dirUserRec{Username: c.Username}
				d.state.Users[c.Ext] = rec
			}
			if disable && !r.Already {
				rec.DisabledAt = at
				// On disk at once: without it the disable would not be the
				// sync's own after a restart (never enabled by it again).
				save = s.dirSyncSnapshotLocked()
			} else if !disable {
				rec.DisabledAt = ""
			}
		})
		if save != nil {
			if err := save(); err != nil {
				return false, "", fmt.Errorf("disabled, but the sync's own state could not be saved: %v", err)
			}
		}
		s.logEvery("dsync:"+c.Kind, "Directory sync: %sd %q [%s]%s", c.Kind, c.Username, c.Agency, dirWhySuffix(c.Why))
		return !r.Already, "already " + c.Kind + "d", nil
	case "delete":
		code, msg := s.dirSyncCall(ctx, s.handleDeleteUser, http.MethodDelete, "/api/users/"+c.Username,
			url.Values{"agency": {c.Agency}}, map[string]string{"username": c.Username}, nil, c.Ext)
		if code == http.StatusOK {
			s.dirSyncLocked(func(d *directorySync) {
				delete(d.state.Users, c.Ext)
				delete(d.state.Moves, c.Ext)
				d.reindexLocked()
			})
			s.logEvery("dsync:delete", "Directory sync: deleted %q [%s]%s", c.Username, c.Agency, dirWhySuffix(c.Why))
			return true, "", nil
		}
		s.mu.RLock()
		_, still := s.users[userKey(c.Agency, c.Username)]
		s.mu.RUnlock()
		if !still {
			// Removed in memory, but the file was not written.
			return false, "", errors.New(msg)
		}
		return false, "delete refused: " + msg, nil
	}
	return false, "unknown change " + c.Kind, nil
}

// dirSyncNameRefusal: why the sync may not give out agency/name, or "". The
// rules an agency admin's create or rename meets (the sync never uses a
// server admin's exceptions): a valid new login name, not reserved, and
// (when the name or agency changes, checkHold) not held in that agency.
func (s *Server) dirSyncNameRefusal(agency, name string, checkHold bool) string {
	if err := validateNewAccountName(name); err != nil {
		return "the directory's username cannot be a login name here: " + err.Error()
	}
	if reservedName(name) {
		return fmt.Sprintf("%q is reserved for the server and dispatch", name)
	}
	if checkHold {
		if e, ok := s.heldNameLike(agency, name); ok {
			return fmt.Sprintf("%q is held until %s (an admin account of that name was %s)", name, time.Unix(e.Until, 0).Format("2006-01-02"), e.Action)
		}
	}
	return ""
}

// dirSyncCreate makes a synced account: role user, no password (it cannot
// sign in by password; phones enrol with a one-time QR code), no dashboard
// login, linked to the directory user and marked as the directory's in the
// same save. Its record (bookkeeping) follows in memory and is saved with
// the pass.
func (s *Server) dirSyncCreate(c dirChange) (done bool, why string, err error) {
	du := c.du
	if why := s.dirSyncNameRefusal(c.NewAgency, c.NewUsername, true); why != "" {
		return false, why, nil
	}
	name := du.Name
	if validateDisplayName("name", name) != nil {
		name = ""
	}
	if err := validateExternalRef(dirSyncUserSource, c.Ext); err != nil {
		return false, "its directory identifier cannot be stored: " + err.Error(), nil
	}
	key := userKey(c.NewAgency, c.NewUsername)
	s.mu.Lock()
	agency := s.agencies[c.NewAgency]
	switch {
	case agency == nil:
		s.mu.Unlock()
		return false, "agency " + c.NewAgency + " no longer exists", nil
	case s.userByExternalIDLocked(dirSyncUserSource, c.Ext) != nil:
		s.mu.Unlock()
		return false, "already linked to an account", nil
	case s.userByExternalIDLocked(handLinkSource, du.UUID) != nil || s.userByExternalIDLocked(handLinkSource, du.UID) != nil ||
		s.userByExternalIDLocked(handLinkSource, c.Ext) != nil:
		s.mu.Unlock()
		return false, "already linked by hand to an account (external ID source " + handLinkSource + ")", nil
	case s.accountNameTakenLocked(c.NewAgency, c.NewUsername, ""):
		owner := s.users[findKeyFold(s.users, key)]
		s.mu.Unlock()
		if owner != nil && owner.ExternalSource == "" {
			return false, dirLocalNameReason + " in " + c.NewAgency + " (local accounts are never changed by the sync)", nil
		}
		return false, "the login name is taken in " + c.NewAgency + " (another account, a dashboard login or a former login name kept for enrolled phones)", nil
	}
	if err := s.checkAgencyRoomLocked(agency); err != nil {
		s.mu.Unlock()
		return false, "over the limit: " + err.Error(), nil
	}
	n := 0
	for _, u := range s.users {
		if u.ExternalSource == dirSyncUserSource {
			n++
		}
	}
	if n >= dirSyncMaxUsers {
		s.mu.Unlock()
		return false, fmt.Sprintf("over the limit: the sync keeps at most %d accounts", dirSyncMaxUsers), nil
	}
	// The directory_managed mark is in the same save as the account: it is
	// the sync's from the moment it exists.
	s.users[key] = &UserAccount{Username: c.NewUsername, Name: name, AgencyID: c.NewAgency, Role: "user",
		CreatedAt: time.Now().Format(time.RFC3339), ExternalSource: dirSyncUserSource, ExternalID: c.Ext, DirectoryManaged: true}
	if err := s.saveUsers(); err != nil {
		delete(s.users, key)
		s.mu.Unlock()
		return false, "", err
	}
	s.mu.Unlock()
	s.dirSyncLocked(func(d *directorySync) {
		rec := d.state.Users[c.Ext]
		if rec == nil {
			rec = &dirUserRec{}
			d.state.Users[c.Ext] = rec
		}
		rec.UUID, rec.UID, rec.PK, rec.Username, rec.Name, rec.Callsign, rec.AgencyID = du.UUID, du.UID, du.PK, du.Username, du.Name, du.Callsign, du.AgencyID
		d.reindexLocked()
	})
	s.logEvery("dsync:create", "Directory sync: created %q [%s]", c.NewUsername, c.NewAgency)
	s.activityLog.Add("user_created", c.NewUsername, fmt.Sprintf("Created in agency %s with role user by %s (no password: phones enrol with a one-time QR code)",
		c.NewAgency, dirSyncActor), c.NewAgency)
	return true, "", nil
}

// dirSyncRenameAgency sets a linked agency's name (follow name on, and all
// of the directory's users of that agency agree on it).
func (s *Server) dirSyncRenameAgency(ctx context.Context, id, name string) (bool, string, error) {
	code, msg := s.dirSyncCall(ctx, s.handleUpdateAgency, http.MethodPut, "/api/agencies/"+id, nil, map[string]string{"id": id},
		map[string]string{"name": name}, "")
	switch {
	case code == http.StatusOK:
		s.activityLog.Add("agency_updated", dirSyncActor, fmt.Sprintf("Agency %s renamed to %q, following the directory", id, name), id)
		return true, "", nil
	case code >= 500:
		return false, "", fmt.Errorf("renaming agency %s: %s", id, msg)
	}
	return false, fmt.Sprintf("agency %s was not renamed to %q: %s", id, name, msg), nil
}

// --- the schedule ------------------------------------------------------------------

// dirLocalNameReason begins the reason a directory user is not created
// when a local account (not the sync's) has the login name: for instance an
// account whose external ID a super admin cleared to manage it here.
const dirLocalNameReason = "a local account has this login name"

// dirQuoteOrNone: a value for a log line, quoted, or "none".
func dirQuoteOrNone(v string) string {
	if v == "" {
		return "none"
	}
	return strconv.Quote(v)
}

// dirWhySuffix: " (why)" for a log line, or nothing when there is no reason.
func dirWhySuffix(why string) string {
	if why == "" {
		return ""
	}
	return " (" + why + ")"
}

// dirSyncFirstPassDelay: the first scheduled pass after start (a variable
// for the tests).
var dirSyncFirstPassDelay = 15 * time.Second

// directorySyncLoop runs a pass every interval_s while the sync is on, and
// at once when kicked ("Sync now", an approval). Stops at shutdown.
func (s *Server) directorySyncLoop() {
	d := &s.dsync
	d.mu.Lock()
	if d.kick == nil {
		d.kick = make(chan struct{}, 1)
	}
	kick := d.kick
	d.mu.Unlock()
	timer := time.NewTimer(dirSyncFirstPassDelay) // the first pass shortly after start
	defer timer.Stop()
	// nextRun is when the timer fires: set here for the first pass, then
	// after each pass for the next one (the status page reports it).
	d.mu.Lock()
	d.nextRun = time.Now().Add(dirSyncFirstPassDelay)
	d.mu.Unlock()
	for {
		select {
		case <-s.shutdown:
			return
		case <-timer.C:
		case <-kick:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		cfg := s.dirSyncConfigCopy()
		if cfg != nil && cfg.Enabled {
			s.runDirectorySyncSafe("schedule")
		}
		next := cfg.interval()
		d.mu.Lock()
		d.nextRun = time.Now().Add(next)
		d.mu.Unlock()
		timer.Reset(next)
	}
}

// runDirectorySyncSafe runs a pass for the loop and the dashboard's
// background passes: an error is logged, and a panic is logged and does not
// take the server down.
func (s *Server) runDirectorySyncSafe(trigger string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Directory sync: internal error (the server keeps running): %v\n%s", r, debug.Stack())
			s.dirSyncLocked(func(d *directorySync) { d.running = false })
		}
	}()
	if _, err := s.runDirectorySync(trigger); err != nil && !errors.Is(err, errDirSyncBusy) {
		log.Printf("Directory sync: %v", err)
	}
}

// kickDirectorySync asks the loop for a pass now (no-op when it is not
// running, or a request is queued already).
func (s *Server) kickDirectorySync() {
	d := &s.dsync
	d.mu.Lock()
	k := d.kick
	d.mu.Unlock()
	if k == nil {
		return
	}
	select {
	case k <- struct{}{}:
	default:
	}
}
