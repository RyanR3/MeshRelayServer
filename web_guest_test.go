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
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// guestEnv: a dashboard server (newWebTestServer) behind a real HTTP
// listener on loopback, with what the server sends to phones captured.
type guestEnv struct {
	s     *Server
	srv   *httptest.Server
	mu    sync.Mutex
	got   map[string][][]byte // phone address -> packets
	ports int
}

func newGuestEnv(t *testing.T) *guestEnv {
	t.Helper()
	t.Chdir(t.TempDir()) // guest_events.json is written to the working directory
	s := newWebTestServer(t)
	s.floor = NewFloorController(s)
	s.groupMgr = NewGroupManager(s)
	for id := range s.agencies {
		s.ensureAgencyChannels(id)
	}
	e := &guestEnv{s: s, got: map[string][][]byte{}, ports: 41000}
	// Phones have no secure session here: capture what they are sent.
	// Consoles and web guests get theirs over their sockets, as in sendRaw.
	s.testFloorSink = func(a *net.UDPAddr, data []byte) {
		if deliverToWebGuest(data, a) || deliverToDispatch(data, a) {
			return
		}
		e.mu.Lock()
		e.got[a.String()] = append(e.got[a.String()], append([]byte(nil), data...))
		e.mu.Unlock()
	}
	e.srv = httptest.NewServer(s.webHandler())
	t.Cleanup(e.srv.Close)
	return e
}

// phone puts a signed-in phone unit of agency on channel ch.
func (e *guestEnv) phone(agency, name string, ch int) *net.UDPAddr {
	s := e.s
	e.ports++
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: e.ports}
	key := userKey(agency, name)
	s.mu.Lock()
	if s.users[key] == nil {
		s.users[key] = &UserAccount{Username: name, AgencyID: agency, Role: "user"}
	}
	c := &Client{Username: name, AgencyID: agency, Account: key, Addr: addr, Channel: ch, LastHeartbeat: time.Now()}
	s.putClientLocked(key, c)
	if s.channels[channelKey(agency, ch)] == nil {
		s.channels[channelKey(agency, ch)] = &Channel{ID: ch, Clients: map[string]*Client{}}
	}
	s.channels[channelKey(agency, ch)].Clients[key] = c
	s.recordAuthLocked(addr.String(), agency, key, credPassword)
	s.mu.Unlock()
	return addr
}

func (e *guestEnv) sent(addr *net.UDPAddr) [][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([][]byte(nil), e.got[addr.String()]...)
}

// audioFrom: the Opus audio packets addr was sent, by sender.
func (e *guestEnv) audioFrom(addr *net.UDPAddr, sender string) int {
	n := 0
	for _, p := range e.sent(addr) {
		if p[0] != PacketTypeAudioOpus {
			continue
		}
		if pk, err := ParseAudioPacket(p[1:]); err == nil && pk.Username == sender {
			n++
		}
	}
	return n
}

// incident creates an incident event as token (a dashboard session).
func (e *guestEnv) incident(t *testing.T, session, body string) (id, tok string) {
	t.Helper()
	rec := doReq(e.s.webHandler(), "POST", "/api/guest-events", session, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("create incident event: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		ID       string `json:"id"`
		WebToken string `json:"web_token"`
		Token    string `json:"token"`
		Type     string `json:"type"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Type != GuestEventTypeIncident || len(out.WebToken) < 40 || out.Token != "" {
		t.Fatalf("incident answer %s", rec.Body.String())
	}
	return out.ID, out.WebToken
}

type guestWS struct {
	t *testing.T
	c *websocket.Conn
}

// dialGuest opens /ws/guest and sends the join; joined reports whether the
// server answered "joined", msg its message (the "joined" or "error").
func (e *guestEnv) dialGuest(t *testing.T, tok, name string) (g *guestWS, msg map[string]interface{}, joined bool) {
	t.Helper()
	url := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/ws/guest"
	c, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		return nil, map[string]interface{}{"type": "http", "code": code}, false
	}
	t.Cleanup(func() { c.Close() })
	g = &guestWS{t: t, c: c}
	c.WriteJSON(map[string]string{"type": "join", "token": tok, "name": name})
	m := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "joined" || m["type"] == "error" })
	return g, m, m != nil && m["type"] == "joined"
}

// next reads frames until want accepts one (true) or 3 s pass (false).
func (g *guestWS) next(want func(mt int, data []byte) bool) bool {
	g.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		mt, data, err := g.c.ReadMessage()
		if err != nil {
			return false
		}
		if want(mt, data) {
			return true
		}
	}
}

func (g *guestWS) nextJSON(want func(map[string]interface{}) bool) map[string]interface{} {
	var got map[string]interface{}
	g.next(func(mt int, data []byte) bool {
		if mt != websocket.TextMessage {
			return false
		}
		var m map[string]interface{}
		if json.Unmarshal(data, &m) != nil || !want(m) {
			return false
		}
		got = m
		return true
	})
	return got
}

// nextFloor waits for a floor packet of type typ.
func (g *guestWS) nextFloor(typ byte) []byte {
	var got []byte
	g.next(func(mt int, data []byte) bool {
		if mt == websocket.BinaryMessage && len(data) > 0 && data[0] == typ {
			got = data
			return true
		}
		return false
	})
	return got
}

func (g *guestWS) send(m map[string]interface{}) { g.c.WriteJSON(m) }
func (g *guestWS) audio(opus []byte) {
	g.c.WriteMessage(websocket.BinaryMessage, append([]byte{dispatchFrameAudioIn}, opus...))
}

// guestConn: the server's side of the guest called name in agency.
func (e *guestEnv) guestConn(agency, name string) *webGuestConn {
	e.s.mu.RLock()
	defer e.s.mu.RUnlock()
	return e.s.webGuests[userKey(agency, name+webGuestSuffix)]
}

// waitFor polls cond for up to 3 s.
func guestWaitFor(cond func() bool) bool {
	for i := 0; i < 150; i++ {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cond()
}

// decodeA0: channel, sender and Opus of a 0xA0 frame.
func decodeA0(f []byte) (int, string, []byte) {
	r := bytes.NewReader(f[1:])
	var ch uint32
	binary.Read(r, binary.BigEndian, &ch)
	sender, _ := getStr(r)
	getStr(r)
	rest := make([]byte, r.Len())
	r.Read(rest)
	return int(ch), sender, rest
}

// ---------------------------------------------------------------------------

// The incident token works on /ws/guest only: it is never an enrolment
// token, a phone password or a dashboard password, and an event loaded
// from the file does not make it one.
func TestIncidentTokenIsWebOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "alice", "alice-password")
	ev, err := s.CreateIncidentEvent("Flood", "a1", "a1", []int{0, 1}, nil, "chief")
	if err != nil {
		t.Fatal(err)
	}
	tok := ev.WebToken
	if ev.Token != "" || ev.Username != "" || ev.OwnsAgency || ev.MutualAidLinkID != "" {
		t.Fatalf("an incident event got app-event credentials: %+v", ev)
	}
	if _, ok := s.enrollmentTokens[tok]; ok || len(s.enrollmentTokens) != 0 {
		t.Fatal("the web token was registered as an enrolment token")
	}
	for i, name := range []string{"alice", "guest", "Flood"} {
		if login(t, s, sink, udp(7001+i), name, "a1", tok) {
			t.Fatalf("phone sign-in as %q with the web token succeeded", name)
		}
	}
	mustLogin(t, s, sink, udp(7010), "alice", "a1", "alice-password")

	// Reloaded from guest_events.json: still not an enrolment token.
	s2, _ := newSecTestServer(t)
	s2.loadGuestEvents()
	if got := s2.guestEvents[ev.ID]; got == nil || got.WebToken != tok || got.Type != GuestEventTypeIncident {
		t.Fatalf("incident event not reloaded: %+v", got)
	}
	if len(s2.enrollmentTokens) != 0 {
		t.Fatal("loading the incident event registered an enrolment token")
	}

	// Nor a dashboard password.
	e := newGuestEnv(t)
	_, wtok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0]}`)
	for _, u := range []string{"chief", "desk1", "root"} {
		rec := doReq(e.s.webHandler(), "POST", "/api/login", "", `{"username":"`+u+`","password":"`+wtok+`","agency_id":"fire"}`)
		if rec.Code == http.StatusOK {
			t.Fatalf("dashboard login as %s with the web token: %d %s", u, rec.Code, rec.Body.String())
		}
	}
}

// A wrong, expired or deleted event's token is refused; repeated wrong
// tokens lock the address out.
func TestWebGuestRefusesBadTokens(t *testing.T) {
	e := newGuestEnv(t)
	id, tok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0]}`)
	if _, m, ok := e.dialGuest(t, strings.Repeat("A", 43), "Pat"); ok || m["type"] != "error" {
		t.Fatalf("wrong token: %v", m)
	}
	if _, m, ok := e.dialGuest(t, tok, "Pat"); !ok {
		t.Fatalf("good token refused: %v", m)
	}

	past := time.Now().Add(-time.Minute)
	e.s.mu.Lock()
	e.s.guestEvents[id].ExpiresAt = &past
	e.s.mu.Unlock()
	if _, m, ok := e.dialGuest(t, tok, "Sam"); ok {
		t.Fatalf("expired event's token accepted: %v", m)
	}

	id2, tok2 := e.incident(t, "fireadmin", `{"name":"Fire 2","type":"incident","channels":[1]}`)
	if rec := doReq(e.s.webHandler(), "DELETE", "/api/guest-events/"+id2, "fireadmin", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if _, m, ok := e.dialGuest(t, tok2, "Sam"); ok {
		t.Fatalf("deleted event's token accepted: %v", m)
	}

	// Ten wrong tokens in a row lock the address out (the good join above
	// cleared the first; expired and deleted count): eight more.
	for i := 0; i < 8; i++ {
		e.dialGuest(t, strings.Repeat("B", 43), "Pat")
	}
	if _, m, _ := e.dialGuest(t, tok2, "Pat"); m["type"] != "http" || m["code"] != http.StatusTooManyRequests {
		t.Fatalf("after ten wrong tokens: %v", m)
	}
}

// The event offers only the agency's own channels, never EMERGENCY; a
// guest can neither tune nor talk anywhere else, whatever it sends.
func TestWebGuestChannelEnforcement(t *testing.T) {
	e := newGuestEnv(t)
	for _, bad := range []string{`[99]`, `[60]`, `[0,7000]`, `[]`} {
		rec := doReq(e.s.webHandler(), "POST", "/api/guest-events", "fireadmin", `{"name":"X","type":"incident","channels":`+bad+`}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("channels %s: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	_, tok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0,1]}`)
	p2 := e.phone("fire", "alice", 2)
	p99 := e.phone("fire", "bob", EmergencyChannel)

	g, m, ok := e.dialGuest(t, tok, "Pat")
	if !ok {
		t.Fatalf("join: %v", m)
	}
	if m["channel"].(float64) != 0 || len(m["channels"].([]interface{})) != 2 {
		t.Fatalf("joined: %v", m)
	}
	for _, ch := range []int{2, EmergencyChannel, -1} {
		g.send(map[string]interface{}{"type": "channel", "channel": ch})
		if r := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "refused" || m["type"] == "tuned" }); r == nil || r["type"] != "refused" {
			t.Fatalf("tune to %d: %v", ch, r)
		}
	}
	g.send(map[string]interface{}{"type": "channel", "channel": 1})
	if r := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "tuned" }); r == nil || r["channel"].(float64) != 1 {
		t.Fatalf("tune to 1: %v", r)
	}

	// Its state forced onto a channel outside the list: PTT refused, and
	// no frame reaches that channel.
	gc := e.guestConn("fire", "Pat")
	for _, ch := range []int{2, EmergencyChannel} {
		gc.channel.Store(int64(ch))
		g.send(map[string]interface{}{"type": "ptt", "down": true})
		if g.nextFloor(PacketTypeFloorDenied) == nil {
			t.Fatalf("PTT on %d was not refused", ch)
		}
		gc.mu.Lock()
		gc.keyed = true
		gc.mu.Unlock()
		e.s.mu.Lock()
		e.s.clients[gc.key].Channel = ch
		e.s.mu.Unlock()
		g.audio([]byte{0xF8, 1, 2})
		time.Sleep(100 * time.Millisecond)
		g.send(map[string]interface{}{"type": "ptt", "down": false})
	}
	if e.audioFrom(p2, "Pat (Guest)") != 0 || e.audioFrom(p99, "Pat (Guest)") != 0 {
		t.Fatal("a web guest's audio reached a channel outside its event")
	}
}

// Guest audio reaches a phone and a console on its channel, through the
// phones' path; a phone's audio reaches the guest.
func TestWebGuestAudioBothWays(t *testing.T) {
	e := newGuestEnv(t)
	_, tok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0]}`)
	alice := e.phone("fire", "alice", 0)
	other := e.phone("ems", "carol", 0) // another agency's channel 0

	url := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/ws/dispatch"
	console, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Cookie": {"session=firedispatch"}})
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	cw := &guestWS{t: t, c: console}

	g, m, ok := e.dialGuest(t, tok, "Pat")
	if !ok {
		t.Fatalf("join: %v", m)
	}
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	if g.nextFloor(PacketTypeFloorGranted) == nil {
		t.Fatal("open channel: no grant")
	}
	opus := []byte{0xF8, 0xAA, 0xBB}
	g.audio(opus)
	if !guestWaitFor(func() bool { return e.audioFrom(alice, "Pat (Guest)") == 1 }) {
		t.Fatal("the phone on the guest's channel did not get its audio")
	}
	if e.audioFrom(other, "Pat (Guest)") != 0 {
		t.Fatal("another agency's phone got the guest's audio")
	}
	if !cw.next(func(mt int, data []byte) bool {
		if mt != websocket.BinaryMessage || data[0] != dispatchFrameAudioOut {
			return false
		}
		ch, sender, got := decodeA0(data)
		return ch == 0 && sender == "Pat (Guest)" && bytes.Equal(got, opus)
	}) {
		t.Fatal("the console did not hear the guest")
	}
	g.send(map[string]interface{}{"type": "ptt", "down": false})

	// Unkeyed: nothing more is relayed.
	time.Sleep(100 * time.Millisecond)
	g.audio(opus)
	time.Sleep(100 * time.Millisecond)
	if e.audioFrom(alice, "Pat (Guest)") != 1 {
		t.Fatal("unkeyed guest audio was relayed")
	}

	// The phone talks: the guest hears it as a 0xA0 frame.
	e.s.handleAudioPacket(&AudioPacket{Username: "alice", AudioData: []byte{0xF8, 7, 7}, Codec: CodecOpus}, alice)
	if !g.next(func(mt int, data []byte) bool {
		if mt != websocket.BinaryMessage || data[0] != dispatchFrameAudioOut {
			return false
		}
		ch, sender, got := decodeA0(data)
		return ch == 0 && sender == "alice" && bytes.Equal(got, []byte{0xF8, 7, 7})
	}) {
		t.Fatal("the guest did not hear the phone")
	}

	// It is listed as a guest unit, and counted on its channel.
	found := false
	for _, c := range e.s.GetClients("fire") {
		if c["username"] == "Pat (Guest)" && c["guest"] == true && c["direct"] == nil {
			found = true
		}
	}
	if !found {
		t.Fatal("the web guest is not listed as a guest")
	}
}

// With floor control on, a guest asks for the floor like any talker: a
// phone holding it keeps it and the guest's frames are not relayed.
func TestWebGuestUsesFloorControl(t *testing.T) {
	e := newGuestEnv(t)
	e.s.agencies["fire"].FloorControl = true
	e.s.floorOn.Store("fire", floorModeBusy)
	_, tok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0]}`)
	alice := e.phone("fire", "alice", 0)
	e.phone("fire", "bob", 0)
	e.s.floor.Request("fire:0", req(0, "bob"), PriorityResponder)

	g, m, ok := e.dialGuest(t, tok, "Pat")
	if !ok {
		t.Fatalf("join: %v", m)
	}
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	time.Sleep(150 * time.Millisecond)
	if e.s.floor.HasFloor("fire:0", "Pat (Guest)") {
		t.Fatal("the guest took a floor a responder holds")
	}
	g.audio([]byte{0xF8, 1})
	time.Sleep(100 * time.Millisecond)
	if e.audioFrom(alice, "Pat (Guest)") != 0 {
		t.Fatal("audio of a guest without the floor was relayed")
	}
	g.send(map[string]interface{}{"type": "ptt", "down": false})
	e.s.floor.Release("fire:0", 0, "bob")
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	if !guestWaitFor(func() bool { return e.s.floor.HasFloor("fire:0", "Pat (Guest)") }) {
		t.Fatal("the guest did not get a free floor")
	}
	g.audio([]byte{0xF8, 2})
	if !guestWaitFor(func() bool { return e.audioFrom(alice, "Pat (Guest)") == 1 }) {
		t.Fatal("the floor holder's audio was not relayed")
	}
}

// On an LMR bridge channel a web guest transmits only when the bridge
// allows guests (bridge_tx.go), refused up front and per frame.
func TestWebGuestFollowsBridgeGuestRule(t *testing.T) {
	e := newGuestEnv(t)
	s := e.s
	bridge := &LMRBridge{ID: "b1", Name: "Radio", Username: "gw", OwnerAgencyID: "fire", Agencies: []string{"fire"}, Channel: 100, Enabled: true}
	s.mu.Lock()
	s.lmrBridges["b1"] = bridge
	s.channels["fire:100"] = &Channel{ID: 100, Clients: map[string]*Client{}}
	s.mu.Unlock()
	gw := e.phone("fire", "gw", 100)
	_, tok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[100]}`)

	g, m, ok := e.dialGuest(t, tok, "Pat")
	if !ok || m["channel"].(float64) != 100 {
		t.Fatalf("join: %v", m)
	}
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	d := g.nextFloor(PacketTypeFloorDenied)
	if d == nil || !bytes.Contains(d, []byte("Guests can't transmit")) {
		t.Fatalf("PTT on a bridge without guests: %v", d)
	}
	// Keyed anyway (a page that ignores the refusal): its frames are dropped.
	gc := e.guestConn("fire", "Pat")
	gc.mu.Lock()
	gc.keyed = true
	gc.mu.Unlock()
	g.audio([]byte{0xF8, 1})
	time.Sleep(150 * time.Millisecond)
	if e.audioFrom(gw, "Pat (Guest)") != 0 {
		t.Fatal("a web guest keyed a radio whose bridge does not allow guests")
	}
	g.send(map[string]interface{}{"type": "ptt", "down": false})

	s.mu.Lock()
	bridge.AllowGuests = true
	s.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	if g.nextFloor(PacketTypeFloorGranted) == nil {
		t.Fatal("PTT refused on a bridge that allows guests")
	}
	g.audio([]byte{0xF8, 2})
	if !guestWaitFor(func() bool { return e.audioFrom(gw, "Pat (Guest)") == 1 }) {
		t.Fatal("the guest's audio did not reach the radio once guests were allowed")
	}
}

// Deleting or expiring the event drops every connected guest at once.
func TestWebGuestsDroppedWhenEventEnds(t *testing.T) {
	e := newGuestEnv(t)
	id, tok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0]}`)
	alice := e.phone("fire", "alice", 0)
	g1, _, ok1 := e.dialGuest(t, tok, "Pat")
	g2, _, ok2 := e.dialGuest(t, tok, "Sam")
	if !ok1 || !ok2 {
		t.Fatal("join")
	}
	if rec := doReq(e.s.webHandler(), "DELETE", "/api/guest-events/"+id, "fireadmin", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	for _, g := range []*guestWS{g1, g2} {
		if m := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "closed" }); m == nil || m["reason"] != "ended" {
			t.Fatalf("guest not told the event ended: %v", m)
		}
	}
	e.s.mu.RLock()
	n, left := len(e.s.webGuests), e.s.clients[userKey("fire", "Pat (Guest)")]
	_, aliceOK := e.s.clients[userKey("fire", "alice")]
	e.s.mu.RUnlock()
	if n != 0 || left != nil || !aliceOK {
		t.Fatalf("after delete: %d guests, record %v, agency phone kept %v", n, left, aliceOK)
	}
	_ = alice

	id2, tok2 := e.incident(t, "fireadmin", `{"name":"Fire 2","type":"incident","channels":[0]}`)
	g3, _, ok := e.dialGuest(t, tok2, "Lee")
	if !ok {
		t.Fatal("join")
	}
	past := time.Now().Add(-time.Second)
	e.s.mu.Lock()
	e.s.guestEvents[id2].ExpiresAt = &past
	e.s.mu.Unlock()
	e.s.cleanupExpiredTokens()
	if m := g3.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "closed" }); m == nil || m["reason"] != "ended" {
		t.Fatalf("guest not dropped at expiry: %v", m)
	}
	if !guestWaitFor(func() bool {
		e.s.mu.RLock()
		defer e.s.mu.RUnlock()
		return e.s.clients[userKey("fire", "Lee (Guest)")] == nil
	}) {
		t.Fatal("expired event's guest record left behind")
	}
}

// At most webGuestMaxPerEvent guests per event, and the per-address rule of
// app guest events.
func TestWebGuestCaps(t *testing.T) {
	e := newGuestEnv(t)
	id, tok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0]}`)
	e.s.config.MaxGuestEventSessionsPerAddress = 2
	if _, _, ok := e.dialGuest(t, tok, "One"); !ok {
		t.Fatal("first")
	}
	if _, _, ok := e.dialGuest(t, tok, "Two"); !ok {
		t.Fatal("second")
	}
	if _, m, ok := e.dialGuest(t, tok, "Three"); ok || !strings.Contains(m["reason"].(string), "your network") {
		t.Fatalf("third from one address: %v", m)
	}

	// Per event: other guests (from elsewhere) fill it.
	e.s.config.MaxGuestEventSessionsPerAddress = 1000
	e.s.mu.Lock()
	for i := 0; i < webGuestMaxPerEvent-2; i++ {
		k := "filler" + itoa(i)
		e.s.webGuests[k] = &webGuestConn{event: id, key: k, addrKey: "198.51.100." + itoa(i%250)}
	}
	e.s.mu.Unlock()
	if _, m, ok := e.dialGuest(t, tok, "Late"); ok || !strings.Contains(m["reason"].(string), "full") {
		t.Fatalf("past the per-event cap: %v", m)
	}
	e.s.mu.Lock()
	for k := range e.s.webGuests {
		if strings.HasPrefix(k, "filler") {
			delete(e.s.webGuests, k)
		}
	}
	e.s.mu.Unlock()
}

// Names go through the callsign rules: no account's or unit's name (or a
// look-alike), no console or server name, and not twice.
func TestWebGuestNameRules(t *testing.T) {
	e := newGuestEnv(t)
	_, tok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0]}`)
	e.phone("fire", "Engine1", 0)
	for _, name := range []string{"Engine1", "ENGINE1", "Server", "Dispatch", "desk1", "chief", " Pat", "", "a<b", strings.Repeat("x", 33)} {
		if _, m, ok := e.dialGuest(t, tok, name); ok {
			t.Fatalf("name %q accepted: %v", name, m)
		}
	}
	if _, m, ok := e.dialGuest(t, tok, "Pat"); !ok || m["name"] != "Pat (Guest)" {
		t.Fatalf("ordinary name: %v", m)
	}
	if _, _, ok := e.dialGuest(t, tok, "Pat"); ok {
		t.Fatal("the same guest name twice")
	}
}

// A GPS fix lands in the unit's location, as a phone's LOCATION_REPORT does.
func TestWebGuestLocation(t *testing.T) {
	e := newGuestEnv(t)
	_, tok := e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0]}`)
	g, _, ok := e.dialGuest(t, tok, "Pat")
	if !ok {
		t.Fatal("join")
	}
	g.send(map[string]interface{}{"type": "location", "lat": 0, "lon": 0})
	if r := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "refused" }); r == nil {
		t.Fatal("a 0,0 fix was not refused")
	}
	g.send(map[string]interface{}{"type": "location", "lat": 12.5, "lon": -45.25, "acc": 8, "speed": 1.5, "heading": 90})
	if !guestWaitFor(func() bool {
		e.s.mu.RLock()
		defer e.s.mu.RUnlock()
		c := e.s.clients[userKey("fire", "Pat (Guest)")]
		return c != nil && c.Loc != nil && c.Loc.Lat == 12.5 && c.Loc.Lon == -45.25 && c.Loc.Accuracy == 8
	}) {
		t.Fatal("the fix did not reach the unit's location")
	}
	if lat, lon, ok := e.s.unitPosition("fire", "Pat (Guest)"); !ok || lat != 12.5 || lon != -45.25 {
		t.Fatalf("unitPosition: %v %v %v", lat, lon, ok)
	}
}

// guest_events.json from an older server (no type) still loads as app
// events with their enrolment tokens; an app event is still made as before.
func TestOldGuestEventsFileAndAppEvents(t *testing.T) {
	e := newGuestEnv(t)
	old := `[{"id":"0123456789abcdef","name":"Parade","agency_id":"event-01234567","channel":3,` +
		`"username":"guest-01234567","token":"00112233445566778899aabbccddeeff","created_at":"2026-01-01T00:00:00Z",` +
		`"created_by":"root","owns_agency":true}]`
	if err := os.WriteFile("guest_events.json", []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s := e.s
	s.guestEvents = map[string]*GuestEvent{}
	s.loadGuestEvents()
	ev := s.guestEvents["0123456789abcdef"]
	if ev == nil || ev.Type != "" || ev.Username != "guest-01234567" {
		t.Fatalf("old event: %+v", ev)
	}
	if et := s.enrollmentTokens["00112233445566778899aabbccddeeff"]; et == nil || !et.IsGuest {
		t.Fatal("old event's enrolment token not registered")
	}

	rec := doReq(s.webHandler(), "POST", "/api/guest-events", "fireadmin", `{"name":"Picnic","channel":2}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("app event: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out["token"] == "" || out["username"] == "" || out["type"] != nil || !strings.HasPrefix(out["agency_id"].(string), "event-") {
		t.Fatalf("app event answer: %v", out)
	}
	if et := s.enrollmentTokens[out["token"].(string)]; et == nil || !et.IsGuest {
		t.Fatal("app event token not registered")
	}
	if rec := doReq(s.webHandler(), "POST", "/api/guest-events", "fireadmin", `{"name":"X","type":"party"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown type: %d", rec.Code)
	}

	// The list shows both kinds; the incident one with its channel names.
	e.incident(t, "fireadmin", `{"name":"Fire","type":"incident","channels":[0,1]}`)
	rec = doReq(s.webHandler(), "GET", "/api/guest-events", "fireadmin", "")
	var list []map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &list)
	kinds := map[string]bool{}
	for _, l := range list {
		kinds[l["name"].(string)] = true
		if l["type"] == GuestEventTypeIncident && len(l["channel_names"].([]interface{})) != 2 {
			t.Fatalf("incident listing: %v", l)
		}
	}
	if !kinds["Picnic"] || !kinds["Fire"] {
		t.Fatalf("listing: %v", list)
	}
}

// The page is served without a dashboard login, with its own policy.
func TestWebGuestPageIsPublic(t *testing.T) {
	e := newGuestEnv(t)
	dir := t.TempDir()
	e.s.config.WebDir = dir
	for _, f := range []string{"guest.html", "guest.js", "guest.css", "guest-worklet.js"} {
		os.WriteFile(dir+"/"+f, []byte("x"), 0o600)
	}
	for _, p := range []string{"/guest", "/guest/guest.js", "/guest/guest.css", "/guest/guest-worklet.js"} {
		rec := doReq(e.s.webHandler(), "GET", p, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", p, rec.Code)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self';") || strings.Contains(csp, "unsafe-inline") && strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
			t.Fatalf("%s CSP %q", p, csp)
		}
	}
	if rec := doReq(e.s.webHandler(), "GET", "/guest/other.js", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("other file under /guest/: %d", rec.Code)
	}
	if rec := doReq(e.s.webHandler(), "GET", "/api/guest-events/channels", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("channel list without a login: %d", rec.Code)
	}
}

// --- events that give both app and web access -----------------------------------

// combined creates an event with app and web access as session.
func (e *guestEnv) combined(t *testing.T, session, body string) *GuestEvent {
	t.Helper()
	rec := doReq(e.s.webHandler(), "POST", "/api/guest-events", session, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("create combined event: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &out)
	e.s.mu.RLock()
	ev := e.s.guestEvents[out["id"].(string)]
	e.s.mu.RUnlock()
	if ev == nil || out["token"] != ev.Token || out["web_token"] != ev.WebToken || out["web_agency_id"] != ev.WebAgencyID {
		t.Fatalf("combined answer %v, event %+v", out, ev)
	}
	return ev
}

// One window, both boxes ticked: one event with an app QR (its temporary
// agency, account and enrolment token) and a web link (a separate token, for
// the owning agency's browser guests), the owning agency patched into the
// event channel, which leads the web guests' channels. Each token works on
// its own path only, and the event counts once against the agency's limits.
func TestCombinedEventCreate(t *testing.T) {
	e := newGuestEnv(t)
	s := e.s
	s.agencies["ems"].AutoAcceptFrom = []string{"fire"} // a standing agreement: fire may include ems
	ev := e.combined(t, "fireadmin", `{"name":"Flood","app":true,"web":true,"channel":0,"channels":[1],"agencies":["ems"]}`)
	if !strings.HasPrefix(ev.AgencyID, "event-") || !ev.OwnsAgency || ev.Token == "" || ev.Username == "" ||
		ev.WebAgencyID != "fire" || ev.OwnerAgencyID != "fire" || ev.Type != "" {
		t.Fatalf("combined event: %+v", ev)
	}
	if len(ev.Channels) != 2 || ev.Channels[0] != ev.Channel || ev.Channels[1] != 1 {
		t.Fatalf("web channels %v, event channel %d", ev.Channels, ev.Channel)
	}
	s.mu.RLock()
	link := s.mutualAidLinks[ev.MutualAidLinkID]
	_, webTokEnrol := s.enrollmentTokens[ev.WebToken]
	appTok := s.enrollmentTokens[ev.Token]
	made := len(s.guestEventsMade["fire"])
	s.mu.RUnlock()
	if link == nil || strings.Join(link.Agencies, ",") != ev.AgencyID+",fire,ems" || link.Channel != ev.Channel {
		t.Fatalf("mutual-aid link: %+v", link)
	}
	if webTokEnrol || appTok == nil || !appTok.IsGuest || appTok.AgencyID != ev.AgencyID {
		t.Fatal("tokens: the web token must not be an enrolment token, the app token must")
	}
	if made != 1 {
		t.Fatalf("the combined event counted %d times against the agency", made)
	}

	// The app token is no web link; the web token is.
	if _, m, ok := e.dialGuest(t, ev.Token, "Pat"); ok {
		t.Fatalf("the app token opened the web page: %v", m)
	}
	g, m, ok := e.dialGuest(t, ev.WebToken, "Pat")
	if !ok || int(m["channel"].(float64)) != ev.Channel {
		t.Fatalf("web join: %v", m)
	}
	chans := m["channels"].([]interface{})
	if len(chans) != 2 || chans[0].(map[string]interface{})["name"] != "Flood" {
		t.Fatalf("web guest's channels: %v", chans)
	}
	_ = g

	// Listed once, with both kinds of access.
	rec := doReq(s.webHandler(), "GET", "/api/guest-events", "fireadmin", "")
	var list []map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 1 || list[0]["app"] != true || list[0]["web"] != true || list[0]["token"] != ev.Token ||
		list[0]["web_token"] != ev.WebToken || list[0]["web_connected"].(float64) != 1 {
		t.Fatalf("listing: %v", list)
	}
	if names := list[0]["channel_names"].([]interface{}); len(names) != 2 || names[0] != "Flood" {
		t.Fatalf("listing channel names: %v", names)
	}

	// Ticking extra channels is optional with both; web only still needs one.
	e.combined(t, "fireadmin", `{"name":"Fair","app":true,"web":true,"channel":0}`)
	for _, body := range []string{
		`{"name":"W","web":true}`,
		`{"name":"W","type":"incident"}`,
		`{"name":"N","app":false,"web":false}`,
		`{"name":"B","app":true,"web":true,"channels":[42]}`, // not one of the agency's
	} {
		if rec := doReq(s.webHandler(), "POST", "/api/guest-events", "fireadmin", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	// A server admin must name the agency whose channels web guests get.
	if rec := doReq(s.webHandler(), "POST", "/api/guest-events", "super", `{"name":"S","app":true,"web":true,"channels":[1]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("super admin without an agency: %d %s", rec.Code, rec.Body.String())
	}
	// The event channel unticked: another channel is needed.
	if rec := doReq(s.webHandler(), "POST", "/api/guest-events", "fireadmin", `{"name":"U","app":true,"web":true,"event_channel":false}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("no web channel at all: %d %s", rec.Code, rec.Body.String())
	}
	// Unticked, with an agency channel: the agency is not patched in.
	un := e.combined(t, "fireadmin", `{"name":"U","app":true,"web":true,"event_channel":false,"channels":[1]}`)
	if len(un.Channels) != 1 || un.Channels[0] != 1 || un.WebAgencyID != "fire" || un.MutualAidLinkID != "" {
		t.Fatalf("event channel unticked: %+v", un)
	}
	sev := e.combined(t, "super", `{"name":"S","app":true,"web":true,"agency_id":"ems","channels":[0]}`)
	if sev.WebAgencyID != "ems" || sev.OwnerAgencyID != "" {
		t.Fatalf("super admin's event: %+v", sev)
	}
	// The flags and the old type field agree: type incident = web only.
	rec = doReq(s.webHandler(), "POST", "/api/guest-events", "fireadmin", `{"name":"Web","web":true,"channels":[0]}`)
	var out map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || out["type"] != GuestEventTypeIncident || out["token"] != nil {
		t.Fatalf("web only via the flags: %d %v", rec.Code, out)
	}
}

// App guests (in the event's temporary agency) and web guests (in the
// owning agency) talk to each other on the event channel through the
// mutual-aid link, both ways; the web guest's limits still hold there.
func TestCombinedEventAppAndWebGuestsTalk(t *testing.T) {
	e := newGuestEnv(t)
	s := e.s
	bridge := &LMRBridge{ID: "b1", Name: "Radio", Username: "gw", OwnerAgencyID: "fire", Agencies: []string{"fire"}, Channel: 100, Enabled: true}
	s.mu.Lock()
	s.lmrBridges["b1"] = bridge
	s.channels["fire:100"] = &Channel{ID: 100, Clients: map[string]*Client{}}
	s.mu.Unlock()
	gw := e.phone("fire", "gw", 100)

	ev := e.combined(t, "fireadmin", `{"name":"Flood","app":true,"web":true,"channel":0,"channels":[100]}`)
	ch := ev.Channel
	app := e.phone(ev.AgencyID, ev.Username, ch) // an app guest, signed in with the QR
	other := e.phone("ems", "carol", ch)         // not in the event

	g, m, ok := e.dialGuest(t, ev.WebToken, "Pat")
	if !ok || int(m["channel"].(float64)) != ch {
		t.Fatalf("join: %v", m)
	}
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	if g.nextFloor(PacketTypeFloorGranted) == nil {
		t.Fatal("no grant on the event channel")
	}
	g.audio([]byte{0xF8, 0x11})
	if !guestWaitFor(func() bool { return e.audioFrom(app, "Pat (Guest)") == 1 }) {
		t.Fatal("the app guest did not hear the web guest")
	}
	g.send(map[string]interface{}{"type": "ptt", "down": false})
	if e.audioFrom(other, "Pat (Guest)") != 0 {
		t.Fatal("an agency outside the event heard the web guest")
	}

	e.s.handleAudioPacket(&AudioPacket{Username: ev.Username, AudioData: []byte{0xF8, 0x22}, Codec: CodecOpus}, app)
	if !g.next(func(mt int, data []byte) bool {
		if mt != websocket.BinaryMessage || data[0] != dispatchFrameAudioOut {
			return false
		}
		c, sender, got := decodeA0(data)
		return c == ch && sender == ev.Username && bytes.Equal(got, []byte{0xF8, 0x22})
	}) {
		t.Fatal("the web guest did not hear the app guest")
	}

	// Still only its own channels, never EMERGENCY.
	for _, bad := range []int{EmergencyChannel, 1} {
		g.send(map[string]interface{}{"type": "channel", "channel": bad})
		if r := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "refused" || m["type"] == "tuned" }); r == nil || r["type"] != "refused" {
			t.Fatalf("tune to %d: %v", bad, r)
		}
	}
	// The bridge's guest rule on a ticked bridged channel.
	g.send(map[string]interface{}{"type": "channel", "channel": 100})
	if r := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "tuned" || m["type"] == "refused" }); r == nil || r["type"] != "tuned" {
		t.Fatalf("tune to the bridged channel: %v", r)
	}
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	if d := g.nextFloor(PacketTypeFloorDenied); d == nil || !bytes.Contains(d, []byte("Guests can't transmit")) {
		t.Fatalf("PTT on a bridge without guests: %v", d)
	}
	g.audio([]byte{0xF8, 3})
	time.Sleep(150 * time.Millisecond)
	if e.audioFrom(gw, "Pat (Guest)") != 0 {
		t.Fatal("a web guest of a combined event keyed a radio whose bridge does not allow guests")
	}
}

// Deleting or expiring an event with both kinds of access ends both: the
// app guests are kicked, the web guests dropped, the temporary agency and
// the mutual-aid link removed; the owning agency's own units stay.
func TestCombinedEventEndsBoth(t *testing.T) {
	for _, how := range []string{"delete", "expire", "delete-event-channel-only"} {
		t.Run(how, func(t *testing.T) {
			e := newGuestEnv(t)
			s := e.s
			alice := e.phone("fire", "alice", 1)
			_ = alice
			body := `{"name":"Flood","app":true,"web":true,"channel":0,"channels":[1]}`
			if how == "delete-event-channel-only" {
				body = `{"name":"Flood","app":true,"web":true,"channel":0}`
			}
			ev := e.combined(t, "fireadmin", body)
			webAgency := ev.WebAgencyID
			e.phone(ev.AgencyID, "visitor", ev.Channel)
			g, _, ok := e.dialGuest(t, ev.WebToken, "Pat")
			if !ok {
				t.Fatal("join")
			}
			if how != "expire" {
				if rec := doReq(s.webHandler(), "DELETE", "/api/guest-events/"+ev.ID, "fireadmin", ""); rec.Code != http.StatusOK {
					t.Fatalf("delete: %d", rec.Code)
				}
			} else {
				past := time.Now().Add(-time.Second)
				s.mu.Lock()
				s.guestEvents[ev.ID].ExpiresAt = &past
				s.mu.Unlock()
				s.cleanupExpiredTokens()
			}
			if m := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "closed" }); m == nil || m["reason"] != "ended" {
				t.Fatalf("web guest not told the event ended: %v", m)
			}
			if !guestWaitFor(func() bool {
				s.mu.RLock()
				defer s.mu.RUnlock()
				return s.clients[userKey(webAgency, "Pat (Guest)")] == nil
			}) {
				t.Fatal("web guest record left behind")
			}
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.guestEvents[ev.ID] != nil || s.agencies[ev.AgencyID] != nil || s.mutualAidLinks[ev.MutualAidLinkID] != nil ||
				s.enrollmentTokens[ev.Token] != nil || s.clients[userKey(ev.AgencyID, "visitor")] != nil || len(s.webGuests) != 0 {
				t.Fatal("the event, its agency, link, token, app guest or web guests survived its end")
			}
			if s.clients[userKey("fire", "alice")] == nil {
				t.Fatal("the owning agency's own unit was kicked")
			}
		})
	}
}

// Files load: an old app event (no type), a web-only event as this branch
// first wrote it (type "incident", no web_agency_id), and an event with
// both kinds of access. Only app tokens become enrolment tokens.
func TestGuestEventFilesLoad(t *testing.T) {
	e := newGuestEnv(t)
	s := e.s
	// As the previous build wrote it: web guests of the owning agency.
	both := e.combined(t, "fireadmin", `{"name":"Flood","app":true,"web":true,"channel":0,"channels":[1]}`)
	// Web guests of the event channel only, in the event's own agency.
	inEvent := e.combined(t, "fireadmin", `{"name":"Fair","app":true,"web":true,"channel":2}`)
	saved, err := os.ReadFile("guest_events.json")
	if err != nil {
		t.Fatal(err)
	}
	var evs []map[string]interface{}
	json.Unmarshal(saved, &evs)
	old := map[string]interface{}{"id": "0123456789abcdef", "name": "Parade", "agency_id": "event-01234567", "channel": 3,
		"username": "guest-01234567", "token": "00112233445566778899aabbccddeeff", "created_at": "2026-01-01T00:00:00Z",
		"created_by": "root", "owns_agency": true}
	webTok := strings.Repeat("A", 43)
	branch := map[string]interface{}{"id": "fedcba9876543210", "name": "Fire", "agency_id": "fire", "channel": 0,
		"username": "", "token": "", "created_at": "2026-12-01T00:00:00Z", "created_by": "chief",
		"owner_agency_id": "fire", "type": "incident", "channels": []int{0, 1}, "web_token": webTok}
	evs = append(evs, old, branch)
	data, _ := json.Marshal(evs)
	os.WriteFile("guest_events.json", data, 0o600)

	s.mu.Lock()
	s.guestEvents = map[string]*GuestEvent{}
	s.enrollmentTokens = map[string]*EnrollmentToken{}
	s.mu.Unlock()
	s.loadGuestEvents()

	s.mu.RLock()
	o, b, c := s.guestEvents["0123456789abcdef"], s.guestEvents["fedcba9876543210"], s.guestEvents[both.ID]
	nTok := len(s.enrollmentTokens)
	_, appTok := s.enrollmentTokens[both.Token]
	s.mu.RUnlock()
	if o == nil || o.hasWebAccess() || b == nil || b.WebAgencyID != "fire" || b.Token != "" ||
		c == nil || c.WebAgencyID != "fire" || c.WebToken != both.WebToken || c.Token != both.Token {
		t.Fatalf("loaded: old %+v, branch %+v, both %+v", o, b, c)
	}
	s.mu.RLock()
	ie := s.guestEvents[inEvent.ID]
	s.mu.RUnlock()
	if ie == nil || ie.WebAgencyID != ie.AgencyID || !strings.HasPrefix(ie.WebAgencyID, "event-") {
		t.Fatalf("loaded event-channel-only event: %+v", ie)
	}
	if nTok != 3 || !appTok {
		t.Fatalf("enrolment tokens after load: %d", nTok)
	}
	for _, tok := range []string{webTok, both.WebToken, inEvent.WebToken} {
		if _, m, ok := e.dialGuest(t, tok, "Pat"+tok[:1]); !ok {
			t.Fatalf("a loaded web link did not work: %v", m)
		}
	}
}

// With app guests and only the event channel ticked for web guests, the web
// guests join the event's own agency on that channel, beside the app guests:
// no agency is patched in for them (the link holds the event's agency and the
// agencies selected, or there is none), one floor is shared, the included
// agencies hear and are heard, the others hear nothing, and the earlier
// limits hold.
func TestCombinedEventChannelOnly(t *testing.T) {
	e := newGuestEnv(t)
	s := e.s
	s.agencies["ems"].AutoAcceptFrom = []string{"fire"}

	// No agency selected: no link at all, as for an app event; a server
	// admin needs no agency.
	solo := e.combined(t, "fireadmin", `{"name":"Solo","app":true,"web":true,"channel":2}`)
	if solo.MutualAidLinkID != "" || solo.WebAgencyID != solo.AgencyID || len(solo.Channels) != 1 || solo.Channels[0] != solo.Channel {
		t.Fatalf("event channel only, no agencies: %+v", solo)
	}
	sup := e.combined(t, "super", `{"name":"Sup","app":true,"web":true,"channel":3}`)
	if sup.WebAgencyID != sup.AgencyID || sup.OwnerAgencyID != "" {
		t.Fatalf("server admin's event: %+v", sup)
	}

	ev := e.combined(t, "fireadmin", `{"name":"Flood","app":true,"web":true,"channel":0,"agencies":["ems"]}`)
	ch := ev.Channel
	s.mu.RLock()
	link := s.mutualAidLinks[ev.MutualAidLinkID]
	s.mu.RUnlock()
	if ev.WebAgencyID != ev.AgencyID || len(ev.Channels) != 1 || ev.Channels[0] != ch ||
		link == nil || strings.Join(link.Agencies, ",") != ev.AgencyID+",ems" {
		t.Fatalf("event %+v, link %+v", ev, link)
	}

	app := e.phone(ev.AgencyID, ev.Username, ch)
	carol := e.phone("ems", "carol", ch)  // an included agency
	alice := e.phone("fire", "alice", ch) // not included (the creator's own agency)
	bob := e.phone("fire", "bob", 0)

	// The name rules cover the event's agency and the included ones.
	for _, bad := range []string{"carol", ev.Username} {
		if _, m, ok := e.dialGuest(t, ev.WebToken, bad); ok || !strings.Contains(m["reason"].(string), "can't be used") {
			t.Fatalf("name %q: %v", bad, m)
		}
	}
	g, m, ok := e.dialGuest(t, ev.WebToken, "Pat")
	if !ok || int(m["channel"].(float64)) != ch {
		t.Fatalf("join: %v", m)
	}
	if chans := m["channels"].([]interface{}); len(chans) != 1 || chans[0].(map[string]interface{})["name"] != "Flood" {
		t.Fatalf("channels: %v", chans)
	}
	found := false
	for _, c := range s.GetClients(ev.AgencyID) {
		found = found || (c["username"] == "Pat (Guest)" && c["guest"] == true)
	}
	if !found {
		t.Fatal("the web guest is not listed as a guest of the event's agency")
	}

	// Web guest -> app guest and the included agency; not the others.
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	if g.nextFloor(PacketTypeFloorGranted) == nil {
		t.Fatal("no grant")
	}
	g.audio([]byte{0xF8, 0x31})
	if !guestWaitFor(func() bool { return e.audioFrom(app, "Pat (Guest)") == 1 && e.audioFrom(carol, "Pat (Guest)") == 1 }) {
		t.Fatal("the app guest or the included agency did not hear the web guest")
	}
	g.send(map[string]interface{}{"type": "ptt", "down": false})
	time.Sleep(100 * time.Millisecond)
	if e.audioFrom(alice, "Pat (Guest)") != 0 || e.audioFrom(bob, "Pat (Guest)") != 0 {
		t.Fatal("an agency not included heard the web guest")
	}
	// App guest and included agency -> web guest.
	heard := func(sender string, opus []byte) bool {
		return g.next(func(mt int, data []byte) bool {
			if mt != websocket.BinaryMessage || data[0] != dispatchFrameAudioOut {
				return false
			}
			c, who, got := decodeA0(data)
			return c == ch && who == sender && bytes.Equal(got, opus)
		})
	}
	s.handleAudioPacket(&AudioPacket{Username: ev.Username, AudioData: []byte{0xF8, 0x32}, Codec: CodecOpus}, app)
	if !heard(ev.Username, []byte{0xF8, 0x32}) {
		t.Fatal("the web guest did not hear the app guest")
	}
	s.handleAudioPacket(&AudioPacket{Username: "carol", AudioData: []byte{0xF8, 0x33}, Codec: CodecOpus}, carol)
	if !heard("carol", []byte{0xF8, 0x33}) {
		t.Fatal("the web guest did not hear the included agency")
	}

	// Still only its channel, never EMERGENCY.
	for _, bad := range []int{EmergencyChannel, 0, 1} {
		if bad == ch {
			continue
		}
		g.send(map[string]interface{}{"type": "channel", "channel": bad})
		if r := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "refused" || m["type"] == "tuned" }); r == nil || r["type"] != "refused" {
			t.Fatalf("tune to %d: %v", bad, r)
		}
	}

	// One floor for both kinds of guest: whoever holds it, the other is refused.
	s.agencies[ev.AgencyID].FloorControl = true
	s.floorOn.Store(ev.AgencyID, floorModeBusy)
	fkey := channelKey(ev.AgencyID, ch)
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	if !guestWaitFor(func() bool { return s.floor.HasFloor(fkey, "Pat (Guest)") }) {
		t.Fatal("the web guest did not get the free floor")
	}
	s.floor.Request(fkey, req(ch, ev.Username), PriorityResponder)
	if s.floor.HasFloor(fkey, ev.Username) {
		t.Fatal("the app guest took the floor the web guest holds")
	}
	n := e.audioFrom(app, "Pat (Guest)")
	g.audio([]byte{0xF8, 0x34})
	if !guestWaitFor(func() bool { return e.audioFrom(app, "Pat (Guest)") == n+1 }) {
		t.Fatal("the floor holder's audio was not relayed")
	}
	g.send(map[string]interface{}{"type": "ptt", "down": false})
	if !guestWaitFor(func() bool { return !s.floor.HasFloor(fkey, "Pat (Guest)") }) {
		t.Fatal("the web guest kept the floor after unkeying")
	}
	s.floor.Release(fkey, ch, ev.Username) // any queued request
	s.floor.Request(fkey, req(ch, ev.Username), PriorityResponder)
	if !s.floor.HasFloor(fkey, ev.Username) {
		t.Fatal("the app guest did not get the free floor")
	}
	g.send(map[string]interface{}{"type": "ptt", "down": true})
	time.Sleep(150 * time.Millisecond)
	if s.floor.HasFloor(fkey, "Pat (Guest)") {
		t.Fatal("the web guest took the floor the app guest holds")
	}
	n = e.audioFrom(app, "Pat (Guest)")
	g.audio([]byte{0xF8, 0x35})
	time.Sleep(100 * time.Millisecond)
	if e.audioFrom(app, "Pat (Guest)") != n {
		t.Fatal("the web guest's audio was relayed while the app guest held the floor")
	}
	g.send(map[string]interface{}{"type": "ptt", "down": false})

	// Deleting the event ends everything; the included agency's unit stays.
	if rec := doReq(s.webHandler(), "DELETE", "/api/guest-events/"+ev.ID, "fireadmin", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if m := g.nextJSON(func(m map[string]interface{}) bool { return m["type"] == "closed" }); m == nil || m["reason"] != "ended" {
		t.Fatalf("web guest not told: %v", m)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.agencies[ev.AgencyID] != nil || s.mutualAidLinks[ev.MutualAidLinkID] != nil || s.clients[userKey(ev.AgencyID, "Pat (Guest)")] != nil ||
		s.clients[userKey(ev.AgencyID, ev.Username)] != nil || s.clients[userKey("ems", "carol")] == nil {
		t.Fatal("after delete: the event's agency, link or guests survived, or the included agency's unit was kicked")
	}
}
