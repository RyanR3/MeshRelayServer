// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// --- helpers -------------------------------------------------------------------

// recAt writes one recording into the index (as Recorder.finish does).
func recAt(t *testing.T, s *Server, id, agency string, ch int, dir string, start time.Time) RecordingInfo {
	t.Helper()
	if s.recorder == nil {
		s.recorder = &Recorder{s: s, dir: t.TempDir(), retention: 7, active: map[string]*activeRec{}}
	}
	day := start.Format(recDayFmt)
	os.MkdirAll(filepath.Join(s.recorder.dir, day, agency), 0o750)
	rel := filepath.Join(day, agency, id+".mrr")
	os.WriteFile(filepath.Join(s.recorder.dir, rel), []byte{0, 0, 0, 0, 0, 1, 7}, 0o640)
	info := RecordingInfo{ID: strings.ReplaceAll(day, "-", "") + "-" + id, Agency: agency, Channel: ch, User: "u-" + id,
		Start: start.UnixMilli(), DurationMs: 1000, File: rel, Dir: dir}
	s.recorder.appendIndex(info)
	return info
}

func consoleList(t *testing.T, s *Server, tok string, day time.Time, q string) map[string]bool {
	t.Helper()
	// The day asked for and the one before it: the tests write recordings
	// "two hours ago", which is yesterday's list when run just after midnight.
	got := map[string]bool{}
	for _, d := range []time.Time{day, day.Add(-24 * time.Hour)} {
		req := httptest.NewRequest("GET", "/api/recordings?date="+d.Format(recDayFmt)+q, nil)
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		rec := httptest.NewRecorder()
		s.handleListRecordings(rec, req)
		var out []RecordingInfo
		json.Unmarshal(rec.Body.Bytes(), &out)
		for _, r := range out {
			got[r.ID] = true
		}
	}
	return got
}

// --- A1: other agencies' recordings only from when reach began ---------------------------

func TestConsoleSeesSharedRecordingsOnlySinceReach(t *testing.T) {
	s, _, d, _, _ := consoleServer(t)
	now := time.Now()
	s.mu.Lock()
	d.Grants["a2"] = now.Add(-30 * time.Minute).Format(time.RFC3339) // a2 was added half an hour ago
	s.mu.Unlock()
	old := now.Add(-2 * time.Hour)
	oldA1 := recAt(t, s, "oa1", "a1", d.Number, d.ID, old)
	newA1 := recAt(t, s, "na1", "a1", d.Number, d.ID, now.Add(-10*time.Minute))
	oldA2 := recAt(t, s, "oa2", "a2", d.Number, d.ID, old)

	got := consoleList(t, s, "d2", now, "")
	if got[oldA1.ID] || !got[newA1.ID] || !got[oldA2.ID] {
		t.Fatalf("a2 console: %v (want a1's new one and a2's own old one, not a1's old one)", got)
	}
	// The owner sees every agency's on its own channel.
	if got := consoleList(t, s, "d1", now, ""); !got[oldA2.ID] || !got[oldA1.ID] {
		t.Fatalf("owner console: %v", got)
	}
	// Removed and added again: starts again.
	s.mu.Lock()
	d.Agencies = []string{"a1"}
	s.saveDirChannelsLocked()
	d.Agencies = []string{"a1", "a2"}
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	if got := consoleList(t, s, "d2", now, ""); got[newA1.ID] {
		t.Fatal("a re-added agency still saw recordings from its earlier grant")
	}
	// Share-all: from when it was turned on; for an agency created later,
	// from its creation.
	s.mu.Lock()
	d.ShareAll = true
	s.saveDirChannelsLocked()
	since, _ := parseStampMs(d.ShareAllSince)
	s.agencies["a3"].CreatedAt = time.Now().Add(time.Hour).Format(time.RFC3339)
	s.mu.Unlock()
	if since < now.UnixMilli()-1000 {
		t.Fatalf("share_all_since not set at turn-on: %v", d.ShareAllSince)
	}
	s.consoleKeepShared(userKey("a3", "d3"), []string{d.ID})
	if got := consoleList(t, s, "d3", now, ""); len(got) != 0 {
		t.Fatalf("a share-all agency saw earlier traffic: %v", got)
	}
	// Upgrade: a channel loaded without grant times starts at load.
	path := s.dirChannelsFile()
	data, _ := os.ReadFile(path)
	data = bytes.ReplaceAll(data, []byte(`"grants"`), []byte(`"x_grants"`))
	data = bytes.ReplaceAll(data, []byte(`"share_all_since"`), []byte(`"x_since"`))
	os.WriteFile(path, data, 0o600)
	s.dirChannels, s.dirByNumber = nil, nil
	s.loadDirChannels()
	d2 := s.dirChannels[d.ID]
	if ms, ok := parseStampMs(d2.Grants["a2"]); !ok || ms < now.UnixMilli()-1000 || d2.ShareAllSince == "" {
		t.Fatalf("migration: %+v %q", d2.Grants, d2.ShareAllSince)
	}
}

// --- A4: a recreated agency inherits no recordings -------------------------------------------

func TestRecreatedAgencySeesNoOlderRecordings(t *testing.T) {
	s, sink, _, ph, _ := consoleServer(t)
	now := time.Now()
	before := recAt(t, s, "pre", "a3", 0, "", now.Add(-time.Hour))
	after := recAt(t, s, "post", "a3", 0, "", now.Add(time.Second))
	s.mu.Lock()
	s.agencies["a3"].CreatedAt = now.Format(time.RFC3339)
	s.mu.Unlock()
	got := consoleList(t, s, "d3", now, "")
	if got[before.ID] || !got[after.ID] {
		t.Fatalf("console of the recreated agency: %v", got)
	}
	// Phones: History and audio.
	eve := ph["eve"]
	join(s, eve.addr, "eve", 0)
	sink.reset()
	s.handleTranscriptRequest(&TranscriptRequest{Channel: 0, Limit: 50}, eve.addr)
	all := bytes.Join(sink.take(eve.addr), nil)
	if bytes.Contains(all, []byte(before.ID)) || !bytes.Contains(all, []byte(after.ID)) {
		t.Fatal("phone History of the recreated agency shows the old agency's recording")
	}
	s.handleRecordingAudioRequest(&RecordingAudioRequest{ID: before.ID}, eve.addr)
	for _, p := range sink.take(eve.addr) {
		if p[0] == PacketTypeRecordingAudioChunk && len(p) > 20 {
			t.Fatal("phone got the old agency's recording audio")
		}
	}
	// An agency without a creation time (from before): everything, as before.
	s.mu.Lock()
	s.agencies["a3"].CreatedAt = ""
	s.mu.Unlock()
	if got := consoleList(t, s, "d3", now, ""); !got[before.ID] {
		t.Fatal("an agency without a creation time lost its recordings")
	}
}

// --- A5: phone History on a reused shared-channel number --------------------------------------

func TestPhoneHistorySharedChannelMatchesChannelID(t *testing.T) {
	s, sink, d, ph, _ := consoleServer(t)
	now := time.Now()
	cur := recAt(t, s, "cur", "a1", d.Number, d.ID, now)
	prev := recAt(t, s, "prev", "a1", d.Number, "an-earlier-channel", now)
	none := recAt(t, s, "none", "a1", d.Number, "", now)
	sink.reset()
	s.handleTranscriptRequest(&TranscriptRequest{Channel: int32(d.Number), Limit: 50}, ph["alice"].addr)
	all := bytes.Join(sink.take(ph["alice"].addr), nil)
	if !bytes.Contains(all, []byte(cur.ID)) || bytes.Contains(all, []byte(prev.ID)) || bytes.Contains(all, []byte(none.ID)) {
		t.Fatal("phone History of a shared channel showed recordings of another channel on that number")
	}
	// The console's channel filter: the same.
	if got := consoleList(t, s, "d1", now, "&channel="+itoa(d.Number)); !got[cur.ID] || got[prev.ID] || got[none.ID] {
		t.Fatalf("console channel filter: %v", got)
	}
}

// --- A2: queued console audio replays under the console's rule, on the queued channel ----------

func TestQueuedConsoleAudioReplay(t *testing.T) {
	s, sink, d, ph, cons := consoleServer(t)
	pkt := &AudioPacket{Username: "d2", AudioData: []byte{0xF8, 1}, Codec: CodecOpus}
	data := append([]byte{PacketTypeAudioOpus}, SerializeAudioPacket(pkt)...)
	// a2's console keeps the channel; a2 may not talk, but a PHONE account
	// named like the console user is on the user list.
	addUser(s, "a2", "d2", "x-password-123")
	s.mu.Lock()
	d.TxUsers = []string{"a2:d2"}
	s.mu.Unlock()
	s.consoleKeepShared(cons["d2"].key, []string{d.ID})
	tune(s, cons["d2"], d.Number)
	s.ensureDirRecordLockedForTest("a2", d.Number)
	sink.reset()
	s.relayDeferred(channelKey("a2", d.Number), d.Number, "d2", pkt, data)
	if u, _ := audioCount(sink.take(ph["alice"].addr)); u != 0 {
		t.Fatal("queued console audio replayed under a phone account's grant")
	}

	// A console allowed to talk, queued on the shared channel, then tuned
	// elsewhere: the replay goes to the shared channel, not where it is now.
	s.mu.Lock()
	d.TxPolicy, d.TxAgencies = txEveryone, nil
	s.mu.Unlock()
	tune(s, cons["d2"], 0)
	sink.reset()
	s.relayDeferred(channelKey("a2", d.Number), d.Number, "d2", pkt, data)
	if u, _ := audioCount(sink.take(ph["alice"].addr)); u != 1 {
		t.Fatalf("replay did not reach the queued channel (alice heard %d)", u)
	}
	if u, _ := audioCount(sink.take(ph["mon"].addr)); u != 0 {
		t.Fatal("replay went to the console's current channel (0)")
	}
	// Withdrawn meanwhile: not replayed.
	s.mu.Lock()
	d.Agencies = []string{"a1"}
	ws := s.withdrawDirLocked(d, false)
	s.mu.Unlock()
	s.sendDirWithdrawals(ws)
	sink.reset()
	s.relayDeferred(channelKey("a2", d.Number), d.Number, "d2", pkt, data)
	if u, _ := audioCount(sink.take(ph["alice"].addr)); u != 0 {
		t.Fatal("queued console audio replayed after the channel was withdrawn")
	}

	// A phone queued on the shared channel and now on channel 0: replayed on
	// the shared channel only.
	s.mu.Lock()
	d.Agencies = []string{"a1", "a2"}
	s.mu.Unlock()
	join(s, ph["alice"].addr, "alice", 0)
	ap := &AudioPacket{Username: "alice", AudioData: []byte{0xF8, 2}, Codec: CodecOpus}
	ad := append([]byte{PacketTypeAudioOpus}, SerializeAudioPacket(ap)...)
	s.ensureDirRecordLockedForTest("a2", d.Number)
	join(s, ph["bob"].addr, "bob", d.Number)
	sink.reset()
	s.lmrTalk = lmrTalkInterlock{}
	s.relayDeferred(channelKey("a1", d.Number), d.Number, "alice", ap, ad)
	if u, _ := audioCount(sink.take(ph["bob"].addr)); u != 1 {
		t.Fatal("a phone's queued audio did not replay on the queued channel")
	}
}

func (s *Server) ensureDirRecordLockedForTest(agency string, n int) {
	s.mu.Lock()
	s.ensureDirRecordLocked(agency, n)
	s.mu.Unlock()
}

// --- A3: guest-event agencies and consoles ---------------------------------------------------

func TestConsoleGuestEventAgencyRule(t *testing.T) {
	s, _, d, _, cons := consoleServer(t)
	s.agencies["event-x"] = &Agency{ID: "event-x", Name: "Event X"}
	ev := addConsole(t, s, "event-x", "evdesk")
	s.mu.Lock()
	d.Agencies = append(d.Agencies, "event-x")
	d.TxPolicy, d.TxAgencies, d.AllowGuests = txEveryone, nil, false
	s.mu.Unlock()
	s.consoleKeepShared(ev.key, []string{d.ID})
	tune(s, ev, d.Number)
	s.dispatchPTT(ev.key, &ev.dc.tx, true)
	if _, text, ok := consoleDenied(ev); !ok || text != "You can't transmit on this channel" {
		t.Fatalf("guest-event console with guests off: %q %v", text, ok)
	}
	s.mu.Lock()
	d.AllowGuests = true
	s.mu.Unlock()
	s.dispatchPTT(ev.key, &ev.dc.tx, false)
	s.dispatchPTT(ev.key, &ev.dc.tx, true)
	if _, _, denied := consoleDenied(ev); denied {
		t.Fatal("guest-event console refused where guests may talk")
	}
	// A super admin console never talks as the guest event while another
	// agency may (the owner may not, here).
	s.mu.Lock()
	d.TxPolicy, d.TxAgencies = txSelected, []string{"event-x", "a2"}
	sc := s.clients[cons["super"].key]
	sc.DispatchDir = map[int]string{d.Number: d.ID}
	sc.Channel = d.Number
	_, ok := s.consoleTxTargetLocked(sc)
	talk := s.dirTalkAgenciesLocked(sc, d)
	s.mu.Unlock()
	if len(ok) == 0 || ok[0] != "a2" || talk[0] != "a2" {
		t.Fatalf("super admin identity: %v %v", ok, talk)
	}
	// Guests off: the guest event is not a candidate at all.
	s.mu.Lock()
	d.AllowGuests = false
	_, ok = s.consoleTxTargetLocked(sc)
	s.mu.Unlock()
	for _, a := range ok {
		if a == "event-x" {
			t.Fatal("guest event offered as an identity with guests off")
		}
	}
}

// --- A7: one console per account; revoked sessions close at once --------------------------------

func TestConsoleSecondTabAndRevocation(t *testing.T) {
	s := newWebTestServer(t)
	s.networkTimeSeries = NewNetworkTimeSeries()
	srv := httptest.NewServer(s.webHandler())
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/dispatch"
	hdr := http.Header{"Cookie": {"session=firedispatch"}}
	dial := func() *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial(url, hdr)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	waitClosed := func(c *websocket.Conn) string {
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return "(no closed message: " + err.Error() + ")"
			}
			var m map[string]interface{}
			if json.Unmarshal(data, &m) == nil && m["type"] == "closed" {
				r, _ := m["reason"].(string)
				return r
			}
		}
	}
	first := dial()
	defer first.Close()
	time.Sleep(100 * time.Millisecond)
	second := dial()
	defer second.Close()
	if r := waitClosed(first); r != "superseded" {
		t.Fatalf("older tab: %q", r)
	}
	// Too big a message: the connection is dropped.
	second.WriteMessage(websocket.TextMessage, bytes.Repeat([]byte("x"), 70<<10))
	second.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := second.ReadMessage(); err != nil {
			break
		}
	}
	third := dial()
	defer third.Close()
	time.Sleep(100 * time.Millisecond)
	s.revokeWebSessions(userKey("fire", "desk1"), "")
	if r := waitClosed(third); r != "session" {
		t.Fatalf("revoked session: %q", r)
	}
}
