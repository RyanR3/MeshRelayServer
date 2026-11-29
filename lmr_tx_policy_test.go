// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ltxFixture: an LMR bridge on channel 100 owned by agency "own" (gateway
// "gw", user "o1"), shared with "shr" (users "s1", "s2" and the guest
// "visitor"). Agency "oth" exists but is not on the bridge (user "x1", on
// channel 100 so it would hear a share-all bridge). Everything a client is
// sent is captured under "agency:name".
type ltxFixture struct {
	s      *Server
	sent   map[string][][]byte
	bridge *LMRBridge
}

func newLTXFixture(t *testing.T) *ltxFixture {
	t.Helper()
	dir := t.TempDir()
	s := &Server{
		clients:            map[string]*Client{},
		channels:           map[string]*Channel{},
		authenticatedAddrs: map[string]string{},
		authAccounts:       map[string]string{},
		users:              map[string]*UserAccount{},
		agencies:           map[string]*Agency{},
		lmrBridges:         map[string]*LMRBridge{},
		mutualAidLinks:     map[string]*MutualAidLink{},
		ssrcToUser:         map[uint32]string{},
		config:             &Config{LMRBridgeFile: filepath.Join(dir, "lmr.json")},
	}
	s.activityLog = NewActivityLog(filepath.Join(dir, "activity.json"), 100)
	s.agencies["own"] = &Agency{ID: "own", Name: "Owner Co"}
	s.agencies["shr"] = &Agency{ID: "shr", Name: "Shared Co"}
	s.agencies["oth"] = &Agency{ID: "oth", Name: "Other Co"}
	f := &ltxFixture{s: s, sent: map[string][][]byte{}}
	byAddr := map[string]string{}
	exp := time.Now().Add(time.Hour)
	port := 41000
	for _, who := range []string{"own:gw", "own:o1", "shr:s1", "shr:s2", "shr:visitor", "oth:x1"} {
		agency, name, _ := strings.Cut(who, ":")
		acct := &UserAccount{Username: name, AgencyID: agency, Role: "user"}
		if name == "visitor" {
			acct.GuestExpiresAt = &exp
		}
		s.users[who] = acct
		addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
		port++
		s.clients[who] = &Client{Username: name, AgencyID: agency, Account: who, Addr: addr, Channel: 100}
		s.recordAuthLocked(addr.String(), agency, who, credPassword)
		byAddr[addr.String()] = who
		key := channelKey(agency, 100)
		if s.channels[key] == nil {
			s.channels[key] = &Channel{ID: 100, Clients: map[string]*Client{}}
		}
		s.channels[key].Clients[who] = s.clients[who]
	}
	s.testFloorSink = func(a *net.UDPAddr, data []byte) {
		w := byAddr[a.String()]
		if w == "" && !deliverToDispatch(data, a) {
			w = "?" + a.String()
		}
		if w != "" {
			f.sent[w] = append(f.sent[w], data)
		}
	}
	f.bridge = &LMRBridge{ID: "b1", Username: "gw", OwnerAgencyID: "own", Agencies: []string{"own", "shr"},
		Channel: 100, ChannelName: "County VHF", Enabled: true}
	s.lmrBridges["b1"] = f.bridge
	s.floor = NewFloorController(s)
	return f
}

// talk sends one audio frame from who, with the one-talker interlock cleared
// first so each call is tested on the policy alone.
func (f *ltxFixture) talk(who string, seq uint16) {
	f.s.lmrTalk = lmrTalkInterlock{}
	f.talkKeep(who, seq)
}

// talkKeep sends one frame without clearing the interlock.
func (f *ltxFixture) talkKeep(who string, seq uint16) {
	c := f.s.clients[who]
	f.s.handleAudioPacket(rtpOpus(c.Username, seq), c.Addr)
}

func (f *ltxFixture) heard(who string) int {
	n := 0
	for _, p := range f.sent[who] {
		switch p[0] {
		case PacketTypeAudioRtp, PacketTypeAudioOpus, PacketTypeAudio, PacketTypeAudioRtpChan:
			n++
		}
	}
	return n
}

func (f *ltxFixture) reset() {
	for k := range f.sent {
		delete(f.sent, k)
	}
}

// floorDenied returns the reason and holder text of the last FloorDenied sent
// to who, or ok=false.
func floorDenied(pk [][]byte) (reason byte, text string, ok bool) {
	for i := len(pk) - 1; i >= 0; i-- {
		p := pk[i]
		if p[0] == PacketTypeFloorDenied && len(p) >= 7 {
			r := bytes.NewReader(p[7:])
			text, _ = getStr(r)
			return p[5], text, true
		}
	}
	return 0, "", false
}

// --- Part A: who may transmit ---------------------------------------------------

func TestLMRTxPolicyMatrix(t *testing.T) {
	cases := []struct {
		name               string
		policy             string
		agencies, users    []string
		allowGuests        bool
		o1, s1, s2, guest  bool
		wantRefusalForNone bool
	}{
		{name: "everyone (default)", policy: "", o1: true, s1: true, s2: true},
		{name: "everyone, guests allowed", policy: "", allowGuests: true, o1: true, s1: true, s2: true, guest: true},
		{name: "owner only", policy: "owner", o1: true},
		{name: "chosen user only (owner not implied)", policy: "selected", users: []string{"shr:s1"}, s1: true},
		{name: "chosen owner agency", policy: "selected", agencies: []string{"own"}, o1: true},
		{name: "chosen shared agency", policy: "selected", agencies: []string{"shr"}, s1: true, s2: true},
		{name: "chosen guest, guests not allowed", policy: "selected", users: []string{"shr:visitor"}},
		{name: "chosen guest, guests allowed", policy: "selected", users: []string{"shr:visitor"}, allowGuests: true, guest: true},
		{name: "listen only", policy: "none", allowGuests: true, wantRefusalForNone: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newLTXFixture(t)
			f.bridge.TxPolicy, f.bridge.TxAgencies, f.bridge.TxUsers = c.policy, c.agencies, c.users
			f.bridge.AllowGuests = c.allowGuests
			for i, who := range []struct {
				id   string
				want bool
			}{{"own:o1", c.o1}, {"shr:s1", c.s1}, {"shr:s2", c.s2}, {"shr:visitor", c.guest}} {
				f.reset()
				f.talk(who.id, uint16(i+1))
				if got := f.heard("own:gw") == 1; got != who.want {
					t.Errorf("%s keyed the radio = %v, want %v", who.id, got, who.want)
				}
				if !who.want && !hasType(f.sent[who.id], PacketTypeFloorDenied) {
					t.Errorf("%s was not told it may not transmit", who.id)
				}
				if c.wantRefusalForNone {
					if r, text, _ := floorDenied(f.sent[who.id]); r != FloorDenyNoPermission || text != "Listen only" {
						t.Errorf("%s refusal = %d %q, want NoPermission \"Listen only\"", who.id, r, text)
					}
				}
			}
			// The gateway is never gated: the radio's audio reaches the phones
			// of both agencies whatever the policy.
			f.reset()
			f.talk("own:gw", 9)
			if f.heard("own:o1") != 1 || f.heard("shr:s1") != 1 {
				t.Errorf("radio audio from the gateway did not reach the phones (o1=%d s1=%d)", f.heard("own:o1"), f.heard("shr:s1"))
			}
		})
	}
}

// A refused phone is told once per transmission, with one log line and one
// activity entry per burst, not per frame; listening is unaffected.
func TestLMRTxRefusalOncePerBurst(t *testing.T) {
	f := newLTXFixture(t)
	f.bridge.TxPolicy = LMRTxOwner
	for i := 0; i < 20; i++ {
		f.talkKeep("shr:s1", uint16(i+1))
	}
	n := 0
	for _, p := range f.sent["shr:s1"] {
		if p[0] == PacketTypeFloorDenied {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("told %d times in one burst, want 1", n)
	}
	acts := 0
	for _, e := range f.s.activityLog.GetRecent(100) {
		if e.Type == "bridge_tx_refused" {
			acts++
		}
	}
	if acts != 1 {
		t.Fatalf("%d activity entries for one burst, want 1", acts)
	}
	if r, text, _ := floorDenied(f.sent["shr:s1"]); r != FloorDenyNoPermission || text != "You can't transmit on this radio channel" {
		t.Fatalf("refusal = %d %q", r, text)
	}
	// The refused agency still hears the owner's user.
	f.reset()
	f.talk("own:o1", 50)
	if f.heard("shr:s1") != 1 || f.heard("own:gw") != 1 {
		t.Fatal("listening was affected by the transmit policy")
	}
}

// The 60 s limit still applies to a permitted user.
func TestLMRTxTimeLimitStillApplies(t *testing.T) {
	f := newLTXFixture(t)
	f.bridge.TxPolicy = LMRTxOwner
	o1 := f.s.clients["own:o1"]
	key := userKey("own", "o1") + "#100"
	t0 := time.Now()
	for d := time.Duration(0); d < bridgeMaxTx; d += 500 * time.Millisecond {
		f.s.bridgeTx.allow(key, t0.Add(d-bridgeMaxTx), true)
	}
	if f.s.bridgeTxAllowed(o1, t0) {
		t.Fatal("a permitted user passed the transmit time limit")
	}
}

// The phone's PTT is refused up front, with floor control off (auto-grant
// branch) and on; releases still pass.
func TestLMRTxFloorRequestDenied(t *testing.T) {
	for _, floorOn := range []bool{false, true} {
		f := newLTXFixture(t)
		f.bridge.TxPolicy = LMRTxOwner
		if floorOn {
			f.s.floorOn.Store("own", floorModeBusy)
			f.s.floorOn.Store("shr", floorModeBusy)
		}
		s1 := f.s.clients["shr:s1"]
		f.s.handleFloorRequest(&FloorRequest{Channel: 100, User: "s1", Priority: PriorityResponder}, s1.Addr)
		if r, _, ok := floorDenied(f.sent["shr:s1"]); !ok || r != FloorDenyNoPermission || hasType(f.sent["shr:s1"], PacketTypeFloorGranted) {
			t.Fatalf("floor on=%v: a non-permitted user was not denied (packets %v)", floorOn, f.sent["shr:s1"])
		}
		if floorOn && f.s.floor.HasFloor(channelKey("shr", 100), "s1") {
			t.Fatalf("floor on: a non-permitted user holds the floor")
		}
		f.reset()
		f.s.handleFloorRequest(&FloorRequest{Channel: 100, User: "s1", Priority: 0}, s1.Addr)
		if hasType(f.sent["shr:s1"], PacketTypeFloorDenied) {
			t.Fatalf("floor on=%v: a release was refused", floorOn)
		}
		// The owner's user is granted as before.
		o1 := f.s.clients["own:o1"]
		f.s.handleFloorRequest(&FloorRequest{Channel: 100, User: "o1", Priority: PriorityResponder}, o1.Addr)
		if !hasType(f.sent["own:o1"], PacketTypeFloorGranted) {
			t.Fatalf("floor on=%v: the owner's user was not granted", floorOn)
		}
	}
}

// Unknown policies fail closed on load and are refused on write; an old file
// without the new fields loads and behaves exactly as before.
func TestLMRTxLoadOldAndUnknown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lmr.json")
	old := `[{"id":"old","name":"Old","username":"gw","owner_agency_id":"own","agencies":["own","shr"],` +
		`"channel":100,"channel_name":"Old VHF","enabled":true,"created_at":"x","created_by":"y"},` +
		`{"id":"odd","username":"gw2","owner_agency_id":"own","agencies":["own"],"channel":101,"enabled":true,"tx_policy":"Everyone!"},` +
		`{"id":"wide","username":"gw3","owner_agency_id":"own","agencies":["own"],"channel":102,"enabled":true,"share_all":true}]`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newLMRTestServer()
	s.config = &Config{LMRBridgeFile: path}
	s.agencies = map[string]*Agency{"own": {ID: "own"}, "shr": {ID: "shr"}}
	s.loadLMRBridges()

	b := s.lmrBridges["old"]
	if b == nil || b.TxPolicy != "" || b.ShareAll || len(b.TxAgencies)+len(b.TxUsers) != 0 {
		t.Fatalf("old bridge changed on load: %+v", b)
	}
	for _, a := range []string{"own", "shr"} {
		if !b.mayTransmit(a, userKey(a, "anyone")) || !b.mayTransmitAgency(a) {
			t.Fatalf("old bridge no longer lets %s transmit", a)
		}
	}
	if got := s.lmrBridgeAgenciesLocked(b); len(got) != 2 || got[0] != "own" || got[1] != "shr" {
		t.Fatalf("old bridge reach = %v", got)
	}
	if odd := s.lmrBridges["odd"]; odd.TxPolicy != LMRTxNone || odd.mayTransmit("own", "own:gw2") {
		t.Fatalf("unknown policy did not fail closed: %+v", odd)
	}
	if wide := s.lmrBridges["wide"]; wide.TxPolicy != LMRTxNone {
		t.Fatalf("share-all with no transmit policy did not fail closed: %+v", wide)
	}

	// Saved again, the old bridge writes none of the new fields.
	delete(s.lmrBridges, "odd")
	delete(s.lmrBridges, "wide")
	if err := s.saveLMRBridges(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, k := range []string{"tx_policy", "tx_agencies", "tx_users", "share_all"} {
		if strings.Contains(string(data), k) {
			t.Fatalf("unset field %s written: %s", k, data)
		}
	}
}

// --- console and emergency -------------------------------------------------------

func ltxConsole(t *testing.T, f *ltxFixture, agency string) (string, *DispatchConn) {
	t.Helper()
	if f.s.dispatchConns == nil {
		f.s.dispatchConns = map[string]*DispatchConn{}
	}
	dc := &DispatchConn{Send: make(chan []byte, 64)}
	addr := newDispatchAddr()
	dispatchByAddr.Store(addr.String(), dc)
	t.Cleanup(func() { dispatchByAddr.Delete(addr.String()) })
	key := userKey(agency, "desk")
	f.s.clients[key] = &Client{Username: "desk", AgencyID: agency, Channel: 100, Addr: addr, LastHeartbeat: time.Now()}
	f.s.dispatchConns[key] = dc
	return key, dc
}

func TestLMRTxConsole(t *testing.T) {
	cases := []struct {
		name     string
		policy   string
		agencies []string
		users    []string
		want     bool
	}{
		{"everyone", "", nil, nil, true},
		{"owner only", "owner", nil, nil, false},
		{"chosen agency", "selected", []string{"shr"}, nil, true},
		{"user grants only", "selected", nil, []string{"shr:s1"}, false},
		{"listen only", "none", nil, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newLTXFixture(t)
			f.bridge.TxPolicy, f.bridge.TxAgencies, f.bridge.TxUsers = c.policy, c.agencies, c.users
			key, dc := ltxConsole(t, f, "shr")
			tx := &dispatchTX{}
			f.s.dispatchPTT(key, tx, true)
			frames := drain(dc)
			granted, denied := false, false
			for _, fr := range frames {
				granted = granted || fr[0] == PacketTypeFloorGranted
				denied = denied || fr[0] == PacketTypeFloorDenied
			}
			if granted != c.want || denied == c.want {
				t.Fatalf("console PTT granted=%v denied=%v, want allowed=%v", granted, denied, c.want)
			}
			f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1, 2})
			if got := f.heard("own:gw") == 1; got != c.want {
				t.Fatalf("console keyed the radio = %v, want %v (gw got %d)", got, c.want, f.heard("own:gw"))
			}
		})
	}
}

// A server admin's all-agency console reaches the radio once, not once per
// agency on the bridge.
func TestLMRTxConsoleAllAgenciesSendsOnce(t *testing.T) {
	f := newLTXFixture(t)
	key, _ := ltxConsole(t, f, "")
	tx := &dispatchTX{}
	f.s.dispatchPTT(key, tx, true)
	f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1, 2})
	if n := f.heard("own:gw"); n != 1 {
		t.Fatalf("gateway got %d copies, want 1", n)
	}
}

func TestLMRTxEmergency(t *testing.T) {
	data := []byte{PacketTypeAudioOpus, 1, 2, 3}
	cases := []struct {
		name     string
		policy   string
		agencies []string
		users    []string
		want     bool
	}{
		{"everyone", "", nil, nil, true},
		{"owner only, shared agency's unit", "owner", nil, nil, false},
		{"chosen agency", "selected", []string{"shr"}, nil, true},
		{"chosen account", "selected", nil, []string{"shr:s1"}, true},
		{"another account chosen", "selected", nil, []string{"shr:s2"}, false},
		{"listen only", "none", nil, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newLTXFixture(t)
			f.bridge.TxPolicy, f.bridge.TxAgencies, f.bridge.TxUsers = c.policy, c.agencies, c.users
			f.s.agencies["shr"].EmergencyLMRBridge = "b1"
			f.s.forwardEmergencyToLMR("shr", "s1", data)
			if got := len(f.sent["own:gw"]) == 1; got != c.want {
				t.Fatalf("emergency reached the radio = %v, want %v", got, c.want)
			}
			if !c.want {
				n := 0
				for _, e := range f.s.activityLog.GetRecent(100) {
					if e.Type == "bridge_tx_refused" {
						n++
					}
				}
				f.s.forwardEmergencyToLMR("shr", "s1", data) // still withheld, not logged again
				for _, e := range f.s.activityLog.GetRecent(100) {
					if e.Type == "bridge_tx_refused" {
						n--
					}
				}
				if n != 0 || len(f.sent["own:gw"]) != 0 {
					t.Fatal("withheld emergency logged more than once, or reached the radio")
				}
			}
		})
	}
}

// --- Part B: share with every agency ---------------------------------------------

func TestLMRShareAllReach(t *testing.T) {
	f := newLTXFixture(t)
	s := f.s
	s.agencies["event-abc"] = &Agency{ID: "event-abc"}
	f.bridge.ShareAll, f.bridge.TxPolicy = true, LMRTxOwner

	got := s.lmrBridgeAgenciesLocked(f.bridge)
	if strings.Join(got, ",") != "own,shr,oth" {
		t.Fatalf("share-all reach = %v, want own,shr,oth (no event- agency)", got)
	}
	if !f.bridge.servesAgency("oth") || f.bridge.servesAgency("event-abc") || f.bridge.servesAgency("") {
		t.Fatal("servesAgency does not follow share-all")
	}
	// An event agency still needs an explicit share.
	f.bridge.Agencies = append(f.bridge.Agencies, "event-abc")
	if !f.bridge.servesAgency("event-abc") {
		t.Fatal("an explicitly shared event agency lost access")
	}

	// Audio from the owner reaches the unlisted agency's listeners.
	f.talk("own:o1", 1)
	if f.heard("oth:x1") != 1 {
		t.Fatal("a share-all bridge did not relay to an unlisted agency")
	}
	// Sign-in announcement for the unlisted agency.
	found := false
	for _, a := range s.joinAnnouncements("oth", "x1", 0) {
		found = found || a.channel == 100
	}
	if !found {
		t.Fatal("share-all bridge not announced at sign-in")
	}
	if !f.bridge.visibleTo("oth") || !f.bridge.sharedWith("oth") {
		t.Fatal("share-all bridge not visible to an unlisted agency")
	}

	// An agency created later gets the channel record.
	s.agencies["late"] = &Agency{ID: "late"}
	s.ensureAgencyChannels("late")
	if s.channels[channelKey("late", 100)] == nil {
		t.Fatal("an agency created after share-all has no channel record")
	}
	s.agencies["event-new"] = &Agency{ID: "event-new"}
	s.ensureAgencyChannels("event-new")
	if s.channels[channelKey("event-new", 100)] != nil {
		t.Fatal("a guest-event agency got a share-all bridge's channel")
	}
}

// Sharing a bridge (even with everyone) never merges rosters.
func TestLMRShareAllDoesNotMergeRosters(t *testing.T) {
	f := newLTXFixture(t)
	f.bridge.ShareAll, f.bridge.TxPolicy = true, LMRTxNone
	vis := f.s.mutualAidAgencies("own")
	if len(vis) != 1 || !vis["own"] {
		t.Fatalf("roster visibility of own = %v, want own only", vis)
	}
	f.s.sendRoster("own", true)
	for _, p := range f.sent["own:o1"] {
		if p[0] == PacketTypeRoster && (bytes.Contains(p, []byte("s1")) || bytes.Contains(p, []byte("x1"))) {
			t.Fatal("another agency's users appeared in the roster")
		}
	}
}

// --- Part C: one talker per radio ------------------------------------------------

func TestLMRTalkInterlock(t *testing.T) {
	f := newLTXFixture(t)
	// Floor control on in both agencies: each agency's floor grants its own
	// talker, which is exactly why the bridge needs its own interlock.
	f.s.floorOn.Store("own", floorModeBusy)
	f.s.floorOn.Store("shr", floorModeBusy)
	for _, who := range []string{"own:o1", "shr:s1"} {
		c := f.s.clients[who]
		f.s.handleFloorRequest(&FloorRequest{Channel: 100, User: c.Username, Priority: PriorityResponder}, c.Addr)
	}
	f.reset()
	f.talkKeep("own:o1", 1)
	f.talkKeep("shr:s1", 2)
	if f.heard("own:gw") != 1 {
		t.Fatalf("two agencies keyed the radio at once (gw got %d)", f.heard("own:gw"))
	}
	if r, holder, ok := floorDenied(f.sent["shr:s1"]); !ok || r != FloorDenyBusy || holder != "o1 (Owner Co)" {
		t.Fatalf("second talker told %d %q, want busy with the holder's name", r, holder)
	}
	// Told once per burst.
	f.talkKeep("shr:s1", 3)
	n := 0
	for _, p := range f.sent["shr:s1"] {
		if p[0] == PacketTypeFloorDenied {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("held-off talker told %d times, want 1", n)
	}
	// Holder silent past the window: the slot frees.
	f.s.lmrTalk.mu.Lock()
	f.s.lmrTalk.m["b1"].last = time.Now().Add(-time.Second)
	f.s.lmrTalk.mu.Unlock()
	f.reset()
	f.talkKeep("shr:s1", 5)
	if f.heard("own:gw") != 1 {
		t.Fatal("the radio did not free after the holder went quiet")
	}

	// Same agency, floor control off: a second talker is held off too.
	g := newLTXFixture(t)
	g.talkKeep("shr:s1", 1)
	g.talkKeep("shr:s2", 2)
	if g.heard("own:gw") != 1 {
		t.Fatal("two users of one agency keyed the radio at once")
	}
	if _, holder, _ := floorDenied(g.sent["shr:s2"]); holder != "s1" {
		t.Fatalf("same-agency holder shown as %q, want the bare callsign", holder)
	}
	// The gateway is never held off (floor control off here, so only the
	// interlock is in play): the radio's audio still reaches the phones.
	g.reset()
	g.talkKeep("own:gw", 3)
	if g.heard("own:o1") != 1 || g.heard("shr:s2") != 1 {
		t.Fatal("the gateway's audio was held off by the interlock")
	}
}

func TestLMRTalkEmergencyTakesOver(t *testing.T) {
	f := newLTXFixture(t)
	f.s.agencies["shr"].EmergencyLMRBridge = "b1"
	f.talkKeep("own:o1", 1)
	if f.heard("own:gw") != 1 {
		t.Fatal("setup: o1 did not reach the radio")
	}
	f.s.forwardEmergencyToLMR("shr", "s1", []byte{PacketTypeAudioOpus, 9})
	if len(f.sent["own:gw"]) != 2 {
		t.Fatal("an emergency was blocked by a non-emergency talker")
	}
	f.reset()
	f.talkKeep("own:o1", 2)
	if f.heard("own:gw") != 0 {
		t.Fatal("a non-emergency talker cut into an emergency on the radio")
	}
	// An emergency never bypasses listen only.
	f.bridge.TxPolicy = LMRTxNone
	f.s.lmrTalk = lmrTalkInterlock{}
	f.reset()
	f.s.forwardEmergencyToLMR("shr", "s1", []byte{PacketTypeAudioOpus, 9})
	if len(f.sent["own:gw"]) != 0 {
		t.Fatal("an emergency keyed a listen-only bridge")
	}
}

func TestLMRTalkInterlockWindow(t *testing.T) {
	var l lmrTalkInterlock
	t0 := time.Now()
	a := lmrTalkSlot{id: "a", callsign: "a", agency: "x"}
	b := lmrTalkSlot{id: "b", callsign: "b", agency: "y", agencyName: "Y"}
	if ok, _ := l.take("br", a, t0); !ok {
		t.Fatal("idle radio refused")
	}
	if ok, h := l.take("br", b, t0.Add(400*time.Millisecond)); ok || h != "a" {
		t.Fatalf("second talker inside the window: ok=%v holder=%q", ok, h)
	}
	if ok, _ := l.take("br", a, t0.Add(450*time.Millisecond)); !ok {
		t.Fatal("holder refused its own slot")
	}
	if ok, _ := l.take("br", b, t0.Add(450*time.Millisecond+lmrTalkWindow)); !ok {
		t.Fatal("slot did not free after the window")
	}
	if ok, _ := l.take("other", a, t0.Add(500*time.Millisecond+lmrTalkWindow)); !ok {
		t.Fatal("one bridge's talker blocked another bridge")
	}
}

// --- API ---------------------------------------------------------------------------

func ltxWebServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	s := newWebTestServer(t)
	addTestSession(s, "emsadmin", "medic", "agency_admin", "ems")
	s.agencies["event-abc"] = &Agency{ID: "event-abc", Name: "EVENT"}
	s.users[userKey("fire", "bob")] = &UserAccount{Username: "bob", AgencyID: "fire", Role: "user"}
	s.users[userKey("ems", "medic1")] = &UserAccount{Username: "medic1", AgencyID: "ems", Role: "user"}
	s.lmrBridges["l1"] = &LMRBridge{ID: "l1", Username: "gw", OwnerAgencyID: "fire", Agencies: []string{"fire", "ems"},
		Channel: 100, ChannelName: "County VHF", Enabled: true}
	for _, a := range []string{"fire", "ems"} {
		s.ensureLMRChannel(a, 100, "County VHF")
	}
	return s, s.webHandler()
}

func TestLMRTxAPIAuthorization(t *testing.T) {
	s, h := ltxWebServer(t)
	mine := "/api/my-agency/lmr-bridges/l1/transmit"
	for _, c := range []struct {
		tok, path string
		code      int
	}{
		{"emsadmin", mine, http.StatusForbidden},     // shared with, not the owner
		{"firedispatch", mine, http.StatusForbidden}, // not an admin
		{"fireadmin", "/api/lmr-bridges/l1/transmit", http.StatusForbidden},
		{"fireadmin", "/api/my-agency/lmr-bridges/nope/transmit", http.StatusNotFound},
	} {
		if rec := doReq(h, "PUT", c.path, c.tok, `{"tx_policy":"owner"}`); rec.Code != c.code {
			t.Errorf("%s %s: %d %s, want %d", c.tok, c.path, rec.Code, rec.Body.String(), c.code)
		}
	}
	if s.lmrBridges["l1"].TxPolicy != "" {
		t.Fatal("a refused caller changed the policy")
	}

	for _, c := range []struct{ body, why string }{
		{`{"tx_policy":"everyone"}`, "unknown policy"},
		{`{"tx_policy":"selected"}`, "selected with nobody chosen"},
		{`{"tx_policy":"selected","tx_agencies":["default"]}`, "agency not on the bridge"},
		{`{"tx_policy":"selected","tx_users":["ems:medic1"]}`, "another agency's user, from an agency admin"},
		{`{"tx_policy":"selected","tx_users":["fire:nobody"]}`, "no such account"},
	} {
		if rec := doReq(h, "PUT", mine, "fireadmin", c.body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", c.why, rec.Code, rec.Body.String())
		}
	}

	rec := doReq(h, "PUT", mine, "fireadmin", `{"tx_policy":"selected","tx_agencies":["ems"],"tx_users":["fire:bob"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner: %d %s", rec.Code, rec.Body.String())
	}
	b := s.lmrBridges["l1"]
	if b.TxPolicy != LMRTxSelected || !containsString(b.TxAgencies, "ems") || !containsString(b.TxUsers, "fire:bob") {
		t.Fatalf("not stored: %+v", b)
	}
	data, _ := os.ReadFile(s.lmrBridgesFile())
	if !strings.Contains(string(data), `"tx_policy": "selected"`) {
		t.Fatalf("not saved: %s", data)
	}
	logged := false
	for _, e := range s.activityLog.GetRecent(20) {
		if e.Type == "lmr_tx_policy" && e.Username == "chief" && strings.Contains(e.Details, "County VHF") {
			logged = true
		}
	}
	if !logged {
		t.Fatal("policy change not in the activity log")
	}

	// The shared agency sees the policy and what it means for it, but not
	// the owner's choices.
	rec = doReq(h, "GET", "/api/my-agency/lmr-bridges", "emsadmin", "")
	var views []map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &views)
	if len(views) != 1 || views[0]["tx_policy"] != "selected" || views[0]["tx_summary"] != "You can transmit" ||
		views[0]["tx_users"] != nil || views[0]["access"] != "shared" {
		t.Fatalf("shared agency view: %s", rec.Body.String())
	}
	rec = doReq(h, "GET", "/api/my-agency/lmr-bridges", "fireadmin", "")
	if !strings.Contains(rec.Body.String(), `"key":"fire:bob"`) {
		t.Fatalf("owner view lacks its chosen user: %s", rec.Body.String())
	}
}

func TestLMRShareAllAPI(t *testing.T) {
	s, h := ltxWebServer(t)
	mine := "/api/my-agency/lmr-bridges/l1/transmit"
	super := "/api/lmr-bridges/l1/transmit"

	// Not with "everyone may transmit".
	if rec := doReq(h, "PUT", super, "super", `{"share_all":true}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "choose who can transmit") {
		t.Fatalf("share-all with policy \"\": %d %s", rec.Code, rec.Body.String())
	}
	// Not by an agency admin, even the owner.
	if rec := doReq(h, "PUT", mine, "fireadmin", `{"tx_policy":"owner","share_all":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("owner turned share-all on: %d %s", rec.Code, rec.Body.String())
	}
	if s.lmrBridges["l1"].ShareAll || s.lmrBridges["l1"].TxPolicy != "" {
		t.Fatal("a refused request changed the bridge")
	}

	if rec := doReq(h, "PUT", super, "super", `{"tx_policy":"selected","tx_agencies":["fire","default"],"share_all":true}`); rec.Code != http.StatusOK {
		t.Fatalf("super share-all on: %d %s", rec.Code, rec.Body.String())
	}
	if s.channels[channelKey("default", 100)] == nil || s.channels[channelKey("event-abc", 100)] != nil {
		t.Fatal("share-all on did not reach every agency except guest events")
	}
	// An agency created afterwards is reached too.
	if rec := doReq(h, "POST", "/api/agencies", "super", `{"id":"newco","name":"New Co"}`); rec.Code != http.StatusOK {
		t.Fatalf("create agency: %d %s", rec.Code, rec.Body.String())
	}
	found := false
	for _, a := range s.joinAnnouncements("newco", "u1", 0) {
		found = found || a.channel == 100
	}
	if s.channels[channelKey("newco", 100)] == nil || !found {
		t.Fatal("an agency created after share-all does not get the bridge")
	}
	// The policy cannot go back to everyone while shared with all.
	if rec := doReq(h, "PUT", mine, "fireadmin", `{"tx_policy":""}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("policy \"\" with share-all on: %d %s", rec.Code, rec.Body.String())
	}
	// A recipient sees it, read-only.
	rec := doReq(h, "GET", "/api/my-agency/lmr-bridges", "emsadmin", "")
	if !strings.Contains(rec.Body.String(), `"share_all":true`) || !strings.Contains(rec.Body.String(), `"tx_summary":"Listen only"`) {
		t.Fatalf("recipient view: %s", rec.Body.String())
	}
	// An agency reached only through share-all cannot "leave".
	addTestSession(s, "defadmin", "boss", "agency_admin", "default")
	if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges/l1/unshare", "defadmin", `{}`); rec.Code != http.StatusConflict {
		t.Fatalf("leaving a share-all bridge: %d %s", rec.Code, rec.Body.String())
	}

	// The owner turns it off: the unlisted agency is withdrawn and its
	// transmit grant goes with it.
	if rec := doReq(h, "PUT", mine, "fireadmin", `{"share_all":false}`); rec.Code != http.StatusOK {
		t.Fatalf("owner share-all off: %d %s", rec.Code, rec.Body.String())
	}
	b := s.lmrBridges["l1"]
	if b.ShareAll || b.servesAgency("default") || s.channels[channelKey("default", 100)] != nil {
		t.Fatal("share-all off did not withdraw the unlisted agency")
	}
	if containsString(b.TxAgencies, "default") || !containsString(b.TxAgencies, "fire") {
		t.Fatalf("transmit grants after share-all off: %v", b.TxAgencies)
	}
	if s.channels[channelKey("ems", 100)] == nil {
		t.Fatal("an explicitly shared agency lost the channel")
	}
}

// A deleted account's grant does not pass to a new account of the same name.
func TestLMRTxGrantDroppedWithAccount(t *testing.T) {
	s, _ := ltxWebServer(t)
	b := s.lmrBridges["l1"]
	b.TxPolicy, b.TxUsers = LMRTxSelected, []string{"fire:bob"}
	if err := s.RemoveUser("fire", "bob"); err != nil {
		t.Fatal(err)
	}
	if containsString(b.TxUsers, "fire:bob") {
		t.Fatal("grant survived the account")
	}
}
