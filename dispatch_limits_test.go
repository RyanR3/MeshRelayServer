// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// R-C1: a console's status for an invented unit name is not kept (it grew a
// table and the log without bound), a real unit's is, and a repeat of the
// same status is not logged again.
func TestConsoleStatusOnlyForRealUnits(t *testing.T) {
	s, dc, key, _ := dispatchTestServer(t)
	dc.Text = make(chan []byte, 4096)
	signInAll(s)
	s.users = map[string]*UserAccount{userKey("ag", "bob"): {Username: "bob", AgencyID: "ag", Role: "user"}}
	console := s.clients[key]

	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	long := strings.Repeat("x", 3000)
	for i := 0; i < 1000; i++ {
		s.consoleSetStatus(console, "ag", fmt.Sprintf("%s%d", long, i), 2)
	}
	s.consoleSetStatus(console, "ag", "dispatcher", 2) // another console is not a unit
	o := s.ops()
	o.mu.Lock()
	n := len(o.status)
	o.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d statuses kept for units that do not exist", n)
	}
	if logs.Len() != 0 {
		t.Fatalf("invented units were logged: %d bytes", logs.Len())
	}

	s.consoleSetStatus(console, "ag", "alice", 2) // connected now
	s.consoleSetStatus(console, "ag", "bob", 3)   // an account, offline
	s.consoleSetStatus(console, "ag", "bob", 3)   // the same again
	if s.statusFor("ag", "alice") == nil || s.statusFor("ag", "bob") == nil {
		t.Fatal("a real unit's status was not kept")
	}
	if c := strings.Count(logs.String(), "Unit status:"); c != 2 {
		t.Fatalf("%d status log lines, want 2 (one per change):\n%s", c, logs.String())
	}
}

// R-C1: console commands are held to a person's pace per account, however
// many sockets or sessions the account opens.
func TestConsoleCommandRate(t *testing.T) {
	acct := "rate-test:" + t.Name()
	now := time.Now()
	ok := 0
	for i := 0; i < 1000; i++ {
		if consoleCommandAllowed(acct, now) {
			ok++
		}
	}
	if ok != int(consoleCmdBurst) {
		t.Fatalf("%d commands at once, want the burst of %d", ok, int(consoleCmdBurst))
	}
	ok = 0
	for i := 0; i < 1000; i++ {
		if consoleCommandAllowed(acct, now.Add(time.Second)) {
			ok++
		}
	}
	if ok != int(consoleCmdRate) {
		t.Fatalf("%d commands a second later, want %d", ok, int(consoleCmdRate))
	}
	if !consoleCommandAllowed("rate-test:other", now) {
		t.Fatal("another account is held by this one's bucket")
	}
}

func lastConsoleOut(s *Server, agency string) dispatchMsg {
	h := s.messageHistory(agency)
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Dir == "out" && h[i].Agency == agency {
			return h[i]
		}
	}
	return dispatchMsg{}
}

// R-C2: invented unit names are not queued (the console is told), each
// agency and console account has its own share of the waiting table, and
// another agency's message to a real offline unit still waits after one
// agency has used its share. A message that cannot wait says why.
func TestWaitingMessagesSharedPerAgency(t *testing.T) {
	s, dc, key, _ := dispatchTestServer(t)
	dc.Text = make(chan []byte, 1<<16)
	signInAll(s)
	s.users = map[string]*UserAccount{}
	s.agencies = map[string]*Agency{"ag": {ID: "ag"}, "bg": {ID: "bg"}}
	console := s.clients[key]

	// Invented names: nothing waits, and the console is told.
	for i := 0; i < 500; i++ {
		s.consoleSendMessage(console, "x", &messageTarget{Agency: "ag", User: fmt.Sprintf("ghost%d", i)}, "", "")
	}
	if n := len(s.ops().pending); n != 0 {
		t.Fatalf("%d queues for invented units", n)
	}
	if m := lastConsoleOut(s, "ag"); m.NotSent == "" || m.Queued != 0 {
		t.Fatalf("message to an invented unit: %+v", m)
	}

	// Agency ag uses its whole share on real offline units.
	for i := 0; i < pendingUnitsPerAgency+5; i++ {
		u := fmt.Sprintf("unit%d", i)
		s.users[userKey("ag", u)] = &UserAccount{Username: u, AgencyID: "ag", Role: "user"}
		s.consoleSendMessage(console, "x", &messageTarget{Agency: "ag", User: u}, "", "")
	}
	if m := lastConsoleOut(s, "ag"); m.Queued != 0 || m.NotSent == "" {
		t.Fatalf("over the share, the message is not refused with a reason: %+v", m)
	}

	// Agency bg's message to its real offline unit still waits.
	s.users[userKey("bg", "medic")] = &UserAccount{Username: "medic", AgencyID: "bg", Role: "user"}
	other := &Client{Username: "desk", AgencyID: "bg", Addr: newDispatchAddr()}
	s.consoleSendMessage(other, "call in", &messageTarget{Agency: "bg", User: "medic"}, "", "")
	if m := lastConsoleOut(s, "bg"); m.Queued != 1 || m.NotSent != "" {
		t.Fatalf("another agency's message was not queued: %+v", m)
	}
}

// S-C5: one large agency with many console accounts cannot fill the whole
// server-wide table of waiting messages: part of it stays for agencies
// under their guaranteed share, and another agency's message still waits.
func TestSC5WaitingMessagesKeepAShareForEveryAgency(t *testing.T) {
	s, dc, key, _ := dispatchTestServer(t)
	dc.Text = make(chan []byte, 1<<16)
	signInAll(s)
	s.users = map[string]*UserAccount{}
	s.agencies = map[string]*Agency{"ag": {ID: "ag"}, "bg": {ID: "bg"}}
	_ = key
	o := s.ops()
	now := time.Now()
	// Agency ag already has messages for 740 offline units, 20 each, from
	// many console accounts (the round-2 run: 10 accounts, 1,000 units).
	o.mu.Lock()
	for i := 0; i < 740; i++ {
		u := fmt.Sprintf("unit%d", i)
		for j := 0; j < pendingPerUnit; j++ {
			o.pending[userKey("ag", u)] = append(o.pending[userKey("ag", u)],
				pendingMsg{data: []byte{1}, at: now, from: fmt.Sprintf("ag:desk%d", (i*pendingPerUnit+j)%10)})
		}
	}
	o.mu.Unlock()
	refusedWhy := ""
	for c := 0; c < 10 && refusedWhy == ""; c++ {
		console := &Client{Username: fmt.Sprintf("desk%d", c), AgencyID: "ag", Addr: newDispatchAddr()}
		for i := 0; i < 600 && refusedWhy == ""; i++ {
			u := fmt.Sprintf("more%d-%d", c, i)
			s.users[userKey("ag", u)] = &UserAccount{Username: u, AgencyID: "ag", Role: "user"}
			s.consoleSendMessage(console, "x", &messageTarget{Agency: "ag", User: u}, "", "")
			if m := lastConsoleOut(s, "ag"); m.Queued == 0 {
				refusedWhy = m.NotSent
			}
		}
	}
	total := 0
	o.mu.Lock()
	for _, q := range o.pending {
		total += len(q)
	}
	o.mu.Unlock()
	if total > pendingMsgsMax-pendingMsgsReserve {
		t.Fatalf("one agency filled %d of %d waiting messages", total, pendingMsgsMax)
	}
	if !strings.Contains(refusedWhy, "kept for other agencies") {
		t.Fatalf("the large agency's refusal does not say why: %q", refusedWhy)
	}
	s.users[userKey("bg", "medic")] = &UserAccount{Username: "medic", AgencyID: "bg", Role: "user"}
	other := &Client{Username: "desk", AgencyID: "bg", Addr: newDispatchAddr()}
	s.consoleSendMessage(other, "call in", &messageTarget{Agency: "bg", User: "medic"}, "", "")
	if m := lastConsoleOut(s, "bg"); m.Queued != 1 || m.NotSent != "" {
		t.Fatalf("another agency's message was refused: %+v", m)
	}
}

// S-C11: the 21st message to one offline unit is refused with the reason
// on the console; it no longer silently pushes out the oldest one, which the
// console had shown as waiting.
func TestSC11FullUnitQueueRefusesNotDrops(t *testing.T) {
	s, dc, key, _ := dispatchTestServer(t)
	dc.Text = make(chan []byte, 1<<16)
	signInAll(s)
	s.users = map[string]*UserAccount{userKey("ag", "medic"): {Username: "medic", AgencyID: "ag", Role: "user"}}
	s.agencies = map[string]*Agency{"ag": {ID: "ag"}}
	_ = key
	console := &Client{Username: "desk", AgencyID: "ag", Addr: newDispatchAddr()}
	for i := 1; i <= 25; i++ {
		s.consoleSendMessage(console, fmt.Sprintf("msg %d", i), &messageTarget{Agency: "ag", User: "medic"}, "", "")
		m := lastConsoleOut(s, "ag")
		if i <= pendingPerUnit && (m.Queued != 1 || m.NotSent != "") {
			t.Fatalf("message %d: %+v", i, m)
		}
		if i > pendingPerUnit && (m.Queued != 0 || m.NotQueued != 1 || !strings.Contains(m.NotSent, "already has 20 messages waiting")) {
			t.Fatalf("message %d over the unit's queue: %+v", i, m)
		}
	}
	q := s.ops().pending[userKey("ag", "medic")]
	if len(q) != pendingPerUnit {
		t.Fatalf("%d waiting", len(q))
	}
	if !bytes.Contains(q[0].data, []byte("msg 1")) {
		t.Fatal("the oldest waiting message was dropped")
	}
}

// S-C10: console commands over the rate are no longer dropped silently: the
// console gets a "refused" notice naming what was not done (a text message
// with its start), and a push-to-talk press right after a burst still goes
// through.
func TestSC10RefusedConsoleCommandsAreReported(t *testing.T) {
	s := newWebTestServer(t)
	s.networkTimeSeries = NewNetworkTimeSeries()
	srv := httptest.NewServer(s.webHandler())
	defer srv.Close()
	consoleCmdBuckets.Delete(userKey("fire", "desk1"))
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/dispatch"
	c, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Cookie": {"session=firedispatch"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 80; i++ {
		c.WriteMessage(websocket.TextMessage, []byte(`{"type":"status","agency":"fire","user":"nobody","code":2}`))
	}
	c.WriteMessage(websocket.TextMessage, []byte(`{"type":"message","text":"Respond to the north gate","unit":{"agency":"fire","user":"nobody"}}`))
	c.WriteMessage(websocket.TextMessage, []byte(`{"type":"ptt","down":true}`))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	gotStatus, gotMessage := false, false
	for !(gotStatus && gotMessage) {
		_, data, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("notices: status %v, message %v: %v", gotStatus, gotMessage, err)
		}
		var m map[string]string
		if json.Unmarshal(data, &m) != nil || m["type"] != "refused" {
			continue
		}
		if m["command"] == "status" && strings.Contains(m["reason"], "status not changed") {
			gotStatus = true
		}
		if m["command"] == "message" && m["text"] == "Respond to the north gate" && strings.Contains(m["reason"], "message not sent") {
			gotMessage = true
		}
	}
	keyed := false
	for i := 0; i < 50 && !keyed; i++ {
		s.mu.RLock()
		for _, dc := range s.dispatchConns {
			dc.tx.mu.Lock()
			keyed = keyed || dc.tx.keyed
			dc.tx.mu.Unlock()
		}
		s.mu.RUnlock()
		time.Sleep(20 * time.Millisecond)
	}
	if !keyed {
		t.Fatal("a push-to-talk press right after a burst did not go through")
	}
}

// S-C12: a super admin's console (no agency of its own) naming agencies that
// do not exist no longer grows a message history for each invented name.
func TestSC12NoHistoryForInventedAgencies(t *testing.T) {
	s, dc, _, _ := dispatchTestServer(t)
	dc.Text = make(chan []byte, 1<<16)
	signInAll(s)
	s.agencies = map[string]*Agency{"ag": {ID: "ag"}}
	s.users = map[string]*UserAccount{userKey("ag", "medic"): {Username: "medic", AgencyID: "ag", Role: "user"}}
	root := &Client{Username: "root", AgencyID: "", Addr: newDispatchAddr()}
	for i := 0; i < 200; i++ {
		a := fmt.Sprintf("invented%d", i)
		s.consoleSendMessage(root, "x", &messageTarget{Agency: a, User: "u"}, "", "")
		s.consoleSendMessage(root, "x", nil, a+":0", "")
		s.consoleSendMessage(root, "x", nil, "", a)
	}
	o := s.ops()
	o.mu.Lock()
	n := len(o.history)
	o.mu.Unlock()
	if n != 0 {
		t.Fatalf("message histories kept for %d invented agencies", n)
	}
	s.consoleSendMessage(root, "call in", &messageTarget{Agency: "ag", User: "medic"}, "", "")
	if m := lastConsoleOut(s, "ag"); m.Queued != 1 {
		t.Fatalf("a real agency's message: %+v", m)
	}
}
