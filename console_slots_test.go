// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// slotConsole is a real console socket; everything it gets is queued.
type slotConsole struct {
	c    *websocket.Conn
	bin  chan []byte
	text chan map[string]interface{}
	gone chan struct{}
}

func openSlot(t *testing.T, srv *httptest.Server, session, origin string) *slotConsole {
	t.Helper()
	code, c := ceDial(t, srv, "/ws/dispatch", session, origin)
	if code != 101 {
		t.Fatalf("console from %q refused: %d", origin, code)
	}
	sc := &slotConsole{c: c, bin: make(chan []byte, 1000), text: make(chan map[string]interface{}, 1000), gone: make(chan struct{})}
	go func() {
		defer close(sc.gone)
		for {
			mt, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.BinaryMessage {
				sc.bin <- data
				continue
			}
			var m map[string]interface{}
			json.Unmarshal(data, &m)
			sc.text <- m
		}
	}()
	sc.wantText(t, "update")
	return sc
}

func (sc *slotConsole) send(t *testing.T, m map[string]interface{}) {
	t.Helper()
	if err := sc.c.WriteJSON(m); err != nil {
		t.Fatal(err)
	}
}

func (sc *slotConsole) wantText(t *testing.T, typ string) map[string]interface{} {
	t.Helper()
	for end := time.After(5 * time.Second); ; {
		select {
		case m := <-sc.text:
			if m["type"] == typ {
				return m
			}
		case <-end:
			t.Fatalf("no %q message", typ)
		}
	}
}

// wantBin: the next frame of this type.
func (sc *slotConsole) wantBin(t *testing.T, typ byte) []byte {
	t.Helper()
	for end := time.After(5 * time.Second); ; {
		select {
		case b := <-sc.bin:
			if b[0] == typ {
				return b
			}
		case <-end:
			t.Fatalf("no 0x%02x frame", typ)
		}
	}
}

func (sc *slotConsole) noBin(t *testing.T, typ byte) {
	t.Helper()
	for end := time.After(150 * time.Millisecond); ; {
		select {
		case b := <-sc.bin:
			if b[0] == typ {
				t.Fatalf("unexpected 0x%02x frame", typ)
			}
		case <-end:
			return
		}
	}
}

func (sc *slotConsole) open(t *testing.T) {
	t.Helper()
	select {
	case <-sc.gone:
		t.Fatal("the console was closed")
	case <-time.After(150 * time.Millisecond):
	}
}

func slotServer(t *testing.T, floor bool) (*Server, *httptest.Server) {
	t.Helper()
	s := newWebTestServer(t)
	s.networkTimeSeries = NewNetworkTimeSeries()
	s.config.ConsoleOrigins = []string{ceMap}
	s.ensureAgencyChannels("fire")
	if floor {
		s.floor = NewFloorController(s)
		s.agencies["fire"].FloorControl = true
		s.floorOn.Store("fire", floorModeBusy)
	}
	srv := httptest.NewServer(s.webHandler())
	t.Cleanup(srv.Close)
	return s, srv
}

func ptt(down bool) map[string]interface{} {
	return map[string]interface{}{"type": "ptt", "down": down}
}

// One embedded console and one Command page per account; the newest wins
// within each kind only.
func TestConsoleSlotsNewestWinsPerKind(t *testing.T) {
	s, srv := slotServer(t, false)
	own := openSlot(t, srv, "firedispatch", srv.URL) // our own page
	panel := openSlot(t, srv, "firedispatch", ceMap)
	own.open(t)

	s.mu.RLock()
	_, a := s.dispatchConns["fire:desk1"]
	_, b := s.dispatchConns[consoleConnKey("fire", "desk1", true)]
	n := len(s.dispatchConns)
	s.mu.RUnlock()
	if !a || !b || n != 2 {
		t.Fatalf("slots: own %v, embedded %v, %d in all", a, b, n)
	}
	consoles := 0
	for _, c := range s.GetClients("fire") {
		if c["console"] == true {
			consoles++
		}
	}
	if consoles != 1 {
		t.Fatalf("the operator is listed %d times", consoles)
	}

	panel2 := openSlot(t, srv, "firedispatch", ceMap)
	if m := panel.wantText(t, "closed"); m["reason"] != "superseded" {
		t.Fatalf("older panel: %v", m)
	}
	own.open(t)
	own2 := openSlot(t, srv, "firedispatch", "")
	if m := own.wantText(t, "closed"); m["reason"] != "superseded" {
		t.Fatalf("older page: %v", m)
	}
	panel2.open(t)

	// Tuning is each one's own.
	panel2.send(t, map[string]interface{}{"type": "channel", "channel": 5, "agency": "fire"})
	own2.send(t, map[string]interface{}{"type": "channel", "channel": 2, "agency": "fire"})
	waitFor(t, "separate channels", func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.clients["fire:desk1"].Channel == 2 && s.clients[consoleConnKey("fire", "desk1", true)].Channel == 5
	})

	// The session ends: both close.
	s.revokeWebSessions(s.webSessions["firedispatch"].adminKey, "")
	for _, sc := range []*slotConsole{own2, panel2} {
		if m := sc.wantText(t, "closed"); m["reason"] != "session" {
			t.Fatalf("revoked: %v", m)
		}
	}
}

// One of the two is on the air at a time, the newest press, and each gets
// its own floor answers.
func TestConsoleSlotsOneOnTheAir(t *testing.T) {
	s, srv := slotServer(t, true)
	own := openSlot(t, srv, "firedispatch", "")
	panel := openSlot(t, srv, "firedispatch", ceMap)
	other := openSlot(t, srv, "fireadmin", "")
	for _, sc := range []*slotConsole{own, panel, other} {
		sc.send(t, map[string]interface{}{"type": "channel", "channel": 0, "agency": "fire"})
	}
	audio := []byte{dispatchFrameAudioIn, 0xF8, 1, 2}

	own.send(t, ptt(true))
	own.wantBin(t, PacketTypeFloorGranted)
	own.c.WriteMessage(websocket.BinaryMessage, audio)
	other.wantBin(t, dispatchFrameAudioOut)
	panel.noBin(t, dispatchFrameAudioOut) // never its own operator
	panel.noBin(t, PacketTypeFloorGranted)

	panel.send(t, ptt(true))
	panel.wantBin(t, PacketTypeFloorGranted)
	if b := own.wantBin(t, PacketTypeFloorPreempted); !strings.Contains(string(b), otherConsoleText) {
		t.Fatalf("preempted by %q", b)
	}
	own.c.WriteMessage(websocket.BinaryMessage, audio)
	other.noBin(t, dispatchFrameAudioOut) // cut off
	panel.c.WriteMessage(websocket.BinaryMessage, audio)
	other.wantBin(t, dispatchFrameAudioOut)

	// The one cut off lets go, changes channel, and closes: the other keeps the floor.
	own.send(t, ptt(false))
	own.send(t, map[string]interface{}{"type": "channel", "channel": 0, "agency": "fire"})
	own.send(t, map[string]interface{}{"type": "direct", "user": ""})
	own.wantText(t, "direct")
	if !s.floor.HasFloor("fire:0", "desk1") {
		t.Fatal("the other console's release took the floor away")
	}
	own.c.Close()
	waitFor(t, "own console gone", func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.dispatchConns["fire:desk1"] == nil
	})
	if !s.floor.HasFloor("fire:0", "desk1") {
		t.Fatal("closing the other console took the floor away")
	}
	panel.send(t, ptt(false))
	waitFor(t, "floor released", func() bool { return !s.floor.HasFloor("fire:0", "desk1") })
	// Alone it still gets its answers.
	panel.send(t, ptt(true))
	panel.wantBin(t, PacketTypeFloorGranted)
}

// A super admin's embedded console gets the floor answers of the agency it
// talks in.
func TestConsoleSlotsSuperAdminFloorAnswer(t *testing.T) {
	_, srv := slotServer(t, true)
	own := openSlot(t, srv, "super", "")
	panel := openSlot(t, srv, "super", ceMap)
	panel.send(t, map[string]interface{}{"type": "channel", "channel": 4, "agency": "fire"})
	panel.send(t, ptt(true))
	panel.wantBin(t, PacketTypeFloorGranted)
	own.noBin(t, PacketTypeFloorGranted)
}

// A unit's direct reply goes to the console that talked to it last, to both
// when neither did.
func TestConsoleSlotsDirectReply(t *testing.T) {
	f, key, dc := directFixture(t)
	pkey := key + embeddedKeySuffix
	c := *f.s.clients[key]
	c.Addr, c.embedded = newDispatchAddr(), true
	pdc := &DispatchConn{Send: make(chan []byte, 256), Text: make(chan []byte, 256)}
	f.s.clients[pkey], f.s.dispatchConns[pkey] = &c, pdc

	reply := func() (own, panel int) {
		f.s.handleDirectAudioPacket(&DirectAudioPacket{Sender: "o1", Recipient: "Dispatch (desk)",
			AudioData: directReply("o1", "Dispatch (desk)", 0x01, []byte{0xF8, 9, 9})}, f.s.clients["own:o1"].Addr)
		return len(drain(dc)), len(drain(pdc))
	}
	if a, b := reply(); a != 1 || b != 1 {
		t.Fatalf("nobody talked: %d, %d", a, b)
	}
	f.s.consoleSetDirect(pkey, &pdc.tx, "own", "o1")
	if a, b := reply(); a != 0 || b != 1 {
		t.Fatalf("the panel picked it: %d, %d", a, b)
	}
	time.Sleep(time.Millisecond)
	f.s.consoleSetDirect(key, &dc.tx, "own", "o1")
	if a, b := reply(); a != 1 || b != 0 {
		t.Fatalf("then the Command page: %d, %d", a, b)
	}
}

// The console's name stays its own: a phone can't join under it while only
// an embedded console is open, and removing a record removes the right one.
func TestConsoleSlotsNameAndRecord(t *testing.T) {
	s := newWebTestServer(t)
	addConsole(t, s, "fire", "desk1")
	s.mu.Lock()
	defer s.mu.Unlock()
	emb := &Client{Username: "desk1", AgencyID: "fire", Addr: newDispatchAddr(), embedded: true}
	ekey := consoleConnKey("fire", "desk1", true)
	s.putClientLocked(ekey, emb)
	s.removeClient(emb)
	if s.clients["fire:desk1"] == nil || s.clients[ekey] != nil {
		t.Fatal("the wrong record was removed")
	}
	s.putClientLocked(ekey, emb)
	s.dropClientLocked("fire:desk1")
	if s.clientNamedLocked("fire", "desk1") != emb || !s.nameTakenLocked("fire", "desk1") {
		t.Fatal("the name counts as free")
	}
	phone := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 4000}
	s.authenticatedAddrs[phone.String()] = "fire"
	s.authAccounts[phone.String()] = "fire:u1"
	if !s.senderBlocked("desk1", phone) || s.senderClient("desk1", phone) != nil {
		t.Fatal("a phone may speak under the console's name")
	}
}
