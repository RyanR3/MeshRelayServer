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
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

// --- helpers -------------------------------------------------------------------

type testConsole struct {
	key  string
	dc   *DispatchConn
	addr *net.UDPAddr
}

// addConsole registers a dispatch console of agency ("" = super admin) the
// way handleDispatchWebSocket does, with a web session (token = name).
func addConsole(t *testing.T, s *Server, agency, name string) *testConsole {
	t.Helper()
	dc := &DispatchConn{Send: make(chan []byte, 256), Text: make(chan []byte, 256)}
	addr := newDispatchAddr()
	dispatchByAddr.Store(addr.String(), dc)
	t.Cleanup(func() { dispatchByAddr.Delete(addr.String()) })
	key := userKey(agency, name)
	s.mu.Lock()
	s.clients[key] = &Client{Username: name, AgencyID: agency, Addr: addr, LastHeartbeat: time.Now()}
	s.dispatchConns[key] = dc
	s.mu.Unlock()
	role := "dispatch"
	if agency == "" {
		role = "super_admin"
	}
	addTestSession(s, name, name, role, agency)
	return &testConsole{key: key, dc: dc, addr: addr}
}

// consoleServer: dirSetup (a1 owns County 1, shared with a2, only a1 talks;
// a3 not on it) plus a console in each agency and a super admin console.
// Packets addressed to a console reach its WebSocket queue.
func consoleServer(t *testing.T) (*Server, *secSink, *DirChannel, map[string]dirPhone, map[string]*testConsole) {
	t.Helper()
	s, sink, d, ph := dirSetup(t)
	// dirSetup shares the channel with a2 directly; the API would save,
	// which records a2's grant time (syncDirGrantsLocked).
	if err := s.saveDirChannels(); err != nil {
		t.Fatal(err)
	}
	prev := s.testFloorSink
	s.testFloorSink = func(a *net.UDPAddr, data []byte) {
		if !deliverToDispatch(data, a) {
			prev(a, data)
		}
	}
	cons := map[string]*testConsole{
		"d1":    addConsole(t, s, "a1", "d1"),
		"d2":    addConsole(t, s, "a2", "d2"),
		"d3":    addConsole(t, s, "a3", "d3"),
		"super": addConsole(t, s, "", "root"),
	}
	return s, sink, d, ph, cons
}

// tune points a console at a channel, as the "channel" message does.
func tune(s *Server, c *testConsole, ch int) {
	s.mu.Lock()
	cl := s.clients[c.key]
	cl.Channel, cl.DispatchTxAgency = ch, ""
	s.mu.Unlock()
}

type heardFrame struct {
	channel        int
	sender, agency string
}

func consoleAudio(c *testConsole) []heardFrame {
	var out []heardFrame
	for _, f := range drain(c.dc) {
		if f[0] != dispatchFrameAudioOut {
			continue
		}
		r := bytes.NewReader(f[1:])
		var ch uint32
		binary.Read(r, binary.BigEndian, &ch)
		sender, _ := getStr(r)
		agency, _ := getStr(r)
		out = append(out, heardFrame{int(ch), sender, agency})
	}
	return out
}

// consoleDenied: the last FLOOR_DENIED the console got (reason, text).
func consoleDenied(c *testConsole) (byte, string, bool) {
	var pk [][]byte
	for _, f := range drain(c.dc) {
		if f[0] == PacketTypeFloorDenied {
			pk = append(pk, f)
		}
	}
	return floorDenied(pk)
}

func consoleTexts(c *testConsole) []map[string]interface{} {
	var out []map[string]interface{}
	for {
		select {
		case b := <-c.dc.Text:
			var m map[string]interface{}
			json.Unmarshal(b, &m)
			out = append(out, m)
		default:
			return out
		}
	}
}

func searchShared(t *testing.T, s *Server, token, query string) (int, []consoleSharedEntry) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/dispatch/shared-channels?"+query, nil)
	req.AddCookie(&http.Cookie{Name: "session", Value: token})
	rec := httptest.NewRecorder()
	s.handleDispatchSharedChannels(rec, req)
	var body struct {
		Total int                  `json:"total"`
		Items []consoleSharedEntry `json:"items"`
	}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusOK {
		return -rec.Code, nil
	}
	return body.Total, body.Items
}

// --- visibility, keep and the limit ----------------------------------------------------

func TestConsoleSharedVisibilityAndKeep(t *testing.T) {
	s, _, d, _, cons := consoleServer(t)
	other := addDir(t, s, dirCreateSpec{Name: "Other & x", Area: "Elsewhere", Owner: "a3", TxPolicy: txEveryone})
	off := addDir(t, s, dirCreateSpec{Name: "Disabled", Owner: "a1", TxPolicy: txEveryone})
	s.mu.Lock()
	off.Enabled = false
	s.catalogChanged()
	s.mu.Unlock()

	if total, items := searchShared(t, s, "d1", ""); total != 1 || items[0].ID != d.ID || !items[0].CanTalk {
		t.Fatalf("a1 console: %d %+v", total, items)
	}
	if total, items := searchShared(t, s, "d2", ""); total != 1 || items[0].CanTalk || items[0].Area != "Example County" {
		t.Fatalf("a2 console (listen only): %d %+v", total, items)
	}
	if total, items := searchShared(t, s, "d3", ""); total != 1 || items[0].ID != other.ID {
		t.Fatalf("a3 console: %d %+v", total, items)
	}
	if total, _ := searchShared(t, s, "root", ""); total != 2 {
		t.Fatalf("super admin console sees %d, want the 2 enabled", total)
	}
	if total, _ := searchShared(t, s, "root", "q=elsewhere"); total != 1 {
		t.Fatalf("search by area: %d", total)
	}
	if total, _ := searchShared(t, s, "d1", "q=nothing-matches"); total != 0 {
		t.Fatal("search matched nothing yet returned rows")
	}

	// Keep: an id it cannot see (another agency's, a disabled one, a made-up
	// one) is never kept, whatever the browser sends.
	kept := s.consoleKeepShared(cons["d3"].key, []string{d.ID, off.ID, "deadbeef", other.ID})
	if len(kept) != 1 || kept[0] != other.ID {
		t.Fatalf("a3 kept %v", kept)
	}
	if rows := s.consoleSharedRows(cons["d3"].key); len(rows) != 1 || rows[0].Kind != "shared" || rows[0].Name != "Other & x" {
		t.Fatalf("rows %+v", rows)
	}

	// The limit: at most consoleKeepMax.
	var ids []string
	s.mu.Lock()
	for i := 0; i < consoleKeepMax+5; i++ {
		x, _, msg := s.createDirLocked(dirCreateSpec{Name: "Bulk " + itoa(i), Owner: "a1", TxPolicy: txEveryone}, true, "test")
		if x == nil {
			s.mu.Unlock()
			t.Fatal(msg)
		}
		ids = append(ids, x.ID)
	}
	s.mu.Unlock()
	if kept := s.consoleKeepShared(cons["d1"].key, ids); len(kept) != consoleKeepMax {
		t.Fatalf("kept %d, want %d", len(kept), consoleKeepMax)
	}

	// Search is rate limited per account.
	limited := false
	for i := 0; i < 40 && !limited; i++ {
		code, _ := searchShared(t, s, "d2", "q=c")
		limited = code == -http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("search was never rate limited")
	}
	// The route is open to dispatch accounts (handlers scope them).
	if apiRolePolicy["GET /api/dispatch/shared-channels"] != allowAll {
		t.Fatal("route missing from the role table")
	}
}

// --- listening: every agency's talkers, labelled; nothing for the unreached -----------

func TestConsoleHearsEveryAgencyOnSharedChannel(t *testing.T) {
	s, _, d, ph, cons := consoleServer(t)
	s.mu.Lock()
	d.TxPolicy = txEveryone
	s.mu.Unlock()
	for _, k := range []string{"d1", "d2", "d3", "super"} {
		s.consoleKeepShared(cons[k].key, []string{d.ID})
	}
	tune(s, cons["d1"], d.Number)
	tune(s, cons["d2"], d.Number)
	tune(s, cons["d3"], d.Number) // guessed the number: not kept, not visible
	// The super admin console monitors it instead of tuning.
	s.mu.Lock()
	setConsoleMonitorLocked(s.clients[cons["super"].key], map[string]bool{channelKey("", d.Number): true})
	s.mu.Unlock()

	s.handleAudioPacket(rtpOpus("bob", 1), ph["bob"].addr) // a2 talks
	if f := consoleAudio(cons["d1"]); len(f) != 1 || f[0].sender != "bob (Agency a2)" || f[0].agency != "a1" || f[0].channel != d.Number {
		t.Fatalf("a1 console: %+v", f)
	}
	if f := consoleAudio(cons["d2"]); len(f) != 1 || f[0].sender != "bob" || f[0].agency != "a2" {
		t.Fatalf("a2 console (own talker): %+v", f)
	}
	if f := consoleAudio(cons["super"]); len(f) != 1 || f[0].sender != "bob (Agency a2)" || f[0].agency != "" {
		t.Fatalf("super console: %+v", f)
	}
	if f := consoleAudio(cons["d3"]); len(f) != 0 {
		t.Fatalf("a console of an agency the channel does not reach heard it: %+v", f)
	}
	// The radio log's "talk" events go the same way.
	found := false
	for _, m := range consoleTexts(cons["d1"]) {
		if m["type"] == "talk" && m["user"] == "bob (Agency a2)" && m["agency"] == "a1" {
			found = true
		}
	}
	if !found {
		t.Fatal("no talk event for another agency's talker on the a1 console")
	}
	if len(consoleTexts(cons["d3"])) != 0 {
		t.Fatal("the unreached console got talk events")
	}

	// Not kept: not heard, even with the number tuned.
	s.consoleKeepShared(cons["d1"].key, nil)
	s.handleAudioPacket(rtpOpus("alice", 2), ph["alice"].addr)
	if f := consoleAudio(cons["d1"]); len(f) != 0 {
		t.Fatalf("heard a shared channel it no longer keeps: %+v", f)
	}
}

// --- talking: txRule, interlock both ways, one copy -----------------------------------------

func TestConsoleTalkOnSharedChannel(t *testing.T) {
	s, sink, d, ph, cons := consoleServer(t)
	for _, k := range []string{"d1", "d2", "d3"} {
		s.consoleKeepShared(cons[k].key, []string{d.ID})
		tune(s, cons[k], d.Number)
	}

	// a2 is listen-only here: refused with the phone's text, nothing relayed.
	c2 := cons["d2"]
	s.dispatchPTT(c2.key, &c2.dc.tx, true)
	if r, text, ok := consoleDenied(c2); !ok || r != FloorDenyNoPermission || text != "You can't transmit on this channel" {
		t.Fatalf("listen-only console: %d %q %v", r, text, ok)
	}
	c2.dc.tx.keyed = true // a console that ignores the refusal and sends anyway
	s.dispatchAudioIn(c2.key, &c2.dc.tx, []byte{0xF8, 1})
	if u, _ := audioCount(sink.take(ph["alice"].addr)); u != 0 {
		t.Fatal("a listen-only console's audio was relayed")
	}
	// Policy none: "Listen only".
	s.mu.Lock()
	d.TxPolicy = txNone
	s.mu.Unlock()
	c1 := cons["d1"]
	s.dispatchPTT(c1.key, &c1.dc.tx, true)
	if _, text, _ := consoleDenied(c1); text != "Listen only" {
		t.Fatalf("policy none: %q", text)
	}
	// An unreached agency guessing the number.
	c3 := cons["d3"]
	s.dispatchPTT(c3.key, &c3.dc.tx, true)
	if _, text, _ := consoleDenied(c3); text != dirNotReachedText {
		t.Fatalf("unreached console: %q", text)
	}

	// Everyone may talk: the a1 console reaches a2's phones.
	s.mu.Lock()
	d.TxPolicy = txEveryone
	s.mu.Unlock()
	s.dispatchPTT(c1.key, &c1.dc.tx, false)
	s.dispatchPTT(c1.key, &c1.dc.tx, true)
	drain(c1.dc)
	sink.reset()
	s.dispatchAudioIn(c1.key, &c1.dc.tx, []byte{0xF8, 2})
	if u, _ := audioCount(sink.take(ph["bob"].addr)); u != 1 {
		t.Fatalf("a2 phone heard %d frames from the a1 console", u)
	}
	if f := consoleAudio(cons["d2"]); len(f) != 1 || f[0].sender != "d1 (Agency a1)" {
		t.Fatalf("a2 console: %+v", f)
	}
	// ...and holds the channel: a phone of another agency is held off.
	sink.reset()
	s.handleAudioPacket(rtpOpus("bob", 5), ph["bob"].addr)
	if u, _ := audioCount(sink.take(ph["alice"].addr)); u != 0 {
		t.Fatal("a phone talked over the console (interlock)")
	}
	if r, holder, ok := lastDenied(sink.take(ph["bob"].addr)); !ok || r != FloorDenyBusy || !strings.HasPrefix(holder, "d1") {
		t.Fatalf("phone busy: %d %q %v", r, holder, ok)
	}
	// The other way: a phone holds it, the console is held off.
	s.dispatchPTT(c1.key, &c1.dc.tx, false)
	s.lmrTalk = lmrTalkInterlock{}
	s.handleAudioPacket(rtpOpus("bob", 6), ph["bob"].addr)
	sink.reset()
	s.dispatchPTT(c1.key, &c1.dc.tx, true)
	drain(c1.dc)
	s.dispatchAudioIn(c1.key, &c1.dc.tx, []byte{0xF8, 3})
	if u, _ := audioCount(sink.take(ph["bob"].addr)); u != 0 {
		t.Fatal("the console talked over a phone (interlock)")
	}
	if r, holder, ok := consoleDenied(c1); !ok || r != FloorDenyBusy || holder != "bob (Agency a2)" {
		t.Fatalf("console busy: %d %q %v", r, holder, ok)
	}
}

func TestMultiAgencyConsoleTalksOnceOnSharedChannel(t *testing.T) {
	s, sink, d, ph, cons := consoleServer(t)
	s.mu.Lock()
	d.TxPolicy = txEveryone
	s.mu.Unlock()
	sc := cons["super"]
	s.consoleKeepShared(sc.key, []string{d.ID})
	tune(s, sc, d.Number)
	s.dispatchPTT(sc.key, &sc.dc.tx, true)
	drain(sc.dc)
	sink.reset()
	s.dispatchAudioIn(sc.key, &sc.dc.tx, []byte{0xF8, 7})
	for _, who := range []string{"alice", "bob"} {
		if u, _ := audioCount(sink.take(ph[who].addr)); u != 1 {
			t.Fatalf("%s got %d copies from the multi-agency console, want 1", who, u)
		}
	}
	if _, tg := audioCount(sink.take(ph["mon"].addr)); tg != 1 {
		t.Fatal("the always-listen phone did not get exactly one copy")
	}
	// It talks as the owner agency: a1 console sees it as its own agency's.
	s.consoleKeepShared(cons["d2"].key, []string{d.ID})
	tune(s, cons["d2"], d.Number)
	s.dispatchAudioIn(sc.key, &sc.dc.tx, []byte{0xF8, 8})
	if f := consoleAudio(cons["d2"]); len(f) != 1 || f[0].sender != "root (Agency a1)" {
		t.Fatalf("a2 console heard %+v", f)
	}
}

// --- withdrawal: drops at once, stops audio and history -------------------------------------

func TestConsoleSharedWithdrawal(t *testing.T) {
	s, _, d, ph, cons := consoleServer(t)
	c2 := cons["d2"]
	s.consoleKeepShared(c2.key, []string{d.ID})
	tune(s, c2, d.Number)
	s.mu.Lock()
	setConsoleMonitorLocked(s.clients[c2.key], map[string]bool{channelKey("a2", d.Number): true})
	s.mu.Unlock()

	// A recording of an a1 talker on the shared channel, and one of a1 on
	// its own talkgroup.
	dir := t.TempDir()
	s.recorder = &Recorder{s: s, dir: dir, retention: 7, active: map[string]*activeRec{}}
	s.handleAudioPacket(rtpOpus("alice", 1), ph["alice"].addr)
	s.recordAudio("a1", 0, "alice", []byte{1, 2, 3})
	s.recorder.mu.Lock()
	for k, a := range s.recorder.active {
		s.recorder.finish(k, a)
	}
	s.recorder.mu.Unlock()
	day := time.Now().Format(recDayFmt)
	var rows []RecordingInfo
	for i := 0; i < 100 && len(rows) < 2; i++ {
		time.Sleep(10 * time.Millisecond)
		rows = s.recorder.Query(day, "", "", -1, "", 0)
	}
	if len(rows) != 2 {
		t.Fatalf("recordings: %+v", rows)
	}
	var shared RecordingInfo
	for _, r := range rows {
		if r.Channel == d.Number {
			shared = r
		}
	}
	if shared.Dir != d.ID {
		t.Fatalf("shared-channel recording without its channel id: %+v", shared)
	}
	list := func(tok, q string) []RecordingInfo {
		req := httptest.NewRequest("GET", "/api/recordings?date="+day+q, nil)
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		rec := httptest.NewRecorder()
		s.handleListRecordings(rec, req)
		var out []RecordingInfo
		json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	audio := func(tok, id string) int {
		req := httptest.NewRequest("GET", "/api/recordings/"+id+"/audio", nil)
		req = mux.SetURLVars(req, map[string]string{"id": id})
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		rec := httptest.NewRecorder()
		s.handleRecordingAudio(rec, req)
		return rec.Code
	}
	got := list("d2", "&agency=a2&channel="+itoa(d.Number))
	if len(got) != 1 || got[0].ID != shared.ID || !got[0].Shared || got[0].AgencyName != "Agency a1" || got[0].ChannelName != "County 1" {
		t.Fatalf("a2 console history of the shared channel: %+v", got)
	}
	if all := list("d2", ""); len(all) != 1 {
		t.Fatalf("a2 console saw %d recordings, want only the shared one (not a1's talkgroup)", len(all))
	}
	if audio("d2", shared.ID) != http.StatusOK {
		t.Fatal("a2 console could not play the shared recording")
	}
	if len(list("d3", "")) != 0 || audio("d3", shared.ID) != http.StatusNotFound {
		t.Fatal("an unreached agency's console got the shared recording")
	}
	consoleTexts(c2)

	// a2 loses access.
	s.mu.Lock()
	d.Agencies = []string{"a1"}
	ws := s.withdrawDirLocked(d, false)
	s.mu.Unlock()
	s.sendDirWithdrawals(ws)
	removed := false
	for _, m := range consoleTexts(c2) {
		removed = removed || (m["type"] == "shared_removed" && m["id"] == d.ID && m["name"] == "County 1")
	}
	if !removed {
		t.Fatal("the a2 console was not told the channel is gone")
	}
	s.mu.RLock()
	stillKept := s.clients[c2.key].DispatchDir[d.Number] != "" || s.clients[c2.key].DispatchMonitor[channelKey("a2", d.Number)]
	s.mu.RUnlock()
	if stillKept {
		t.Fatal("the withdrawn channel stayed in the console's kept list or monitors")
	}
	drain(c2.dc)
	s.handleAudioPacket(rtpOpus("alice", 2), ph["alice"].addr)
	if f := consoleAudio(c2); len(f) != 0 {
		t.Fatal("audio still reached the console after the withdrawal")
	}
	if len(list("d2", "")) != 0 || audio("d2", shared.ID) != http.StatusNotFound {
		t.Fatal("history of the withdrawn channel still reachable")
	}
	// Re-keeping it by id is refused; the rows are empty.
	if k := s.consoleKeepShared(c2.key, []string{d.ID}); len(k) != 0 || len(s.consoleSharedRows(c2.key)) != 0 {
		t.Fatal("a withdrawn channel could be kept again")
	}
	// Talking refused too.
	s.dispatchPTT(c2.key, &c2.dc.tx, true)
	if _, text, _ := consoleDenied(c2); text != dirNotReachedText {
		t.Fatalf("after withdrawal: %q", text)
	}

	// A later channel given the same number never shows the old recording.
	s.mu.Lock()
	d.Agencies = []string{"a1", "a2"}
	d.ID = "reused-id"
	s.dirChannels["reused-id"] = d
	s.mu.Unlock()
	if len(list("d2", "")) != 0 {
		t.Fatal("a reused number exposed an older channel's recording")
	}
}
