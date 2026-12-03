// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Every time in these tests is a fixed instant or the publisher's fake
// clock, so they pass at any hour of the day.

const testServerKey = "00ff11ee22dd33cc44bb55aa66997788"

// --- CoT builders ------------------------------------------------------------------

func TestSharedMarkerCoTExact(t *testing.T) {
	m := newDirMarker(dirMarker{Kind: "shared", UID: sharedMarkerUID(testServerKey, "a1b2c3d4e5f60718"), ID: "a1b2c3d4e5f60718",
		Channel: 25000, Name: "County 1", Area: "Example County", Lat: 39.8283, Lon: -98.5795, Server: testServerKey})
	got := m.markerCoT(lmrTestNow, dirMarkerStale)
	want := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<event version="2.0" uid="MeshRelay-SC-00ff11ee22dd33cc-a1b2c3d4e5f60718" type="a-n-G" how="h-g-i-g-o" ` +
		`time="2026-11-21T15:04:05.123Z" start="2026-11-21T15:04:05.123Z" stale="2026-11-21T15:19:05.123Z">` +
		`<point lat="39.8283" lon="-98.5795" hae="9999999.0" ce="9999999.0" le="9999999.0"/>` +
		`<detail><contact callsign="County 1 (Example County)"/>` +
		`<usericon iconsetpath="de450cbf-2ffc-47fb-bd2b-ba2db89b035e/Incident/Communication-Ops-Generic.png"/>` +
		`<__meshrelay kind="shared" v="1" id="a1b2c3d4e5f60718" channel="25000" name="County 1" area="Example County" server="00ff11ee22dd33cc44bb55aa66997788"/>` +
		`<remarks>Shared talk channel on MeshRelay (channel 25000). Listen or talk with the MeshRelay ATAK plugin if your agency has access.</remarks>` +
		`</detail></event>`
	if got != want {
		t.Fatalf("shared marker\n got: %s\nwant: %s", got, want)
	}
	if !strings.Contains(docSection(t, "shared"), want) {
		t.Fatal("docs/MAP_MARKERS.md does not carry the shared marker byte for byte")
	}

	// The area already in the name: not repeated. No area: none.
	if c := sharedMarkerCallsign("Example County Fire", "example county"); c != "Example County Fire" {
		t.Fatalf("callsign %q", c)
	}
	if c := sharedMarkerCallsign("Fire 1", ""); c != "Fire 1" {
		t.Fatalf("callsign %q", c)
	}
	// No identity key: "local" in the uid, no server attribute.
	m2 := newDirMarker(dirMarker{Kind: "shared", UID: sharedMarkerUID("", "x"), ID: "x", Channel: 25001, Name: "n", Lat: 1, Lon: 2})
	if g := m2.markerCoT(lmrTestNow, dirMarkerStale); !strings.Contains(g, `uid="MeshRelay-SC-local-x"`) || strings.Contains(g, "server=") ||
		!strings.Contains(g, `area=""`) {
		t.Fatalf("no key: %s", g)
	}
	// The withdraw pair: stale now, then the delete of the same uid.
	w := parseEvents(t, m.markerWithdrawCoT(lmrTestNow))
	if len(w) != 2 || w[0].Stale != "2026-11-21T15:04:05.123Z" || w[1].Type != "t-x-d-d" ||
		w[1].Detail.Link.UID != "MeshRelay-SC-00ff11ee22dd33cc-a1b2c3d4e5f60718" {
		t.Fatalf("withdraw: %+v", w)
	}
}

func TestAreaMarkerCoTExact(t *testing.T) {
	m := newDirMarker(dirMarker{Kind: "area", UID: areaMarkerUID(testServerKey, dirAreaKey("Example County")), Area: "Example County",
		Lat: 39.83, Lon: -98.58, Server: testServerKey})
	got := m.markerCoT(lmrTestNow, dirMarkerStale)
	want := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<event version="2.0" uid="MeshRelay-Area-00ff11ee22dd33cc-93a71cb1957d9478" type="a-n-G" how="h-g-i-g-o" ` +
		`time="2026-11-21T15:04:05.123Z" start="2026-11-21T15:04:05.123Z" stale="2026-11-21T15:19:05.123Z">` +
		`<point lat="39.83" lon="-98.58" hae="9999999.0" ce="9999999.0" le="9999999.0"/>` +
		`<detail><contact callsign="Example County channels"/>` +
		`<usericon iconsetpath="de450cbf-2ffc-47fb-bd2b-ba2db89b035e/Incident/Communication-Ops-Generic.png"/>` +
		`<__meshrelay kind="area" v="1" area="Example County" server="00ff11ee22dd33cc44bb55aa66997788"/>` +
		`<remarks>MeshRelay talk channels for Example County. Open the list with the MeshRelay ATAK plugin.</remarks>` +
		`</detail></event>`
	if got != want {
		t.Fatalf("area marker\n got: %s\nwant: %s", got, want)
	}
	if !strings.Contains(docSection(t, "area"), want) {
		t.Fatal("docs/MAP_MARKERS.md does not carry the area marker byte for byte")
	}
	// The uid follows the area key: any letter case, outer spaces.
	if areaMarkerUID(testServerKey, dirAreaKey("  EXAMPLE county ")) != m.UID {
		t.Fatal("area uid depends on spelling")
	}
}

// docSection returns the ```xml <label> block of docs/MAP_MARKERS.md.
func docSection(t *testing.T, label string) string {
	t.Helper()
	doc, err := os.ReadFile("docs/MAP_MARKERS.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```xml " + label + "\n(.*?)\n```").FindSubmatch(doc)
	if m == nil {
		t.Fatalf("no ```xml %s block in docs/MAP_MARKERS.md", label)
	}
	return strings.ReplaceAll(string(m[1]), "\n", "")
}

// What a plugin's parser sees in the new markers.
type parsedDirMarker struct {
	UID    string `xml:"uid,attr"`
	Detail struct {
		Contact struct {
			Callsign string `xml:"callsign,attr"`
		} `xml:"contact"`
		MR struct {
			Kind    string `xml:"kind,attr"`
			V       string `xml:"v,attr"`
			ID      string `xml:"id,attr"`
			Channel string `xml:"channel,attr"`
			Name    string `xml:"name,attr"`
			Area    string `xml:"area,attr"`
			Server  string `xml:"server,attr"`
		} `xml:"__meshrelay"`
		Remarks string `xml:"remarks"`
		Extra   []struct {
			XMLName xml.Name
		} `xml:",any"`
	} `xml:"detail"`
}

func parseDirEvents(t *testing.T, doc string) []parsedDirMarker {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(doc))
	var out []parsedDirMarker
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "event" {
			var ev parsedDirMarker
			if err := dec.DecodeElement(&ev, &se); err != nil {
				t.Fatalf("event does not parse: %v\n%s", err, doc)
			}
			out = append(out, ev)
		}
	}
	return out
}

// Names, areas and ids that got into the store some other way than the API
// (which refuses them) still cannot add markup to the CoT.
func TestDirMarkerCoTEscapesHostileNames(t *testing.T) {
	hostile := []string{
		`Ops"/><__meshrelay kind="shared" channel="25001" server="evil"/></detail><x a='1'>`,
		`<script>alert(1)</script>`,
		`Fire & Rescue &amp; "quoted" 'single'`,
		"tab\tnew\nline\rcr\x00nul\x01\x1f ",
		strings.Repeat("Long name ", 400),
	}
	for _, h := range hostile {
		for _, kind := range []string{"shared", "area"} {
			m := newDirMarker(dirMarker{Kind: kind, UID: `uid"<&>`, ID: `id"'<&>`, Channel: 25000, Name: h, Area: h, Lat: 1, Lon: 2, Server: `k"<`})
			doc := m.markerCoT(lmrTestNow, dirMarkerStale)
			if strings.Contains(doc, "<script>") || strings.Contains(doc, `server="evil"`) || strings.Contains(doc, "<x ") {
				t.Fatalf("hostile text leaked markup: %s", doc)
			}
			evs := parseDirEvents(t, doc)
			if len(evs) != 1 {
				t.Fatalf("%s: want one event, got %d: %s", kind, len(evs), doc)
			}
			ev := evs[0]
			for _, e := range ev.Detail.Extra {
				switch e.XMLName.Local {
				case "contact", "usericon", "__meshrelay", "remarks":
				default:
					t.Fatalf("unexpected element <%s>: %s", e.XMLName.Local, doc)
				}
			}
			// XML cannot carry most control characters: they come out as U+FFFD.
			// \r in an attribute is escaped and survives; a long text is cut.
			wantText := strings.Map(func(r rune) rune {
				if r == '\t' || r == '\n' || r == '\r' || r >= 0x20 {
					return r
				}
				return '�'
			}, cutUTF8(h, dirMarkerTextMax))
			if ev.Detail.MR.Area != wantText || ev.Detail.MR.Server != `k"<` || ev.UID != `uid"<&>` || ev.Detail.MR.Kind != kind || ev.Detail.MR.V != "1" {
				t.Fatalf("%s: attributes did not survive escaping: %+v", kind, ev.Detail.MR)
			}
			if kind == "shared" && (ev.Detail.MR.Name != wantText || ev.Detail.MR.ID != `id"'<&>` || ev.Detail.MR.Channel != "25000") {
				t.Fatalf("shared: %+v", ev.Detail.MR)
			}
			if len(doc) > 4096 {
				t.Fatalf("a long name made a %d-byte event", len(doc))
			}
			if w := parseDirEvents(t, m.markerWithdrawCoT(lmrTestNow)); len(w) != 2 {
				t.Fatalf("withdraw pair: %d events", len(w))
			}
		}
	}
	// The API refuses them in the first place.
	for _, h := range hostile[:4] {
		if dirAreaOK(h) == nil && validDirName(h) == nil {
			t.Errorf("API would accept %q", h)
		}
	}
}

// Inbound: another MeshRelay server's markers are never shown as TAK users,
// even without the <__meshrelay> detail.
func TestInboundSharedMarkersNotTakUsers(t *testing.T) {
	for _, uid := range []string{"MeshRelay-SC-local-abc", "MeshRelay-Area-0011223344556677-8899aabbccddeeff", "MeshRelay-LMR-x"} {
		if !isMeshRelayMarker(&cotEvent{UID: uid}) {
			t.Errorf("%s not recognised", uid)
		}
	}
	if isMeshRelayMarker(&cotEvent{UID: "ANDROID-123"}) {
		t.Fatal("a TAK user taken for a marker")
	}
}

// --- persistence -------------------------------------------------------------------

func TestDirMarkersPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir.json")
	// A file written by v4.12.0: none of the new fields.
	old := `{"channels":[{"id":"aaaa000000000001","number":25000,"name":"County 1","owner_agency_id":"fire","area":"North",` +
		`"enabled":true,"created_at":"2026-01-01T00:00:00Z","created_by":"root","agencies":["fire"]}],"retired":[]}`
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	s := newWebTestServer(t)
	s.config.DirChannelFile = path
	s.loadDirChannels()
	d := s.dirChannels["aaaa000000000001"]
	if d == nil || !d.Enabled || d.MapOn || d.Lat != nil || len(s.dirAreas) != 0 || s.dirMarkerModeLocked() != dirModeChannels {
		t.Fatalf("old file loaded as %+v, areas %v", d, s.dirAreas)
	}
	if err := s.saveDirChannels(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, k := range []string{"map_on", `"lat"`, `"lon"`, "map_by", "areas", "marker_mode"} {
		if strings.Contains(string(data), k) {
			t.Fatalf("unset field %s written: %s", k, data)
		}
	}

	// Round trip, including 0,0 and the mode.
	s.mu.Lock()
	d.MapOn, d.Lat, d.Lon, d.MapBy = true, f64(0), f64(0), "chief"
	s.dirAreas = map[string]*dirArea{"north": {Name: "North", Lat: f64(39.7), Lon: f64(-98.4), MapOn: true, SetBy: "root"}}
	s.dirMarkerMode = dirModeBoth
	s.mu.Unlock()
	if err := s.saveDirChannels(); err != nil {
		t.Fatal(err)
	}
	s2 := newWebTestServer(t)
	s2.config.DirChannelFile = path
	s2.loadDirChannels()
	d2 := s2.dirChannels["aaaa000000000001"]
	if !d2.MapOn || *d2.Lat != 0 || *d2.Lon != 0 || d2.MapBy != "chief" || s2.dirMarkerModeLocked() != dirModeBoth {
		t.Fatalf("round trip: %+v mode %q", d2, s2.dirMarkerMode)
	}
	if a := s2.dirAreas["north"]; a == nil || !a.markerOn() || *a.Lat != 39.7 {
		t.Fatalf("area round trip: %+v", a)
	}

	// Bad values on load: fail closed, the rest of the file still loads.
	bad := `{"channels":[` +
		`{"id":"b1","number":25001,"name":"Bad lat","owner_agency_id":"fire","enabled":true,"agencies":["fire"],"map_on":true,"lat":91,"lon":0},` +
		`{"id":"b2","number":25002,"name":"Half","owner_agency_id":"fire","enabled":true,"agencies":["fire"],"map_on":true,"lat":41},` +
		`{"id":"b3","number":25003,"name":"No position","owner_agency_id":"fire","enabled":true,"agencies":["fire"],"map_on":true},` +
		`{"id":"b4","number":25004,"name":"Good","owner_agency_id":"fire","enabled":true,"agencies":["fire"],"map_on":true,"lat":41,"lon":-74}],` +
		`"retired":[],"marker_mode":"everything","areas":[` +
		`{"name":"North","lat":41,"lon":-74,"map_on":true},{"name":"NORTH ","lat":1,"lon":1},{"name":"<b>","lat":1,"lon":1},` +
		`{"name":"","lat":1,"lon":1},{"name":"West","lat":0,"lon":200,"map_on":true},{"name":"East","map_on":true}]}`
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	s3 := newWebTestServer(t)
	s3.config.DirChannelFile = path
	s3.loadDirChannels()
	for _, id := range []string{"b1", "b2", "b3"} {
		if c := s3.dirChannels[id]; c == nil || c.MapOn || c.mapMarkerOn() || !c.Enabled {
			t.Fatalf("%s loaded as %+v", id, c)
		}
	}
	if c := s3.dirChannels["b1"]; c.Lat != nil || c.Lon != nil {
		t.Fatal("a bad location was kept")
	}
	if !s3.dirChannels["b4"].mapMarkerOn() {
		t.Fatal("the good channel lost its marker")
	}
	if s3.dirMarkerModeLocked() != dirModeChannels {
		t.Fatalf("unknown mode became %q", s3.dirMarkerModeLocked())
	}
	if len(s3.dirAreas) != 3 || s3.dirAreas["north"].Name != "North" || !s3.dirAreas["north"].markerOn() ||
		s3.dirAreas["west"].markerOn() || s3.dirAreas["west"].Lat != nil || s3.dirAreas["east"].MapOn {
		t.Fatalf("areas loaded as %v", s3.dirAreas)
	}
}

// --- API ---------------------------------------------------------------------------

func TestDirMapAPI(t *testing.T) {
	s := newWebTestServer(t)
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	addTestSession(s, "emsadmin", "medic", "agency_admin", "ems")
	addTestSession(s, "defaultadmin", "boss", "agency_admin", "default")
	h := s.webHandler()
	d := addDir(t, s, dirCreateSpec{Name: "County 1", Area: "North", Owner: "fire", TxPolicy: txOwner})
	other := addDir(t, s, dirCreateSpec{Name: "EMS 1", Area: "North", Owner: "ems", TxPolicy: txOwner})
	s.mu.Lock()
	d.Agencies = append(d.Agencies, "ems") // shared with ems: ems may not place it
	s.mu.Unlock()
	mine := "/api/my-agency/dir-channels/" + d.ID + "/map"
	on := `{"show_on_map":true,"lat":39.83,"lon":-98.58}`

	for _, c := range []struct{ body, why string }{
		{`{"show_on_map":true}`, "on without a position"},
		{`{"show_on_map":true,"lat":null,"lon":null}`, "on with a null position"},
		{`{"show_on_map":false,"lat":39.83}`, "latitude without longitude"},
		{`{"show_on_map":true,"lat":91,"lon":0}`, "latitude out of range"},
		{`{"show_on_map":true,"lat":0,"lon":-181}`, "longitude out of range"},
		{`{"show_on_map":true,"lat":"x","lon":0}`, "not a number"},
		{`{"show_on_map":true,"lat":1e999,"lon":0}`, "infinite"},
		{`{"show_on_map":true,"lat":1,"lon":2,"pad":"` + strings.Repeat("x", 5000) + `"}`, "too large"},
		{`not json`, "not JSON"},
	} {
		if rec := doReq(h, "PUT", mine, "fireadmin", c.body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", c.why, rec.Code, rec.Body.String())
		}
	}
	if d.MapOn || d.Lat != nil {
		t.Fatal("a refused request changed the channel")
	}

	// Who may: the owner and the server admin. The agency it is shared with,
	// an unrelated agency, dispatch and an agency admin on the server admin's
	// route may not.
	for _, c := range []struct {
		tok, path string
		code      int
	}{
		{"emsadmin", mine, http.StatusForbidden},
		{"defaultadmin", mine, http.StatusForbidden},
		{"firedispatch", mine, http.StatusForbidden},
		{"", mine, http.StatusUnauthorized},
		{"fireadmin", "/api/dir-channels/" + d.ID + "/map", http.StatusForbidden},
		{"fireadmin", "/api/my-agency/dir-channels/nope/map", http.StatusNotFound},
		{"fireadmin", "/api/my-agency/dir-channels/" + other.ID + "/map", http.StatusForbidden},
	} {
		if rec := doReq(h, "PUT", c.path, c.tok, on); rec.Code != c.code {
			t.Errorf("%q PUT %s: %d %s, want %d", c.tok, c.path, rec.Code, rec.Body.String(), c.code)
		}
	}
	if d.MapOn || other.MapOn {
		t.Fatal("a refused caller switched a marker on")
	}

	rec := doReq(h, "PUT", mine, "fireadmin", on)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Channel dirView `json:"channel"`
	}
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if !resp.Channel.ShowOnMap || *resp.Channel.Lat != 39.83 || resp.Channel.MapState != "on" ||
		resp.Channel.MapMarker == nil || resp.Channel.MapMarker.AgencyID != "fire" || resp.Channel.MapMarker.TAK != "none" || resp.Channel.MapCounts != nil {
		t.Fatalf("owner response: %s", rec.Body.String())
	}
	if !d.mapMarkerOn() || d.MapBy != "chief" {
		t.Fatalf("not stored: %+v", d)
	}
	data, _ := os.ReadFile(s.dirChannelsFile())
	var saved dirChannelFile
	if json.Unmarshal(data, &saved) != nil || len(saved.Channels) != 2 {
		t.Fatalf("not saved: %s", data)
	}
	for _, c := range saved.Channels {
		if c.ID == d.ID && (!c.MapOn || c.Lat == nil || *c.Lat != 39.83 || *c.Lon != -98.58) {
			t.Fatalf("not saved: %s", data)
		}
	}
	found := false
	for _, e := range s.activityLog.GetRecent(20) {
		if strings.Contains(e.Details, "map marker ON") {
			found = true
		}
	}
	if !found {
		t.Fatal("no activity entry")
	}

	// The list: the owner sees the position; ems, which it is shared with,
	// does not (the catalog gives it what it may know).
	var views []dirView
	json.Unmarshal(doReq(h, "GET", "/api/my-agency/dir-channels", "fireadmin", "").Body.Bytes(), &views)
	if len(views) != 1 || !views[0].ShowOnMap || views[0].Lat == nil || views[0].MapMarker == nil {
		t.Fatalf("owner list: %+v", views)
	}
	raw := doReq(h, "GET", "/api/my-agency/dir-channels", "emsadmin", "").Body.String()
	views = nil
	json.Unmarshal([]byte(raw), &views)
	for _, v := range views {
		if v.ID == d.ID && (v.ShowOnMap || v.Lat != nil || v.MapState != "" || v.MapMarker != nil) {
			t.Fatalf("shared viewer sees the marker settings: %s", raw)
		}
	}
	// The server admin: counts of agencies, not rows.
	views = nil
	json.Unmarshal(doReq(h, "GET", "/api/dir-channels", "super", "").Body.Bytes(), &views)
	for _, v := range views {
		if v.ID == d.ID && (v.MapCounts == nil || v.MapCounts["none"] != 2 || v.MapMarker != nil) {
			t.Fatalf("super list: %+v", v)
		}
	}

	// Server admin, through its own route: off, position cleared.
	if rec := doReq(h, "PUT", "/api/dir-channels/"+d.ID+"/map", "super", `{"show_on_map":false,"lat":null,"lon":null}`); rec.Code != http.StatusOK {
		t.Fatalf("super: %d %s", rec.Code, rec.Body.String())
	}
	if d.MapOn || d.Lat != nil {
		t.Fatalf("not cleared: %+v", d)
	}
}

func TestDirMapBulkAPI(t *testing.T) {
	s := newWebTestServer(t)
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	addTestSession(s, "emsadmin", "medic", "agency_admin", "ems")
	h := s.webHandler()
	a := addDir(t, s, dirCreateSpec{Name: "Fire 1", Owner: "fire"})
	b := addDir(t, s, dirCreateSpec{Name: "Fire 2", Owner: "fire"})
	e := addDir(t, s, dirCreateSpec{Name: "EMS 1", Owner: "ems"})
	s.mu.Lock()
	e.Agencies = append(e.Agencies, "fire") // shared with fire: fire still may not place it
	s.mu.Unlock()
	path := "/api/my-agency/dir-channels/map-bulk"
	line := func(n int, lat, lon string) string { return fmt.Sprintf("%d, %s, %s", n, lat, lon) }

	for _, c := range []struct{ body, why string }{
		{`{"lines":""}`, "empty"},
		{`{"lines":"` + line(a.Number, "41", "-74") + `\n` + line(e.Number, "41", "-74") + `"}`, "a line for another agency's channel"},
		{`{"lines":"` + line(a.Number, "41", "-74") + `\n` + line(a.Number, "42", "-74") + `"}`, "the same channel twice"},
		{`{"lines":"` + line(a.Number, "91", "-74") + `"}`, "latitude out of range"},
		{`{"lines":"` + line(a.Number, "x", "-74") + `"}`, "not a number"},
		{`{"lines":"25999, 41, -74"}`, "no such number"},
		{`{"lines":"41, -74"}`, "too few fields"},
		{`{"lines":"` + strings.Repeat(line(a.Number, "41", "-74")+`\n`, dirAgencyBulkMax+1) + `"}`, "too many lines"},
	} {
		rec := doReq(h, "POST", path, "fireadmin", c.body)
		if rec.Code == http.StatusOK {
			t.Errorf("%s: accepted", c.why)
		}
	}
	if a.MapOn || a.Lat != nil || e.MapOn {
		t.Fatal("a refused bulk request changed a channel (all or nothing)")
	}
	for _, tok := range []string{"firedispatch", "emsadmin"} {
		if rec := doReq(h, "POST", path, tok, `{"lines":"`+line(a.Number, "41", "-74")+`"}`); rec.Code != http.StatusForbidden {
			t.Errorf("%s bulk on fire's channel: %d", tok, rec.Code)
		}
	}
	if rec := doReq(h, "POST", "/api/dir-channels/map-bulk", "fireadmin", `{"lines":"`+line(a.Number, "41", "-74")+`"}`); rec.Code != http.StatusForbidden {
		t.Errorf("agency admin on the server admin's route: %d", rec.Code)
	}
	// By number and by id.
	rec := doReq(h, "POST", path, "fireadmin", `{"lines":"`+line(a.Number, "39.5", "-98.25")+`\n`+b.ID+`, 40, -97"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"updated":2`) {
		t.Fatalf("bulk: %d %s", rec.Code, rec.Body.String())
	}
	if !a.mapMarkerOn() || *a.Lat != 39.5 || !b.mapMarkerOn() || *b.Lon != -97 {
		t.Fatalf("not stored: %+v %+v", a, b)
	}
	// The server admin: any owner, up to 1000 lines.
	if rec := doReq(h, "POST", "/api/dir-channels/map-bulk", "super", `{"lines":"`+line(e.Number, "1", "2")+`","show_on_map":false}`); rec.Code != http.StatusOK {
		t.Fatalf("super bulk: %d %s", rec.Code, rec.Body.String())
	}
	if e.MapOn || e.Lat == nil || *e.Lat != 1 {
		t.Fatalf("super bulk with show off: %+v", e)
	}
	if rec := doReq(h, "POST", "/api/dir-channels/map-bulk", "super", `{"lines":"`+strings.Repeat(line(e.Number, "1", "2")+`\n`, dirBulkMax+1)+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("super over the limit: %d", rec.Code)
	}
	if rec := doReq(h, "POST", path, "fireadmin", `{"lines":"`+strings.Repeat("x", dirMapBulkBodyMax)+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized body: %d", rec.Code)
	}
}

func TestDirAreasAndModeAPI(t *testing.T) {
	s := newWebTestServer(t)
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	h := s.webHandler()
	addDir(t, s, dirCreateSpec{Name: "C1", Area: "Example County", Owner: "fire"})
	off := addDir(t, s, dirCreateSpec{Name: "C2", Area: "EXAMPLE county", Owner: "ems"})
	s.mu.Lock()
	off.Enabled = false
	s.mu.Unlock()

	// Server admin only.
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/dir-areas", ""},
		{"POST", "/api/dir-areas", `{"name":"Example County","lat":41,"lon":-74,"show_on_map":true}`},
		{"POST", "/api/dir-areas/bulk", `{"lines":"Example County, 41, -74"}`},
		{"POST", "/api/dir-areas/remove", `{"name":"Example County"}`},
		{"PUT", "/api/dir-channels/map-settings", `{"marker_mode":"off"}`},
	} {
		for _, tok := range []string{"fireadmin", "firedispatch"} {
			if rec := doReq(h, c.method, c.path, tok, c.body); rec.Code != http.StatusForbidden {
				t.Errorf("%s %s %s: %d, want 403", tok, c.method, c.path, rec.Code)
			}
		}
	}
	if len(s.dirAreas) != 0 || s.dirMarkerMode != "" {
		t.Fatal("a refused caller changed areas or the mode")
	}

	for _, c := range []struct{ body, why string }{
		{`{"name":"","lat":1,"lon":1}`, "no name"},
		{`{"name":"<b>","lat":1,"lon":1}`, "markup"},
		{`{"name":"` + strings.Repeat("a", 65) + `","lat":1,"lon":1}`, "too long"},
		{`{"name":"A","show_on_map":true}`, "on without a position"},
		{`{"name":"A","lat":1}`, "half a position"},
		{`{"name":"A","lat":1,"lon":181}`, "out of range"},
	} {
		if rec := doReq(h, "POST", "/api/dir-areas", "super", c.body); rec.Code != http.StatusBadRequest {
			t.Errorf("area %s: %d", c.why, rec.Code)
		}
	}
	if rec := doReq(h, "POST", "/api/dir-areas", "super", `{"name":"Example County","lat":39.83,"lon":-98.58,"show_on_map":true}`); rec.Code != http.StatusOK {
		t.Fatalf("area: %d %s", rec.Code, rec.Body.String())
	}
	// Bulk: the name may hold commas; a bad line refuses all.
	if rec := doReq(h, "POST", "/api/dir-areas/bulk", "super", `{"lines":"Town, North, 40, -97\nBad, 95, 0"}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "line 2") || s.dirAreas["town, north"] != nil {
		t.Fatalf("bad bulk: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/dir-areas/bulk", "super", `{"lines":"Town, North, 40, -97\nTown, NORTH, 41, -97"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate area in bulk: %d", rec.Code)
	}
	if rec := doReq(h, "POST", "/api/dir-areas/bulk", "super", `{"lines":"Town, North, 40, -97"}`); rec.Code != http.StatusOK {
		t.Fatalf("bulk: %d %s", rec.Code, rec.Body.String())
	}
	if a := s.dirAreas["town, north"]; a == nil || a.Name != "Town, North" || !a.markerOn() {
		t.Fatalf("bulk area: %+v", a)
	}

	var got struct {
		Plan  dirMapPlan     `json:"plan"`
		Areas []*dirAreaView `json:"areas"`
	}
	json.Unmarshal(doReq(h, "GET", "/api/dir-areas", "super", "").Body.Bytes(), &got)
	if len(got.Areas) != 2 || got.Areas[0].Name != "Example County" || got.Areas[0].Channels != 2 || got.Areas[0].Enabled != 1 ||
		!got.Areas[0].Record || got.Areas[0].Published || !got.Areas[1].Orphaned || got.Plan.Mode != dirModeChannels {
		t.Fatalf("areas: %+v plan %+v", got.Areas, got.Plan)
	}

	// The mode; map-settings is not taken for a channel id.
	if rec := doReq(h, "PUT", "/api/dir-channels/map-settings", "super", `{"marker_mode":"everything"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown mode: %d", rec.Code)
	}
	if rec := doReq(h, "PUT", "/api/dir-channels/map-settings", "super", `{"marker_mode":"areas"}`); rec.Code != http.StatusOK || s.dirMarkerModeLocked() != dirModeAreas {
		t.Fatalf("mode: %d %s", rec.Code, rec.Body.String())
	}
	json.Unmarshal(doReq(h, "GET", "/api/dir-areas", "super", "").Body.Bytes(), &got)
	if !got.Areas[0].Published {
		t.Fatalf("area not published in areas mode: %+v", got.Areas[0])
	}
	data, _ := os.ReadFile(s.dirChannelsFile())
	var saved dirChannelFile
	if json.Unmarshal(data, &saved) != nil || saved.MarkerMode != dirModeAreas || len(saved.Areas) != 2 || saved.Areas[1].Name != "Town, North" {
		t.Fatalf("not saved: %s", data)
	}

	if rec := doReq(h, "POST", "/api/dir-areas/remove", "super", `{"name":"TOWN, north"}`); rec.Code != http.StatusOK || s.dirAreas["town, north"] != nil {
		t.Fatalf("remove: %d", rec.Code)
	}
	if rec := doReq(h, "POST", "/api/dir-areas/remove", "super", `{"name":"Nowhere"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("remove unknown: %d", rec.Code)
	}
}

// The new routes in the role table: agency admins get exactly the two
// owner-checked channel routes; dispatch none; everything else is the
// server admin's by omission.
func TestDirMapRoutePolicy(t *testing.T) {
	s := newWebTestServer(t)
	want := map[string][2]bool{ // agency admin, dispatch
		"PUT /api/my-agency/dir-channels/{id}/map":  {true, false},
		"POST /api/my-agency/dir-channels/map-bulk": {true, false},
		"PUT /api/dir-channels/{id}/map":            {false, false},
		"POST /api/dir-channels/map-bulk":           {false, false},
		"PUT /api/dir-channels/map-settings":        {false, false},
		"GET /api/dir-areas":                        {false, false},
		"POST /api/dir-areas":                       {false, false},
		"POST /api/dir-areas/bulk":                  {false, false},
		"POST /api/dir-areas/remove":                {false, false},
	}
	seen := map[string]bool{}
	walkAPIRoutes(t, s, func(method, tmpl string) {
		k := method + " " + tmpl
		w, ok := want[k]
		if !ok {
			return
		}
		seen[k] = true
		if routeAllowed("agency_admin", method, tmpl) != w[0] || routeAllowed("dispatch", method, tmpl) != w[1] || !routeAllowed("super_admin", method, tmpl) {
			t.Errorf("%s: agency admin %v dispatch %v", k, routeAllowed("agency_admin", method, tmpl), routeAllowed("dispatch", method, tmpl))
		}
	})
	for k := range want {
		if !seen[k] {
			t.Errorf("route %s not registered", k)
		}
	}
}

// --- publisher ---------------------------------------------------------------------

type dirMarkRig struct {
	s     *Server
	p     *takMarkerPublisher
	links *fakeTakLinks
	now   time.Time
}

// newDirMarkRig: agencies default, fire, ems, dpw; TAK links up for all of
// them through the deliver seam; the publisher's clock is r.now.
func newDirMarkRig(t *testing.T) *dirMarkRig {
	t.Helper()
	s := newWebTestServer(t)
	s.setIdentity(nil) // marker UIDs without a server fingerprint (scUID)
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	s.agencies["dpw"] = &Agency{ID: "dpw", Name: "DPW"}
	r := &dirMarkRig{s: s, now: lmrTestNow,
		links: &fakeTakLinks{up: map[string]bool{"default": true, "fire": true, "ems": true, "dpw": true}, sent: map[string][]string{}}}
	p := s.dirMarkers()
	p.deliver = r.links.deliver
	p.now = func() time.Time { return r.now }
	p.desired = func() map[string]map[string]takMarkerItem { return s.dirDesiredMarkers(nil) }
	p.sameServer, p.sameAudience = nil, nil
	r.p = p
	return r
}

func (r *dirMarkRig) channel(t *testing.T, name, area, owner string, agencies ...string) *DirChannel {
	t.Helper()
	d := addDir(t, r.s, dirCreateSpec{Name: name, Area: area, Owner: owner, TxPolicy: txOwner})
	r.s.mu.Lock()
	d.Agencies = append(d.Agencies, agencies...)
	d.MapOn, d.Lat, d.Lon = true, f64(39.83), f64(-98.58)
	r.s.mu.Unlock()
	return d
}

// count shows and deletes of uid in doc.
func countUID(doc, uid string) (shows, deletes int) {
	u := `uid="` + uid + `"`
	for _, ev := range strings.Split(doc, "<event ")[1:] {
		switch {
		case strings.Contains(ev, `type="t-x-d-d"`) && strings.Contains(ev, `<link `+u):
			deletes++
		case strings.HasPrefix(ev, `version="2.0" `+u):
			shows++
		}
	}
	return
}

func events(doc string) int { return strings.Count(doc, "<event ") }

func scUID(d *DirChannel) string { return sharedMarkerUID("", d.ID) }

func TestSharedMarkerPublishAndWithdraw(t *testing.T) {
	r := newDirMarkRig(t)
	d := r.channel(t, "County 1", "North", "fire", "ems")
	r.s.mu.Lock()
	d.MapOn = false
	r.s.mu.Unlock()
	uid := scUID(d)

	r.p.pass()
	if len(r.links.sent) != 0 {
		t.Fatalf("sent while off: %v", r.links.sent)
	}
	set := func(f func()) { r.s.mu.Lock(); f(); r.s.mu.Unlock() }

	set(func() { d.MapOn = true })
	r.p.pass()
	for _, a := range []string{"fire", "ems"} {
		got := r.links.take(a)
		if sh, del := countUID(got, uid); sh != 1 || del != 0 || !strings.Contains(got, `stale="2026-11-21T15:19:05.123Z"`) ||
			!strings.Contains(got, `kind="shared"`) {
			t.Fatalf("%s after switch-on: %s", a, got)
		}
	}
	if r.links.take("dpw") != "" || r.links.take("default") != "" {
		t.Fatal("an agency the channel does not reach got the marker")
	}

	// Not re-sent before 5 minutes, re-sent after.
	r.p.pass()
	r.now = lmrTestNow.Add(4 * time.Minute)
	r.p.drain()
	if r.links.take("fire") != "" {
		t.Fatal("re-sent before the interval")
	}
	r.now = lmrTestNow.Add(5 * time.Minute)
	r.p.drain()
	if sh, _ := countUID(r.links.take("fire"), uid); sh != 1 {
		t.Fatal("not re-sent after the interval")
	}
	r.links.take("ems")

	// Rename and move: same uid, sent at once.
	set(func() { d.Name = "County One" })
	r.p.pass()
	if got := r.links.take("fire"); !strings.Contains(got, `callsign="County One (North)"`) || !strings.Contains(got, `uid="`+uid+`"`) {
		t.Fatalf("rename: %s", got)
	}
	set(func() { d.Lat = f64(40.5) })
	r.p.pass()
	if got := r.links.take("fire"); !strings.Contains(got, `lat="40.5"`) {
		t.Fatalf("move: %s", got)
	}
	r.links.take("ems")

	// Unshared from ems: ems withdraws (stale copy + delete), fire keeps it.
	set(func() { d.Agencies = []string{"fire"} })
	r.p.pass()
	if sh, del := countUID(r.links.take("ems"), uid); sh != 1 || del != 1 {
		t.Fatalf("unshare: shows %d deletes %d", sh, del)
	}
	if _, del := countUID(r.links.take("fire"), uid); del != 0 {
		t.Fatal("fire lost the marker")
	}
	r.p.pass()
	if r.links.take("ems") != "" {
		t.Fatal("withdrawal repeated")
	}

	// Share-all on: every agency; off again: withdrawn from all but fire.
	set(func() { d.ShareAll = true })
	r.p.pass()
	for _, a := range []string{"default", "ems", "dpw"} {
		if sh, _ := countUID(r.links.take(a), uid); sh != 1 {
			t.Fatalf("share-all: %s did not get it", a)
		}
	}
	set(func() { d.ShareAll = false })
	r.p.pass()
	for _, a := range []string{"default", "ems", "dpw"} {
		if _, del := countUID(r.links.take(a), uid); del != 1 {
			t.Fatalf("share-all off: %s not withdrawn", a)
		}
	}
	if _, del := countUID(r.links.take("fire"), uid); del != 0 {
		t.Fatal("share-all off withdrew the owner's copy")
	}

	// Disabled: withdrawn; enabled: back. Switched off: withdrawn.
	set(func() { d.Enabled = false })
	r.p.pass()
	if _, del := countUID(r.links.take("fire"), uid); del != 1 {
		t.Fatal("disable did not withdraw")
	}
	set(func() { d.Enabled = true })
	r.p.pass()
	if sh, _ := countUID(r.links.take("fire"), uid); sh != 1 {
		t.Fatal("enable did not restore")
	}
	set(func() { d.MapOn = false })
	r.p.pass()
	if _, del := countUID(r.links.take("fire"), uid); del != 1 {
		t.Fatal("switch-off did not withdraw")
	}
	// Owner agency deleted (the channel goes ownerless and disabled).
	set(func() { d.MapOn = true })
	r.p.pass()
	r.links.take("fire")
	set(func() { d.FormerOwner, d.OwnerAgencyID, d.Enabled = "fire", "", false })
	r.p.pass()
	if _, del := countUID(r.links.take("fire"), uid); del != 1 {
		t.Fatal("ownerless channel not withdrawn")
	}
	// Deleted while shown.
	set(func() { d.OwnerAgencyID, d.Enabled = "fire", true })
	r.p.pass()
	r.links.take("fire")
	set(func() { delete(r.s.dirChannels, d.ID); delete(r.s.dirByNumber, d.Number) })
	r.p.pass()
	if _, del := countUID(r.links.take("fire"), uid); del != 1 {
		t.Fatal("delete did not withdraw")
	}
}

func TestAreaMarkersAndModes(t *testing.T) {
	r := newDirMarkRig(t)
	c1 := r.channel(t, "North 1", "North", "fire")
	c2 := r.channel(t, "North 2", "north", "ems")
	set := func(f func()) { r.s.mu.Lock(); f(); r.s.mu.Unlock() }
	set(func() {
		r.s.dirAreas = map[string]*dirArea{"north": {Name: "North", Lat: f64(39.7), Lon: f64(-98.4), MapOn: true}}
	})
	area := areaMarkerUID("", "north")

	// Default mode "channels": channel markers only.
	r.p.pass()
	f := r.links.take("fire")
	if sh, _ := countUID(f, scUID(c1)); sh != 1 || strings.Contains(f, area) {
		t.Fatalf("channels mode: %s", f)
	}
	r.links.take("ems")

	// "areas": channel markers withdrawn, one area marker to both agencies.
	set(func() { r.s.dirMarkerMode = dirModeAreas })
	r.p.pass()
	f, e := r.links.take("fire"), r.links.take("ems")
	if _, del := countUID(f, scUID(c1)); del != 1 {
		t.Fatalf("areas mode kept the channel marker: %s", f)
	}
	if sh, _ := countUID(f, area); sh != 1 || !strings.Contains(f, `callsign="North channels"`) || !strings.Contains(f, `kind="area"`) {
		t.Fatalf("fire area marker: %s", f)
	}
	if sh, _ := countUID(e, area); sh != 1 {
		t.Fatalf("ems area marker: %s", e)
	}
	if r.links.take("dpw") != "" {
		t.Fatal("an agency with no channel in the area got its marker")
	}

	// "both".
	set(func() { r.s.dirMarkerMode = dirModeBoth })
	r.p.pass()
	if sh, _ := countUID(r.links.take("fire"), scUID(c1)); sh != 1 {
		t.Fatal("both: no channel marker")
	}
	r.links.take("ems")

	// c2 moves to another area: ems loses the North marker, fire keeps it.
	set(func() { c2.Area = "South" })
	r.p.pass()
	if _, del := countUID(r.links.take("ems"), area); del != 1 {
		t.Fatal("area change: old area marker not withdrawn from ems")
	}
	if _, del := countUID(r.links.take("fire"), area); del != 0 {
		t.Fatal("area change: fire lost the area marker")
	}
	// The last channel of the area disabled: the area marker goes.
	set(func() { c1.Enabled = false })
	r.p.pass()
	if _, del := countUID(r.links.take("fire"), area); del != 1 {
		t.Fatal("area with no enabled channel still shown")
	}
	set(func() { c1.Enabled = true })
	r.p.pass()
	r.links.take("fire")
	r.links.take("ems")

	// "off": everything withdrawn, nothing re-sent.
	set(func() { r.s.dirMarkerMode = dirModeOff })
	r.p.pass()
	f = r.links.take("fire")
	if _, d1 := countUID(f, scUID(c1)); d1 != 1 {
		t.Fatalf("off: channel marker not withdrawn: %s", f)
	}
	if _, d2 := countUID(f, area); d2 != 1 {
		t.Fatalf("off: area marker not withdrawn: %s", f)
	}
	if _, d3 := countUID(r.links.take("ems"), scUID(c2)); d3 != 1 {
		t.Fatal("off: ems's channel marker not withdrawn")
	}
	r.now = r.now.Add(time.Hour)
	r.p.pass()
	if f, e := r.links.take("fire"), r.links.take("ems"); f != "" || e != "" {
		t.Fatalf("sent in mode off: %s | %s", f, e)
	}
}

func TestSharedMarkerCap(t *testing.T) {
	r := newDirMarkRig(t)
	r.s.config.DirMapMarkersMax = 2
	var chans []*DirChannel
	for i := 0; i < 3; i++ {
		chans = append(chans, r.channel(t, fmt.Sprintf("C%d", i), "North", "fire"))
	}
	r.s.dirAreas = map[string]*dirArea{"north": {Name: "North", Lat: f64(41), Lon: f64(-74), MapOn: true}}
	r.p.pass()
	if got := r.links.take("fire"); got != "" {
		t.Fatalf("over the cap but published: %s", got)
	}
	r.s.mu.RLock()
	pl := r.s.dirMapPlanLocked()
	state := dirMapState(chans[0], pl)
	r.s.mu.RUnlock()
	if !pl.Capped || pl.ChannelMarkers != 3 || state != "capped" {
		t.Fatalf("plan %+v state %q", pl, state)
	}
	// Area markers still go out above the cap.
	r.s.dirMarkerMode = dirModeBoth
	r.p.pass()
	if got := r.links.take("fire"); events(got) != 1 || !strings.Contains(got, areaMarkerUID("", "north")) {
		t.Fatalf("both over the cap: %s", got)
	}
	// Back under the cap: the channels appear.
	r.s.mu.Lock()
	chans[0].MapOn = false
	r.s.mu.Unlock()
	r.p.pass()
	if got := r.links.take("fire"); events(got) != 2 {
		t.Fatalf("under the cap: %d events", events(got))
	}
}

// Pacing: at most the burst at once, then the rate; changes go before
// re-sends.
func TestSharedMarkerPacing(t *testing.T) {
	r := newDirMarkRig(t)
	r.s.config.DirMapMarkersMax = 1000
	var chans []*DirChannel
	for i := 0; i < 300; i++ {
		chans = append(chans, r.channel(t, fmt.Sprintf("C%03d", i), "", "fire"))
	}
	wait := r.p.pass()
	if n := events(r.links.take("fire")); n != dirMarkerBurst {
		t.Fatalf("first pass sent %d events, want the burst %d", n, dirMarkerBurst)
	}
	if wait != time.Second {
		t.Fatalf("backlog: next wake %v", wait)
	}
	total := dirMarkerBurst
	for i := 1; total < 300; i++ {
		r.now = lmrTestNow.Add(time.Duration(i) * time.Second)
		r.p.drain()
		n := events(r.links.take("fire"))
		if n > dirMarkerRate {
			t.Fatalf("second %d: %d events, want at most %d", i, n, dirMarkerRate)
		}
		total += n
		if i > 30 {
			t.Fatalf("only %d of 300 after 30 s", total)
		}
	}
	// Everything shown; nothing more until the interval.
	r.now = r.now.Add(time.Minute)
	r.p.drain()
	if n := events(r.links.take("fire")); n != 0 {
		t.Fatalf("%d events with nothing due", n)
	}
	// All due again, and one renamed: the change goes first.
	r.now = lmrTestNow.Add(10 * time.Minute)
	r.s.mu.Lock()
	chans[299].Name = "Renamed"
	r.s.mu.Unlock()
	r.p.pass()
	got := r.links.take("fire")
	if events(got) != dirMarkerBurst {
		t.Fatalf("re-send burst: %d", events(got))
	}
	first := strings.SplitN(got, "<event ", 3)[1]
	if !strings.Contains(first, `uid="`+scUID(chans[299])+`"`) || !strings.Contains(first, "Renamed") {
		t.Fatalf("change not first: %s", first)
	}
	// Another target has its own bucket.
	r.s.mu.Lock()
	chans[0].Agencies = append(chans[0].Agencies, "ems")
	r.s.mu.Unlock()
	r.p.pass()
	if sh, _ := countUID(r.links.take("ems"), scUID(chans[0])); sh != 1 {
		t.Fatal("a new target waited for another target's bucket")
	}
}

// Two agencies on one TAK server: one losing the channel does not delete
// the marker the other still carries there.
func TestSharedMarkerSameServerKeepsMarker(t *testing.T) {
	r := newDirMarkRig(t)
	same := func(a, b string) bool { return (a == "fire" && b == "ems") || (a == "ems" && b == "fire") }
	r.p.sameServer = same
	d := r.channel(t, "County 1", "", "fire", "ems")
	uid := scUID(d)
	r.p.pass()
	r.links.take("fire")
	r.links.take("ems")
	r.s.mu.Lock()
	d.Agencies = []string{"fire"}
	r.s.mu.Unlock()
	r.p.pass()
	if got := r.links.take("ems"); got != "" {
		t.Fatalf("delete sent on a connection whose TAK server still carries the marker: %s", got)
	}
	// Now nobody on that server wants it: the delete goes out.
	r.s.mu.Lock()
	d.Enabled = false
	r.s.mu.Unlock()
	r.p.pass()
	if _, del := countUID(r.links.take("fire"), uid); del != 1 {
		t.Fatal("delete not sent when no connection wants it")
	}
	// A different TAK server: the delete goes out as usual.
	r.p.sameServer = func(a, b string) bool { return false }
	r.s.mu.Lock()
	d.Enabled, d.Agencies = true, []string{"fire", "ems"}
	r.s.mu.Unlock()
	r.p.pass()
	r.links.take("fire")
	r.links.take("ems")
	r.s.mu.Lock()
	d.Agencies = []string{"fire"}
	r.s.mu.Unlock()
	r.p.pass()
	if _, del := countUID(r.links.take("ems"), uid); del != 1 {
		t.Fatal("delete suppressed across different TAK servers")
	}
}

// Two connections reaching the same TAK server and groups: one copy.
func TestSharedMarkerSameAudienceSentOnce(t *testing.T) {
	r := newDirMarkRig(t)
	r.p.sameAudience = func(a, b string) bool { return a != b && (a == "fire" || a == "ems") && (b == "fire" || b == "ems") }
	r.p.sameServer = r.p.sameAudience
	d := r.channel(t, "County 1", "", "fire", "ems")
	r.p.pass()
	f, e := r.links.take("fire"), r.links.take("ems")
	sf, _ := countUID(f, scUID(d))
	se, _ := countUID(e, scUID(d))
	if sf+se != 1 {
		t.Fatalf("sent %d + %d times", sf, se)
	}
	// The carrier loses access: the other takes over, and no delete wipes it.
	r.s.mu.Lock()
	d.Agencies = []string{"fire"}
	r.s.mu.Unlock()
	r.p.pass()
	f, e = r.links.take("fire"), r.links.take("ems")
	if sh, _ := countUID(f, scUID(d)); sh != 1 {
		t.Fatalf("fire did not take over: %s", f)
	}
	if _, del := countUID(e, scUID(d)); del != 0 {
		t.Fatal("a delete was sent while fire carries the marker on the same server")
	}
}

// The real TAK seams: master routing, same-server suppression and
// withdrawFromMaster, over pipe connections.
func TestSharedMarkersMaster(t *testing.T) {
	r := newMasterRig(t)
	r.s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	d := addDir(t, r.s, dirCreateSpec{Name: "County 1", Owner: "bravo"})
	r.s.mu.Lock()
	d.MapOn, d.Lat, d.Lon = true, f64(41), f64(-74)
	r.s.mu.Unlock()
	uid := scUID(d)
	if _, ok := r.s.dirDesiredMarkers(nil)[takMasterTarget][uid]; !ok {
		t.Fatal("bravo shares with the master: its marker should go there")
	}
	p := r.s.dirMarkers()
	now := lmrTestNow
	p.now = func() time.Time { return now }
	p.pass()
	if sh, _ := countUID(r.master.take(t), uid); sh != 1 {
		t.Fatal("not published on the master")
	}
	// bravo stops sharing: withdrawn from the master.
	r.s.agencies["bravo"].ShareMasterTAK = false
	p.pass()
	if _, del := countUID(r.master.take(t), uid); del != 1 {
		t.Fatal("not withdrawn from the master")
	}
	r.s.agencies["bravo"].ShareMasterTAK = true
	p.pass()
	r.master.take(t)

	// withdrawFromMaster takes it off.
	r.s.withdrawFromMaster(r.master.tc)
	if _, del := countUID(r.master.take(t), uid); del != 1 {
		t.Fatal("withdrawFromMaster left the shared marker")
	}

	// charlie (not sharing) has its own connection to the master's TAK
	// server and the channel: neither the publisher nor withdrawFromMaster
	// may delete the marker there.
	own := r.ownConn(t, "charlie", "TAK.example.org", 8089)
	r.s.mu.Lock()
	d.Agencies = append(d.Agencies, "charlie")
	r.s.mu.Unlock()
	p.pass()
	r.master.take(t)
	if sh, _ := countUID(own.take(t), uid); sh != 1 {
		t.Fatal("charlie's own connection did not get the marker")
	}
	r.s.withdrawFromMaster(r.master.tc)
	if got := r.master.take(t); strings.Contains(got, uid) {
		t.Fatalf("withdrawFromMaster deleted a marker charlie carries on that server: %s", got)
	}
	r.s.agencies["bravo"].ShareMasterTAK = false
	p.pass()
	if _, del := countUID(r.master.take(t), uid); del != 0 {
		t.Fatal("the publisher deleted a marker charlie carries on that server")
	}
}

// End to end over a real TLS CoT stream: the marker arrives, and the delete
// arrives when the channel is disabled. The publisher stops with its stop
// channel.
func TestSharedMarkerOverTakConnection(t *testing.T) {
	s := newLMRTestServer()
	s.agencies = map[string]*Agency{"ag": {ID: "ag", Name: "Agency"}}
	d := &DirChannel{ID: "e2e0000000000001", Number: 25000, Name: "County <1>", Area: "North", OwnerAgencyID: "ag",
		Agencies: []string{"ag"}, Enabled: true, MapOn: true, Lat: f64(39.83), Lon: f64(-98.58)}
	s.dirChannels = map[string]*DirChannel{d.ID: d}
	s.dirByNumber = map[int]*DirChannel{d.Number: d}
	f := startFakeTAK(t)
	enrollPort, _ := strconv.Atoi(strings.Split(f.enroll.Listener.Addr().String(), ":")[1])
	cfg := TakConfig{AgencyID: "ag", Host: "127.0.0.1", AllowLocal: true, // a TAK server on this machine, set up by a server admin
		StreamPort: f.stream.Addr().(*net.TCPAddr).Port,
		EnrollPort: enrollPort, Username: "dispatch", Callsign: "MeshRelay Dispatch", UID: "MeshRelay-Dispatch-ag-sc", Enabled: true}
	if err := takEnroll(&cfg, "secret"); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { s.dirMarkers().run(stop); close(done) }()
	s.startTak(cfg)
	defer s.stopTak("ag")
	select {
	case <-f.connCh:
	case <-time.After(5 * time.Second):
		t.Fatal("connector never connected")
	}
	uid := scUID(d)
	waitFor(t, "shared marker on the TAK stream", func() bool {
		sh, _ := countUID(f.got(), uid)
		return sh >= 1 && strings.Contains(f.got(), `callsign="County &lt;1&gt; (North)"`)
	})
	s.mu.Lock()
	d.Enabled = false
	s.mu.Unlock()
	s.takMarkersChanged()
	waitFor(t, "delete on the TAK stream", func() bool {
		_, del := countUID(f.got(), uid)
		return del == 1
	})
	close(stop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publisher did not stop")
	}
}

// --- catalog -----------------------------------------------------------------------

func TestCatalogSharedEntryLocation(t *testing.T) {
	s, sink, addrs := catalogServer(t)
	d := addDir(t, s, dirCreateSpec{Name: "County 1", Area: "North", Owner: "a1", TxPolicy: txOwner})
	entry := func() *CatalogEntry {
		resp := fetchCatalog(t, s, sink, addrs["alice"], "alice", CatalogRequest{Limit: 20, Kinds: 0x01})
		if resp == nil {
			t.Fatal("no response")
		}
		for i := range resp.Entries {
			if resp.Entries[i].ID == d.ID {
				return &resp.Entries[i]
			}
		}
		t.Fatal("channel not in the catalog")
		return nil
	}
	if e := entry(); e.Flags&catalogFlagLocation != 0 {
		t.Fatal("location flag without a marker")
	}
	v0 := s.catalogVersionFor("a1")
	s.mu.Lock()
	d.MapOn, d.Lat, d.Lon = true, f64(39.5), f64(-98.25)
	s.mu.Unlock()
	if e := entry(); e.Flags&catalogFlagLocation == 0 || e.Lat != 39.5 || e.Lon != -98.25 {
		t.Fatalf("entry: %+v", e)
	}
	v1 := s.catalogVersionFor("a1")
	if v1 == v0 {
		t.Fatal("version did not move when the marker came on")
	}
	s.mu.Lock()
	d.Lat = f64(39.6)
	s.mu.Unlock()
	if e := entry(); e.Lat != 39.6 {
		t.Fatalf("moved: %+v", e)
	}
	if s.catalogVersionFor("a1") == v1 {
		t.Fatal("version did not move on a move")
	}
	// Switched off (position kept): no location in the catalog.
	s.mu.Lock()
	d.MapOn = false
	s.mu.Unlock()
	if e := entry(); e.Flags&catalogFlagLocation != 0 {
		t.Fatal("location with the marker off")
	}
}

// A link that is down: nothing is lost, a withdrawal waits (up to an hour),
// and after the link is back everything shown there is sent again.
func TestSharedMarkerLinkDownAndBack(t *testing.T) {
	r := newDirMarkRig(t)
	c1 := r.channel(t, "C1", "", "fire")
	c2 := r.channel(t, "C2", "", "fire")
	r.links.up["fire"] = false
	if wait := r.p.pass(); wait != dirMarkerRefresh {
		t.Fatalf("down link: next wake %v, want the refresh %v", wait, dirMarkerRefresh)
	}
	r.links.up["fire"] = true
	r.p.pass()
	if n := events(r.links.take("fire")); n != 2 {
		t.Fatalf("after the link came up: %d events", n)
	}
	// Down again while c1 is renamed: the rename fails, then the link is
	// back: the rename and c2 (not due yet) both go out.
	r.now = lmrTestNow.Add(2 * time.Minute)
	r.links.up["fire"] = false
	r.s.mu.Lock()
	c1.Name = "C1 renamed"
	r.s.mu.Unlock()
	r.p.pass()
	r.now = lmrTestNow.Add(3 * time.Minute)
	r.links.up["fire"] = true
	r.p.pass()
	got := r.links.take("fire")
	if sh, _ := countUID(got, scUID(c1)); sh != 1 || !strings.Contains(got, "C1 renamed") {
		t.Fatalf("rename after reconnect: %s", got)
	}
	if sh, _ := countUID(got, scUID(c2)); sh != 1 {
		t.Fatal("a marker shown before the outage was not sent again after it")
	}
	// Switched off while down: the withdrawal waits, and is dropped after an
	// hour (the TAK server's copy went stale long before).
	r.links.up["fire"] = false
	r.s.mu.Lock()
	c1.MapOn, c2.MapOn = false, false
	r.s.mu.Unlock()
	r.p.pass()
	r.now = lmrTestNow.Add(10 * time.Minute)
	r.links.up["fire"] = true
	r.p.pass()
	if _, del := countUID(r.links.take("fire"), scUID(c1)); del != 1 {
		t.Fatal("pending withdrawal not delivered after the link came back")
	}
	r.s.mu.Lock()
	c1.MapOn = true
	r.s.mu.Unlock()
	r.p.pass()
	r.links.take("fire")
	r.links.up["fire"] = false
	r.s.mu.Lock()
	c1.MapOn = false
	r.s.mu.Unlock()
	r.p.pass()
	r.now = r.now.Add(2 * time.Hour)
	r.p.pass()
	r.links.up["fire"] = true
	r.p.pass()
	if got := r.links.take("fire"); got != "" {
		t.Fatalf("a withdrawal older than an hour was still sent: %s", got)
	}
}
