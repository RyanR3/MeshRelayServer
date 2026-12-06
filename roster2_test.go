// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// r2Phone collects what a test client is sent and keeps a roster as the
// spec tells a client to.
type r2Phone struct {
	gen      uint32
	names    map[string]bool
	collect  map[int][]string
	colGen   uint32
	requests int
	fulls    int
	deltas   int
	digests  int
	old      int // 0x11 received
	hbRelays int // other units' heartbeats received
	self     string
}

func (p *r2Phone) take(t *testing.T, pkts [][]byte) {
	t.Helper()
	for _, pkt := range pkts {
		switch pkt[0] {
		case PacketTypeRoster:
			p.old++
		case PacketTypeHeartbeat:
			hb, err := ParseHeartbeatPacket(pkt[1:])
			if err == nil && hb.Username != p.self {
				p.hbRelays++
			}
		case PacketTypeRoster2:
			r, err := ParseRoster2(pkt)
			if err != nil {
				t.Fatalf("server sent a 0x47 a client must ignore: %x", pkt)
			}
			if len(pkt) > roster2MaxPacket {
				t.Fatalf("0x47 of %d bytes", len(pkt))
			}
			switch r.Kind {
			case roster2KindFull:
				p.fulls++
				if p.collect == nil || r.Gen != p.colGen {
					p.collect, p.colGen = map[int][]string{}, r.Gen
				}
				p.collect[r.PageIndex] = r.Names
				if len(p.collect) == r.PageCount {
					p.names = map[string]bool{}
					for _, ns := range p.collect {
						for _, n := range ns {
							p.names[n] = true
						}
					}
					p.gen, p.collect = r.Gen, nil
				}
			case roster2KindDelta:
				p.deltas++
				if p.names == nil || p.gen != r.BaseGen {
					p.requests++
					continue
				}
				for _, n := range r.Add {
					p.names[n] = true
				}
				for _, n := range r.Remove {
					delete(p.names, n)
				}
				p.gen = r.Gen
			case roster2KindDigest:
				p.digests++
				if p.gen != r.Gen || len(p.names) != r.Count {
					p.requests++
				}
			}
		}
	}
}

func (p *r2Phone) list() []string {
	var out []string
	for n := range p.names {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// captureSink records plaintext packets per address (servers without
// secure sessions send through testFloorSink).
type captureSink struct {
	mu   sync.Mutex
	sent map[string][][]byte
}

func (c *captureSink) add(a *net.UDPAddr, d []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sent == nil {
		c.sent = map[string][][]byte{}
	}
	c.sent[a.String()] = append(c.sent[a.String()], append([]byte(nil), d...))
}

func (c *captureSink) take(a *net.UDPAddr) [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.sent[a.String()]
	delete(c.sent, a.String())
	return out
}

func r2Addr(i int) *net.UDPAddr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 1, byte(i/250)), Port: 40000 + i}
}

// The whole flow on a real sign-in: the first flagged heartbeat brings a
// FULL; a v2 phone gets no 0x11 and no other unit's heartbeats; a join
// reaches it as a delta, at most one per second; a request is answered once
// per 5 s; an old phone keeps 0x11 and relayed heartbeats.
func TestRoster2SignInFlow(t *testing.T) {
	const roster2DeltaEvery = 200 * time.Millisecond

	s, sink := newSecTestServer(t)
	s.r2.deltaEvery = roster2DeltaEvery
	for _, u := range []string{"newbie", "oldie", "third", "fourth"} {
		addUser(s, "a1", u, u+"-password-123")
	}
	pn, po, p3, p4 := udp(7201), udp(7202), udp(7203), udp(7204)
	mustLogin(t, s, sink, pn, "newbie", "a1", "newbie-password-123")
	mustLogin(t, s, sink, po, "oldie", "a1", "oldie-password-123")
	join(s, pn, "newbie", 0)
	join(s, po, "oldie", 0)
	sink.take(pn)
	sink.take(po)

	nb := &r2Phone{self: "newbie"}
	ob := &r2Phone{self: "oldie"}
	hbNew := func() {
		// A real phone's heartbeats are 10 s apart, past the relay's
		// one-a-second limit per unit (T-B12).
		s.mu.Lock()
		if c := s.clients[userKey("a1", "newbie")]; c != nil {
			c.lastHBRelay = time.Time{}
		}
		s.mu.Unlock()
		s.handleHeartbeat(&HeartbeatPacket{Username: "newbie", Flags: HeartbeatFlagRoster2 | HeartbeatFlagEmergencyChannel}, pn)
	}
	hbNew()
	nb.take(t, sink.take(pn))
	// The first FULL carries what a 0x11 sent now would: everyone online,
	// the phone itself included, even inside the delta window.
	if nb.fulls != 1 || strings.Join(nb.list(), ",") != "newbie,oldie" {
		t.Fatalf("first FULL: fulls %d roster %v", nb.fulls, nb.list())
	}
	// When the window ends, nothing more is owed to it (no delta, no request).
	time.Sleep(2 * roster2DeltaEvery)
	nb.take(t, sink.take(pn))
	if nb.deltas != 0 {
		t.Fatalf("%d deltas after a FULL of the current state", nb.deltas)
	}
	if nb.fulls != 1 || nb.requests != 0 || strings.Join(nb.list(), ",") != "newbie,oldie" {
		t.Fatalf("first flagged heartbeat: fulls %d roster %v", nb.fulls, nb.list())
	}
	// The old phone's heartbeat is not relayed to the v2 phone; the v2
	// phone's is still relayed to the old one.
	s.handleHeartbeat(&HeartbeatPacket{Username: "oldie", Flags: HeartbeatFlagEmergencyChannel}, po)
	hbNew()
	nb.take(t, sink.take(pn))
	ob.take(t, sink.take(po))
	if nb.hbRelays != 0 || ob.hbRelays != 2 {
		t.Fatalf("relayed heartbeats: v2 got %d (want 0), old got %d (want 2: both of its heartbeats)", nb.hbRelays, ob.hbRelays)
	}
	if nb.fulls != 1 {
		t.Fatal("a second flagged heartbeat sent another FULL")
	}

	// Two joins inside the delta window: one delta now, one coalesced later.
	time.Sleep(roster2DeltaEvery)
	mustLogin(t, s, sink, p3, "third", "a1", "third-password-123")
	join(s, p3, "third", 1)
	mustLogin(t, s, sink, p4, "fourth", "a1", "fourth-password-123")
	join(s, p4, "fourth", 1)
	nb.take(t, sink.take(pn))
	ob.take(t, sink.take(po))
	if nb.deltas != 1 || nb.old != 0 {
		t.Fatalf("after two joins at once: %d deltas (want 1 now), %d old rosters", nb.deltas, nb.old)
	}
	if ob.old != 2 {
		t.Fatalf("old phone: %d 0x11 (want one per join)", ob.old)
	}
	time.Sleep(3 * roster2DeltaEvery)
	nb.take(t, sink.take(pn))
	if nb.deltas != 2 || nb.requests != 0 || strings.Join(nb.list(), ",") != "fourth,newbie,oldie,third" {
		t.Fatalf("coalesced delta: deltas %d requests %d roster %v", nb.deltas, nb.requests, nb.list())
	}

	// Requests: the first inside the window waits for its end, the rest are
	// merged into that one answer.
	req := SerializeRoster2Request(nb.gen)
	deliver(s, sink, pn, req)
	deliver(s, sink, pn, req)
	deliver(s, sink, pn, req)
	nb.take(t, sink.take(pn))
	full := nb.fulls
	if full != 1 {
		t.Fatalf("request answered inside the 5 s window (fulls %d)", full)
	}
	time.Sleep(roster2RequestWindow + 300*time.Millisecond)
	nb.take(t, sink.take(pn))
	if nb.fulls != 2 {
		t.Fatalf("requests inside the window: %d FULLs at its end (want exactly 1)", nb.fulls-1)
	}
	deliver(s, sink, pn, []byte{PacketTypeRoster2Request, 2, 0, 0, 0, 0})
	time.Sleep(roster2RequestWindow + 300*time.Millisecond)
	nb.take(t, sink.take(pn))
	if nb.fulls != 2 {
		t.Fatal("a request of another version was answered")
	}

	// Digest: matches, so no request.
	s.mu.Lock()
	for _, c := range s.clients {
		c.r2.lastDigest = time.Time{}
	}
	s.mu.Unlock()
	s.roster2Digests(time.Now())
	nb.take(t, sink.take(pn))
	if nb.digests != 1 || nb.requests != 0 {
		t.Fatalf("digest: %d digests, %d requests", nb.digests, nb.requests)
	}
	// A new sign-in clears v2 until the next flagged heartbeat, which
	// brings a FULL again.
	mustLogin(t, s, sink, pn, "newbie", "a1", "newbie-password-123")
	join(s, pn, "newbie", 0)
	sink.take(pn)
	before := nb.fulls
	hbNew()
	nb.take(t, sink.take(pn))
	if nb.fulls != before+1 {
		t.Fatal("no FULL after a new sign-in's first flagged heartbeat")
	}
}

// A view's changes reach v2 clients in order and the client's roster always
// ends equal to the server's, through joins, leaves, pages and coalescing.
func TestRoster2ConvergesUnderChurn(t *testing.T) {
	const roster2DeltaEvery = 30 * time.Millisecond
	s := linkedServer(t)
	s.r2.deltaEvery = roster2DeltaEvery
	cap := &captureSink{}
	s.testFloorSink = cap.add
	watcher := r2Addr(0)
	s.clients[userKey("a1", "watch")] = &Client{Username: "watch", AgencyID: "a1", Addr: watcher, Roster2: true}
	ph := &r2Phone{self: "watch"}
	var late []*r2Phone
	var lateAddr []*net.UDPAddr
	s.roster2SendFull(s.clients[userKey("a1", "watch")])
	for round := 0; round < 40; round++ {
		for i := 1; i <= 25; i++ {
			k := userKey("a1", fmt.Sprintf("unit-with-a-long-callsign-%04d", round*25+i))
			s.mu.Lock()
			if round%3 == 2 && i%2 == 0 {
				delete(s.clients, userKey("a1", fmt.Sprintf("unit-with-a-long-callsign-%04d", (round-1)*25+i)))
			}
			s.clients[k] = &Client{Username: strings.TrimPrefix(k, "a1:"), AgencyID: "a1", Addr: r2Addr(round*25 + i)}
			s.mu.Unlock()
		}
		// a partner's unit too (labelled)
		s.mu.Lock()
		s.clients[userKey("a2", fmt.Sprintf("medic%d", round))] = &Client{Username: fmt.Sprintf("medic%d", round), AgencyID: "a2", Addr: r2Addr(5000 + round)}
		s.mu.Unlock()
		s.broadcastRoster("a1")
		ph.take(t, cap.take(watcher))
		if round%7 == 3 {
			// Late phones get a FULL of a state not yet published; the
			// next publish must bring them on without a request.
			la := r2Addr(9000 + round)
			lc := &Client{Username: fmt.Sprintf("late%d", round), AgencyID: "a1", Addr: la, Roster2: true}
			s.mu.Lock()
			s.clients[userKey("a1", lc.Username)] = lc
			s.mu.Unlock()
			lp := &r2Phone{self: lc.Username}
			s.roster2SendFull(lc)
			late = append(late, lp)
			lateAddr = append(lateAddr, la)
		}
		for i, lp := range late {
			lp.take(t, cap.take(lateAddr[i]))
		}
		if round%10 == 0 {
			time.Sleep(2 * roster2DeltaEvery)
		}
	}
	s.roster2Refresh("a1")
	s.mu.RLock()
	want, _ := s.rosterNamesLocked("a1")
	s.mu.RUnlock()
	sort.Strings(want)
	// A backlog bigger than one delta goes out a delta per window.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		time.Sleep(roster2DeltaEvery)
		ph.take(t, cap.take(watcher))
		for i, lp := range late {
			lp.take(t, cap.take(lateAddr[i]))
		}
		if strings.Join(ph.list(), "\n") == strings.Join(want, "\n") {
			break
		}
	}
	time.Sleep(3 * roster2DeltaEvery)
	for i, lp := range late {
		lp.take(t, cap.take(lateAddr[i]))
	}
	if ph.requests != 0 {
		t.Fatalf("client had to ask %d times", ph.requests)
	}
	if strings.Join(ph.list(), "\n") != strings.Join(want, "\n") {
		t.Fatalf("client roster (%d) != server (%d)", len(ph.list()), len(want))
	}
	if ph.fulls != 1 {
		t.Fatalf("%d FULL packets: a change too big for one delta must go as several deltas, not as the list to everyone", ph.fulls)
	}
	for i, lp := range late {
		if lp.requests != 0 || strings.Join(lp.list(), "\n") != strings.Join(want, "\n") {
			t.Fatalf("late phone %d: %d requests, roster %d of %d", i, lp.requests, len(lp.list()), len(want))
		}
	}
	if !ph.names["medic5 (a2)"] {
		t.Fatal("partner unit not labelled in the view")
	}
}

// Old clients: a list too long for one datagram is cut, not failed; the
// cut is logged once.
func TestOldRosterTruncatedNotFailed(t *testing.T) {
	s := linkedServer(t)
	cap := &captureSink{}
	s.testFloorSink = cap.add
	n := maxDatagramPayload/12 + 50 // 10-byte names: more than one datagram
	for i := 0; i < n; i++ {
		s.clients[userKey("a3", fmt.Sprintf("u%09d", i))] = &Client{Username: fmt.Sprintf("u%09d", i), AgencyID: "a3", Addr: r2Addr(i)}
	}
	s.broadcastRoster("a3")
	got := cap.take(r2Addr(7))
	if len(got) != 1 {
		t.Fatalf("%d packets", len(got))
	}
	if len(got[0])+secOverhead > maxDatagramPayload {
		t.Fatalf("0x11 of %d bytes cannot be sent", len(got[0]))
	}
	shown := int(got[0][1])<<8 | int(got[0][2])
	if shown >= n || shown < n/2 {
		t.Fatalf("shows %d of %d", shown, n)
	}
	// A small one is unchanged: whole list, exact old format.
	s2 := linkedServer(t)
	cap2 := &captureSink{}
	s2.testFloorSink = cap2.add
	s2.clients[userKey("a3", "b")] = &Client{Username: "b", AgencyID: "a3", Addr: r2Addr(1)}
	s2.clients[userKey("a3", "a")] = &Client{Username: "a", AgencyID: "a3", Addr: r2Addr(2)}
	s2.broadcastRoster("a3")
	if p := cap2.take(r2Addr(1)); len(p) != 1 || string(p[0]) != string(SerializeRosterPacket([]string{"a", "b"})) {
		t.Fatalf("small roster changed: %x", p)
	}
}

// Every page and delta fits in 1100 bytes, and pages hold every name once.
func TestRoster2PagesBounded(t *testing.T) {
	var names []string
	for i := 0; i < 3000; i++ {
		names = append(names, fmt.Sprintf("callsign-%05d (A Partner Agency Name)", i))
	}
	pages := roster2FullPages(9, names)
	seen := 0
	for i, p := range pages {
		r, err := ParseRoster2(p)
		if err != nil || len(p) > roster2MaxPacket || r.PageIndex != i || r.PageCount != len(pages) || r.Gen != 9 {
			t.Fatalf("page %d: %d bytes %+v %v", i, len(p), r, err)
		}
		seen += len(r.Names)
	}
	if seen != len(names) {
		t.Fatalf("%d of %d names in pages", seen, len(names))
	}
	if roster2Delta(2, 1, names[:100], nil) != nil {
		t.Fatal("an oversize delta was built")
	}
}

// Old clients: a burst of joins sends the 0x11 once at once and once when
// the second ends, not once per join; the last one lists everyone.
func TestOldRosterBurstsCoalesced(t *testing.T) {
	s := linkedServer(t)
	s.r2.deltaEvery = 100 * time.Millisecond
	cap := &captureSink{}
	s.testFloorSink = cap.add
	watcher := r2Addr(1)
	s.mu.Lock()
	s.clients[userKey("a3", "watch")] = &Client{Username: "watch", AgencyID: "a3", Addr: watcher}
	s.mu.Unlock()
	for i := 0; i < 50; i++ {
		s.mu.Lock()
		s.clients[userKey("a3", fmt.Sprintf("u%02d", i))] = &Client{Username: fmt.Sprintf("u%02d", i), AgencyID: "a3", Addr: r2Addr(100 + i)}
		s.mu.Unlock()
		s.broadcastRoster("a3")
	}
	time.Sleep(300 * time.Millisecond)
	got := cap.take(watcher)
	n := 0
	var last []byte
	for _, p := range got {
		if p[0] == PacketTypeRoster {
			n++
			last = p
		}
	}
	if n != 2 {
		t.Fatalf("%d rosters for 50 joins in one window (want 2)", n)
	}
	if cnt := int(last[1])<<8 | int(last[2]); cnt != 51 {
		t.Fatalf("last roster lists %d of 51", cnt)
	}
}

// T-B12: two sessions of one login sending heartbeats for one callsign as
// fast as they can are relayed to a colleague at most once a second; each
// sender still gets its own echo.
func TestTB12HeartbeatRelayPerUnitLimited(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	addUser(s, "a1", "mate", "pw-mate-123")
	a, b, m := udp(30264), udp(30265), udp(30266)
	mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
	join(s, a, "Engine4", 1)
	mustLogin(t, s, sink, b, "crew", "a1", "pw-crew-123")
	mustLogin(t, s, sink, m, "mate", "a1", "pw-mate-123")
	join(s, m, "mate", 1)
	sink.reset()
	for i := 0; i < 500; i++ {
		s.handleHeartbeat(&HeartbeatPacket{Username: "Engine4"}, a)
		s.handleHeartbeat(&HeartbeatPacket{Username: "Engine4"}, b)
	}
	if n := sink.countType(m, PacketTypeHeartbeat); n > 3 {
		t.Fatalf("the colleague was sent %d copies of one unit's heartbeats in an instant", n)
	}
	if sink.countType(a, PacketTypeHeartbeat)+sink.countType(b, PacketTypeHeartbeat) < 500 {
		t.Fatal("the senders did not get their echoes")
	}
}
