// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func (sc *slotConsole) tune(t *testing.T, agency string, ch int) map[string]interface{} {
	t.Helper()
	sc.send(t, map[string]interface{}{"type": "channel", "agency": agency, "channel": ch})
	return sc.wantText(t, "channel")
}

// denied: the next denial's text and channel.
func (sc *slotConsole) denied(t *testing.T) (string, int) {
	t.Helper()
	b := sc.wantBin(t, PacketTypeFloorDenied)
	return string(b[9:]), int(int32(binary.BigEndian.Uint32(b[1:])))
}

// A super admin's console talks nowhere before it has picked a channel of a
// known agency, and never wider: the Command page and an embedded one.
func TestSuperConsoleTalksOnlyWhereItChose(t *testing.T) {
	for _, origin := range []string{"", ceMap} {
		s, srv := slotServer(t, false)
		s.ensureAgencyChannels("ems")
		fire := openSlot(t, srv, "firedispatch", "")
		fire.tune(t, "fire", 0)
		sc := openSlot(t, srv, "super", origin)
		speak := func() {
			sc.send(t, ptt(true))
			sc.c.WriteMessage(websocket.BinaryMessage, []byte{dispatchFrameAudioIn, 0xF8, 1})
		}

		speak()
		if why, ch := sc.denied(t); why != consoleNoChannelText || ch != consoleNoChannel {
			t.Fatalf("idle: %q on %d", why, ch)
		}
		fire.noBin(t, dispatchFrameAudioOut)
		// It hears nothing either.
		fire.send(t, ptt(true))
		fire.c.WriteMessage(websocket.BinaryMessage, []byte{dispatchFrameAudioIn, 0xF8, 1})
		sc.noBin(t, dispatchFrameAudioOut)
		fire.send(t, ptt(false))

		if m := sc.tune(t, "fire", 0); m["ok"] != true || m["agency"] != "fire" || m["channel"] != 0.0 || m["why"] != "" {
			t.Fatalf("tuned: %v", m)
		}
		speak()
		sc.wantBin(t, PacketTypeFloorGranted)
		fire.wantBin(t, dispatchFrameAudioOut)

		// Refused: it does not stay on the last channel.
		for _, bad := range []map[string]interface{}{
			{"agency": "gone", "channel": 0},
			{"channel": 0},
			{"agency": "", "channel": 0, "allcall": true},
			{"agency": "fire", "channel": -1},
		} {
			sc.tune(t, "fire", 0)
			bad["type"] = "channel"
			sc.send(t, bad)
			if m := sc.wantText(t, "channel"); m["ok"] != false || m["why"] == "" {
				t.Fatalf("%v accepted: %v", bad, m)
			}
			speak()
			if why, _ := sc.denied(t); why != consoleNoChannelText {
				t.Fatalf("%v: %q", bad, why)
			}
			fire.noBin(t, dispatchFrameAudioOut)
		}
	}
}

func TestAgencyConsoleChannelAnswers(t *testing.T) {
	_, srv := slotServer(t, false)
	sc := openSlot(t, srv, "firedispatch", ceMap)
	sc.send(t, ptt(true)) // channel 0 of its agency from the start
	sc.wantBin(t, PacketTypeFloorGranted)
	sc.send(t, map[string]interface{}{"type": "channel", "channel": 3}) // no agency: its own
	if m := sc.wantText(t, "channel"); m["ok"] != true || m["agency"] != "fire" {
		t.Fatalf("%v", m)
	}
	if m := sc.tune(t, "ems", 3); m["ok"] != false {
		t.Fatalf("another agency's: %v", m)
	}
	sc.send(t, map[string]interface{}{"type": "monitor", "keys": []string{"fire:1", "ems:1", "fire:2", "fire:1"}})
	m := sc.wantText(t, "monitor")
	keys, _ := m["keys"].([]interface{})
	if len(keys) != 2 || keys[0] != "fire:1" || keys[1] != "fire:2" || m["max"] != 64.0 {
		t.Fatalf("monitor: %v", m)
	}
	sc.send(t, map[string]interface{}{"type": "monitor", "keys": []string{}})
	if keys, ok := sc.wantText(t, "monitor")["keys"].([]interface{}); !ok || len(keys) != 0 {
		t.Fatal("empty list not answered with one")
	}
}

// A press for another target than the console is on goes nowhere.
func TestPressNamesItsTarget(t *testing.T) {
	s, srv := slotServer(t, false)
	other := openSlot(t, srv, "fireadmin", "")
	other.tune(t, "fire", 3)
	sc := openSlot(t, srv, "firedispatch", ceMap)
	sc.tune(t, "fire", 3)
	press := func(f map[string]interface{}) {
		f["type"], f["down"] = "ptt", true
		sc.send(t, f)
		sc.c.WriteMessage(websocket.BinaryMessage, []byte{dispatchFrameAudioIn, 0xF8, 1})
	}
	unit := map[string]interface{}{"agency": "fire", "user": "Engine 1"}
	good := map[string]interface{}{"target": "channel", "agency": "fire", "channel": 3}

	press(good)
	sc.wantBin(t, PacketTypeFloorGranted)
	other.wantBin(t, dispatchFrameAudioOut)
	// Refused while keyed too: that ends the transmission.
	for _, bad := range []map[string]interface{}{
		{"target": "direct", "unit": unit}, // the call ended, the panel does not know yet
		{"target": "direct"},
		{"target": "channel", "agency": "fire", "channel": 4},
		{"target": "channel", "agency": "ems", "channel": 3},
		{"target": "channel", "agency": "fire"},
		{"target": "channel", "agency": "fire", "channel": 3, "allcall": true},
		{"target": "", "agency": "fire", "channel": 3},
		{"target": "elsewhere"},
		{"target": 5},
	} {
		press(bad)
		if why, ch := sc.denied(t); why != consoleTargetText || ch != 3 {
			t.Fatalf("%v: %q on %d", bad, why, ch)
		}
		other.noBin(t, dispatchFrameAudioOut)
	}

	// On a unit now: a press meant for the channel does not reach the unit.
	s.mu.RLock()
	dc := s.dispatchConns[consoleConnKey("fire", "desk1", true)]
	s.mu.RUnlock()
	dc.tx.mu.Lock()
	dc.tx.direct = &directTarget{agency: "fire", user: "Engine 1"}
	dc.tx.mu.Unlock()
	press(good)
	if why, _ := sc.denied(t); why != consoleTargetText {
		t.Fatal(why)
	}
	// The right unit passes the check; here it is offline, which ends it.
	press(map[string]interface{}{"target": "direct", "unit": unit})
	if why, _ := sc.denied(t); !strings.Contains(why, "offline") {
		t.Fatal(why)
	}
	sc.wantText(t, "direct_end")
}

// 60 s in one go: an embedded console on every channel, the Command page
// where it was (radios) only.
func TestEmbeddedConsoleTimeLimit(t *testing.T) {
	for _, embedded := range []bool{false, true} {
		for _, allCall := range []bool{false, true} {
			s := newWebTestServer(t)
			s.networkTimeSeries = NewNetworkTimeSeries()
			s.ensureAgencyChannels("fire")
			tc := addConsole(t, s, "fire", "desk1")
			lis := addConsole(t, s, "fire", "desk2")
			s.clients[tc.key].embedded = embedded
			s.clients[tc.key].DispatchAllCall = allCall
			s.dispatchPTT(tc.key, &tc.dc.tx, true)
			s.dispatchAudioIn(tc.key, &tc.dc.tx, []byte{0xF8, 1})
			if n := len(drain(lis.dc)); n != 1 {
				t.Fatalf("before: %d frames", n)
			}
			// As if that had gone on for a minute.
			s.bridgeTx.mu.Lock()
			for _, st := range s.bridgeTx.m {
				st.start = st.start.Add(-bridgeMaxTx)
			}
			s.bridgeTx.mu.Unlock()
			drain(tc.dc)
			s.dispatchAudioIn(tc.key, &tc.dc.tx, []byte{0xF8, 2})
			want := 1
			if embedded {
				want = 0
			}
			if n := len(drain(lis.dc)); n != want {
				t.Fatalf("embedded %v, all-call %v: %d frames after a minute", embedded, allCall, n)
			}
			told := false
			for _, b := range drain(tc.dc) {
				told = told || b[0] == PacketTypeFloorPreempted && strings.Contains(string(b), "Transmit limit")
			}
			if told != embedded {
				t.Fatalf("embedded %v, all-call %v: told %v", embedded, allCall, told)
			}
		}
	}
}

func TestClientsMapUID(t *testing.T) {
	s := newWebTestServer(t)
	s.clients["fire:Engine 1"] = &Client{Username: "Engine 1", AgencyID: "fire", LastHeartbeat: time.Now(),
		Addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 5), Port: 4000}}
	addConsole(t, s, "fire", "desk1")
	uids := func() map[string]interface{} {
		out := map[string]interface{}{}
		for _, c := range s.GetClients("fire") {
			if u, ok := c["map_uid"]; ok {
				out[c["username"].(string)] = u
			}
		}
		return out
	}
	if u := uids(); len(u) != 0 {
		t.Fatalf("positions off: %v", u)
	}
	s.agencies["fire"].TakPositions = &TakPositions{Enabled: true}
	if u := uids(); len(u) != 1 || u["Engine 1"] != takPosUID(s.lmrServerID(), "fire", "Engine 1") {
		t.Fatalf("positions on: %v", u)
	}
	s.agencies["fire"].TakPositions = &TakPositions{Enabled: true, NoApp: true}
	if u := uids(); len(u) != 0 {
		t.Fatalf("app users left out: %v", u)
	}
}

// can_talk on radio and mutual aid rows follows who may transmit.
func TestDirectoryCanTalk(t *testing.T) {
	s := newWebTestServer(t)
	s.mutualAidLinks["m"] = &MutualAidLink{ID: "m", Active: true, Channel: 60, Agencies: []string{"fire", "ems"}}
	s.lmrBridges["b"] = &LMRBridge{ID: "b", Name: "VHF", Enabled: true, Channel: 100, OwnerAgencyID: "ems", Agencies: []string{"ems", "fire"}, TxPolicy: txOwner}
	for agency, want := range map[string]map[string]bool{"fire": {"lmr": false, "mutual_aid": true}, "ems": {"lmr": true, "mutual_aid": true}} {
		_, rows := s.dispatchDirectory(agency)
		seen := 0
		for _, r := range rows {
			w, has := want[r.Kind]
			if !has {
				if r.CanTalk != nil {
					t.Errorf("%s: can_talk on a %s row", agency, r.Kind)
				}
				continue
			}
			seen++
			if r.CanTalk == nil || *r.CanTalk != w {
				t.Errorf("%s: %s row can_talk %v, want %v", agency, r.Kind, r.CanTalk, w)
			}
		}
		if seen != 2 {
			t.Errorf("%s: %d rows", agency, seen)
		}
	}
}
