// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"encoding/xml"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// posEvent is a relayed position as a TAK client parses it.
type posEvent struct {
	UID   string `xml:"uid,attr"`
	Type  string `xml:"type,attr"`
	How   string `xml:"how,attr"`
	Time  string `xml:"time,attr"`
	Stale string `xml:"stale,attr"`
	Point struct {
		Lat float64 `xml:"lat,attr"`
		Lon float64 `xml:"lon,attr"`
		Ce  string  `xml:"ce,attr"`
	} `xml:"point"`
	Detail struct {
		Contact *struct {
			Callsign string `xml:"callsign,attr"`
			Endpoint string `xml:"endpoint,attr"`
		} `xml:"contact"`
		Group *struct {
			Name string `xml:"name,attr"`
			Role string `xml:"role,attr"`
		} `xml:"__group"`
		Precision *struct {
			Src string `xml:"geopointsrc,attr"`
		} `xml:"precisionlocation"`
		Track *struct {
			Speed  string `xml:"speed,attr"`
			Course string `xml:"course,attr"`
		} `xml:"track"`
		MeshRelay *struct {
			Kind string `xml:"kind,attr"`
		} `xml:"__meshrelay"`
		Link *struct {
			UID string `xml:"uid,attr"`
		} `xml:"link"`
		Takv *struct {
			Platform string `xml:"platform,attr"`
		} `xml:"takv"`
		Remarks string `xml:"remarks"`
	} `xml:"detail"`
	raw string
}

// posEvents: the events in doc (one or more XML documents) about relayed
// positions: the dots and their deletes.
func posEvents(t *testing.T, doc string) (shown []posEvent, deleted []string) {
	t.Helper()
	for _, part := range strings.Split(doc, "<?xml") {
		i := strings.Index(part, "<event")
		if i < 0 {
			continue
		}
		var ev posEvent
		if err := xml.Unmarshal([]byte(part[i:]), &ev); err != nil {
			t.Fatalf("unparsable event %q: %v", part, err)
		}
		ev.raw = part[i:]
		switch {
		case ev.Type == "t-x-d-d" && ev.Detail.Link != nil && strings.HasPrefix(ev.Detail.Link.UID, takPosUIDPrefix):
			deleted = append(deleted, ev.Detail.Link.UID)
		case strings.HasPrefix(ev.UID, takPosUIDPrefix):
			shown = append(shown, ev)
		}
	}
	return shown, deleted
}

// posRig: the master rig (alpha and bravo share, charlie does not), its
// medics with fresh fixes, a relay with a settable clock.
type posRig struct {
	*masterRig
	p   *takPosRelay
	now time.Time
}

func newPosRig(t *testing.T) *posRig {
	t.Helper()
	r := &posRig{masterRig: newMasterRig(t), now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	r.p = r.s.takPositions()
	r.p.now = func() time.Time { return r.now }
	for _, a := range []string{"alpha", "bravo", "charlie"} {
		r.fix(a, "medic", 41.5, -74.5)
	}
	return r
}

func (r *posRig) fix(agency, user string, lat, lon float64) {
	r.s.mu.Lock()
	if c := r.s.clients[userKey(agency, user)]; c != nil {
		c.Loc = &UnitLocation{Lat: lat, Lon: lon, Accuracy: 8, Speed: 2.5, Heading: 90, Battery: 77, At: r.now}
	}
	r.s.mu.Unlock()
}

func (r *posRig) on(agency string, set TakPositions) {
	set.Enabled = true
	r.s.mu.Lock()
	r.s.agencies[agency].TakPositions = &set
	r.s.mu.Unlock()
}

func (r *posRig) step(d time.Duration) {
	r.now = r.now.Add(d)
	r.p.pass()
}

func TestTakPositionsOffSendsNothing(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.step(time.Second)
	if g := own.take(t) + r.master.take(t); strings.Contains(g, takPosUIDPrefix) {
		t.Fatalf("sent with the setting off: %s", g)
	}
	if st := r.s.takPositionsStatus("alpha"); st["enabled"] != false || st["units"] != 0 || st["include_guests"] != true {
		t.Fatalf("status: %v", st)
	}
}

func TestTakPositionsAppUnitEvent(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{Color: "Green"})
	r.step(time.Second)
	g := own.take(t)
	shown, _ := posEvents(t, g)
	if len(shown) != 1 {
		t.Fatalf("own connection: %d dots: %s", len(shown), g)
	}
	ev := shown[0]
	if ev.UID != takPosUID(r.s.lmrServerID(), "alpha", "medic") || ev.Type != "a-f-G-U-C" || ev.How != "m-g" {
		t.Fatalf("event: %+v", ev)
	}
	if ev.Detail.Contact == nil || ev.Detail.Contact.Callsign != "medic" || ev.Detail.Contact.Endpoint != "" || strings.Contains(ev.raw, "endpoint") {
		t.Fatalf("contact (no endpoint allowed): %s", ev.raw)
	}
	if ev.Point.Lat != 41.5 || ev.Point.Lon != -74.5 || ev.Point.Ce != "8.0" {
		t.Fatalf("point: %+v", ev.Point)
	}
	if ev.Detail.MeshRelay == nil || ev.Detail.MeshRelay.Kind != "position" || ev.Detail.Precision == nil ||
		ev.Detail.Track == nil || ev.Detail.Track.Speed != "2.5" || ev.Detail.Track.Course != "90.0" {
		t.Fatalf("detail: %s", ev.raw)
	}
	if ev.Detail.Group == nil || ev.Detail.Group.Name != "Green" || ev.Detail.Group.Role != "Team Member" {
		t.Fatalf("group: %s", ev.raw)
	}
	tm, _ := time.Parse(time.RFC3339Nano, ev.Time)
	st, _ := time.Parse(time.RFC3339Nano, ev.Stale)
	if st.Sub(tm) != takPosStale {
		t.Fatalf("stale %v after time", st.Sub(tm))
	}
	// Alpha shares with the master (another TAK server): there too, named
	// with the agency as the master's alerts are, same uid.
	shown, _ = posEvents(t, r.master.take(t))
	if len(shown) != 1 || shown[0].Detail.Contact.Callsign != "medic (Alpha)" || shown[0].UID != ev.UID {
		t.Fatalf("master: %+v", shown)
	}
	// Never another unit's uid, nor the same across agencies.
	if takPosUID("", "alpha", "medic") == takPosUID("", "bravo", "medic") ||
		takPosUID("", "alpha", "Medic ") != takPosUID("", "alpha", "medic") ||
		takPosUID("", "a", "b\x00c") == takPosUID("", "a\x00b", "c") {
		t.Fatal("uid derivation")
	}
	if s := r.s.takPositionsStatus("alpha"); s["units"] != 1 || s["last_sent"] == "" {
		t.Fatalf("status: %v", s)
	}
}

// A web guest: sent as "<name> (Guest)", gone when its event ends, or when
// guests are switched off.
func TestTakPositionsWebGuest(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{NoApp: true})
	key := userKey("alpha", "Sam (Guest)")
	c := &Client{Username: "Sam (Guest)", AgencyID: "alpha", Addr: newWebGuestAddr(),
		Loc: &UnitLocation{Lat: 41.6, Lon: -74.6, Battery: -1, At: r.now}}
	g := &webGuestConn{event: "ev1", agency: "alpha", key: key, name: c.Username, client: c}
	r.s.mu.Lock()
	r.s.clients[key] = c
	r.s.guestEvents = map[string]*GuestEvent{"ev1": {ID: "ev1", WebAgencyID: "alpha"}}
	r.s.webGuests = map[string]*webGuestConn{key: g}
	r.s.mu.Unlock()
	r.step(time.Second)
	shown, _ := posEvents(t, own.take(t))
	if len(shown) != 1 || shown[0].Detail.Contact.Callsign != "Sam (Guest)" || shown[0].Detail.Track != nil {
		t.Fatalf("guest (app users off): %+v", shown)
	}
	uid := shown[0].UID

	// The event ends (deleted, or expired before the cleanup): withdrawn.
	past := r.now.Add(-time.Minute)
	r.s.mu.Lock()
	r.s.guestEvents["ev1"].ExpiresAt = &past
	r.s.mu.Unlock()
	r.step(time.Second)
	shown, deleted := posEvents(t, own.take(t))
	if len(deleted) != 1 || deleted[0] != uid || len(shown) != 1 || shown[0].Stale != shown[0].Time {
		t.Fatalf("expired event: shown %+v deleted %v", shown, deleted)
	}

	// Guests switched off: same.
	r.s.mu.Lock()
	r.s.guestEvents["ev1"].ExpiresAt = nil
	r.s.mu.Unlock()
	r.step(time.Second)
	if shown, _ := posEvents(t, own.take(t)); len(shown) != 1 {
		t.Fatalf("event back: %+v", shown)
	}
	r.on("alpha", TakPositions{NoApp: true, NoGuests: true})
	r.step(time.Second)
	if _, deleted := posEvents(t, own.take(t)); len(deleted) != 1 {
		t.Fatalf("guests off: %v", deleted)
	}
}

func TestTakPositionsRateAndKeepAlive(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	count := func() int {
		shown, _ := posEvents(t, own.take(t))
		return len(shown)
	}
	r.step(0)
	if n := count(); n != 1 {
		t.Fatalf("first: %d", n)
	}
	// A new fix a second later: held back for the minimum gap.
	r.now = r.now.Add(time.Second)
	r.fix("alpha", "medic", 41.51, -74.5)
	r.step(time.Second)
	if n := count(); n != 0 {
		t.Fatalf("within the gap: %d", n)
	}
	r.step(3 * time.Second) // 5 s after the first send
	if n := count(); n != 1 {
		t.Fatalf("after the gap: %d", n)
	}
	// No new fix: nothing until the keep-alive.
	r.step(30 * time.Second)
	if n := count(); n != 0 {
		t.Fatalf("no new fix: %d", n)
	}
	r.step(31 * time.Second)
	if n := count(); n != 1 {
		t.Fatalf("keep-alive: %d", n)
	}
	// The fix grows old: nothing more is sent and the dot is left to go
	// stale (no delete).
	r.step(takPosFresh)
	shown, deleted := posEvents(t, own.take(t))
	if len(shown) != 0 || len(deleted) != 0 {
		t.Fatalf("old fix: shown %d deleted %d", len(shown), len(deleted))
	}
	r.step(takPosStale)
	if n := count(); n != 0 {
		t.Fatalf("after stale: %d", n)
	}
	if st := r.s.takPositionsStatus("alpha"); st["units"] != 0 {
		t.Fatalf("units after fading: %v", st["units"])
	}
	// A fresh fix again: sent at once.
	r.fix("alpha", "medic", 41.52, -74.5)
	r.step(time.Second)
	if n := count(); n != 1 {
		t.Fatalf("fresh again: %d", n)
	}
}

func TestTakPositionsReconnectResends(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	r.step(0)
	own.take(t)
	r.step(2 * time.Second)
	if shown, _ := posEvents(t, own.take(t)); len(shown) != 0 {
		t.Fatal("re-sent without a reason")
	}
	// Link down: nothing goes out, nothing is lost.
	own.tc.mu.Lock()
	own.tc.status = "error"
	own.tc.mu.Unlock()
	r.step(70 * time.Second)
	// Back (a new session): every fresh dot at once.
	r.fix("alpha", "medic", 41.5, -74.5)
	own.tc.mu.Lock()
	own.tc.status, own.tc.since = "connected", r.now
	own.tc.mu.Unlock()
	r.step(time.Second)
	if shown, _ := posEvents(t, own.take(t)); len(shown) != 1 {
		t.Fatalf("after reconnect: %d", len(shown))
	}
	r.step(time.Second)
	if shown, _ := posEvents(t, own.take(t)); len(shown) != 0 {
		t.Fatal("re-sent twice")
	}
}

// A unit whose own ATAK reports into the same TAK server under its callsign
// gets no second dot; if it appears later, ours is withdrawn.
func TestTakPositionsSelfReportingUnitNotRelayed(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	r.step(0)
	shown, _ := posEvents(t, own.take(t))
	if len(shown) != 1 {
		t.Fatalf("first: %d", len(shown))
	}
	uid := shown[0].UID
	own.feed(t, pli("ANDROID-medic", "Medic"))
	r.step(time.Second)
	shown, deleted := posEvents(t, own.take(t))
	if len(deleted) != 1 || deleted[0] != uid {
		t.Fatalf("own TAK client appeared: shown %d deleted %v", len(shown), deleted)
	}
	r.step(2 * time.Minute)
	if shown, _ := posEvents(t, own.take(t)); len(shown) != 0 {
		t.Fatal("relayed next to its own TAK client")
	}
	// The master is another TAK server without that unit: still relayed there.
	if shown, _ := posEvents(t, r.master.take(t)); len(shown) == 0 {
		t.Fatal("master copy stopped too")
	}
}

// Our dots coming back from TAK (the same connection, another agency's
// connection to the same server, the master) are no TAK users and no units.
func TestTakPositionsEchoIgnored(t *testing.T) {
	r := newPosRig(t)
	ownA := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	ownB := r.ownConn(t, "bravo", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	r.step(0)
	doc := ownA.take(t)
	shown, _ := posEvents(t, doc)
	if len(shown) != 1 {
		t.Fatalf("sent: %d", len(shown))
	}
	for _, p := range []*pipeTak{ownA, ownB, r.master} {
		p.feed(t, shown[0].raw)
		// Also without the marker detail: known by its uid.
		p.feed(t, strings.Replace(shown[0].raw, `<__meshrelay kind="position"/>`, "", 1))
	}
	for _, a := range []string{"alpha", "bravo", ""} {
		if u := r.s.takUnitsFor(a); len(u) != 0 {
			t.Fatalf("%q console lists a relayed dot as a TAK user: %v", a, u)
		}
	}
	// And it never counts as the unit reporting itself.
	r.step(time.Minute)
	if _, deleted := posEvents(t, ownA.take(t)); len(deleted) != 0 {
		t.Fatal("own echo taken for the unit's own TAK client")
	}
	if c := r.s.clients[userKey("alpha", "medic")]; c.Loc.Lat != 41.5 {
		t.Fatal("a TAK event changed a MeshRelay position")
	}
}

// Only the agency's own units: another agency's unit on a shared channel
// stays out; and units of an agency without the setting are never sent.
func TestTakPositionsOnlyOwnAgency(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	// Bravo's medic on alpha's mutual-aid channel.
	r.s.mu.Lock()
	r.s.clients[userKey("bravo", "medic")].Channel = 60
	r.s.clients[userKey("alpha", "medic")].Channel = 60
	r.s.mu.Unlock()
	r.step(0)
	shown, _ := posEvents(t, own.take(t)+r.master.take(t))
	if len(shown) != 2 {
		t.Fatalf("dots: %d", len(shown))
	}
	for _, ev := range shown {
		if ev.UID != takPosUID(r.s.lmrServerID(), "alpha", "medic") {
			t.Fatalf("another agency's unit sent: %s", ev.raw)
		}
	}
	// Consoles are no units.
	r.s.mu.Lock()
	r.s.clients[userKey("alpha", "desk")].Loc = &UnitLocation{Lat: 41, Lon: -74, At: r.now}
	r.s.mu.Unlock()
	r.step(time.Minute)
	shown, _ = posEvents(t, own.take(t))
	for _, ev := range shown {
		if ev.Detail.Contact.Callsign == "desk" {
			t.Fatal("a console was sent")
		}
	}
}

func TestTakPositionsDisabledAndRemovedStop(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	c := r.s.clients[userKey("alpha", "medic")]
	r.s.mu.Lock()
	r.s.users = map[string]*UserAccount{userKey("alpha", "medic"): {Username: "medic", AgencyID: "alpha"}}
	r.s.authAccounts = map[string]string{c.Addr.String(): userKey("alpha", "medic")}
	r.s.mu.Unlock()
	r.step(0)
	if shown, _ := posEvents(t, own.take(t)); len(shown) != 1 {
		t.Fatal("not sent")
	}
	r.s.mu.Lock()
	r.s.users[userKey("alpha", "medic")].Disabled = &AccountDisabled{At: "2026-12-01T12:00:00Z"}
	r.s.mu.Unlock()
	r.step(time.Second)
	if _, deleted := posEvents(t, own.take(t)); len(deleted) != 1 {
		t.Fatal("disabled account not withdrawn")
	}
	r.s.mu.Lock()
	r.s.users[userKey("alpha", "medic")].Disabled = nil
	r.s.mu.Unlock()
	r.step(time.Second)
	own.take(t)
	r.s.mu.Lock()
	delete(r.s.clients, userKey("alpha", "medic"))
	r.s.mu.Unlock()
	r.step(time.Second)
	if _, deleted := posEvents(t, own.take(t)); len(deleted) != 1 {
		t.Fatal("unit that left not withdrawn")
	}
	// Switched off: every dot withdrawn.
	r.s.mu.Lock()
	r.s.clients[userKey("alpha", "medic")] = c
	r.s.mu.Unlock()
	r.step(time.Second)
	own.take(t)
	r.s.mu.Lock()
	r.s.agencies["alpha"].TakPositions = nil
	r.s.mu.Unlock()
	r.step(time.Second)
	if _, deleted := posEvents(t, own.take(t)); len(deleted) != 1 {
		t.Fatal("not withdrawn when switched off")
	}
}

// An agency that shares the master and has no connection of its own goes
// through the master only; one that does not share, nowhere; one whose own
// connection is to the master's TAK server, once (on its own).
func TestTakPositionsRouting(t *testing.T) {
	r := newPosRig(t)
	r.on("bravo", TakPositions{})
	r.on("charlie", TakPositions{})
	r.step(0)
	shown, _ := posEvents(t, r.master.take(t))
	if len(shown) != 1 || shown[0].Detail.Contact.Callsign != "medic (Bravo)" {
		t.Fatalf("master: %+v", shown)
	}
	if st := r.s.takPositionsStatus("charlie"); st["units"] != 0 {
		t.Fatalf("charlie: %v", st)
	}
	ownB := r.ownConn(t, "bravo", "TAK.example.org", 8089) // the master's server
	r.step(time.Second)
	shown, _ = posEvents(t, ownB.take(t))
	if len(shown) != 1 || shown[0].Detail.Contact.Callsign != "medic" {
		t.Fatalf("own, same server: %+v", shown)
	}
	if _, deleted := posEvents(t, r.master.take(t)); len(deleted) != 1 {
		t.Fatalf("master copy not withdrawn once the own link goes to the same server")
	}
	// Leaving the master: withdrawn there (nothing was left there here) and
	// removing the master withdraws what it carries.
	r.s.mu.Lock()
	r.s.agencies["alpha"].TakPositions = &TakPositions{Enabled: true}
	r.s.mu.Unlock()
	r.step(time.Second)
	if shown, _ := posEvents(t, r.master.take(t)); len(shown) != 1 {
		t.Fatalf("alpha via master: %d", len(shown))
	}
	r.s.withdrawFromMaster(r.master.tc)
	if _, deleted := posEvents(t, r.master.take(t)); len(deleted) != 1 {
		t.Fatal("master removal did not withdraw")
	}
}

// The dashboard switch: an agency admin for its own agency, logged in the
// activity feed; the status carries the counters.
func TestTakPositionsAPI(t *testing.T) {
	r := newPosRig(t)
	addTestSession(r.s, "alphaadmin", "chief", "agency_admin", "alpha")
	addTestSession(r.s, "super", "root", "super_admin", "")
	h := r.s.webHandler()
	rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"enabled":true,"include_guests":false,"color":"Blue"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	var st map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &st)
	pos, _ := st["positions"].(map[string]interface{})
	if pos["enabled"] != true || pos["include_guests"] != false || pos["include_app"] != true || pos["color"] != "Blue" {
		t.Fatalf("status: %v", pos)
	}
	if a := r.s.agencies["alpha"].TakPositions; a == nil || !a.Enabled || !a.NoGuests || a.Color != "Blue" {
		t.Fatalf("stored: %+v", a)
	}
	data, _ := os.ReadFile(r.s.config.AgenciesFile)
	if !strings.Contains(string(data), `"tak_positions"`) {
		t.Fatal("not saved")
	}
	found := false
	for _, e := range r.s.activityLog.GetRecentForAgency(50, "alpha") {
		if e.Type == "tak_positions" && strings.Contains(e.Details, "switched on") {
			found = true
		}
	}
	if !found {
		t.Fatal("no activity entry")
	}
	if rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"agency_id":"bravo","enabled":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("other agency = %d", rec.Code)
	}
	if rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"color":"Plaid"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad colour = %d", rec.Code)
	}
	if rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "super", `{"agency_id":"bravo","enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("super = %d", rec.Code)
	}
	if rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("off = %d", rec.Code)
	}
	if a := r.s.agencies["alpha"].TakPositions; a == nil || a.Enabled || !a.NoGuests {
		t.Fatalf("off keeps the rest: %+v", a)
	}
}

// Groups per direction: "send to" sets TAK's IN direction, "listen to" OUT;
// a config saved before (one list) means both.
func TestTakGroupsPerDirection(t *testing.T) {
	f := startFakeTAK(t)
	enrollPort, _ := strconv.Atoi(strings.Split(f.enroll.Listener.Addr().String(), ":")[1])
	cfg := TakConfig{AgencyID: "ag", Host: "127.0.0.1", AllowLocal: true,
		StreamPort: f.stream.Addr().(*net.TCPAddr).Port, EnrollPort: enrollPort,
		APIPort: f.api.Addr().(*net.TCPAddr).Port, Username: "dispatch", UID: "MeshRelay-Dispatch-ag-test"}
	if err := takEnroll(&cfg, "secret"); err != nil {
		t.Fatal(err)
	}
	cfg.Groups, cfg.SendGroups = []string{"Fire", "EMS"}, []string{"EMS"}
	if err := takApplyGroups(&cfg); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	body := f.putBody
	f.mu.Unlock()
	want := map[string]bool{"Fire/IN": false, "Fire/OUT": true, "EMS/IN": true, "EMS/OUT": true}
	if len(body) != 4 {
		t.Fatalf("PUT: %v", body)
	}
	for _, g := range body {
		k := g["name"].(string) + "/" + g["direction"].(string)
		if g["active"] != want[k] {
			t.Fatalf("%s active %v, want %v", k, g["active"], want[k])
		}
	}
	groups, _ := takListGroups(&cfg)
	if groups[0].Name != "EMS" || !groups[0].ActiveIn || !groups[0].ActiveOut || groups[1].ActiveIn || !groups[1].ActiveOut {
		t.Fatalf("listed: %+v", groups)
	}

	// An old tak_connections.json: one list, both directions.
	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(old)
	os.WriteFile(filepath.Join(dir, takConnectionsFile), []byte(`[{"agency_id":"ag","host":"tak.example.org","stream_port":8089,"groups":["Fire"],"uid":"u1","enabled":false,"local_checked":true}]`), 0600)
	s, _, _, _ := dispatchTestServer(t)
	s.loadTakConnections()
	loaded := s.tak().cfgs["ag"]
	if len(loaded.Groups) != 1 || loaded.SendGroups != nil || len(loaded.sendGroups()) != 1 || loaded.sendGroups()[0] != "Fire" {
		t.Fatalf("old file: %+v", loaded)
	}
	cfg.Groups, cfg.SendGroups = []string{"Fire"}, nil
	if err := takApplyGroups(&cfg); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	body = f.putBody
	f.mu.Unlock()
	for _, g := range body {
		if (g["name"] == "Fire") != (g["active"] == true) {
			t.Fatalf("one list must apply both ways: %v", g)
		}
	}
	if why := takGroupsRefusal([]string{"Fire"}, &[]string{}); why == "" {
		t.Fatal("empty send list accepted")
	}
	if why := takGroupsRefusal(nil, nil); why == "" {
		t.Fatal("empty listen list accepted")
	}
}

// Over a real TLS connector: the dot follows the connection's own contact,
// and after the TAK server drops the link the reconnect sends it again.
func TestTakPositionsOverTakConnection(t *testing.T) {
	s, _, _, _ := dispatchTestServer(t)
	s.agencies = map[string]*Agency{"ag": {ID: "ag", Name: "Agency", TakPositions: &TakPositions{Enabled: true}}}
	alice := s.clients[userKey("ag", "alice")]
	alice.Loc = &UnitLocation{Lat: 41.65, Lon: -74.69, Battery: -1, At: time.Now()}
	f := startFakeTAK(t)
	enrollPort, _ := strconv.Atoi(strings.Split(f.enroll.Listener.Addr().String(), ":")[1])
	cfg := TakConfig{AgencyID: "ag", Host: "127.0.0.1", AllowLocal: true,
		StreamPort: f.stream.Addr().(*net.TCPAddr).Port, EnrollPort: enrollPort,
		Username: "dispatch", Callsign: "MeshRelay Dispatch", UID: "MeshRelay-Dispatch-ag-test", Enabled: true}
	if err := takEnroll(&cfg, "secret"); err != nil {
		t.Fatal(err)
	}
	s.startTak(cfg)
	defer s.stopTak("ag")
	<-f.connCh
	p := s.takPositions()
	waitFor(t, "dot on the first session", func() bool {
		p.pass()
		return strings.Contains(f.gotOn(0), takPosUIDPrefix)
	})
	first := f.gotOn(0)
	if strings.Index(first, `callsign="MeshRelay Dispatch"`) > strings.Index(first, takPosUIDPrefix) {
		t.Fatal("a dot went out before the connection's own contact")
	}
	f.mu.Lock()
	f.conn.Close()
	f.mu.Unlock()
	select {
	case <-f.connCh:
	case <-time.After(10 * time.Second):
		t.Fatal("no reconnect")
	}
	waitFor(t, "dot again after the reconnect", func() bool {
		p.pass()
		return strings.Contains(f.gotOn(1), takPosUIDPrefix)
	})
}

// docs/TAK_POSITIONS.md shows exactly what the code builds.
func TestTakPositionsDocExample(t *testing.T) {
	doc, err := os.ReadFile("docs/TAK_POSITIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 14, 5, 0, 0, time.UTC)
	it := takPosItem{UID: takPosUID("", "alpha", "medic"), Callsign: "medic", Color: "Cyan",
		Loc: UnitLocation{Lat: 41.5, Lon: -74.5, Accuracy: 8, Speed: 2.5, Heading: 90, Battery: 77, At: now}}
	if want := takPositionCoT(it, now, takPosStale); !strings.Contains(string(doc), "```xml\n"+want+"\n```") {
		t.Fatalf("the document's example is not what the code builds:\n%s", want)
	}
}

// "List these units in TAK contacts": the same dot with the server-routed
// endpoint ATAK needs to list a contact, remarks saying it cannot be
// messaged, no takv; toggling re-sends at once (off: delete, then plain).
func TestTakPositionsContacts(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	r.step(0)
	shown, _ := posEvents(t, own.take(t))
	if len(shown) != 1 || shown[0].Detail.Contact.Endpoint != "" || shown[0].Detail.Remarks != takPosRemarks {
		t.Fatalf("plain form: %+v", shown)
	}
	uid := shown[0].UID

	// On: sent again at once in contact form, no delete needed.
	r.on("alpha", TakPositions{Contacts: true})
	r.step(time.Second)
	shown, deleted := posEvents(t, own.take(t))
	if len(shown) != 1 || len(deleted) != 0 {
		t.Fatalf("switched on: shown %d deleted %v", len(shown), deleted)
	}
	ev := shown[0]
	if ev.UID != uid || ev.Type != "a-f-G-U-C" || ev.Detail.Contact.Callsign != "medic" ||
		ev.Detail.Contact.Endpoint != takPosEndpoint || ev.Detail.MeshRelay == nil ||
		ev.Detail.Remarks != takPosContactRemarks || ev.Detail.Takv != nil {
		t.Fatalf("contact form: %s", ev.raw)
	}
	if !strings.Contains(ev.Detail.Remarks, "cannot be messaged from TAK") {
		t.Fatalf("remarks: %q", ev.Detail.Remarks)
	}
	r.step(2 * time.Second)
	if shown, _ := posEvents(t, own.take(t)); len(shown) != 0 {
		t.Fatal("re-sent without a reason")
	}
	// Master copy too.
	if shown, _ := posEvents(t, r.master.take(t)); len(shown) == 0 || shown[len(shown)-1].Detail.Contact.Endpoint != takPosEndpoint {
		t.Fatalf("master copy not in contact form: %v", shown)
	}

	// Off: delete, then the plain dot, in that order.
	r.on("alpha", TakPositions{})
	r.step(time.Second)
	doc := own.take(t)
	shown, deleted = posEvents(t, doc)
	if len(shown) != 1 || len(deleted) != 1 || deleted[0] != uid || shown[0].Detail.Contact.Endpoint != "" {
		t.Fatalf("switched off: shown %d deleted %v: %s", len(shown), deleted, doc)
	}
	if strings.Index(doc, `type="t-x-d-d"`) > strings.Index(doc, `type="a-f-G-U-C"`) {
		t.Fatalf("plain dot before the delete: %s", doc)
	}
}

// A contact-form dot whose fix ages is withdrawn when it would go stale (ATAK
// keeps a stale contact listed), and one left behind by a down link is
// withdrawn when the link is back.
func TestTakPositionsContactsWithdrawn(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{Contacts: true})
	r.step(0)
	own.take(t)
	// Keep-alives while fresh, then the fix ages: nothing more is sent, and
	// the contact is withdrawn once its last copy would be stale.
	for i := 0; i < 5; i++ {
		r.step(takPosKeepAlive)
	}
	r.step(takPosFresh - 5*takPosKeepAlive + time.Second)
	if shown, deleted := posEvents(t, own.take(t)); len(deleted) != 0 || len(shown) != 5 {
		t.Fatalf("while fresh: shown %d deleted %v", len(shown), deleted)
	}
	r.step(takPosStale - 2*time.Second)
	if _, deleted := posEvents(t, own.take(t)); len(deleted) != 0 {
		t.Fatal("withdrawn before its last copy went stale")
	}
	r.step(2 * time.Second)
	if _, deleted := posEvents(t, own.take(t)); len(deleted) != 1 {
		t.Fatal("aged contact not withdrawn")
	}
	r.step(time.Minute)
	if shown, deleted := posEvents(t, own.take(t)); len(shown)+len(deleted) != 0 {
		t.Fatal("withdrawn twice")
	}

	// Link down while the unit leaves: withdrawn after the reconnect.
	r.fix("alpha", "medic", 41.5, -74.5)
	r.step(time.Second)
	if shown, _ := posEvents(t, own.take(t)); len(shown) != 1 {
		t.Fatal("not sent again")
	}
	own.tc.mu.Lock()
	own.tc.status = "error"
	own.tc.mu.Unlock()
	r.s.mu.Lock()
	delete(r.s.clients, userKey("alpha", "medic"))
	r.s.mu.Unlock()
	r.step(takPosStale + time.Minute)
	own.tc.mu.Lock()
	own.tc.status, own.tc.since = "connected", r.now
	own.tc.mu.Unlock()
	r.step(time.Second)
	if _, deleted := posEvents(t, own.take(t)); len(deleted) != 1 {
		t.Fatal("contact left behind by a down link not withdrawn")
	}

	// The plain form still just goes stale.
	r2 := newPosRig(t)
	own2 := r2.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r2.on("alpha", TakPositions{})
	r2.step(0)
	own2.take(t)
	r2.step(takPosFresh + time.Second)
	r2.step(takPosStale + time.Second)
	if _, deleted := posEvents(t, own2.take(t)); len(deleted) != 0 {
		t.Fatal("plain dot deleted instead of going stale")
	}
}

// A contact-form dot coming back (own connection, another agency's, the
// master) is still no TAK user: the marker and uid prefix win over the
// endpoint. And a unit whose own TAK client is there still gets no second dot.
func TestTakPositionsContactsEchoIgnored(t *testing.T) {
	r := newPosRig(t)
	ownA := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	ownB := r.ownConn(t, "bravo", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{Contacts: true})
	r.step(0)
	shown, _ := posEvents(t, ownA.take(t))
	if len(shown) != 1 || shown[0].Detail.Contact.Endpoint == "" {
		t.Fatalf("sent: %v", shown)
	}
	for _, p := range []*pipeTak{ownA, ownB, r.master} {
		p.feed(t, shown[0].raw)
		p.feed(t, strings.Replace(shown[0].raw, `<__meshrelay kind="position"/>`, "", 1))
	}
	for _, a := range []string{"alpha", "bravo", "charlie", ""} {
		if u := r.s.takUnitsFor(a); len(u) != 0 {
			t.Fatalf("%q console lists a relayed contact as a TAK user: %v", a, u)
		}
	}
	r.step(time.Minute)
	if _, deleted := posEvents(t, ownA.take(t)); len(deleted) != 0 {
		t.Fatal("own echo taken for the unit's own TAK client")
	}
	ownA.feed(t, pli("ANDROID-medic", "Medic"))
	r.step(time.Second)
	if _, deleted := posEvents(t, ownA.take(t)); len(deleted) != 1 {
		t.Fatal("duplicate rule: not withdrawn when its own TAK client appeared")
	}
}

// The option is stored with the others, role-checked, and a config saved
// before it existed loads as off.
func TestTakPositionsContactsAPI(t *testing.T) {
	r := newPosRig(t)
	addTestSession(r.s, "alphaadmin", "chief", "agency_admin", "alpha")
	addTestSession(r.s, "alphauser", "medic2", "user", "alpha")
	h := r.s.webHandler()
	if rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"enabled":true,"contacts":true}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	} else {
		var st map[string]interface{}
		json.Unmarshal(rec.Body.Bytes(), &st)
		if pos, _ := st["positions"].(map[string]interface{}); pos["contacts"] != true {
			t.Fatalf("status: %v", pos)
		}
	}
	data, _ := os.ReadFile(r.s.config.AgenciesFile)
	if !strings.Contains(string(data), `"contacts": true`) && !strings.Contains(string(data), `"contacts":true`) {
		t.Fatalf("not saved: %s", data)
	}
	if rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"color":"Blue"}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d", rec.Code)
	}
	if a := r.s.agencies["alpha"].TakPositions; a == nil || !a.Contacts || a.Color != "Blue" {
		t.Fatalf("left out = kept: %+v", a)
	}
	if rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "alphaadmin", `{"agency_id":"bravo","contacts":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("other agency = %d", rec.Code)
	}
	if rec := doReq(h, "PUT", "/api/my-agency/tak/positions", "alphauser", `{"contacts":false}`); rec.Code != http.StatusForbidden {
		t.Fatalf("plain user = %d", rec.Code)
	}
	if a := r.s.agencies["alpha"].TakPositions; !a.Contacts {
		t.Fatal("changed by a refused request")
	}
	var old Agency
	if err := json.Unmarshal([]byte(`{"id":"x","tak_positions":{"enabled":true,"color":"Green"}}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.TakPositions == nil || old.TakPositions.Contacts {
		t.Fatalf("old config: %+v", old.TakPositions)
	}
	if st := r.s.takPositionsStatus("bravo"); st["contacts"] != false {
		t.Fatalf("default: %v", st)
	}
}

// The contact-form example in the document is what the code builds.
func TestTakPositionsContactDocExample(t *testing.T) {
	doc, err := os.ReadFile("docs/TAK_POSITIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 14, 5, 0, 0, time.UTC)
	it := takPosItem{UID: takPosUID("", "alpha", "medic"), Callsign: "medic", Color: "Cyan", Contact: true,
		Loc: UnitLocation{Lat: 41.5, Lon: -74.5, Accuracy: 8, Speed: 2.5, Heading: 90, Battery: 77, At: now}}
	if want := takPositionCoT(it, now, takPosStale); !strings.Contains(string(doc), "```xml\n"+want+"\n```") {
		t.Fatalf("the document's contact example is not what the code builds:\n%s", want)
	}
}
