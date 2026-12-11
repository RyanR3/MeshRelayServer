// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

// lmrHistServer: "ag" (Agency) owns bridge b1 on channel 100 and transcribes;
// "other" (Other) is on the bridge since an hour ago; "far" (Far) is not on
// it. The bridge was created two hours ago.
func lmrHistServer(t *testing.T) (*Server, *LMRBridge) {
	t.Helper()
	trSubsMu.Lock()
	trSubs = map[string]trSub{}
	trSubsMu.Unlock()
	s, _ := newTranscribeTestServer(t, fakeHelper)
	s.agencies["far"] = &Agency{ID: "far", Name: "Far"}
	s.lmrBridges = map[string]*LMRBridge{}
	s.config.LMRBridgeFile = filepath.Join(t.TempDir(), "lmr.json")
	now := time.Now()
	b := &LMRBridge{ID: "b1", Username: "gw", OwnerAgencyID: "ag", Agencies: []string{"ag", "other"},
		Channel: 100, ChannelName: "County VHF", Enabled: true, CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)}
	syncLMRGrantsLocked(b, now.Add(-time.Hour).Format(time.RFC3339))
	s.lmrBridges[b.ID] = b
	return s, b
}

// lmrRecAt stores a finished recording of agency/user on channel ch that
// started at the given time (group: an ad-hoc group's id, or "").
func lmrRecAt(t *testing.T, s *Server, agency, user string, ch int, at time.Time, group string) RecordingInfo {
	t.Helper()
	a := s.recorder.open(agency, ch, user, at)
	if a == nil {
		t.Fatal("recording not opened")
	}
	for i := 0; i < 20; i++ {
		a.w.Write([]byte{0, 0, 0, byte(i * 20), 0, 1, 0xF8})
	}
	a.info.Frames = 20
	a.info.Group = group
	a.w.Flush()
	a.f.Close()
	a.info.DurationMs = 420
	s.recorder.appendIndex(a.info)
	return a.info
}

func setBridgeAgencies(s *Server, b *LMRBridge, agencies ...string) {
	s.mu.Lock()
	b.Agencies = agencies
	syncLMRGrantsLocked(b, nowRFC3339())
	s.mu.Unlock()
}

// phoneHistory asks for a channel's history as the phone at addr and returns
// the flags and the entries' ids (newest first) with their talker names.
func phoneHistory(t *testing.T, s *Server, sent func(string) [][]byte, reset func(), addr *net.UDPAddr, ch int32) (byte, []string, map[string]string) {
	t.Helper()
	reset()
	s.handleTranscriptRequest(&TranscriptRequest{Channel: ch, Limit: 50}, addr)
	var flags byte
	var ids []string
	users := map[string]string{}
	for _, p := range sent(addr.String()) {
		h := parseTranscriptsPacket(t, p)
		flags = h.flags
		for _, e := range h.entries {
			ids = append(ids, e.ID)
			users[e.ID] = e.User
		}
	}
	return flags, ids, users
}

// phoneAudioTotal asks for a recording's audio as the phone at addr and
// returns the chunk total of the first answer (0 = not found / not allowed).
func phoneAudioTotal(t *testing.T, s *Server, sent func(string) [][]byte, reset func(), addr *net.UDPAddr, id string) int {
	t.Helper()
	reset()
	s.handleRecordingAudioRequest(&RecordingAudioRequest{ID: id}, addr)
	deadline := time.Now().Add(3 * time.Second)
	for len(sent(addr.String())) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	pk := sent(addr.String())
	if len(pk) == 0 {
		t.Fatal("no audio answer")
	}
	r := bytes.NewReader(pk[0][1:])
	got, _ := getStr(r)
	var seq, total uint16
	binary.Read(r, binary.BigEndian, &seq)
	binary.Read(r, binary.BigEndian, &total)
	if got != id {
		t.Fatalf("audio answer for %q, want %q", got, id)
	}
	// Let the stream finish so the next request is not queued behind it.
	time.Sleep(20 * time.Millisecond)
	return int(total)
}

func sameIDs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestLMRHistoryPhones(t *testing.T) {
	s, b := lmrHistServer(t)
	sent, reset := phoneSink(s)
	shr := addPhone(s, "other", "unit8", 43000)
	own := addPhone(s, "ag", "medic3", 43001)
	far := addPhone(s, "far", "spy", 43002)

	now := time.Now()
	before := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-3*time.Hour), "")   // before the bridge existed
	early := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-90*time.Minute), "") // before "other" was added
	radio := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-5*time.Minute), "")  // the radio, recorded under the owner
	partner := lmrRecAt(t, s, "other", "unit7", 100, now.Add(-4*time.Minute), "")
	group := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-3*time.Minute), "grp1") // an ad-hoc group's
	tg := lmrRecAt(t, s, "ag", "medic3", 0, now.Add(-2*time.Minute), "")      // the owner's own talkgroup

	// The shared agency sees the radio and its own talker, newest first,
	// with the bare callsign the phone shows for live audio. Recording and
	// transcription follow the owner's settings ("other" has neither on).
	flags, ids, users := phoneHistory(t, s, sent, reset, shr, 100)
	if !sameIDs(ids, partner.ID, radio.ID) || users[radio.ID] != "gw" {
		t.Fatalf("shared agency history = %v %v, want [%s %s]", ids, users, partner.ID, radio.ID)
	}
	if flags&trFlagEnabled == 0 || flags&trFlagRecords == 0 {
		t.Fatalf("shared agency flags %#x, want enabled + records", flags)
	}
	if _, ids, _ := phoneHistory(t, s, sent, reset, shr, 0); len(ids) != 0 {
		t.Fatalf("shared agency saw the owner's talkgroup: %v", ids)
	}

	// The owner: everything it saw before, plus the shared agency's talker.
	_, ids, _ = phoneHistory(t, s, sent, reset, own, 100)
	if !sameIDs(ids, group.ID, partner.ID, radio.ID, early.ID, before.ID) {
		t.Fatalf("owner history = %v", ids)
	}
	if _, ids, _ := phoneHistory(t, s, sent, reset, own, 0); !sameIDs(ids, tg.ID) {
		t.Fatalf("owner talkgroup history = %v", ids)
	}

	// An agency not on the bridge sees nothing and is told nothing.
	if flags, ids, _ := phoneHistory(t, s, sent, reset, far, 100); len(ids) != 0 || flags&trFlagEnabled != 0 {
		t.Fatalf("unrelated agency: flags %#x, %v", flags, ids)
	}

	// Audio by id: the shared agency gets what it may list, nothing else.
	if n := phoneAudioTotal(t, s, sent, reset, shr, radio.ID); n != 1 {
		t.Fatalf("shared agency radio audio total %d", n)
	}
	for _, id := range []string{early.ID, before.ID, group.ID, tg.ID} {
		if n := phoneAudioTotal(t, s, sent, reset, shr, id); n != 0 {
			t.Fatalf("shared agency got audio of %s", id)
		}
	}
	if n := phoneAudioTotal(t, s, sent, reset, far, radio.ID); n != 0 {
		t.Fatal("unrelated agency got the radio's audio")
	}
	if n := phoneAudioTotal(t, s, sent, reset, own, partner.ID); n != 1 {
		t.Fatal("owner could not play the shared agency's talker")
	}

	// Live: phones of all three subscribe; a new radio transmission reaches
	// the owner and the shared agency only; a group's reaches neither other.
	for _, p := range []*net.UDPAddr{shr, own, far} {
		s.handleTranscriptRequest(&TranscriptRequest{Channel: 100, Subscribe: true}, p)
	}
	reset()
	live := lmrRecAt(t, s, "ag", "gw", 100, time.Now(), "")
	s.pushTranscriptToPhones(live, trStateDone, "copy that")
	if pk := sent(shr.String()); len(pk) != 1 {
		t.Fatalf("shared agency got %d live packets", len(pk))
	} else if e := parseTranscriptsPacket(t, pk[0]); e.flags&trFlagLive == 0 || len(e.entries) != 1 ||
		e.entries[0].ID != live.ID || e.entries[0].User != "gw" || e.entries[0].Text != "copy that" {
		t.Fatalf("shared agency live packet %+v", e)
	}
	if len(sent(own.String())) != 1 || len(sent(far.String())) != 0 {
		t.Fatal("live push went to the wrong phones")
	}
	reset()
	s.pushTranscriptToPhones(lmrRecAt(t, s, "ag", "gw", 100, time.Now(), "grp1"), trStateDone, "x")
	if len(sent(shr.String())) != 0 {
		t.Fatal("an ad-hoc group's transcript reached another agency")
	}

	// Taken off the bridge: at once, the open subscription, the history and
	// audio by id all stop.
	setBridgeAgencies(s, b, "ag")
	reset()
	s.pushTranscriptToPhones(lmrRecAt(t, s, "ag", "gw", 100, time.Now(), ""), trStateDone, "y")
	if len(sent(shr.String())) != 0 || len(sent(own.String())) != 1 {
		t.Fatal("a removed agency's open subscription still got the radio")
	}
	if flags, ids, _ := phoneHistory(t, s, sent, reset, shr, 100); !sameIDs(ids, partner.ID) || flags&trFlagEnabled != 0 {
		t.Fatalf("removed agency history = %v (flags %#x), want only its own", ids, flags)
	}
	if n := phoneAudioTotal(t, s, sent, reset, shr, radio.ID); n != 0 {
		t.Fatal("a removed agency still got the radio's audio by id")
	}

	// Added again: it starts again from now, nothing older.
	time.Sleep(1100 * time.Millisecond) // grant times are kept to the second
	setBridgeAgencies(s, b, "ag", "other")
	if _, ids, _ := phoneHistory(t, s, sent, reset, shr, 100); !sameIDs(ids, partner.ID) {
		t.Fatalf("re-added agency sees older traffic: %v", ids)
	}
	// The owner no longer sees the shared agency's talker from before its
	// current grant either.
	if _, ids, _ := phoneHistory(t, s, sent, reset, own, 100); containsString(ids, partner.ID) {
		t.Fatal("owner sees the shared agency's traffic from an earlier grant")
	}
}

func TestLMRHistoryShareAllAndLimits(t *testing.T) {
	s, b := lmrHistServer(t)
	now := time.Now()
	s.agencies["late"] = &Agency{ID: "late", Name: "Late", CreatedAt: now.Add(-3 * time.Minute).Format(time.RFC3339)}
	s.agencies["event-x"] = &Agency{ID: "event-x", Name: "Event"}
	b.Agencies = []string{"ag"}
	b.ShareAll = true
	syncLMRGrantsLocked(b, now.Add(-time.Hour).Format(time.RFC3339))
	if b.Grants != nil || b.ShareAllSince == "" {
		t.Fatalf("grants after share-all: %+v %q", b.Grants, b.ShareAllSince)
	}
	early := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-90*time.Minute), "")
	radio := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-5*time.Minute), "")
	recent := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-time.Minute), "")
	visible := func(viewer string, info RecordingInfo) bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.lmrHistoryLocked(viewer, 100).allows(&info)
	}
	if !visible("far", radio) || visible("far", early) {
		t.Fatal("share-all agency: wrong view of the radio")
	}
	if visible("late", radio) || !visible("late", recent) {
		t.Fatal("an agency created after share-all sees traffic from before it existed")
	}
	if visible("event-x", recent) {
		t.Fatal("a guest-event agency sees a share-all bridge's traffic")
	}
	// Share-all off: the time goes, and so does the view.
	s.mu.Lock()
	b.ShareAll = false
	syncLMRGrantsLocked(b, nowRFC3339())
	s.mu.Unlock()
	if b.ShareAllSince != "" || visible("far", radio) {
		t.Fatal("share-all off still shows the radio")
	}

	// A bridge on a reused number: nothing older than the bridge itself,
	// even with a grant time (here set by hand) before it.
	b.ShareAll = false
	b.Agencies = []string{"ag", "other"}
	b.CreatedAt = now.Add(-2 * time.Minute).Format(time.RFC3339)
	b.Grants = map[string]string{"other": now.Add(-24 * time.Hour).Format(time.RFC3339)}
	if visible("other", radio) || !visible("other", recent) {
		t.Fatal("an earlier bridge's traffic on the reused number is visible")
	}
	if visible("ag", lmrRecAt(t, s, "other", "unit7", 100, now.Add(-5*time.Minute), "")) {
		t.Fatal("the owner sees a shared agency's traffic from before the bridge")
	}

	// A disabled bridge shows nothing of other agencies.
	b.Enabled = false
	if visible("other", recent) {
		t.Fatal("a disabled bridge's traffic is shown to another agency")
	}
	b.Enabled = true

	// A recording on the number tagged with a shared channel is never
	// matched by the bridge rule.
	tagged := recent
	tagged.Dir = "d1"
	if visible("other", tagged) {
		t.Fatal("a shared-channel recording matched the bridge rule")
	}
}

func TestLMRHistoryConsoles(t *testing.T) {
	s, b := lmrHistServer(t)
	oc := addConsole(t, s, "other", "oc")
	fc := addConsole(t, s, "far", "fc")
	ac := addConsole(t, s, "ag", "ac")

	now := time.Now()
	early := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-90*time.Minute), "")
	radio := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-5*time.Minute), "")
	partner := lmrRecAt(t, s, "other", "unit7", 100, now.Add(-4*time.Minute), "")
	group := lmrRecAt(t, s, "ag", "gw", 100, now.Add(-3*time.Minute), "grp1")
	tg := lmrRecAt(t, s, "ag", "medic3", 0, now.Add(-2*time.Minute), "")

	day := func(r RecordingInfo) string { return time.UnixMilli(r.Start).Format(recDayFmt) }
	list := func(tok, q string, r RecordingInfo) map[string]RecordingInfo {
		req := httptest.NewRequest("GET", "/api/recordings?date="+day(r)+q, nil)
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		rec := httptest.NewRecorder()
		s.handleListRecordings(rec, req)
		var out []RecordingInfo
		json.Unmarshal(rec.Body.Bytes(), &out)
		m := map[string]RecordingInfo{}
		for _, x := range out {
			m[x.ID] = x
		}
		return m
	}
	audio := func(tok, id string) int {
		req := httptest.NewRequest("GET", "/api/recordings/"+id+"/audio", nil)
		req = mux.SetURLVars(req, map[string]string{"id": id})
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		rec := httptest.NewRecorder()
		s.handleRecordingAudio(rec, req)
		return rec.Code
	}
	row := "&agency=other&channel=100"

	// The shared agency's console, on its own row of the bridge channel.
	got := list("oc", row, radio)
	if r, ok := got[radio.ID]; !ok || r.AgencyName != "Agency" || r.ChannelName != "County VHF" || r.Shared {
		t.Fatalf("shared agency console: radio row %+v (ok %v)", r, ok)
	}
	if r, ok := list("oc", row, partner)[partner.ID]; !ok || r.AgencyName != "" {
		t.Fatalf("shared agency console: its own talker %+v (ok %v)", r, ok)
	}
	for _, r := range []RecordingInfo{early, group} {
		if _, ok := list("oc", row, r)[r.ID]; ok {
			t.Fatalf("shared agency console listed %s", r.ID)
		}
	}
	if _, ok := list("oc", "", radio)[radio.ID]; !ok {
		t.Fatal("shared agency console: the radio missing from All channels")
	}
	if _, ok := list("oc", "", tg)[tg.ID]; ok {
		t.Fatal("shared agency console: the owner's talkgroup listed")
	}
	if audio("oc", radio.ID) != http.StatusOK || audio("oc", early.ID) != http.StatusNotFound || audio("oc", group.ID) != http.StatusNotFound {
		t.Fatal("shared agency console playback")
	}
	if len(list("fc", "", radio)) != 0 || audio("fc", radio.ID) != http.StatusNotFound {
		t.Fatal("unrelated agency console got the radio")
	}
	// The owner's console: its own as before, plus the shared agency's talker.
	own := list("ac", "&agency=ag&channel=100", radio)
	if _, ok := own[radio.ID]; !ok {
		t.Fatal("owner console lost its own radio recording")
	}
	if r, ok := list("ac", "&agency=ag&channel=100", partner)[partner.ID]; !ok || r.AgencyName != "Other" {
		t.Fatalf("owner console: shared agency's talker %+v (ok %v)", r, ok)
	}
	if _, ok := list("ac", "&agency=ag&channel=100", group)[group.ID]; !ok {
		t.Fatal("owner console lost its own group recording")
	}

	// Live events: a finished radio recording and its transcript reach the
	// shared agency's console on its own row, the talker named with his
	// agency; the owner's console as before; not the unrelated one.
	for _, c := range []*testConsole{oc, fc, ac} {
		consoleTexts(c)
	}
	r := s.recorder
	a := r.open("ag", 100, "gw", time.Now())
	for i := 0; i < 50; i++ {
		a.w.Write([]byte{0, 0, 0, byte(i * 20), 0, 1, 0xF8})
	}
	a.info.Frames = 50
	a.last = a.start.Add(time.Second)
	r.mu.Lock()
	r.active["k"] = a
	r.finish("k", a)
	r.mu.Unlock()
	wait := func(c *testConsole, typ string) map[string]interface{} {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case raw := <-c.dc.Text:
				var m map[string]interface{}
				json.Unmarshal(raw, &m)
				if m["type"] == typ {
					return m
				}
			case <-deadline:
				t.Fatalf("no %s message", typ)
			}
		}
	}
	m := wait(oc, "recording")
	if m["id"] != a.info.ID || m["agency"] != "other" || m["user"] != "gw (Agency)" {
		t.Fatalf("shared agency console recording event %v", m)
	}
	m = wait(oc, "transcript")
	if m["id"] != a.info.ID || m["agency"] != "other" || m["user"] != "gw (Agency)" || !strings.HasPrefix(m["text"].(string), "heard ") {
		t.Fatalf("shared agency console transcript event %v", m)
	}
	if m := wait(ac, "recording"); m["agency"] != "ag" || m["user"] != "gw" {
		t.Fatalf("owner console recording event %v", m)
	}
	time.Sleep(50 * time.Millisecond)
	if got := consoleTexts(fc); len(got) != 0 {
		t.Fatalf("unrelated console got %v", got)
	}

	// Taken off: the list and playback stop at once.
	setBridgeAgencies(s, b, "ag")
	if _, ok := list("oc", row, radio)[radio.ID]; ok || audio("oc", radio.ID) != http.StatusNotFound {
		t.Fatal("a removed agency's console still lists or plays the radio")
	}
}

func TestLMRGrantsStampedOnLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lmr.json")
	old := `[{"id":"b1","username":"gw","owner_agency_id":"own","agencies":["own","shr"],"channel":100,"enabled":true,` +
		`"created_at":"2026-01-01T00:00:00Z","share_all":true,"tx_policy":"owner"},` +
		`{"id":"b2","username":"gw2","owner_agency_id":"own","agencies":["own","shr"],"channel":101,"enabled":true,` +
		`"created_at":"2026-01-01T00:00:00Z","grants":{"shr":"2026-02-01T00:00:00Z"}}]`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newLMRTestServer()
	s.config = &Config{LMRBridgeFile: path}
	s.agencies = map[string]*Agency{"own": {ID: "own"}, "shr": {ID: "shr"}, "third": {ID: "third"}}
	start := time.Now().Add(-time.Second)
	s.loadLMRBridges()

	b1 := s.lmrBridges["b1"]
	ms, ok := parseStampMs(b1.Grants["shr"])
	if !ok || ms < start.UnixMilli()-1000 || b1.Grants["own"] != "" {
		t.Fatalf("listed agency not stamped with the load time: %+v", b1.Grants)
	}
	if ms, ok := parseStampMs(b1.ShareAllSince); !ok || ms < start.UnixMilli()-1000 {
		t.Fatalf("share-all not stamped: %q", b1.ShareAllSince)
	}
	if g := s.lmrBridges["b2"].Grants; len(g) != 1 || g["shr"] != "2026-02-01T00:00:00Z" {
		t.Fatalf("an existing grant time changed: %+v", g)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"share_all_since"`) || strings.Count(string(data), `"grants"`) != 2 {
		t.Fatalf("grant times not saved: %s", data)
	}

	// Nothing recorded before the upgrade shows to the sharing agencies.
	s.mu.RLock()
	defer s.mu.RUnlock()
	before := &RecordingInfo{Agency: "own", Channel: 100, Start: start.Add(-time.Minute).UnixMilli()}
	after := &RecordingInfo{Agency: "own", Channel: 100, Start: time.Now().Add(time.Second).UnixMilli()}
	for _, a := range []string{"shr", "third"} {
		h := s.lmrHistoryLocked(a, 100)
		if h.allows(before) || !h.allows(after) {
			t.Fatalf("%s: before %v, after %v", a, h.allows(before), h.allows(after))
		}
	}
}

// Every place that changes a bridge's list or share-all keeps the grant
// times in step: share, unshare, the super admin's edit, share-all on and
// off, and deleting an agency.
func TestLMRGrantsFollowEveryChange(t *testing.T) {
	s, h := ltxWebServer(t)
	s.agencies["fire"].Discoverable = true
	s.agencies["ems"].Discoverable = true
	b := s.lmrBridges["l1"]
	grant := func(a string) string {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return b.Grants[a]
	}
	if err := s.saveLMRBridges(); err != nil { // the save stamps what was set directly
		t.Fatal(err)
	}
	if grant("ems") == "" || grant("fire") != "" {
		t.Fatalf("after save: %+v", b.Grants)
	}
	old := "2026-01-01T00:00:00Z"
	s.mu.Lock()
	b.Grants["ems"] = old
	s.mu.Unlock()

	if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges/l1/unshare", "fireadmin", `{"agency_id":"ems"}`); rec.Code != http.StatusOK {
		t.Fatalf("unshare: %d %s", rec.Code, rec.Body.String())
	}
	if grant("ems") != "" {
		t.Fatal("unshare kept the grant time")
	}
	if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges/l1/share", "fireadmin", `{"agency_id":"ems"}`); rec.Code != http.StatusOK {
		t.Fatalf("share: %d %s", rec.Code, rec.Body.String())
	}
	if g := grant("ems"); g == "" || g == old {
		t.Fatalf("re-share did not start again: %q", g)
	}

	if rec := doReq(h, "PUT", "/api/lmr-bridges/l1", "super", `{"agencies":["fire","default"]}`); rec.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body.String())
	}
	if grant("ems") != "" || grant("default") == "" {
		t.Fatalf("edit: %+v", b.Grants)
	}

	if rec := doReq(h, "PUT", "/api/lmr-bridges/l1/transmit", "super", `{"tx_policy":"owner","share_all":true}`); rec.Code != http.StatusOK {
		t.Fatalf("share-all on: %d %s", rec.Code, rec.Body.String())
	}
	if b.ShareAllSince == "" {
		t.Fatal("share-all on without a time")
	}
	if rec := doReq(h, "PUT", "/api/lmr-bridges/l1/transmit", "super", `{"share_all":false}`); rec.Code != http.StatusOK {
		t.Fatalf("share-all off: %d %s", rec.Code, rec.Body.String())
	}
	if b.ShareAllSince != "" {
		t.Fatal("share-all off kept its time")
	}

	s.mu.Lock()
	s.forgetAgencyLocked("default")
	s.mu.Unlock()
	if grant("default") != "" {
		t.Fatal("a deleted agency kept its grant time")
	}
	data, _ := os.ReadFile(s.lmrBridgesFile())
	if strings.Contains(string(data), old) {
		t.Fatalf("the old grant time is still saved: %s", data)
	}
}
