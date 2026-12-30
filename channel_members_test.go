// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"fmt"
	"math/rand"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"
)

// --- helpers -------------------------------------------------------------------

// cmAsk: what phone (agency, name) would be told about ch now.
func cmAsk(s *Server, agency, name string, ch int) channelMembers {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.channelMembersLocked(s.clients[userKey(agency, name)], ch, time.Now())
}

func cmWant(t *testing.T, what string, m channelMembers, tuned, listening string, flags byte) {
	t.Helper()
	if got := strings.Join(m.tuned, ","); got != tuned || m.status != membersOK {
		t.Errorf("%s: status %d, tuned %q, want %q", what, m.status, got, tuned)
	}
	if got := strings.Join(m.listening, ","); got != listening {
		t.Errorf("%s: listening %q, want %q", what, got, listening)
	}
	if m.flags != flags {
		t.Errorf("%s: flags %#02x, want %#02x", what, m.flags, flags)
	}
}

func cmRefused(t *testing.T, what string, m channelMembers) {
	t.Helper()
	if !reflect.DeepEqual(m, channelMembers{status: membersUnavailable}) {
		t.Errorf("%s: got %+v, want the plain refusal", what, m)
	}
}

func cmMon(s *Server, a *net.UDPAddr, chs ...int) {
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: chs}, a)
}

// cmTake: the CHANNEL_MEMBERS pages addr was sent (clears what it was sent).
func cmTake(t *testing.T, sink *secSink, addr *net.UDPAddr) []*ChannelMembersPacket {
	t.Helper()
	var out []*ChannelMembersPacket
	for _, p := range sink.take(addr) {
		if len(p) > 0 && p[0] == PacketTypeChannelMembers {
			m, err := ParseChannelMembers(p)
			if err != nil {
				t.Fatalf("the server's own page does not parse: % x", p)
			}
			out = append(out, m)
		}
	}
	return out
}

// --- who is named ----------------------------------------------------------------

func TestMembersOwnAgencyTalkgroup(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", 1, 0)
	ccPhone(t, s, sink, "a1", "zulu", 1, 0)
	both := ccPhone(t, s, sink, "a1", "both", 1, 0)
	cmMon(s, both, 1, 2) // tuned and always-listening: once, under tuned
	mon := ccPhone(t, s, sink, "a1", "mon", 3, 0)
	cmMon(s, mon, 1)
	cmMon(s, r, 1)
	ccPhone(t, s, sink, "a1", "away", 4, 0)
	other := ccPhone(t, s, sink, "a2", "other", 1, 0) // same number, another agency
	cmMon(s, other, 1, 2)

	cmWant(t, "talkgroup 1", cmAsk(s, "a1", "r", 1), "both,zulu", "mon", 0)
	cmWant(t, "talkgroup 2, not tuned by the asker", cmAsk(s, "a1", "r", 2), "", "both", 0)
	cmWant(t, "talkgroup 0, empty", cmAsk(s, "a1", "r", 0), "", "", 0)
	cmWant(t, "agency a2 sees only itself", cmAsk(s, "a2", "other", 1), "", "", 0)
}

func TestMembersMutualAid(t *testing.T) {
	s, sink := ccServer(t)
	s.mutualAidLinks["l1"] = &MutualAidLink{ID: "l1", Agencies: []string{"a1", "a2"}, Channel: 50, ChannelName: "MA", Active: true}
	ccPhone(t, s, sink, "a1", "r", 0, 0)
	ccPhone(t, s, sink, "a1", "own", 50, 0)
	ccPhone(t, s, sink, "a2", "alpha", 50, 0)
	b := ccPhone(t, s, sink, "a2", "bravo", 0, 0)
	cmMon(s, b, 50)
	x := ccPhone(t, s, sink, "a3", "x", 50, 0) // not on the link
	cmMon(s, x, 50)
	s.mu.RLock()
	name := " (" + s.agencyNameLocked("a2") + ")"
	s.mu.RUnlock()
	cmWant(t, "linked", cmAsk(s, "a1", "r", 50), "own,alpha"+name, "bravo"+name, 0)
	cmRefused(t, "agency not on the link, though tuned and listening", cmAsk(s, "a3", "x", 50))
	s.mu.Lock()
	s.mutualAidLinks["l1"].Active = false
	s.mu.Unlock()
	cmRefused(t, "link switched off", cmAsk(s, "a1", "r", 50))
}

func TestMembersSharedChannel(t *testing.T) {
	s, sink := ccServer(t)
	d := addDir(t, s, dirCreateSpec{Name: "County 1", Owner: "a1", TxPolicy: txOwner})
	s.mu.Lock()
	d.Agencies = append(d.Agencies, "a2", "a3")
	s.mu.Unlock()
	ccPhone(t, s, sink, "a1", "r", d.Number, 0)
	b := ccPhone(t, s, sink, "a2", "b", 0, 0)
	cmMon(s, b, d.Number)
	ccPhone(t, s, sink, "a3", "c", 0, 0) // has the channel, never used it
	e := ccPhone(t, s, sink, "a4", "e", d.Number, 0)
	cmMon(s, e, d.Number)
	s.mu.RLock()
	n1, n2 := " ("+s.agencyNameLocked("a1")+")", " ("+s.agencyNameLocked("a2")+")"
	s.mu.RUnlock()
	cmWant(t, "owner", cmAsk(s, "a1", "r", d.Number), "", "b"+n2, 0)
	cmWant(t, "agency with no record yet", cmAsk(s, "a3", "c", d.Number), "r"+n1, "b"+n2, 0)
	cmRefused(t, "agency it does not reach", cmAsk(s, "a4", "e", d.Number))
	cmRefused(t, "shared number that does not exist", cmAsk(s, "a4", "e", d.Number+1))
}

func TestMembersAdhocGroup(t *testing.T) {
	s, sink := ccServer(t)
	s.mutualAidLinks["l1"] = &MutualAidLink{ID: "l1", Agencies: []string{"a1", "a2"}, Channel: 50, ChannelName: "MA", Active: true}
	r := ccPhone(t, s, sink, "a1", "r", 0, 0)
	m := ccPhone(t, s, sink, "a2", "m", 0, 0)
	out := ccPhone(t, s, sink, "a1", "out", 0, 0)
	cmMon(s, out, 60)
	ccPhone(t, s, sink, "a2", "r", 60, 0) // a partner's unit with the creator's callsign
	s.groupMgr.CreateAdhoc(channelKey("a1", 60), 60, "Group", GroupTypeAdhoc, "r", 0)
	s.groupMgr.addMember(channelKey("a1", 60), "a2", "m")
	s.mu.RLock()
	n1, n2 := " ("+s.agencyNameLocked("a1")+")", " ("+s.agencyNameLocked("a2")+")"
	s.mu.RUnlock()
	// A member on another channel does not hear the group: not named.
	cmWant(t, "member elsewhere", cmAsk(s, "a1", "r", 60), "", "", 0)
	cmMon(s, m, 60)
	cmWant(t, "creator", cmAsk(s, "a1", "r", 60), "", "m"+n2, 0)
	join(s, r, "r", 60)
	cmWant(t, "invited partner", cmAsk(s, "a2", "m", 60), "r"+n1, "", 0)
	cmRefused(t, "non-member always-listening to the number", cmAsk(s, "a1", "out", 60))
	cmRefused(t, "same callsign, another agency", cmAsk(s, "a2", "r", 60))
	// The refusal is what any number nothing is on gets.
	cmMon(s, out, 60, 61)
	if a, b := cmAsk(s, "a1", "out", 60), cmAsk(s, "a1", "out", 61); !reflect.DeepEqual(a, b) {
		t.Errorf("a private group can be told from an unused number: %+v vs %+v", a, b)
	}
}

func TestMembersExcludedAndRefused(t *testing.T) {
	s, sink := ccServer(t)
	ccPhone(t, s, sink, "a1", "r", 0, 0)
	for _, n := range []string{"dis", "guest", "ok"} {
		ccPhone(t, s, sink, "a1", n, 1, 0)
	}
	past := time.Now().Add(-time.Minute)
	s.mu.Lock()
	s.users[userKey("a1", "dis")].Disabled = &AccountDisabled{}
	g := s.users[userKey("a1", "guest")]
	g.InvitedBy, g.GuestExpiresAt = "ok", &past
	s.mu.Unlock()
	cmWant(t, "disabled and expired left out", cmAsk(s, "a1", "r", 1), "ok", "", 0)
	cmRefused(t, "expired guest asks", cmAsk(s, "a1", "guest", 1))
	for _, ch := range []int{EmergencyChannel, -1, 40, 51, 100, 150, 25000, 1 << 30, -1 << 31} {
		cmRefused(t, fmt.Sprintf("channel %d", ch), cmAsk(s, "a1", "r", ch))
	}
}

func TestMembersRadioAndConsoleAreFlags(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	m := cmAsk(s, "a1", "olive", 100)
	if m.flags&countsChRadio == 0 || len(m.tuned)+len(m.listening) != 2 {
		t.Errorf("bridge channel: %+v", m)
	}
	for _, n := range append(m.tuned, m.listening...) {
		if strings.HasPrefix(n, "gw") {
			t.Errorf("the radio gateway is named: %q", n)
		}
	}
	// The gateway may ask about its own bridge only.
	cmRefused(t, "gateway asks about a talkgroup", cmAsk(s, "a1", "gw", 0))
	if g := cmAsk(s, "a1", "gw", 100); g.status != membersOK {
		t.Errorf("gateway on its own bridge refused")
	}
	s.mu.Lock()
	f.b.TxPolicy = LMRTxOwner
	s.mu.Unlock()
	if m := cmAsk(s, "a2", "dual", 100); m.flags&countsChRadio != 0 {
		t.Error("RADIO for an agency whose talk the gateway does not get")
	}
	s.mu.Lock()
	f.b.Enabled = false
	s.refreshPausedGateways()
	s.mu.Unlock()
	cmRefused(t, "paused bridge", cmAsk(s, "a2", "dual", 100))
}

// Names and counts say the same: as many names as the count, the same flags,
// for every phone and channel of the radio fixture.
func TestMembersMatchCounts(t *testing.T) {
	for _, tx := range []bool{false, true} {
		f := newRadioFix(t)
		f.link(t, "b1", tx)
		seen := 0
		for who, agency := range map[string]string{"alice": "a1", "olive": "a1", "bob": "a2", "mon": "a2", "dual": "a2", "watch": "a2"} {
			for _, ch := range []int{0, 2, 100, f.d.Number} {
				v, m := ccValue(f.s, agency, who, ch), cmAsk(f.s, agency, who, ch)
				seen += int(v.n)
				if m.status != membersOK || len(m.tuned)+len(m.listening) != int(v.n) || m.flags != v.f {
					t.Errorf("%s ch %d: count %+v, members %+v", who, ch, v, m)
				}
				for _, n := range append(m.tuned, m.listening...) {
					if n == who {
						t.Errorf("%s ch %d: the asker is named", who, ch)
					}
				}
			}
		}
		if seen == 0 {
			t.Fatal("fixture: nobody was ever counted")
		}
	}
}

// --- the request -------------------------------------------------------------------

func TestMembersRequestEndToEnd(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", 0, HeartbeatFlagLowPower)
	ccPhone(t, s, sink, "a1", "u", 1, 0)
	sink.reset()
	s.handlePlainPacket(SerializeChannelMembersRequest(0xBEEF, 1), r)
	pk := cmTake(t, sink, r)
	if len(pk) != 1 || pk[0].ID != 0xBEEF || pk[0].Channel != 1 || pk[0].Status != membersOK ||
		pk[0].TunedTotal != 1 || !reflect.DeepEqual(pk[0].Tuned, []string{"u"}) {
		t.Fatalf("answer: %+v", pk)
	}
	// Ignored: an address that is not signed in, another version, malformed.
	stranger := udp(45678)
	s.handlePlainPacket(SerializeChannelMembersRequest(1, 1), stranger)
	s.mu.Lock()
	s.clients[userKey("a1", "r")].membersAt = time.Time{}
	s.mu.Unlock()
	s.handlePlainPacket([]byte{PacketTypeChannelMembersRequest, 2, 0, 1, 0, 0, 0, 1}, r)
	for n := 0; n < 1+membersReqBody; n++ {
		s.handlePlainPacket(SerializeChannelMembersRequest(1, 1)[:n], r)
	}
	if len(cmTake(t, sink, stranger)) != 0 || len(cmTake(t, sink, r)) != 0 {
		t.Fatal("a request that must be ignored was answered")
	}
}

// One answer a second: a burst is answered once at once and once more, for
// the newest request, when the gap is over.
func TestMembersRateLimit(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", 0, 0)
	o := ccPhone(t, s, sink, "a1", "o", 0, 0)
	sink.reset()
	for i := 1; i <= 50; i++ {
		s.handlePlainPacket(SerializeChannelMembersRequest(uint16(i), i%8), r)
	}
	if pk := cmTake(t, sink, r); len(pk) != 1 || pk[0].ID != 1 {
		t.Fatalf("burst: %d answers at once, want the first only", len(pk))
	}
	s.handlePlainPacket(SerializeChannelMembersRequest(7, 0), o)
	if len(cmTake(t, sink, o)) != 1 {
		t.Fatal("one phone's burst held another phone's answer")
	}
	var late []*ChannelMembersPacket
	for end := time.Now().Add(5 * time.Second); len(late) == 0 && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
		late = cmTake(t, sink, r)
	}
	time.Sleep(200 * time.Millisecond)
	late = append(late, cmTake(t, sink, r)...)
	if len(late) != 1 || late[0].ID != 50 || late[0].Channel != 50%8 {
		t.Fatalf("after the gap: %+v, want one answer to the newest request", late)
	}
}

// A phone that signs out while its request waits is sent nothing.
func TestMembersNotSentAfterSignOut(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", 0, 0)
	s.mu.Lock()
	c := s.clients[userKey("a1", "r")]
	c.membersReq = &ChannelMembersRequest{Version: 1, ID: 9, Channel: 0}
	delete(s.authenticatedAddrs, r.String())
	s.mu.Unlock()
	sink.reset()
	s.sendChannelMembers(userKey("a1", "r"), c)
	if len(cmTake(t, sink, r)) != 0 {
		t.Fatal("answered after sign-out")
	}
}

// Requests while units come, go and switch (run with -race).
func TestMembersConcurrent(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", 0, 0)
	u := ccPhone(t, s, sink, "a1", "u", 0, 0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			join(s, u, "u", i%4)
			cmMon(s, u, (i+1)%4)
		}
	}()
	for i := 0; i < 200; i++ {
		s.mu.Lock()
		s.clients[userKey("a1", "r")].membersAt = time.Time{}
		s.mu.Unlock()
		s.handlePlainPacket(SerializeChannelMembersRequest(uint16(i), i%4), r)
	}
	<-done
}

// --- the packet --------------------------------------------------------------------

func TestMembersPagesAndCut(t *testing.T) {
	names := func(p string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s-%04d (Example County)", p, i)
		}
		return out
	}
	for _, c := range []struct {
		tuned, listening int
		cut              bool
	}{{0, 0, false}, {1, 1, false}, {60, 60, false}, {0, 200, false}, {5000, 70000, true}} {
		m := channelMembers{flags: countsChRadio, tuned: names("T", c.tuned), listening: names("L", c.listening)}
		pages := buildChannelMembers(3, 25000, m)
		var tuned, listening []string
		for i, b := range pages {
			if len(b) > membersMaxPacket {
				t.Fatalf("page of %d bytes", len(b))
			}
			p, err := ParseChannelMembers(b)
			if err != nil || p.PageIndex != i || p.PageCount != len(pages) || p.Flags != countsChRadio ||
				p.TunedTotal != c.tuned || p.ListeningTotal != min(c.listening, 0xFFFF) {
				t.Fatalf("page %d: %+v %v", i, p, err)
			}
			tuned, listening = append(tuned, p.Tuned...), append(listening, p.Listening...)
		}
		if len(pages) > membersMaxPages {
			t.Fatalf("%d pages", len(pages))
		}
		if c.cut {
			if len(pages) != membersMaxPages || len(tuned) == 0 || !reflect.DeepEqual(tuned, m.tuned[:len(tuned)]) {
				t.Fatalf("cut list: %d pages, %d tuned", len(pages), len(tuned))
			}
			continue
		}
		if len(tuned) != c.tuned || len(listening) != c.listening ||
			(c.tuned > 0 && !reflect.DeepEqual(tuned, m.tuned)) || (c.listening > 0 && !reflect.DeepEqual(listening, m.listening)) {
			t.Fatalf("%d/%d names became %d/%d", c.tuned, c.listening, len(tuned), len(listening))
		}
	}
}

func TestMembersMalformedNeverPanics(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	good := buildChannelMembers(1, 5, channelMembers{tuned: []string{"alpha"}, listening: []string{"bravo"}})[0]
	for i := 0; i < len(good); i++ {
		if _, err := ParseChannelMembers(good[:i]); err == nil {
			t.Fatalf("cut at %d parsed", i)
		}
	}
	if _, err := ParseChannelMembers(append(bytes.Clone(good), 1, 2, 3)); err != nil {
		t.Fatal("bytes after the known fields must be ignored")
	}
	for i := 0; i < 50000; i++ {
		b := bytes.Clone(good)
		for j := 0; j < 1+rng.Intn(4); j++ {
			b[rng.Intn(len(b))] = byte(rng.Intn(256))
		}
		ParseChannelMembers(b)
		q := make([]byte, 1+rng.Intn(12))
		rng.Read(q)
		q[0] = PacketTypeChannelMembersRequest
		ParsePacket(q)
	}
}
