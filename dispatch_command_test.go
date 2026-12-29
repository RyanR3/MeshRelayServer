// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func locationPayload(lat, lon float64) []byte {
	var b bytes.Buffer
	binary.Write(&b, binary.BigEndian, lat)
	binary.Write(&b, binary.BigEndian, lon)
	binary.Write(&b, binary.BigEndian, float32(8))
	binary.Write(&b, binary.BigEndian, float32(0))
	binary.Write(&b, binary.BigEndian, float32(0))
	binary.Write(&b, binary.BigEndian, int8(77))
	return b.Bytes()
}

func TestLocationReportShowsOnConsole(t *testing.T) {
	s, _, _, _ := dispatchTestServer(t)
	signInAll(s)
	alice := s.clients[userKey("ag", "alice")]

	p, err := ParseLocationReport(locationPayload(41.65, -74.69))
	if err != nil {
		t.Fatal(err)
	}
	s.handleLocationReport(p, alice.Addr)
	var loc map[string]interface{}
	for _, c := range s.GetClients("ag") {
		if c["username"] == "alice" {
			loc, _ = c["location"].(map[string]interface{})
		}
	}
	if loc == nil || loc["lat"] != 41.65 || loc["battery"] != int8(77) {
		t.Fatalf("alice's location not reported: %v", loc)
	}

	// Junk fixes are ignored.
	p0, _ := ParseLocationReport(locationPayload(0, 0))
	s.handleLocationReport(p0, alice.Addr)
	if alice.Loc.Lat != 41.65 {
		t.Fatalf("a 0,0 fix must not replace a real one")
	}
}

func TestConsoleMonitorsExtraChannels(t *testing.T) {
	s, dc, key, _ := dispatchTestServer(t)
	opus := []byte{0xF8, 1}
	if s.fanOutToDispatch("ag", 5, "alice", opus) != 0 {
		t.Fatalf("console should not hear an unmonitored channel")
	}
	s.clients[key].DispatchMonitor = map[string]bool{"ag:5": true}
	if s.fanOutToDispatch("ag", 5, "alice", opus) != 1 {
		t.Fatalf("console should hear a monitored channel")
	}
	drain(dc)
}

func TestEmergencyAndTalkReachConsole(t *testing.T) {
	s, dc, _, _ := dispatchTestServer(t)
	dc.Text = make(chan []byte, 8)
	s.clients[userKey("ag", "alice")].Loc = &UnitLocation{Lat: 1.5, Lon: 2.5}

	s.notifyDispatchEmergency("ag", 0, "alice", true)
	s.noteDispatchTalk("ag", 3, "alice")
	s.notifyDispatchEmergency("other", 0, "bob", true) // another agency: not ours

	var got []map[string]interface{}
	for len(dc.Text) > 0 {
		var m map[string]interface{}
		json.Unmarshal(<-dc.Text, &m)
		got = append(got, m)
	}
	if len(got) != 2 || got[0]["type"] != "emergency" || got[0]["lat"] != 1.5 || got[1]["type"] != "talk" {
		t.Fatalf("console got %v", got)
	}
}

func TestDirectoryListsAgencyChannels(t *testing.T) {
	s, _, _, _ := dispatchTestServer(t)
	s.agencies = map[string]*Agency{"ag": {ID: "ag", Name: "Agency", MaxChannels: 3}, "fire": {ID: "fire", Name: "Fire"}}
	s.mutualAidLinks = map[string]*MutualAidLink{"l": {Agencies: []string{"ag", "fire"}, Channel: 60, ChannelName: "Fire assist", Active: true}}
	agencies, chans := s.dispatchDirectory("ag")
	if len(agencies) != 1 || agencies[0]["id"] != "ag" {
		t.Fatalf("agency console should see only its agency: %v", agencies)
	}
	var tg, ma int
	for _, c := range chans {
		if c.Kind == "talkgroup" {
			tg++
		}
		if c.Kind == "mutual_aid" && c.Channel == 60 && c.Name == "Fire assist" {
			ma++
		}
	}
	if tg != 3 || ma != 1 {
		t.Fatalf("talkgroups %d mutual aid %d: %+v", tg, ma, chans)
	}
	if a, _ := s.dispatchDirectory(""); len(a) != 2 {
		t.Fatalf("super admin console should see every agency")
	}
}

// A bridge's row says when its gateway (or Zello session) is connected: the
// console's "In use" filter shows it then, whoever is on the channel.
func TestDirectoryBridgeOnline(t *testing.T) {
	s, _, _, _ := dispatchTestServer(t)
	s.agencies = map[string]*Agency{"own": {ID: "own", Name: "Owner", MaxChannels: 2}, "ag": {ID: "ag", Name: "Agency", MaxChannels: 2}, "other": {ID: "other", Name: "Other", MaxChannels: 2}}
	b := &LMRBridge{ID: "b", Username: "gw", OwnerAgencyID: "own", Agencies: []string{"own", "ag"}, Channel: 100, Enabled: true}
	s.lmrBridges = map[string]*LMRBridge{"b": b}
	z := &ZelloBridge{ID: "z", AgencyID: "ag", Enabled: true, Mappings: []ZelloMapping{
		{ZelloChannel: "Ops", MeshChannel: 120, AgencyID: "ag"}, {ZelloChannel: "Own", MeshChannel: 1, AgencyID: "ag"}}}
	s.zelloBridges = map[string]*ZelloBridge{"z": z}
	row := func(agency string, ch int) *dispatchChannel {
		t.Helper()
		_, chans := s.dispatchDirectory(agency)
		var got *dispatchChannel
		for i := range chans {
			c := &chans[i]
			if c.Online && c.Kind != "lmr" && c.Kind != "zello" && c.Kind != "mutual_aid" {
				t.Fatalf("online on another kind of row: %+v", c)
			}
			if c.Agency == agency && c.Channel == ch {
				got = c
			}
		}
		return got
	}
	want := func(what, agency string, ch int, online bool) {
		t.Helper()
		if r := row(agency, ch); r == nil || r.Online != online {
			t.Fatalf("%s: %+v, want online %v", what, r, online)
		}
	}
	want("no gateway", "ag", 100, false)
	js, _ := json.Marshal(row("ag", 100))
	if strings.Contains(string(js), "online") {
		t.Fatalf("offline row: %s", js)
	}
	gw := &Client{Username: "gw", AgencyID: "own", Channel: 100, Account: userKey("own", "gw")}
	s.clients[userKey("own", "gw")] = gw
	want("shared with the agency", "ag", 100, true)
	want("the owner's", "own", 100, true)
	if row("ag", 100).Units != 0 {
		t.Fatal("the gateway is no unit of the other agency")
	}
	if js, _ = json.Marshal(row("ag", 100)); !strings.Contains(string(js), `"online":true`) {
		t.Fatalf("online row: %s", js)
	}
	if r := row("other", 100); r != nil {
		t.Fatalf("not shared with this agency: %+v", r)
	}
	// Somebody else under the gateway's callsign is not the gateway.
	gw.Account = userKey("own", "alice")
	want("not the bridge's account", "ag", 100, false)
	gw.Account = userKey("own", "gw")
	// Paused (switched off): no row at all, as before.
	b.Enabled = false
	if r := row("ag", 100); r != nil {
		t.Fatalf("paused: %+v", r)
	}
	b.Enabled = true
	// A mutual aid link on the same channel lists it first.
	s.mutualAidLinks = map[string]*MutualAidLink{"l": {Agencies: []string{"ag"}, Channel: 100, ChannelName: "Aid", Active: true}}
	want("under a mutual aid row", "ag", 100, true)
	s.mutualAidLinks = nil
	delete(s.clients, userKey("own", "gw"))
	want("gateway gone", "ag", 100, false)

	want("Zello stopped", "ag", 120, false)
	z.running = 1
	z.Status = "connecting"
	want("Zello connecting", "ag", 120, false)
	z.Status = "connected"
	want("Zello connected", "ag", 120, true)
	want("Zello on a talkgroup: its own row, not the talkgroup's", "ag", 1, true)
}

// Disabling the gateway's login disconnects it, so its row is offline.
func TestDirectoryBridgeGatewayDisabled(t *testing.T) {
	s, _, h := identityServer(t)
	addUser(s, "a1", "gw", "gateway-password-1")
	s.lmrBridges = map[string]*LMRBridge{"b": {ID: "b", Username: "gw", OwnerAgencyID: "a1", Agencies: []string{"a1", "a2"}, Channel: 100, Enabled: true}}
	s.clients[userKey("a1", "gw")] = &Client{Username: "gw", AgencyID: "a1", Channel: 100, Account: userKey("a1", "gw"), Addr: udp(8701), LastHeartbeat: time.Now()}
	s.authAccounts[udp(8701).String()] = userKey("a1", "gw")
	online := func() bool {
		_, chans := s.dispatchDirectory("a2")
		for _, c := range chans {
			if c.Channel == 100 {
				return c.Online
			}
		}
		t.Fatal("no row")
		return false
	}
	if !online() {
		t.Fatal("offline before")
	}
	mustCode(t, doReq(h, "POST", "/api/users/gw/disable?agency=a1", "super", `{"reason":"x"}`), 200, "disable")
	if online() {
		t.Fatal("a disabled gateway is online")
	}
}
