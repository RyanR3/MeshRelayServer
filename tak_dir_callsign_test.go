// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"strings"
	"testing"
	"time"
)

// The directory's radio callsign as a second name in TAK
// (tak_dir_callsign.go): the no-duplicates rule of the relayed positions,
// the console's pairing of a MeshRelay unit with its TAK unit, and the
// optional naming of the relayed dot.

var dirTestPort = 43000

// dirUnit signs in agency's account username (a phone that has sent texts:
// a known client) with a fresh fix. managed: the directory manages the
// account; dirCS: the radio callsign the directory holds for it ("" none).
func (r *posRig) dirUnit(t *testing.T, agency, username, dirCS string, managed bool) {
	t.Helper()
	key := userKey(agency, username)
	ext := "ext-" + agency + "-" + username
	dirTestPort++
	r.s.mu.Lock()
	if r.s.users == nil {
		r.s.users = map[string]*UserAccount{}
	}
	r.s.users[key] = &UserAccount{Username: username, AgencyID: agency, Role: "user",
		ExternalSource: dirSyncUserSource, ExternalID: ext, DirectoryManaged: managed}
	r.s.clients[key] = &Client{Username: username, AgencyID: agency, Account: key, SentText: true,
		Addr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 4), Port: dirTestPort},
		Loc:  &UnitLocation{Lat: 41.55, Lon: -74.55, Battery: -1, At: r.now}}
	r.s.mu.Unlock()
	r.s.dsync.mu.Lock()
	r.s.dsync.loaded = true
	if r.s.dsync.state.Users == nil {
		r.s.dsync.state.Users = map[string]*dirUserRec{}
	}
	r.s.dsync.state.Users[ext] = &dirUserRec{Username: username, Callsign: dirCS}
	r.s.dsync.mu.Unlock()
}

func dirPosUID(r *posRig, agency, user string) string {
	return takPosUID(r.s.lmrServerID(), agency, user)
}

// dots: the callsign of each dot shown, by uid, and the uids deleted.
func dots(t *testing.T, doc string) (map[string]string, []string) {
	t.Helper()
	shown, deleted := posEvents(t, doc)
	out := map[string]string{}
	for _, ev := range shown {
		if ev.Stale != ev.Time { // not a withdraw copy
			out[ev.UID] = ev.Detail.Contact.Callsign
		}
	}
	return out, deleted
}

func stalePLI(uid, callsign string) string {
	return strings.Replace(pli(uid, callsign), `stale="2099-01-01T00:00:00Z"`, `stale="2026-01-01T00:05:00Z"`, 1)
}

func has(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// The login and the ATAK callsign differ (user1 / Unit-1): a fresh TAK unit
// under the directory callsign, any case, withdraws the relayed dot; a stale
// one does not.
func TestTakDirCallsignSuppressesRelayedDot(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	r.dirUnit(t, "alpha", "user1", "Unit-1", true)
	r.step(0)
	shown, _ := dots(t, own.take(t))
	uid := dirPosUID(r, "alpha", "user1")
	if shown[uid] != "user1" {
		t.Fatalf("first: %v", shown)
	}
	r.master.take(t)

	// A stale TAK unit of that name: no change.
	own.feed(t, stalePLI("ANDROID-u1-old", "Unit-1"))
	r.step(time.Minute)
	shown, deleted := dots(t, own.take(t))
	if len(deleted) != 0 || shown[uid] != "user1" {
		t.Fatalf("stale TAK unit suppressed the dot: shown %v deleted %v", shown, deleted)
	}

	own.feed(t, pli("ANDROID-u1", "  unit-1 "))
	r.step(time.Second)
	shown, deleted = dots(t, own.take(t))
	if len(deleted) != 1 || deleted[0] != uid {
		t.Fatalf("own ATAK under the directory callsign: shown %v deleted %v", shown, deleted)
	}
	if _, ok := shown[dirPosUID(r, "alpha", "medic")]; ok {
		// medic is not due again yet; it must not be withdrawn either.
		t.Fatalf("medic resent unexpectedly: %v", shown)
	}
	r.step(2 * time.Minute)
	if shown, _ := dots(t, own.take(t)); shown[uid] != "" || shown[dirPosUID(r, "alpha", "medic")] == "" {
		t.Fatalf("after: %v", shown)
	}
	// The master is another TAK server: still relayed there.
	if shown, _ := dots(t, r.master.take(t)); shown[uid] != "user1 (Alpha)" {
		t.Fatalf("master: %v", shown)
	}
}

// Without a directory callsign, or for an account the directory does not
// manage (a callsign record and a display name of that text do not count),
// only the MeshRelay callsign matches, as before.
func TestTakDirCallsignOnlyFromTheDirectory(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{DirCallsign: true})
	r.dirUnit(t, "alpha", "user1", "", true)        // managed, no radio callsign
	r.dirUnit(t, "alpha", "user2", "Unit-2", false) // linked by hand: not the sync's
	r.dirUnit(t, "alpha", "user3", "Unit<3>", true) // a text the sync would not accept
	r.dirUnit(t, "alpha", "user4", "Unit-4", true)  // the control
	r.s.mu.Lock()
	r.s.users[userKey("alpha", "user2")].Name = "Unit-2"
	r.s.mu.Unlock()
	r.step(0)
	shown, _ := dots(t, own.take(t))
	if shown[dirPosUID(r, "alpha", "user2")] != "user2" || shown[dirPosUID(r, "alpha", "user4")] != "Unit-4" ||
		shown[dirPosUID(r, "alpha", "user3")] != "user3" {
		t.Fatalf("names: %v", shown)
	}
	for i, cs := range []string{"Unit-1", "Unit-2", "Unit&lt;3&gt;", "Unit-4"} {
		own.feed(t, pli("ANDROID-"+string(rune('a'+i)), cs))
	}
	r.step(time.Second)
	_, deleted := dots(t, own.take(t))
	if len(deleted) != 1 || deleted[0] != dirPosUID(r, "alpha", "user4") {
		t.Fatalf("withdrawn: %v (want user4 only)", deleted)
	}
	// The username still matches.
	own.feed(t, pli("ANDROID-user1", "USER1"))
	r.step(time.Second)
	if _, deleted := dots(t, own.take(t)); !has(deleted, dirPosUID(r, "alpha", "user1")) {
		t.Fatalf("username rule: %v", deleted)
	}
}

// Collisions: a directory callsign that names someone else in the agency is
// used for nobody, so one TAK unit never hides two people's dots.
func TestTakDirCallsignCollisions(t *testing.T) {
	t.Run("same directory callsign twice", func(t *testing.T) {
		r := newPosRig(t)
		own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
		r.on("alpha", TakPositions{DirCallsign: true})
		r.dirUnit(t, "alpha", "user1", "Unit-1", true)
		r.dirUnit(t, "alpha", "user5", "unit-1", true)
		r.step(0)
		shown, _ := dots(t, own.take(t))
		if shown[dirPosUID(r, "alpha", "user1")] != "user1" || shown[dirPosUID(r, "alpha", "user5")] != "user5" {
			t.Fatalf("ambiguous names used: %v", shown)
		}
		own.feed(t, pli("ANDROID-u1", "Unit-1"))
		r.step(time.Second)
		if _, deleted := dots(t, own.take(t)); len(deleted) != 0 {
			t.Fatalf("one TAK unit hid: %v", deleted)
		}
	})
	t.Run("another account's username", func(t *testing.T) {
		r := newPosRig(t)
		own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
		r.on("alpha", TakPositions{DirCallsign: true})
		r.dirUnit(t, "alpha", "user1", "Unit-1", true)
		r.dirUnit(t, "alpha", "unit-1", "", true) // signed in under its own login
		r.step(0)
		shown, _ := dots(t, own.take(t))
		if shown[dirPosUID(r, "alpha", "user1")] != "user1" {
			t.Fatalf("named after another account's login: %v", shown)
		}
		own.feed(t, pli("ANDROID-u1", "Unit-1"))
		r.step(time.Second)
		_, deleted := dots(t, own.take(t))
		if len(deleted) != 1 || deleted[0] != dirPosUID(r, "alpha", "unit-1") {
			t.Fatalf("withdrawn %v, want only the account called unit-1", deleted)
		}
		// Not signed in, the account still owns its login name.
		r.s.mu.Lock()
		delete(r.s.clients, userKey("alpha", "unit-1"))
		r.s.mu.Unlock()
		r.s.mu.RLock()
		got := r.s.takDirNamesLocked(nil).of("alpha", "user1")
		r.s.mu.RUnlock()
		if got != "" {
			t.Fatalf("directory callsign used while another account is called that: %q", got)
		}
	})
	t.Run("another unit's chosen callsign", func(t *testing.T) {
		r := newPosRig(t)
		own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
		r.on("alpha", TakPositions{DirCallsign: true})
		r.dirUnit(t, "alpha", "user1", "Unit-1", true)
		// Another account's phone joined under the callsign "Unit-1".
		r.s.mu.Lock()
		r.s.users[userKey("alpha", "user6")] = &UserAccount{Username: "user6", AgencyID: "alpha", Role: "user"}
		r.s.clients[userKey("alpha", "Unit-1")] = &Client{Username: "Unit-1", AgencyID: "alpha", Account: userKey("alpha", "user6"),
			Addr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 6), Port: 1}, Loc: &UnitLocation{Lat: 41.4, Lon: -74.4, Battery: -1, At: r.now}}
		r.s.mu.Unlock()
		r.step(0)
		shown, _ := dots(t, own.take(t))
		if shown[dirPosUID(r, "alpha", "user1")] != "user1" || shown[dirPosUID(r, "alpha", "Unit-1")] != "Unit-1" {
			t.Fatalf("named after another unit's callsign: %v", shown)
		}
		own.feed(t, pli("ANDROID-u1", "Unit-1"))
		r.step(time.Second)
		_, deleted := dots(t, own.take(t))
		if len(deleted) != 1 || deleted[0] != dirPosUID(r, "alpha", "Unit-1") {
			t.Fatalf("withdrawn %v, want only the unit called Unit-1", deleted)
		}
	})
	t.Run("own phone under the directory callsign", func(t *testing.T) {
		r := newPosRig(t)
		r.dirUnit(t, "alpha", "user1", "Unit-1", true)
		// The same account's phone also joined as "Unit-1": still its own.
		r.s.mu.Lock()
		r.s.clients[userKey("alpha", "Unit-1")] = &Client{Username: "Unit-1", AgencyID: "alpha", Account: userKey("alpha", "user1"),
			Addr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 6), Port: 2}}
		got := r.s.takDirNamesLocked(nil).of("alpha", "user1")
		r.s.mu.Unlock()
		if got != "Unit-1" {
			t.Fatalf("own callsign made it ambiguous: %q", got)
		}
	})
	t.Run("other agency", func(t *testing.T) {
		r := newPosRig(t)
		own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
		r.on("alpha", TakPositions{})
		r.dirUnit(t, "alpha", "user1", "Unit-1", true)
		r.dirUnit(t, "bravo", "user9", "Unit-1", true) // the same text in another agency
		r.s.mu.Lock()
		r.s.users[userKey("bravo", "unit-1")] = &UserAccount{Username: "unit-1", AgencyID: "bravo", Role: "user"}
		r.s.mu.Unlock()
		r.step(0)
		own.take(t)
		own.feed(t, pli("ANDROID-u1", "Unit-1"))
		r.step(time.Second)
		if _, deleted := dots(t, own.take(t)); len(deleted) != 1 || deleted[0] != dirPosUID(r, "alpha", "user1") {
			t.Fatalf("scoped to the agency: %v", deleted)
		}
	})
}

// "Name units with their directory callsign": off by default; on, the dot
// is renamed in place (same uid, no delete) and named on the master too;
// off again, back to the MeshRelay callsign. Our own dot coming back from
// TAK under the directory callsign never counts as the person's ATAK.
func TestTakDirCallsignNaming(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	r.dirUnit(t, "alpha", "user1", "Unit-1", true)
	uid := dirPosUID(r, "alpha", "user1")
	r.step(0)
	shown, _ := dots(t, own.take(t))
	if shown[uid] != "user1" {
		t.Fatalf("off: %v", shown)
	}
	r.master.take(t)

	r.on("alpha", TakPositions{DirCallsign: true})
	r.step(time.Second)
	g := own.take(t)
	shown, deleted := dots(t, g)
	if shown[uid] != "Unit-1" || len(deleted) != 0 {
		t.Fatalf("on: shown %v deleted %v", shown, deleted)
	}
	if m, _ := dots(t, r.master.take(t)); m[uid] != "Unit-1 (Alpha)" {
		t.Fatalf("master: %v", m)
	}
	// The echo of our own dot is not the person's ATAK.
	own.feed(t, g)
	r.step(time.Minute)
	if shown, deleted := dots(t, own.take(t)); len(deleted) != 0 || shown[uid] != "Unit-1" {
		t.Fatalf("own echo suppressed the dot: shown %v deleted %v", shown, deleted)
	}
	own.tc.mu.Lock()
	n := len(own.tc.units)
	own.tc.mu.Unlock()
	if n != 0 {
		t.Fatalf("our dot became a TAK unit")
	}
	// A TAK chat addressed to the dot (by its uid, with its name as the
	// room) is not taken as a message for dispatch, as with the option off;
	// one to dispatch still is.
	own.feed(t, strings.Replace(geoChat("ANDROID-x", "Other", uid, "hello"), `chatroom="x"`, `chatroom="Unit-1"`, 1))
	r.wantInbound(t, map[string]int{})
	own.feed(t, geoChat("ANDROID-x", "Other", "MeshRelay-Dispatch-alpha", "to dispatch"))
	r.wantInbound(t, map[string]int{"alpha": 1})

	// The person's own ATAK appears: withdrawn as before.
	own.feed(t, pli("ANDROID-u1", "Unit-1"))
	r.step(time.Second)
	if _, deleted := dots(t, own.take(t)); len(deleted) != 1 || deleted[0] != uid {
		t.Fatalf("own ATAK: %v", deleted)
	}
	own.tc.mu.Lock()
	delete(own.tc.units, "ANDROID-u1")
	own.tc.mu.Unlock()

	r.on("alpha", TakPositions{})
	r.step(time.Second)
	if shown, deleted := dots(t, own.take(t)); shown[uid] != "user1" || len(deleted) != 0 {
		t.Fatalf("off again: shown %v deleted %v", shown, deleted)
	}
}

// The setting through the API: the agency's admin, the same rule as the
// other position settings; the change is in the activity log.
func TestTakDirCallsignAPI(t *testing.T) {
	r := newPosRig(t)
	addTestSession(r.s, "alphaadmin", "chief", "agency_admin", "alpha")
	h := r.s.webHandler()
	rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"enabled":true,"directory_callsign":true}`)
	mustCode(t, rec, 200, "PUT: "+rec.Body.String())
	if a := r.s.agencies["alpha"].TakPositions; a == nil || !a.DirCallsign || a.Contacts {
		t.Fatalf("stored: %+v", a)
	}
	if st := r.s.takPositionsStatus("alpha"); st["directory_callsign"] != true {
		t.Fatalf("status: %v", st)
	}
	mustCode(t, doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"agency_id":"bravo","directory_callsign":true}`), 403, "other agency")
	mustCode(t, doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"color":"Blue"}`), 200, "other field")
	if a := r.s.agencies["alpha"].TakPositions; !a.DirCallsign {
		t.Fatal("a PUT without the field changed it")
	}
	found := false
	for _, e := range r.s.activityLog.GetRecentForAgency(50, "alpha") {
		found = found || strings.Contains(e.Details, "directory callsign switched on")
	}
	if !found {
		t.Fatal("no activity entry")
	}
}

// The console: the TAK unit under the directory callsign is not listed a
// second time; the MeshRelay entry carries it. A console message to an
// ATAK plugin user and a unit's TAK position find it too.
func TestTakDirCallsignConsolePairing(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.dirUnit(t, "alpha", "user1", "Unit-1", true)
	own.feed(t, pli("ANDROID-u1", "Unit-1"))
	own.feed(t, pli("ANDROID-other", "Unit-7"))
	listed := map[string]bool{}
	for _, u := range r.s.takUnitsFor("alpha") {
		listed[u["uid"].(string)] = true
	}
	if listed["ANDROID-u1"] || !listed["ANDROID-other"] {
		t.Fatalf("TAK list: %v", listed)
	}
	var entry map[string]interface{}
	for _, c := range r.s.GetClients("alpha") {
		if c["username"] == "user1" {
			entry = c
		}
	}
	tk, _ := entry["tak"].(map[string]interface{})
	if tk == nil || tk["uid"] != "ANDROID-u1" {
		t.Fatalf("MeshRelay entry: %v", entry)
	}
	if u, _ := r.s.takUnitOfNames("alpha", r.s.takUnitNames("alpha", "user1"), time.Now(), true); u == nil || u.UID != "ANDROID-u1" {
		t.Fatalf("takUnitOfNames: %+v", u)
	}
	// Ambiguous: listed on its own again, not carried by user1.
	r.dirUnit(t, "alpha", "user5", "Unit-1", true)
	listed = map[string]bool{}
	for _, u := range r.s.takUnitsFor("alpha") {
		listed[u["uid"].(string)] = true
	}
	if !listed["ANDROID-u1"] {
		t.Fatalf("ambiguous name still paired: %v", listed)
	}
	if u, _ := r.s.takUnitOfNames("alpha", r.s.takUnitNames("alpha", "user1"), time.Now(), true); u != nil {
		t.Fatalf("ambiguous name found a TAK unit: %+v", u)
	}
}
