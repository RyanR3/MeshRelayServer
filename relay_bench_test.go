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
)

// relayBenchServer: 1,000 phones in 50 agencies. Every agency is reached by
// one shared channel (a share-all LMR bridge with no gateway online, routed
// exactly as a channel shared with every agency is). In each agency 4 phones
// are tuned to it, 4 always-listen to it, the rest sit on talkgroups.
func relayBenchServer(b testing.TB, ch int) (*Server, *Client) {
	s := &Server{
		clients:        map[string]*Client{},
		channels:       map[string]*Channel{},
		agencies:       map[string]*Agency{},
		users:          map[string]*UserAccount{},
		lmrBridges:     map[string]*LMRBridge{},
		zelloBridges:   map[string]*ZelloBridge{},
		mutualAidLinks: map[string]*MutualAidLink{},
		config:         &Config{},
		monIndex:       map[int]map[string]struct{}{},
	}
	s.testFloorSink = func(*net.UDPAddr, []byte) {}
	for a := 0; a < 50; a++ {
		id := fmt.Sprintf("ag%02d", a)
		s.agencies[id] = &Agency{ID: id, Name: id}
		s.ensureAgencyChannels(id)
		if isLMRChannel(ch) {
			s.ensureLMRChannel(id, ch, "Shared")
		} else {
			s.channels[channelKey(id, ch)] = &Channel{ID: ch, Clients: map[string]*Client{}}
		}
	}
	s.lmrBridges["b"] = &LMRBridge{ID: "b", Username: "gw", OwnerAgencyID: "ag00", Agencies: []string{"ag00"},
		Channel: ch, Enabled: true, ShareAll: true, TxPolicy: LMRTxOwner}
	port := 20000
	var sender *Client
	for a := 0; a < 50; a++ {
		agency := fmt.Sprintf("ag%02d", a)
		for i := 0; i < 20; i++ {
			name := fmt.Sprintf("u%02d", i)
			key := userKey(agency, name)
			c := &Client{Username: name, AgencyID: agency, Account: key, Addr: &net.UDPAddr{IP: net.IPv4(10, 1, byte(a), byte(i)), Port: port}}
			port++
			switch {
			case i < 4:
				c.Channel = ch
			case i < 8:
				c.Channel = i % 3
				s.setMonitoredLocked(key, c, []int{ch})
			default:
				c.Channel = i % 5
			}
			s.clients[key] = c
			s.channels[channelKey(agency, c.Channel)].Clients[key] = c
			if agency == "ag00" && i == 0 {
				sender = c
			}
		}
	}
	return s, sender
}

func BenchmarkRelayAudioSharedChannel(b *testing.B) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	s, sender := relayBenchServer(b, LMRChannelMin)
	pkt := rtpOpus(sender.Username, 1)
	data := append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(pkt)...)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.relayAudioData(sender, pkt, data)
	}
}

// The same 1,000 phones on a shared ("directory") channel shared with every
// agency, every agency holding a record for it.
func BenchmarkRelayAudioDirChannel(b *testing.B) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	s, sender := relayBenchServer(b, DirChannelMin)
	s.lmrBridges = map[string]*LMRBridge{}
	s.dirInitLocked()
	d := &DirChannel{ID: "d", Number: DirChannelMin, Name: "Open", OwnerAgencyID: "ag00", Agencies: []string{"ag00"},
		Enabled: true, ShareAll: true, TxPolicy: txEveryone}
	s.dirChannels["d"], s.dirByNumber[d.Number] = d, d
	for id := range s.agencies {
		s.ensureDirRecordLocked(id, d.Number)
	}
	pkt := rtpOpus(sender.Username, 1)
	data := append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(pkt)...)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.relayAudioData(sender, pkt, data)
	}
}

// One catalog request from a phone of an agency that sees 5,000 shared
// channels (all shared with every agency), first page.
func BenchmarkCatalogRequest5000(b *testing.B) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	s, sender := relayBenchServer(b, 0)
	s.dirInitLocked()
	for i := 0; i < 5000; i++ {
		d := &DirChannel{ID: fmt.Sprintf("d%04d", i), Number: DirChannelMin + i, Name: fmt.Sprintf("Channel %04d", i),
			Area: fmt.Sprintf("County %02d", i%60), OwnerAgencyID: "ag00", Agencies: []string{"ag00"}, Enabled: true, ShareAll: true, TxPolicy: txEveryone}
		s.dirChannels[d.ID], s.dirByNumber[d.Number] = d, d
	}
	s.authenticatedAddrs = map[string]string{sender.Addr.String(): sender.AgencyID}
	s.authAccounts = map[string]string{sender.Addr.String(): sender.Account}
	s.users[sender.Account] = &UserAccount{Username: sender.Username, AgencyID: sender.AgencyID}
	req := &CatalogRequest{RequestID: 1, Callsign: sender.Username, Limit: 50, WireLen: 1200}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.catalog.limiter = nil
		s.handleCatalogRequest(req, sender.Addr)
	}
}

// The catalog version recompute with 5,000 shared channels: what the
// periodic check costs, all of it under the server's read lock.
func BenchmarkCatalogVersion5000(b *testing.B) {
	s, _ := relayBenchServer(b, 0)
	s.dirInitLocked()
	for i := 0; i < 5000; i++ {
		d := &DirChannel{ID: fmt.Sprintf("d%04d", i), Number: DirChannelMin + i, Name: fmt.Sprintf("Channel %04d", i),
			OwnerAgencyID: "ag00", Agencies: []string{"ag00"}, Enabled: true, ShareAll: true, TxPolicy: txEveryone}
		s.dirChannels[d.ID], s.dirByNumber[d.Number] = d, d
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		catalogVersionBench(s)
	}
}

// After one change, every one of 50 agencies' catalogs rebuilt (what the
// notice pass does), 5,000 shared channels.
func BenchmarkCatalogChange50Agencies(b *testing.B) {
	s, _ := relayBenchServer(b, 0)
	s.dirInitLocked()
	for i := 0; i < 5000; i++ {
		d := &DirChannel{ID: fmt.Sprintf("d%04d", i), Number: DirChannelMin + i, Name: fmt.Sprintf("Channel %04d", i),
			OwnerAgencyID: "ag00", Agencies: []string{"ag00"}, Enabled: true, ShareAll: true, TxPolicy: txEveryone}
		s.dirChannels[d.ID], s.dirByNumber[d.Number] = d, d
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.catalogChanged()
		for a := range s.agencies {
			s.catalogVersionFor(a)
		}
	}
}

// catalogVersionBench: one change, then one agency's catalog rebuilt.
func catalogVersionBench(s *Server) {
	s.catalogChanged()
	s.catalogVersionFor("ag00")
}
