// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"
	"time"
)

// directFixture: the LMR fixture (lmr_tx_policy_test.go: agency "own" with
// the radio gateway "gw" and phone "o1", agency "shr" with "s1", "s2" and the
// guest "visitor", all on the bridge channel 100) with client names as the
// apps send them, and a console "desk" in "own".
func directFixture(t *testing.T) (*ltxFixture, string, *DispatchConn) {
	t.Helper()
	f := newLTXFixture(t)
	setClientName(f, "own:o1", "android 4.3.0")
	setClientName(f, "own:gw", "gateway-app 1.5")
	setClientName(f, "shr:s1", "ios 1.2.0")
	setClientName(f, "shr:s2", "atak-plugin")
	setClientName(f, "shr:visitor", "android 4.3.0")
	setClientName(f, "oth:x1", "android 4.3.0")
	key, dc := directConsole(t, f, "own", "desk")
	return f, key, dc
}

func setClientName(f *ltxFixture, who, name string) {
	a := f.s.clients[who].Addr.String()
	as := f.s.authSessions[a]
	as.client = name
	f.s.authSessions[a] = as
}

func directConsole(t *testing.T, f *ltxFixture, agency, name string) (string, *DispatchConn) {
	t.Helper()
	if f.s.dispatchConns == nil {
		f.s.dispatchConns = map[string]*DispatchConn{}
	}
	dc := &DispatchConn{Send: make(chan []byte, 256), Text: make(chan []byte, 64)}
	addr := newDispatchAddr()
	dispatchByAddr.Store(addr.String(), dc)
	t.Cleanup(func() { dispatchByAddr.Delete(addr.String()) })
	key := userKey(agency, name)
	f.s.clients[key] = &Client{Username: name, AgencyID: agency, Channel: 100, Addr: addr, LastHeartbeat: time.Now()}
	f.s.dispatchConns[key] = dc
	return key, dc
}

func drainText(dc *DispatchConn) []map[string]interface{} {
	var out []map[string]interface{}
	for {
		select {
		case b := <-dc.Text:
			var m map[string]interface{}
			json.Unmarshal(b, &m)
			out = append(out, m)
		default:
			return out
		}
	}
}

func lastText(dc *DispatchConn, typ string) map[string]interface{} {
	var last map[string]interface{}
	for _, m := range drainText(dc) {
		if m["type"] == typ {
			last = m
		}
	}
	return last
}

// directPackets: the 0x07 packets who was sent.
func directPackets(f *ltxFixture, who string) [][]byte {
	var out [][]byte
	for _, p := range f.sent[who] {
		if len(p) > 0 && p[0] == PacketTypeDirectAudio {
			out = append(out, p)
		}
	}
	return out
}

// anythingSent: every packet sent to anyone but the console's own address.
func anythingSentExcept(f *ltxFixture, except string) []string {
	var who []string
	for k, v := range f.sent {
		if k != except && len(v) > 0 {
			who = append(who, k)
		}
	}
	return who
}

// talkDirect keys the console at its direct target and sends n frames.
func talkDirect(f *ltxFixture, key string, tx *dispatchTX, n int) {
	f.s.dispatchPTT(key, tx, true)
	for i := 0; i < n; i++ {
		f.s.dispatchAudioIn(key, tx, []byte{0xF8, byte(i), 2, 3})
	}
}

// The 0x07 packet a unit gets is the one released apps play: the
// DirectAudioPacket (0xDA, Opus flag) from "Dispatch (<operator>)" to it.
func TestConsoleDirectReachesOnlyTheUnit(t *testing.T) {
	f, key, dc := directFixture(t)
	// Another console in the same agency, tuned to the same channel: it
	// does not hear direct audio, as it does not hear phone-to-phone direct.
	_, dc2 := directConsole(t, f, "own", "desk2")
	tx := &dispatchTX{}
	f.s.consoleSetDirect(key, tx, "own", "o1")
	if m := lastText(dc, "direct"); m == nil || m["ok"] != true || m["user"] != "o1" {
		t.Fatalf("direct target not confirmed: %v", m)
	}
	drain(dc)
	talkDirect(f, key, tx, 5)

	got := directPackets(f, "own:o1")
	if len(got) != 5 {
		t.Fatalf("o1 got %d direct packets, want 5 (all: %v)", len(got), f.sent["own:o1"])
	}
	if len(f.sent["own:o1"]) != 5 {
		t.Fatalf("o1 got other packets too: %d", len(f.sent["own:o1"]))
	}
	for _, who := range anythingSentExcept(f, "own:o1") {
		t.Errorf("%s was sent something (%d packets) — direct talk must reach the one unit only", who, len(f.sent[who]))
	}
	if n := len(drain(dc2)); n != 0 {
		t.Fatalf("another console got %d frames of direct talk", n)
	}
	// The console was told it may talk (as on an open channel).
	granted := false
	for _, fr := range drain(dc) {
		granted = granted || fr[0] == PacketTypeFloorGranted
	}
	if !granted {
		t.Fatal("console was not granted on PTT")
	}

	// Wire format.
	p, err := ParseDirectAudioPacket(got[0][1:])
	if err != nil {
		t.Fatal(err)
	}
	if p.Sender != "Dispatch (desk)" || p.Recipient != "o1" {
		t.Fatalf("outer sender/recipient %q -> %q", p.Sender, p.Recipient)
	}
	in := p.AudioData
	if in[0] != 0xDA {
		t.Fatalf("payload marker %x, want 0xDA", in[0])
	}
	r := bytes.NewReader(in[1:])
	snd, _ := getStr(r)
	rcp, _ := getStr(r)
	var n int32
	binary.Read(r, binary.BigEndian, &n)
	flag, _ := r.ReadByte()
	rest := make([]byte, r.Len())
	r.Read(rest)
	if snd != "Dispatch (desk)" || rcp != "o1" || flag != 0x01 || int(n) != len(rest) || !bytes.Equal(rest, []byte{0xF8, 0, 2, 3}) {
		t.Fatalf("inner packet: %q -> %q flag %d len %d %v", snd, rcp, flag, n, rest)
	}
	// The sender name is the one a dispatch text to the unit carries.
	msg := buildDispatchMessage("Dispatch (desk)", "x", time.Now())
	if !bytes.Contains(msg, []byte(p.Sender)) {
		t.Fatal("direct sender differs from the dispatch text sender")
	}

	// Back to the channel: the next frames go to the channel, not the unit.
	f.reset()
	f.s.consoleSetDirect(key, tx, "", "")
	if tx.directTargetOf() != nil {
		t.Fatal("direct target not cleared")
	}
	talkDirect(f, key, tx, 1)
	if len(directPackets(f, "own:o1")) != 0 {
		t.Fatal("audio still went direct after going back to the channel")
	}
}

// Never a radio: a direct target must be a phone or ATAK plugin session of
// the console's agency, signed in, not disabled. Refused at selection and on
// every frame (a target forced past the selection still gets nothing), and
// nothing reaches the bridge's gateway.
func TestConsoleDirectRefusals(t *testing.T) {
	cases := []struct {
		name   string
		target string // agency:user
		setup  func(f *ltxFixture)
	}{
		{"radio gateway login", "own:gw", nil},
		{"radio gateway login that claims to be a phone", "own:gw", func(f *ltxFixture) { setClientName(f, "own:gw", "android 4.3.0") }},
		{"gateway app client", "own:o1", func(f *ltxFixture) { setClientName(f, "own:o1", "gateway-app 1.5") }},
		{"pi bridge client", "own:o1", func(f *ltxFixture) { setClientName(f, "own:o1", "pi-bridge") }},
		{"board client", "own:o1", func(f *ltxFixture) { setClientName(f, "own:o1", "meshpttd 1.5.0") }},
		{"unknown client", "own:o1", func(f *ltxFixture) { setClientName(f, "own:o1", "") }},
		{"paused gateway", "own:gw", func(f *ltxFixture) {
			setClientName(f, "own:gw", "android 4.3.0")
			f.bridge.Enabled = false
			f.s.refreshPausedGateways()
		}},
		{"other agency unit", "shr:s1", nil},
		{"partner agency unit", "shr:s2", func(f *ltxFixture) {
			f.s.mutualAidLinks["l"] = &MutualAidLink{ID: "l", Agencies: []string{"own", "shr"}, Channel: 100, Active: true}
		}},
		{"disabled account", "own:o1", func(f *ltxFixture) {
			f.s.users["own:o1"].Disabled = &AccountDisabled{By: "admin"}
		}},
		{"guest of a disabled inviter", "own:o1", func(f *ltxFixture) {
			exp := time.Now().Add(time.Hour)
			f.s.users["own:o1"].GuestExpiresAt = &exp
			f.s.users["own:o1"].InvitedBy = "inviter"
			f.s.users["own:inviter"] = &UserAccount{Username: "inviter", AgencyID: "own", Role: "user", Disabled: &AccountDisabled{By: "admin"}}
		}},
		{"not signed in", "own:o1", func(f *ltxFixture) {
			delete(f.s.authenticatedAddrs, f.s.clients["own:o1"].Addr.String())
		}},
		{"a console", "own:desk2", func(f *ltxFixture) {}},
		{"TAK-only contact", "own:TAK user", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, key, dc := directFixture(t)
			if c.name == "a console" {
				directConsole(t, f, "own", "desk2")
			}
			if c.setup != nil {
				c.setup(f)
			}
			agency, user := splitChannelKeyUser(c.target)
			tx := &dispatchTX{}
			f.s.consoleSetDirect(key, tx, agency, user)
			if m := lastText(dc, "direct"); m == nil || m["ok"] != false || m["why"] == "" {
				t.Fatalf("selection not refused: %v", m)
			}
			if tx.directTargetOf() != nil {
				t.Fatal("refused target kept")
			}
			// Forced past the selection: still nothing on any frame.
			// Keyed while the target was fine; the refusal arises mid-burst.
			tx.mu.Lock()
			tx.direct = &directTarget{agency: agency, user: user}
			tx.keyed = true
			tx.mu.Unlock()
			for i := 0; i < 5; i++ {
				f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1})
			}
			if who := anythingSentExcept(f, ""); len(who) != 0 {
				t.Fatalf("sent to %v", who)
			}
			// PTT at it is refused too, and sends nothing.
			if tx.directTargetOf() != nil {
				f.s.dispatchPTT(key, tx, true)
				f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1})
				if who := anythingSentExcept(f, ""); len(who) != 0 {
					t.Fatalf("after PTT: sent to %v", who)
				}
			}
			if n := len(f.sent["own:gw"]); n != 0 {
				t.Fatalf("%d packets reached the radio gateway", n)
			}
		})
	}
}

func splitChannelKeyUser(k string) (string, string) {
	for i := 0; i < len(k); i++ {
		if k[i] == ':' {
			return k[:i], k[i+1:]
		}
	}
	return "", k
}

// Nothing a console does in direct mode reaches a bridge: not the LMR
// gateway on the console's channel, not the channel's listeners.
func TestConsoleDirectNeverForwardsToBridge(t *testing.T) {
	f, key, _ := directFixture(t)
	tx := &dispatchTX{}
	f.s.consoleSetDirect(key, tx, "own", "o1")
	talkDirect(f, key, tx, 20)
	if n := len(f.sent["own:gw"]); n != 0 {
		t.Fatalf("the radio gateway got %d packets", n)
	}
	if f.heard("shr:s1") != 0 || f.heard("own:o1") != 0 {
		t.Fatal("direct talk was relayed as channel audio")
	}
}

// A super admin console (no agency) may talk to a unit of any agency.
func TestConsoleDirectSuperAdmin(t *testing.T) {
	f, _, _ := directFixture(t)
	key, dc := directConsole(t, f, "", "root")
	tx := &dispatchTX{}
	f.s.consoleSetDirect(key, tx, "shr", "s1")
	if m := lastText(dc, "direct"); m == nil || m["ok"] != true {
		t.Fatalf("super admin refused: %v", m)
	}
	talkDirect(f, key, tx, 1)
	if len(directPackets(f, "shr:s1")) != 1 {
		t.Fatal("super admin direct talk not delivered")
	}
}

// The 60 s limit: past it, frames are dropped and the console is told once
// (FLOOR_PREEMPTED by "Transmit limit", as toward a radio).
func TestConsoleDirectTimeLimit(t *testing.T) {
	f, key, dc := directFixture(t)
	tx := &dispatchTX{}
	f.s.consoleSetDirect(key, tx, "own", "o1")
	f.s.dispatchPTT(key, tx, true)
	drain(dc)
	now := time.Now()
	// 59 s into a transmission: passes.
	f.s.bridgeTx.mu.Lock()
	if f.s.bridgeTx.m == nil {
		f.s.bridgeTx.m = map[string]*bridgeTxState{}
	}
	f.s.bridgeTx.m["console-direct#"+key] = &bridgeTxState{start: now.Add(-59 * time.Second), last: now.Add(-20 * time.Millisecond)}
	f.s.bridgeTx.mu.Unlock()
	f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1})
	if len(directPackets(f, "own:o1")) != 1 {
		t.Fatal("a frame inside 60 s was dropped")
	}
	// 61 s: dropped, console told once.
	f.s.bridgeTx.mu.Lock()
	f.s.bridgeTx.m["console-direct#"+key].start = now.Add(-61 * time.Second)
	f.s.bridgeTx.mu.Unlock()
	for i := 0; i < 5; i++ {
		f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1})
	}
	if n := len(directPackets(f, "own:o1")); n != 1 {
		t.Fatalf("%d frames passed the 60 s limit", n-1)
	}
	pre := 0
	for _, fr := range drain(dc) {
		if fr[0] == PacketTypeFloorPreempted && bytes.Contains(fr, []byte("Transmit limit")) {
			pre++
		}
	}
	if pre != 1 {
		t.Fatalf("console told %d times, want 1", pre)
	}
}

// Frame checks: empty, oversize and a flood beyond a microphone's rate.
func TestConsoleDirectFrameChecks(t *testing.T) {
	f, key, _ := directFixture(t)
	tx := &dispatchTX{}
	f.s.consoleSetDirect(key, tx, "own", "o1")
	f.s.dispatchPTT(key, tx, true)
	f.s.dispatchAudioIn(key, tx, nil)
	f.s.dispatchAudioIn(key, tx, make([]byte, 1501))
	if n := len(directPackets(f, "own:o1")); n != 0 {
		t.Fatalf("%d bad frames passed", n)
	}
	for i := 0; i < 3*directMaxFramesPerSec; i++ {
		f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1})
	}
	if n := len(directPackets(f, "own:o1")); n > directMaxFramesPerSec {
		t.Fatalf("%d frames in a second passed (cap %d)", n, directMaxFramesPerSec)
	}
	// Unkeyed: nothing.
	f.reset()
	f.s.dispatchPTT(key, tx, false)
	tx.mu.Lock()
	tx.directRateN = 0
	tx.mu.Unlock()
	f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1})
	if len(directPackets(f, "own:o1")) != 0 {
		t.Fatal("audio relayed while unkeyed")
	}
}

// A target that goes offline: the console is told (direct_end) and goes
// back to its channel; PTT at an offline target is refused.
func TestConsoleDirectTargetOffline(t *testing.T) {
	f, key, dc := directFixture(t)
	tx := &dispatchTX{}
	f.s.consoleSetDirect(key, tx, "own", "o1")
	drainText(dc)
	f.s.dispatchPTT(key, tx, true)
	delete(f.s.clients, "own:o1")
	f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1})
	if m := lastText(dc, "direct_end"); m == nil || m["user"] != "o1" || m["why"] != "offline" {
		t.Fatalf("console not told the unit went offline: %v", m)
	}
	if tx.directTargetOf() != nil {
		t.Fatal("offline target kept")
	}
	if len(directPackets(f, "own:o1")) != 0 {
		t.Fatal("sent to an offline unit")
	}

	// Offline at the moment of PTT.
	g, key2, dc2 := directFixture(t)
	tx2 := &dispatchTX{}
	g.s.consoleSetDirect(key2, tx2, "own", "o1")
	drain(dc2)
	drainText(dc2)
	delete(g.s.clients, "own:o1")
	g.s.dispatchPTT(key2, tx2, true)
	denied := false
	for _, fr := range drain(dc2) {
		denied = denied || fr[0] == PacketTypeFloorDenied
	}
	if !denied || lastText(dc2, "direct_end") == nil {
		t.Fatal("PTT at an offline unit not refused / not ended")
	}
}

// directReply builds a unit's 0x07 payload as the apps do (DirectPTTActivity).
func directReply(from, to string, flag byte, opus []byte) []byte {
	var b bytes.Buffer
	b.WriteByte(0xDA)
	binary.Write(&b, binary.BigEndian, int16(len(from)))
	b.WriteString(from)
	binary.Write(&b, binary.BigEndian, int16(len(to)))
	b.WriteString(to)
	binary.Write(&b, binary.BigEndian, int32(len(opus)))
	b.WriteByte(flag)
	b.Write(opus)
	return b.Bytes()
}

// A unit answers "Dispatch (<operator>)" by direct audio: it reaches that
// console only (as an 0xA1 frame), not a same-named console of another
// agency, and not a phone that took the name.
func TestDirectReplyReachesConsole(t *testing.T) {
	f, _, dc := directFixture(t)
	_, other := directConsole(t, f, "shr", "desk") // same operator name, other agency
	// A phone in "own" that calls itself "Dispatch (desk)".
	imp := &Client{Username: "Dispatch (desk)", AgencyID: "own", Account: "own:o1", Addr: f.s.clients["own:o1"].Addr, Channel: 100}
	f.s.clients["own:Dispatch (desk)"] = imp

	o1 := f.s.clients["own:o1"]
	opus := []byte{0xF8, 9, 9}
	f.s.handleDirectAudioPacket(&DirectAudioPacket{Sender: "o1", Recipient: "Dispatch (desk)",
		AudioData: directReply("o1", "Dispatch (desk)", 0x01, opus)}, o1.Addr)
	frames := drain(dc)
	if len(frames) != 1 || frames[0][0] != dispatchFrameDirectOut {
		t.Fatalf("console got %v", frames)
	}
	r := bytes.NewReader(frames[0][1:])
	snd, _ := getStr(r)
	ag, _ := getStr(r)
	rest := make([]byte, r.Len())
	r.Read(rest)
	if snd != "o1" || ag != "own" || !bytes.Equal(rest, opus) {
		t.Fatalf("reply frame %q [%s] %v", snd, ag, rest)
	}
	if n := len(drain(other)); n != 0 {
		t.Fatalf("a console of another agency got %d frames", n)
	}
	if n := len(directPackets(f, "own:o1")); n != 0 {
		t.Fatal("the reply was relayed to a phone")
	}

	// Unplayable replies: told, never played.
	for _, c := range []struct {
		name    string
		payload []byte
	}{
		{"encrypted", append([]byte{0x02}, make([]byte, 40)...)},
		{"pcm", directReply("o1", "Dispatch (desk)", 0x00, make([]byte, 640))},
	} {
		f.s.directLogNote = noteGate{}
		drainText(dc)
		f.s.handleDirectAudioPacket(&DirectAudioPacket{Sender: "o1", Recipient: "Dispatch (desk)", AudioData: c.payload}, o1.Addr)
		if n := len(drain(dc)); n != 0 {
			t.Fatalf("%s: played %d frames", c.name, n)
		}
		if m := lastText(dc, "direct_unplayable"); m == nil || m["user"] != "o1" {
			t.Fatalf("%s: console not told", c.name)
		}
	}
	// Inner sender is someone else: dropped.
	f.s.handleDirectAudioPacket(&DirectAudioPacket{Sender: "o1", Recipient: "Dispatch (desk)",
		AudioData: directReply("gw", "Dispatch (desk)", 0x01, opus)}, o1.Addr)
	if n := len(drain(dc)); n != 0 {
		t.Fatal("a reply naming another sender was played")
	}
	// Receipts, positions and call signalling on the relay: dropped quietly.
	drainText(dc)
	f.s.handleDirectAudioPacket(&DirectAudioPacket{Sender: "o1", Recipient: "Dispatch (desk)", AudioData: []byte{0xCA, 1, 2}}, o1.Addr)
	if len(drain(dc)) != 0 || len(drainText(dc)) != 0 {
		t.Fatal("a non-audio relay payload reached the console")
	}

	// A unit of another agency cannot reach this console.
	s1 := f.s.clients["shr:s1"]
	drain(dc)
	f.s.handleDirectAudioPacket(&DirectAudioPacket{Sender: "s1", Recipient: "Dispatch (desk)",
		AudioData: directReply("s1", "Dispatch (desk)", 0x01, opus)}, s1.Addr)
	if n := len(drain(dc)); n != 0 {
		t.Fatal("a unit of another agency reached the console")
	}
	if n := len(drain(other)); n != 1 {
		t.Fatalf("its own agency's console got %d frames, want 1", n)
	}
}

// The units list marks who a console may talk to directly.
func TestDispatchClientsMarkDirect(t *testing.T) {
	f, _, _ := directFixture(t)
	want := map[string]bool{"o1": true, "gw": false, "desk": false}
	for _, c := range f.s.GetClients("own") {
		u := c["username"].(string)
		w, ok := want[u]
		if !ok {
			continue
		}
		if got := c["direct"] == true; got != w {
			t.Errorf("%s: direct=%v, want %v", u, got, w)
		}
	}
}
