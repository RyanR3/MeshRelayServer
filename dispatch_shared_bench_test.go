// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"testing"
	"time"
)

// consoleBenchServer: 200 agencies, one shared channel open to every agency
// (everyone may talk), one console per agency keeping it and tuned to it, and
// a super admin console tuned to it.
func consoleBenchServer(b testing.TB) (*Server, *DirChannel, string) {
	s := &Server{
		clients:        map[string]*Client{},
		channels:       map[string]*Channel{},
		agencies:       map[string]*Agency{},
		users:          map[string]*UserAccount{},
		lmrBridges:     map[string]*LMRBridge{},
		zelloBridges:   map[string]*ZelloBridge{},
		mutualAidLinks: map[string]*MutualAidLink{},
		dispatchConns:  map[string]*DispatchConn{},
		config:         &Config{},
		monIndex:       map[int]map[string]struct{}{},
	}
	s.testFloorSink = func(*net.UDPAddr, []byte) {}
	s.dirInitLocked()
	d := &DirChannel{ID: "d1", Number: DirChannelMin, Name: "County", OwnerAgencyID: "ag000", Agencies: []string{"ag000"},
		ShareAll: true, Enabled: true, TxPolicy: txEveryone}
	s.dirChannels[d.ID], s.dirByNumber[d.Number] = d, d
	add := func(agency, name string) string {
		key := userKey(agency, name)
		// A tiny buffer drained by nobody: the frames are dropped after the
		// first few, as on a stuck console; the fan-out work is the same.
		dc := &DispatchConn{Send: make(chan []byte, 1), Text: make(chan []byte, 1)}
		s.clients[key] = &Client{Username: name, AgencyID: agency, Addr: newDispatchAddr(), Channel: d.Number,
			DispatchDir: map[int]string{d.Number: d.ID}}
		s.dispatchConns[key] = dc
		return key
	}
	for a := 0; a < 200; a++ {
		id := fmt.Sprintf("ag%03d", a)
		s.agencies[id] = &Agency{ID: id, Name: "Agency " + id}
		s.channels[channelKey(id, d.Number)] = &Channel{ID: d.Number, Clients: map[string]*Client{}}
		d.recAgencies = map[string]bool{}
		add(id, "desk")
	}
	for id := range s.agencies {
		d.recAgencies[id] = true
	}
	super := add("", "root")
	return s, d, super
}

func quietLog(b *testing.B) {
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(os.Stderr) })
}

// One phone frame on the shared channel to 201 consoles.
func BenchmarkConsoleFanOutShared(b *testing.B) {
	quietLog(b)
	s, d, _ := consoleBenchServer(b)
	opus := []byte{0xF8, 1, 2, 3, 4, 5, 6, 7}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.fanOutToDispatch("ag007", d.Number, "engine1", opus)
	}
}

// One frame from the super admin console (every agency a candidate) while
// keyed: the permission work per frame (the relay itself reaches nobody).
func BenchmarkConsoleAudioInSuper(b *testing.B) {
	quietLog(b)
	s, _, super := consoleBenchServer(b)
	for k := range s.dispatchConns {
		if k != super {
			delete(s.dispatchConns, k)
		}
	}
	tx := &dispatchTX{keyed: true, keyedAt: time.Now()}
	opus := []byte{0xF8, 1, 2, 3}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.dispatchAudioIn(super, tx, opus)
		s.lmrTalk = lmrTalkInterlock{} // the console holds it; keep the slot map small
	}
}
