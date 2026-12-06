// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Cross-agency emergencies (emergency_cross.go, docs/EMERGENCY.md).

const xMA = 51 // the mutual-aid link channel between a1 and a2

// xServer: agencies a1, a2 (linked by mutual aid on channel 51) and a3 (not
// linked). Phones are added with xPhoneOn.
func xServer(t *testing.T) (*Server, *secSink) {
	t.Helper()
	s, sink := newSecTestServer(t)
	s.monIndex = map[int]map[string]struct{}{}
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	s.agencies["a3"] = &Agency{ID: "a3", Name: "Agency a3", MaxUsers: 100}
	s.ensureAgencyChannels("a3")
	s.mutualAidLinks["l1"] = &MutualAidLink{ID: "l1", Agencies: []string{"a1", "a2"}, Channel: xMA, ChannelName: "MA 51", Active: true}
	return s, sink
}

var xPort = struct {
	sync.Mutex
	n int
}{n: 1}

// xPhoneOn signs a phone in through the real path, on channel ch. aware: it
// sends heartbeat flag 0x02 (knows the EMERGENCY channel) and 0x04.
func xPhoneOn(t *testing.T, s *Server, sink *secSink, agency, name string, ch int, aware bool) *net.UDPAddr {
	t.Helper()
	xPort.Lock()
	xPort.n++
	n := xPort.n
	xPort.Unlock()
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, byte(n%250+1)), Port: 20000 + n}
	if s.users[userKey(agency, name)] == nil {
		addUser(s, agency, name, name+"-password-123")
	}
	if ok, msg := loginWith(t, s, sink, addr, name, agency, name+"-password-123"); !ok {
		t.Fatalf("login %s/%s: %s", agency, name, msg)
	}
	join(s, addr, name, ch)
	flags := HeartbeatFlagCatalog
	if aware {
		flags |= HeartbeatFlagEmergencyChannel
	}
	s.handleHeartbeat(&HeartbeatPacket{Username: name, Flags: flags}, addr)
	return addr
}

type xAlert struct {
	ch     int
	user   string
	active bool
	fix    bool
}

func parseAlerts(pk [][]byte) []xAlert {
	var out []xAlert
	for _, p := range pk {
		if len(p) == 0 || p[0] != PacketTypeEmergencyAlert {
			continue
		}
		a, err := ParseEmergencyAlert(p[1:])
		if err != nil {
			continue
		}
		out = append(out, xAlert{a.Channel, a.User, a.Active, len(p) > 1+4+2+len(a.User)+1})
	}
	return out
}

type xFrame struct {
	tagged bool
	ch     int
	sender string
}

func parseAudio(pk [][]byte) []xFrame {
	var out []xFrame
	for _, p := range pk {
		if len(p) == 0 {
			continue
		}
		var f xFrame
		var body []byte
		switch p[0] {
		case PacketTypeAudioRtpChan:
			f.tagged = true
			f.ch = int(int32(binary.BigEndian.Uint32(p[1:5])))
			body = p[5+12:]
		case PacketTypeAudioRtp:
			body = p[1+12:]
		case PacketTypeAudioOpus, PacketTypeAudio:
			body = p[1:]
		default:
			continue
		}
		n := int(binary.BigEndian.Uint16(body[0:2]))
		f.sender = string(body[2 : 2+n])
		out = append(out, f)
	}
	return out
}

func xEmergency(s *Server, addr *net.UDPAddr, user string, ch int, on bool) {
	s.handleEmergencyAlert(&EmergencyAlert{Channel: ch, User: user, Active: on}, addr)
}

func xTalk(s *Server, addr *net.UDPAddr, user string, seq uint16) {
	s.handleAudioPacket(rtpOpus(user, seq), addr)
}

// --- mutual aid ------------------------------------------------------------------

func TestCrossEmergencyMutualAid(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	alice := xPhoneOn(t, s, sink, "a1", "alice", 0, true) // own agency, other channel
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	old := xPhoneOn(t, s, sink, "a2", "old", xMA, false) // an app without flag 0x02
	far := xPhoneOn(t, s, sink, "a2", "far", 0, true)    // a2, not on the channel
	mon := xPhoneOn(t, s, sink, "a2", "mon", 0, true)    // a2, always-listening to it
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{xMA}}, mon)
	eve := xPhoneOn(t, s, sink, "a3", "eve", xMA, true) // a3: no link
	sink.reset()

	xEmergency(s, medic, "medic", xMA, true)
	want := "medic [Agency a1]"
	for name, a := range map[string]*net.UDPAddr{"bob": bob, "old": old, "mon": mon} {
		al := parseAlerts(sink.take(a))
		if len(al) != 1 || al[0].user != want || al[0].ch != xMA || !al[0].active {
			t.Fatalf("%s: alerts %+v, want one set from %q on %d", name, al, want, xMA)
		}
	}
	if al := parseAlerts(sink.take(alice)); len(al) != 1 || al[0].user != "medic" {
		t.Fatalf("own agency: %+v, want the plain callsign", al)
	}
	for name, a := range map[string]*net.UDPAddr{"far": far, "eve": eve} {
		if al := parseAlerts(sink.take(a)); len(al) != 0 {
			t.Fatalf("%s got %+v; it does not have the channel on with the caller", name, al)
		}
	}

	sink.reset()
	xTalk(s, medic, "medic", 1)
	for name, a := range map[string]*net.UDPAddr{"bob": bob, "mon": mon} {
		fr := parseAudio(sink.take(a))
		if len(fr) != 1 || !fr[0].tagged || fr[0].ch != EmergencyChannel || fr[0].sender != want {
			t.Fatalf("%s: audio %+v, want one frame tagged 99 from %q", name, fr, want)
		}
	}
	if fr := parseAudio(sink.take(old)); len(fr) != 1 || fr[0].tagged || fr[0].sender != want {
		t.Fatalf("old app: %+v, want one untagged frame from %q", fr, want)
	}
	if fr := parseAudio(sink.take(alice)); len(fr) != 1 || fr[0].sender != "medic" {
		t.Fatalf("own agency: %+v", fr)
	}
	for name, a := range map[string]*net.UDPAddr{"far": far, "eve": eve, "medic": medic} {
		if fr := parseAudio(sink.take(a)); len(fr) != 0 {
			t.Fatalf("%s heard %+v", name, fr)
		}
	}
	// Nothing in another agency's own emergency state, floor or consoles.
	if s.emergencyActiveFor("a2", "medic") || s.floor.FloorStatusFor("a2:99", EmergencyChannel) != nil {
		t.Fatal("a2's EMERGENCY channel must not be touched")
	}
	if len(activeEmergencies("a2")) != 0 {
		t.Fatal("a foreign emergency must not be remembered as a2's own (TAK, consoles)")
	}

	sink.reset()
	xEmergency(s, medic, "medic", xMA, false)
	for name, a := range map[string]*net.UDPAddr{"bob": bob, "old": old, "mon": mon} {
		al := parseAlerts(sink.take(a))
		if len(al) != 1 || al[0].user != want || al[0].active || al[0].ch != EmergencyChannel {
			t.Fatalf("%s: clear %+v, want one clear of %q on channel 99", name, al, want)
		}
	}
	if got := s.crossEmergencyFor("a1", "medic"); got != nil {
		t.Fatalf("recipients left after the clear: %+v", got)
	}
}

// The link going inactive (or the caller's agency leaving it) stops it.
func TestCrossEmergencyLinkWithdrawn(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)
	sink.reset()
	s.mu.Lock()
	s.mutualAidLinks["l1"].Active = false
	s.mu.Unlock()
	xTalk(s, medic, "medic", 1)
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active {
		t.Fatalf("bob: %+v, want the clear", al)
	}
	xTalk(s, medic, "medic", 2)
	if fr := parseAudio(sink.take(bob)); len(fr) != 0 {
		t.Fatalf("bob still hears the emergency: %+v", fr)
	}
}

// --- shared channels ---------------------------------------------------------------

func xShared(t *testing.T, s *Server, shareWith ...string) *DirChannel {
	t.Helper()
	d := addDir(t, s, dirCreateSpec{Name: "County 1", Area: "Example County", Owner: "a1", TxPolicy: txEveryone})
	s.mu.Lock()
	d.Agencies = append(d.Agencies, shareWith...)
	s.mu.Unlock()
	return d
}

func TestCrossEmergencySharedChannel(t *testing.T) {
	s, sink := xServer(t)
	d := xShared(t, s, "a2") // chosen agencies: a1 (owner) and a2
	medic := xPhoneOn(t, s, sink, "a1", "medic", d.Number, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", d.Number, true)
	mon := xPhoneOn(t, s, sink, "a2", "mon", 0, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, mon)
	eve := xPhoneOn(t, s, sink, "a3", "eve", 0, true) // a3 has no rights
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, eve)
	sink.reset()

	xEmergency(s, medic, "medic", d.Number, true)
	for name, a := range map[string]*net.UDPAddr{"bob": bob, "mon": mon} {
		al := parseAlerts(sink.take(a))
		if len(al) != 1 || al[0].ch != d.Number || al[0].user != "medic [Agency a1]" {
			t.Fatalf("%s: %+v", name, al)
		}
	}
	if al := parseAlerts(sink.take(eve)); len(al) != 0 {
		t.Fatalf("a3 is not on the channel's list: %+v", al)
	}
	xTalk(s, medic, "medic", 1)
	if fr := parseAudio(sink.take(eve)); len(fr) != 0 {
		t.Fatal("a3 heard it")
	}
	if fr := parseAudio(sink.take(bob)); len(fr) != 1 || fr[0].ch != EmergencyChannel {
		t.Fatalf("bob: %+v", fr)
	}

	// Shared with every agency: eve's agency may now hear the channel, and
	// once her always-listen list names it again (the app re-sends it), she
	// gets the emergency.
	s.mu.Lock()
	d.ShareAll = true
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, eve)
	sink.reset()
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(eve)); len(al) != 1 || !al[0].active {
		t.Fatalf("share-all: eve %+v", al)
	}
	if al := parseAlerts(sink.take(bob)); len(al) != 0 {
		t.Fatalf("bob was alerted again: %+v", al)
	}

	// Withdrawn from a2: a2 phones are cleared.
	s.mu.Lock()
	d.ShareAll = false
	d.Agencies = []string{"a1"}
	ws := s.withdrawDirLocked(d, false)
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	s.sendDirWithdrawals(ws)
	sink.reset()
	s.reconcileCrossEmergencies()
	for name, a := range map[string]*net.UDPAddr{"bob": bob, "mon": mon, "eve": eve} {
		if al := parseAlerts(sink.take(a)); len(al) != 1 || al[0].active {
			t.Fatalf("%s: %+v, want the clear", name, al)
		}
	}
}

// The caller has the common channel only in its always-listen list.
func TestCrossEmergencyCallerAlwaysListenOnly(t *testing.T) {
	s, sink := xServer(t)
	d := xShared(t, s, "a2")
	medic := xPhoneOn(t, s, sink, "a1", "medic", 3, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{xMA, d.Number}}, medic)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	carol := xPhoneOn(t, s, sink, "a2", "carol", d.Number, true)
	sink.reset()
	xEmergency(s, medic, "medic", 3, true)
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].ch != xMA {
		t.Fatalf("bob: %+v", al)
	}
	if al := parseAlerts(sink.take(carol)); len(al) != 1 || al[0].ch != d.Number {
		t.Fatalf("carol: %+v", al)
	}
	// The caller stops listening to the mutual-aid channel: bob is cleared,
	// carol (shared channel, still on) is not.
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, medic)
	sink.reset()
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active {
		t.Fatalf("bob: %+v, want the clear", al)
	}
	if al := parseAlerts(sink.take(carol)); len(al) != 0 {
		t.Fatalf("carol: %+v, want nothing new", al)
	}
}

func TestCrossEmergencyJoinAndLeaveMidEmergency(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	far := xPhoneOn(t, s, sink, "a2", "far", 0, true)
	xEmergency(s, medic, "medic", xMA, true)
	if al := parseAlerts(sink.take(far)); len(al) != 0 {
		t.Fatal("far is not on the channel yet")
	}
	// Tunes to the mutual-aid channel: the tick picks the change up.
	gen := s.xemerg.gen.Load()
	join(s, far, "far", xMA)
	if s.xemerg.gen.Load() == gen {
		t.Fatal("a JOIN must mark the recipients for re-evaluation")
	}
	sink.reset()
	s.crossEmergencyTick()
	if al := parseAlerts(sink.take(far)); len(al) != 1 || !al[0].active || al[0].ch != xMA {
		t.Fatalf("far after tuning in: %+v", al)
	}
	xTalk(s, medic, "medic", 1)
	if fr := parseAudio(sink.take(far)); len(fr) != 1 {
		t.Fatalf("far audio: %+v", fr)
	}
	// Leaves: audio stops at once, the clear comes with the tick.
	join(s, far, "far", 0)
	xTalk(s, medic, "medic", 2)
	if fr := parseAudio(sink.take(far)); len(fr) != 0 {
		t.Fatalf("far still hears it after leaving: %+v", fr)
	}
	sink.reset()
	s.crossEmergencyTick()
	if al := parseAlerts(sink.take(far)); len(al) != 1 || al[0].active || al[0].user != "medic [Agency a1]" {
		t.Fatalf("far after leaving: %+v, want the clear", al)
	}
	// A quiet tick sends nothing.
	sink.reset()
	s.crossEmergencyTick()
	if n := len(parseAlerts(sink.take(far))); n != 0 {
		t.Fatalf("%d alerts on an idle tick", n)
	}
}

// The caller's phone going away does not end the emergency for anyone.
func TestCrossEmergencyCallerOffline(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)
	sink.reset()
	s.handleLeave(medic)
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(bob)); len(al) != 0 {
		t.Fatalf("bob: %+v; the emergency is still active", al)
	}
	if len(s.crossEmergencyFor("a1", "medic")) != 1 {
		t.Fatal("bob should still be a recipient")
	}
	// The 30-minute idle timeout clears it, for bob too.
	s.emergMu.Lock()
	s.emergCalls["a1"]["medic"].LastActive = time.Now().Add(-time.Hour)
	s.emergMu.Unlock()
	s.emergencyTick()
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active {
		t.Fatalf("bob after the timeout: %+v", al)
	}
}

// A re-send that lands after the clear (two packets racing) must not leave
// other agencies with an emergency that is over.
func TestCrossEmergencyResendAfterClear(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)
	xEmergency(s, medic, "medic", xMA, false)
	sink.reset()
	s.crossEmergencyRaised("a1", "medic") // the late half of a raise
	al := parseAlerts(sink.take(bob))
	if len(al) > 0 && al[len(al)-1].active {
		t.Fatalf("bob was left with an active alert: %+v", al)
	}
	if s.crossEmergencyFor("a1", "medic") != nil {
		t.Fatal("a cleared emergency kept its recipients")
	}
}

// --- identity ------------------------------------------------------------------------

// The same callsign in both agencies: the a2 phone named like the caller must
// see the alert as someone else's and hear its audio (the app drops a talker
// named "<own callsign> (", so the label uses brackets).
func TestCrossEmergencySameCallsign(t *testing.T) {
	s, sink := xServer(t)
	medic1 := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	medic2 := xPhoneOn(t, s, sink, "a2", "medic", xMA, true)
	sink.reset()
	xEmergency(s, medic1, "medic", xMA, true)
	al := parseAlerts(sink.take(medic2))
	if len(al) != 1 || al[0].user == "medic" || stripRosterLabel(al[0].user) == "medic" {
		t.Fatalf("a2 medic: %+v; the label must never read as its own callsign", al)
	}
	xTalk(s, medic1, "medic", 1)
	fr := parseAudio(sink.take(medic2))
	if len(fr) != 1 || fr[0].sender == "medic" || strings.HasPrefix(fr[0].sender, "medic (") {
		t.Fatalf("a2 medic audio: %+v", fr)
	}
	// a2's own medic raises its own: a1's medic gets a2's labelled one, and
	// a2's own state is untouched by a1's.
	sink.reset()
	xEmergency(s, medic2, "medic", xMA, true)
	if !s.emergencyActiveFor("a1", "medic") || !s.emergencyActiveFor("a2", "medic") {
		t.Fatal("both emergencies must be active")
	}
	if al := parseAlerts(sink.take(medic1)); len(al) != 1 || al[0].user != "medic [Agency a2]" {
		t.Fatalf("a1 medic: %+v", al)
	}
	// a1's medic clears its own: a2's medic gets a clear for the LABEL only.
	sink.reset()
	xEmergency(s, medic1, "medic", xMA, false)
	for _, a := range parseAlerts(sink.take(medic2)) {
		if a.user == "medic" {
			t.Fatalf("a2 medic got a clear naming its own callsign: %+v", a)
		}
	}
	if !s.emergencyActiveFor("a2", "medic") {
		t.Fatal("a2's emergency was cleared by a1's")
	}
}

// A label that is a name in the recipient's agency is not used there.
func TestCrossEmergencyLabelCollision(t *testing.T) {
	s, sink := xServer(t)
	addUser(s, "a2", "medic [Agency a1]", "x-password-123") // someone named like the label
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	sink.reset()
	xEmergency(s, medic, "medic", xMA, true)
	al := parseAlerts(sink.take(bob))
	if len(al) != 1 || al[0].user != "medic [a1]" {
		t.Fatalf("bob: %+v, want the agency-id label", al)
	}
}

func TestCrossEmergencyLabelSafety(t *testing.T) {
	s, _ := xServer(t)
	s.agencies["a1"].Name = "Fire\x00 [North]‮" + strings.Repeat("x", 100)
	s.agencies["a3"].Name = "Same"
	s.agencies["a2"].Name = "same"
	s.mu.RLock()
	l := s.crossLabelForLocked("a1", "unit\x07one"+strings.Repeat("y", 100), "a2")
	dup := s.crossLabelForLocked("a3", "u", "a1")
	s.mu.RUnlock()
	for _, r := range l {
		if r < 0x20 || r == 0x7f || r == '‮' {
			t.Fatalf("label %q has a control or format character", l)
		}
	}
	if strings.Count(l, "[") != 1 || strings.Count(l, "]") != 1 {
		t.Fatalf("label %q: brackets in the agency name must not nest", l)
	}
	if n := len([]rune(l)); n > crossLabelUserMax+crossLabelAgencyMax+3 {
		t.Fatalf("label is %d characters", n)
	}
	if dup != "u [a3]" {
		t.Fatalf("two agencies named alike: %q, want the id", dup)
	}
}

// --- two emergencies at once ---------------------------------------------------------

func TestCrossEmergencySimultaneous(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	alice := xPhoneOn(t, s, sink, "a1", "alice", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	carol := xPhoneOn(t, s, sink, "a2", "carol", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)
	xEmergency(s, bob, "bob", xMA, true)
	if !s.floor.HasFloor("a1:99", "medic") || !s.floor.HasFloor("a2:99", "bob") {
		t.Fatal("each agency's EMERGENCY channel must be held by its own caller")
	}
	sink.reset()
	// medic talks: a2 has had no emergency audio yet, so carol hears medic.
	xTalk(s, medic, "medic", 1)
	if fr := parseAudio(sink.take(carol)); len(fr) != 1 || fr[0].sender != "medic [Agency a1]" {
		t.Fatalf("carol: %+v", fr)
	}
	if fr := parseAudio(sink.take(alice)); len(fr) != 1 || fr[0].sender != "medic" {
		t.Fatalf("alice: %+v", fr)
	}
	// bob talks: a1 just had its own emergency audio, so alice hears only
	// her own agency's; carol hears bob (her own).
	xTalk(s, bob, "bob", 1)
	if fr := parseAudio(sink.take(alice)); len(fr) != 0 {
		t.Fatalf("alice got a2's emergency over her own agency's: %+v", fr)
	}
	if fr := parseAudio(sink.take(carol)); len(fr) != 1 || fr[0].sender != "bob" {
		t.Fatalf("carol: %+v", fr)
	}
	// medic again: a2's own emergency is live, so carol does not get medic.
	xTalk(s, medic, "medic", 2)
	if fr := parseAudio(sink.take(carol)); len(fr) != 0 {
		t.Fatalf("carol got a1's emergency over her own agency's: %+v", fr)
	}
	// a2 quiet for longer than the hold: medic reaches carol again.
	s.xemerg.mu.Lock()
	s.xemerg.ownAudio["a2"] = time.Now().Add(-2 * crossOwnFirstHold)
	s.xemerg.mu.Unlock()
	xTalk(s, medic, "medic", 3)
	if fr := parseAudio(sink.take(carol)); len(fr) != 1 {
		t.Fatalf("carol after a2 went quiet: %+v", fr)
	}
	// The floors were never touched across agencies.
	if !s.floor.HasFloor("a1:99", "medic") || !s.floor.HasFloor("a2:99", "bob") {
		t.Fatal("floors changed")
	}
}

// --- queue and replay ------------------------------------------------------------------

func TestCrossEmergencyReplay(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	alice := xPhoneOn(t, s, sink, "a1", "alice", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)
	xEmergency(s, alice, "alice", xMA, true) // queued: medic holds a1's EMERGENCY channel
	if !s.floor.IsRecording("a1:99", "alice") {
		t.Fatal("alice should be recorded for replay")
	}
	sink.reset()
	for i := uint16(1); i <= 3; i++ {
		xTalk(s, alice, "alice", i)
	}
	if fr := parseAudio(sink.take(bob)); len(fr) != 0 {
		t.Fatalf("a queued caller is heard live: %+v", fr)
	}
	s.floor.Release("a1:99", EmergencyChannel, "alice") // alice lets go: recording complete
	xEmergency(s, medic, "medic", xMA, false)           // medic cleared: alice's recording plays
	deadline := time.Now().Add(3 * time.Second)
	var got []xFrame
	for time.Now().Before(deadline) && len(got) < 3 {
		got = append(got, parseAudio(sink.take(bob))...)
		time.Sleep(20 * time.Millisecond)
	}
	n := 0
	for _, f := range got {
		if f.sender == "alice [Agency a1]" && f.ch == EmergencyChannel {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("bob heard %d of alice's 3 replayed frames (%+v)", n, got)
	}

	// After alice's emergency is cleared, a replay of hers reaches her own
	// agency only.
	xEmergency(s, alice, "alice", xMA, false)
	sink.reset()
	s.relayEmergencyAudio("a1", "alice", nil, rtpOpus("alice", 9), append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(rtpOpus("alice", 9))...))
	if fr := parseAudio(sink.take(bob)); len(fr) != 0 {
		t.Fatalf("bob got a replay of a cleared emergency: %+v", fr)
	}
	if fr := parseAudio(sink.take(medic)); len(fr) != 1 {
		t.Fatalf("own agency replay: %+v", fr)
	}
}

// --- clears -------------------------------------------------------------------------------

func TestCrossEmergencyClears(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	s.users[userKey("a2", "sup")] = &UserAccount{Username: "sup", AgencyID: "a2", Role: "admin", Password: tv("sup", "sup-password-123")}
	sup := xPhoneOn(t, s, sink, "a2", "sup", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)

	// A supervisor of the OTHER agency cannot clear it from a phone ...
	xEmergency(s, sup, "sup", xMA, false)
	if !s.emergencyActiveFor("a1", "medic") {
		t.Fatal("an a2 supervisor cleared a1's emergency")
	}
	// ... nor naming the caller (the packet must be the sender's own) ...
	xEmergency(s, sup, "medic [Agency a1]", xMA, false)
	xEmergency(s, sup, "medic", xMA, false)
	if !s.emergencyActiveFor("a1", "medic") {
		t.Fatal("a2 cleared a1's emergency by naming it")
	}
	// ... nor from the dashboard.
	addTestSession(s, "a2admin", "a2admin", "admin", "a2")
	clear := func(token string) int {
		req := httptest.NewRequest("POST", "/api/my-agency/emergency/clear", bytes.NewBufferString(`{"agency_id":"a1","user":"medic"}`))
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
		rec := httptest.NewRecorder()
		s.handleClearAgencyEmergency(rec, req)
		return rec.Code
	}
	if code := clear("a2admin"); code != http.StatusNotFound || !s.emergencyActiveFor("a1", "medic") {
		t.Fatalf("a2 admin dashboard clear: %d", code)
	}
	// The caller's agency admin can, and bob gets the clear.
	addTestSession(s, "a1admin", "a1admin", "admin", "a1")
	sink.reset()
	if code := clear("a1admin"); code != http.StatusOK {
		t.Fatalf("a1 admin dashboard clear: %d", code)
	}
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active {
		t.Fatalf("bob after the dashboard clear: %+v", al)
	}

	// An a1 supervisor's cancel from a phone on the caller's channel.
	xEmergency(s, medic, "medic", xMA, true)
	s.users[userKey("a1", "chief")] = &UserAccount{Username: "chief", AgencyID: "a1", Role: "admin", Password: tv("chief", "chief-password-123")}
	chief := xPhoneOn(t, s, sink, "a1", "chief", xMA, true)
	sink.reset()
	xEmergency(s, chief, "chief", xMA, false)
	if s.emergencyActiveFor("a1", "medic") {
		t.Fatal("the a1 supervisor's cancel did not clear it")
	}
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active {
		t.Fatalf("bob after the supervisor clear: %+v", al)
	}
}

// --- who never gets it ---------------------------------------------------------------------

func TestCrossEmergencyExclusions(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	// An LMR bridge gateway login of a2 tuned to the mutual-aid channel.
	s.mu.Lock()
	s.lmrBridges["b2"] = &LMRBridge{ID: "b2", Name: "Radio", Username: "gw", OwnerAgencyID: "a2", Agencies: []string{"a2"}, Channel: 100, Enabled: true}
	s.mu.Unlock()
	gw := xPhoneOn(t, s, sink, "a2", "gw", xMA, true)
	dis := xPhoneOn(t, s, sink, "a2", "dis", xMA, true)
	guest := xPhoneOn(t, s, sink, "a2", "guest", xMA, true)
	gone := xPhoneOn(t, s, sink, "a2", "gone", xMA, true)
	s.mu.Lock()
	future, past := time.Now().Add(time.Hour), time.Now().Add(-time.Minute)
	s.users[userKey("a2", "guest")].GuestExpiresAt = &future
	s.users[userKey("a2", "gone")].GuestExpiresAt = &past
	s.users[userKey("a2", "dis")].Disabled = &AccountDisabled{At: "now"}
	s.mu.Unlock()
	sink.reset()
	xEmergency(s, medic, "medic", xMA, true)
	xTalk(s, medic, "medic", 1)
	for name, a := range map[string]*net.UDPAddr{"gateway": gw, "disabled": dis, "expired guest": gone} {
		pk := sink.take(a)
		if len(parseAlerts(pk)) != 0 || len(parseAudio(pk)) != 0 {
			t.Fatalf("%s got the emergency", name)
		}
	}
	if pk := sink.take(guest); len(parseAlerts(pk)) != 1 || len(parseAudio(pk)) != 1 {
		t.Fatal("a guest who may hear the channel should get it")
	}
	// Disabling an account mid-emergency: cleared at the next evaluation.
	s.mu.Lock()
	s.users[userKey("a2", "guest")].Disabled = &AccountDisabled{At: "now"}
	s.mu.Unlock()
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(guest)); len(al) != 1 || al[0].active {
		t.Fatalf("disabled mid-emergency: %+v", al)
	}
}

// A foreign recipient agency's LMR bridge (its emergency bridge included)
// is never keyed by another agency's emergency.
func TestCrossEmergencyNeverKeysRecipientBridge(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	s.mu.Lock()
	s.lmrBridges["b2"] = &LMRBridge{ID: "b2", Name: "Radio", Username: "gw", OwnerAgencyID: "a2", Agencies: []string{"a2"}, Channel: 100, Enabled: true}
	s.agencies["a2"].EmergencyLMRBridge = "b2"
	s.mu.Unlock()
	gw := xPhoneOn(t, s, sink, "a2", "gw", 100, true)
	xEmergency(s, medic, "medic", xMA, true)
	sink.reset()
	xTalk(s, medic, "medic", 1)
	if pk := sink.take(gw); len(pk) != 0 {
		t.Fatalf("a2's radio gateway got %d packet(s)", len(pk))
	}
}

// A phone with two common channels on gets one alert and one copy of each frame.
func TestCrossEmergencyNoDuplicateAudio(t *testing.T) {
	s, sink := xServer(t)
	d := xShared(t, s, "a2")
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, medic)
	bob := xPhoneOn(t, s, sink, "a2", "bob", d.Number, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{xMA}}, bob)
	sink.reset()
	xEmergency(s, medic, "medic", xMA, true)
	al := parseAlerts(sink.take(bob))
	if len(al) != 1 || al[0].ch != d.Number {
		t.Fatalf("bob: %+v, want one alert on the channel he is tuned to", al)
	}
	for i := uint16(1); i <= 5; i++ {
		xTalk(s, medic, "medic", i)
	}
	if fr := parseAudio(sink.take(bob)); len(fr) != 5 {
		t.Fatalf("bob got %d frames for 5", len(fr))
	}
}

func TestCrossEmergencySwitchOff(t *testing.T) {
	s, sink := xServer(t)
	off := false
	s.config.CrossAgencyEmergency = &off
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	sink.reset()
	xEmergency(s, medic, "medic", xMA, true)
	xTalk(s, medic, "medic", 1)
	if pk := sink.take(bob); len(parseAlerts(pk)) != 0 || len(parseAudio(pk)) != 0 {
		t.Fatal("switched off, a2 still got it")
	}
	// Switched off mid-emergency: recipients are cleared.
	on := true
	s.config.CrossAgencyEmergency = &on
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || !al[0].active {
		t.Fatalf("switched on: %+v", al)
	}
	s.config.CrossAgencyEmergency = &off
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active {
		t.Fatalf("switched off again: %+v", al)
	}
}

// Position re-sends reach the foreign recipients with the position tail.
func TestCrossEmergencyPositionResend(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	sink.reset()
	s.handleEmergencyAlert(&EmergencyAlert{Channel: xMA, User: "medic", Active: true, HasFix: true, Lat: 41.5, Lon: -74.25}, medic)
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || !al[0].fix {
		t.Fatalf("bob: %+v, want the position", al)
	}
	s.handleEmergencyAlert(&EmergencyAlert{Channel: xMA, User: "medic", Active: true, HasFix: true, Lat: 41.6, Lon: -74.25}, medic)
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || !al[0].fix || !al[0].active {
		t.Fatalf("bob after a move: %+v", al)
	}
}

// --- consoles ------------------------------------------------------------------------------

func TestCrossEmergencyConsoles(t *testing.T) {
	s, sink := xServer(t)
	d := xShared(t, s, "a2")
	if err := s.saveDirChannels(); err != nil {
		t.Fatal(err)
	}
	prev := s.testFloorSink
	s.testFloorSink = func(a *net.UDPAddr, data []byte) {
		if !deliverToDispatch(data, a) {
			prev(a, data)
		}
	}
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, medic)
	c2 := addConsole(t, s, "a2", "d2")      // tuned to the mutual-aid channel
	c2b := addConsole(t, s, "a2", "d2b")    // keeps and monitors the shared channel
	c2off := addConsole(t, s, "a2", "d2o")  // on its own talkgroup
	c3 := addConsole(t, s, "a3", "d3")      // a3: no link, not shared
	root := addConsole(t, s, "", "rootcon") // super admin: as before
	tune(s, c2, xMA)
	tune(s, c3, xMA)
	if kept := s.consoleKeepShared(c2b.key, []string{d.ID}); len(kept) != 1 {
		t.Fatal("keep failed")
	}
	s.mu.Lock()
	setConsoleMonitorLocked(s.clients[c2b.key], map[string]bool{channelKey("a2", d.Number): true})
	s.mu.Unlock()
	for _, c := range []*testConsole{c2, c2b, c2off, c3, root} {
		drain(c.dc)
		consoleTexts(c)
	}

	xEmergency(s, medic, "medic", xMA, true)
	for name, c := range map[string]*testConsole{"d2": c2, "d2b": c2b} {
		var got map[string]interface{}
		for _, m := range consoleTexts(c) {
			if m["type"] == "emergency" {
				got = m
			}
		}
		if got == nil || got["user"] != "medic [Agency a1]" || got["agency"] != "a2" || got["active"] != true ||
			got["foreign"] != true || got["from_agency"] != "a1" {
			t.Fatalf("%s: %v", name, got)
		}
	}
	for name, c := range map[string]*testConsole{"d2o": c2off, "d3": c3} {
		for _, m := range consoleTexts(c) {
			if m["type"] == "emergency" {
				t.Fatalf("%s got %v", name, m)
			}
		}
	}
	rootGot := 0
	for _, m := range consoleTexts(root) {
		if m["type"] == "emergency" && m["user"] == "medic" {
			rootGot++
		}
		if m["type"] == "emergency" && m["foreign"] == true {
			t.Fatal("the super admin console gets the caller's own alert, not a foreign copy")
		}
	}
	if rootGot != 1 {
		t.Fatalf("super admin console: %d alerts", rootGot)
	}

	xTalk(s, medic, "medic", 1)
	for name, c := range map[string]*testConsole{"d2": c2, "d2b": c2b} {
		fr := consoleAudio(c)
		if len(fr) != 1 || fr[0].channel != EmergencyChannel || fr[0].agency != "a2" || fr[0].sender != "medic [Agency a1]" {
			t.Fatalf("%s audio: %+v", name, fr)
		}
	}
	for name, c := range map[string]*testConsole{"d2o": c2off, "d3": c3} {
		if fr := consoleAudio(c); len(fr) != 0 {
			t.Fatalf("%s heard %+v", name, fr)
		}
	}
	if fr := consoleAudio(root); len(fr) != 1 || fr[0].sender != "medic" {
		t.Fatalf("super admin console: %+v", fr)
	}

	// The console tunes away: cleared.
	tune(s, c2, 0)
	s.reconcileCrossEmergencies()
	var cleared bool
	for _, m := range consoleTexts(c2) {
		if m["type"] == "emergency" && m["active"] == false && m["user"] == "medic [Agency a1]" {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("d2 was not cleared after tuning away")
	}
	xEmergency(s, medic, "medic", xMA, false)
	cleared = false
	for _, m := range consoleTexts(c2b) {
		if m["type"] == "emergency" && m["active"] == false {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("d2b was not cleared")
	}
}

// --- scale ----------------------------------------------------------------------------------

// xBulkShared: a shared channel with every agency, n other agencies with
// perAgency phones each always-listening to it (records made directly: the
// login path is not what is measured).
func xBulkShared(t testing.TB, n, perAgency int) (*Server, *DirChannel, *Client, *int) {
	s := &Server{
		config:             &Config{DirChannelFile: filepath.Join(t.TempDir(), "dir.json")},
		clients:            map[string]*Client{},
		channels:           map[string]*Channel{},
		users:              map[string]*UserAccount{},
		agencies:           map[string]*Agency{},
		authenticatedAddrs: map[string]string{},
		authAccounts:       map[string]string{},
		dispatchConns:      map[string]*DispatchConn{},
		mutualAidLinks:     map[string]*MutualAidLink{},
		lmrBridges:         map[string]*LMRBridge{},
		monIndex:           map[int]map[string]struct{}{},
	}
	s.floor = NewFloorController(s)
	sent := 0
	var mu sync.Mutex
	s.testFloorSink = func(*net.UDPAddr, []byte) { mu.Lock(); sent++; mu.Unlock() }
	for i := 0; i <= n; i++ {
		id := fmt.Sprintf("g%03d", i)
		s.agencies[id] = &Agency{ID: id, Name: "Agency " + id}
		s.ensureAgencyChannels(id)
	}
	s.mu.Lock()
	d, _, msg := s.createDirLocked(dirCreateSpec{Name: "Statewide", Owner: "g000", TxPolicy: txEveryone}, true, "test")
	if d == nil {
		s.mu.Unlock()
		t.Fatalf("create: %s", msg)
	}
	d.ShareAll = true
	port := 1
	add := func(agency, name string, ch int, mon []int) *Client {
		port++
		addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, byte(port%250+1)), Port: 30000 + port}
		c := &Client{Username: name, AgencyID: agency, Addr: addr, Channel: ch, EmergencyAware: true}
		key := userKey(agency, name)
		s.clients[key] = c
		s.channels[channelKey(agency, ch)].Clients[key] = c
		s.recordAuthLocked(addr.String(), agency, key, credPassword)
		if len(mon) > 0 {
			s.handleMonitorChannelsLocked(key, c, mon)
		}
		return c
	}
	caller := add("g000", "medic", 0, []int{d.Number})
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("g%03d", i)
		for j := 0; j < perAgency; j++ {
			add(id, fmt.Sprintf("u%d", j), 0, []int{d.Number})
		}
	}
	s.mu.Unlock()
	return s, d, caller, &sent
}

// A shared channel that 300 agencies listen to: one emergency reaches all
// 600 phones, the evaluation is quick, and each frame costs one send per
// recipient (no walk over the server's clients per frame).
func TestCrossEmergencyLoad(t *testing.T) {
	s, _, caller, sent := xBulkShared(t, 300, 2)
	start := time.Now()
	s.raiseEmergency("g000", "medic", 0)
	took := time.Since(start)
	if got := len(s.crossEmergencyFor("g000", "medic")); got != 600 {
		t.Fatalf("%d recipients, want 600", got)
	}
	if took > 2*time.Second {
		t.Fatalf("raising took %v", took)
	}
	*sent = 0
	pkt := rtpOpus("medic", 1)
	data := append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(pkt)...)
	start = time.Now()
	const frames = 50
	for i := 0; i < frames; i++ {
		s.relayCrossEmergencyAudio("g000", "medic", pkt, data)
	}
	per := time.Since(start) / frames
	if *sent != 600*frames {
		t.Fatalf("%d sends, want %d", *sent, 600*frames)
	}
	if per > 20*time.Millisecond {
		t.Fatalf("%v per frame for 600 recipients", per)
	}
	// An idle re-evaluation sends nothing.
	*sent = 0
	s.reconcileCrossEmergencies()
	if *sent != 0 {
		t.Fatalf("idle re-evaluation sent %d packets", *sent)
	}
	_ = caller
}

func BenchmarkCrossEmergencyFrame600(b *testing.B) {
	s, _, _, _ := xBulkShared(b, 300, 2)
	s.raiseEmergency("g000", "medic", 0)
	pkt := rtpOpus("medic", 1)
	data := append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(pkt)...)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.relayCrossEmergencyAudio("g000", "medic", pkt, data)
	}
}

func BenchmarkCrossEmergencyReconcile600(b *testing.B) {
	s, _, _, _ := xBulkShared(b, 300, 2)
	s.raiseEmergency("g000", "medic", 0)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.reconcileCrossEmergencies()
	}
}

// T-B9: another account that cycled an emergency under a free callsign
// does not spend the cross-agency budget of the real unit that uses the
// callsign next: its raise reaches the partner agency at once and its
// clear is repeated.
func TestTB9CrossBudgetPerSession(t *testing.T) {
	s, sink := xServer(t)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	addUser(s, "a1", "evil", "pw-evil-123")
	addUser(s, "a1", "real", "pw-real-123")
	e := udp(30290)
	mustLogin(t, s, sink, e, "evil", "a1", "pw-evil-123")
	join(s, e, "Rescue1", xMA)
	for i := 0; i < 24; i++ {
		xEmergency(s, e, "Rescue1", xMA, i%2 == 0)
	}
	xEmergency(s, e, "Rescue1", xMA, false)
	s.clearEmergency("a1", "Rescue1", "dispatch")
	s.handleLeave(e)
	s.flushClearRepeats(time.Now().Add(10 * time.Second))
	r := udp(30291)
	mustLogin(t, s, sink, r, "real", "a1", "pw-real-123")
	join(s, r, "Rescue1", xMA)
	s.handleHeartbeat(&HeartbeatPacket{Username: "Rescue1", Flags: HeartbeatFlagCatalog | HeartbeatFlagEmergencyChannel}, r)
	sink.reset()
	xEmergency(s, r, "Rescue1", xMA, true)
	if al := parseAlerts(sink.take(bob)); len(al) == 0 || !al[0].active {
		t.Fatalf("the real unit's raise did not reach the partner agency at once: %+v", al)
	}
	xEmergency(s, r, "Rescue1", xMA, false)
	s.xemerg.mu.Lock()
	b := s.xemerg.changes["sid:"+itoa(int(s.authSessions[r.String()].sid))]
	s.xemerg.mu.Unlock()
	if b == nil {
		t.Fatal("the real unit's cross-agency changes were not charged to its own sign-in")
	}
	if al := parseAlerts(sink.take(bob)); len(al) == 0 || al[0].active {
		t.Fatalf("the partner agency did not get the clear: %+v", al)
	}
	s.flushClearRepeats(time.Now().Add(1500 * time.Millisecond))
	s.flushClearRepeats(time.Now().Add(3500 * time.Millisecond))
	if n := len(parseAlerts(sink.take(bob))); n < 2 {
		t.Fatalf("the real unit's clear was repeated %d times to the partner, want 2", n)
	}
}
