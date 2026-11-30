// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// docHex returns the bytes of the ```hex <label> block in the protocol
// document.
func docHex(t *testing.T, label string) []byte {
	t.Helper()
	doc, err := os.ReadFile("docs/SHARED_CHANNELS.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```hex " + label + "\n(.*?)```").FindSubmatch(doc)
	if m == nil {
		t.Fatalf("no ```hex %s block in docs/SHARED_CHANNELS.md", label)
	}
	b, err := hex.DecodeString(strings.Join(strings.Fields(string(m[1])), ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCatalogDocumentExample(t *testing.T) {
	req := &CatalogRequest{RequestID: 7, Callsign: "Engine1", Offset: 0, Limit: 20, Kinds: catalogFilterDir | catalogFilterLMR, Search: "north"}
	if got, want := SerializeCatalogRequest(req), docHex(t, "request"); !bytes.Equal(got, want) {
		t.Fatalf("request:\n got %x\nwant %x", got, want)
	}
	parsed, err := ParseCatalogRequest(docHex(t, "request")[1:])
	if err != nil || parsed.RequestID != 7 || parsed.Callsign != "Engine1" || parsed.Limit != 20 || parsed.Kinds != 3 || parsed.Search != "north" || len(parsed.IDs) != 0 {
		t.Fatalf("request decode: %v %+v", err, parsed)
	}
	resp := &CatalogResponse{RequestID: 7, Version: 3, Total: 2, Entries: []CatalogEntry{
		{Kind: catalogKindDir, ID: "a1b2c3d4e5f60718", Number: 25000, Name: "County 1", Owner: "Example Fire", Area: "North", Service: "fire", Flags: catalogFlagCanTalk | catalogFlagOnline},
		{Kind: catalogKindLMR, ID: "0f1e2d3c4b5a6978", Number: 100, Name: "North VHF", Owner: "Example Fire", Flags: catalogFlagOnline | catalogFlagLocation, Lat: 41.5, Lon: -74.25},
	}}
	want := docHex(t, "response")
	if got := SerializeCatalogResponse(resp); !bytes.Equal(got, want) {
		t.Fatalf("response:\n got %x\nwant %x", got, want)
	}
	if len(want) != 149 {
		t.Fatalf("document says 149 bytes, example is %d", len(want))
	}
	dec, err := ParseCatalogResponse(want)
	if err != nil || dec.Version != 3 || dec.Total != 2 || len(dec.Entries) != 2 || dec.Entries[0].Number != 25000 ||
		dec.Entries[0].Area != "North" || dec.Entries[1].Lat != 41.5 || dec.Entries[1].Lon != -74.25 {
		t.Fatalf("response decode: %v %+v", err, dec)
	}
	if got := buildCatalogChanged(4); !bytes.Equal(got, docHex(t, "changed")) {
		t.Fatalf("changed: %x", got)
	}
	// The packet types and the flag bit the document names.
	if PacketTypeCatalogRequest != 0x38 || PacketTypeCatalogResponse != 0x39 || PacketTypeCatalogChanged != 0x3A || HeartbeatFlagCatalog != 0x04 {
		t.Fatal("packet types or flag changed: update docs/SHARED_CHANNELS.md")
	}
	// Parsed through the normal packet path, with padding after the ids.
	typ, p, err := ParsePacket(append(docHex(t, "request"), make([]byte, 300)...))
	if err != nil || typ != PacketTypeCatalogRequest || p.(*CatalogRequest).WireLen != len(docHex(t, "request"))+300 {
		t.Fatalf("ParsePacket: %v", err)
	}
}

// catalogServer: agencies a1, a2, a3 (a3 hidden); signed-in phones a1:alice,
// a1:guest (an invited guest), a2:bob, all catalog-capable.
func catalogServer(t *testing.T) (*Server, *secSink, map[string]*net.UDPAddr) {
	t.Helper()
	s, sink := newSecTestServer(t)
	s.monIndex = map[int]map[string]struct{}{}
	s.config.DirChannelFile = t.TempDir() + "/dir.json"
	s.agencies["a3"] = &Agency{ID: "a3", Name: "Agency a3"}
	s.ensureAgencyChannels("a3")
	addrs := map[string]*net.UDPAddr{}
	exp := time.Now().Add(time.Hour)
	port := 7300
	for _, w := range []struct{ agency, name string }{{"a1", "alice"}, {"a1", "guest"}, {"a2", "bob"}} {
		addUser(s, w.agency, w.name, w.name+"-password-123")
		if w.name == "guest" {
			s.users[userKey("a1", "guest")].GuestExpiresAt = &exp
		}
		a := &net.UDPAddr{IP: net.IPv4(10, 0, 2, byte(port-7300)), Port: port}
		port++
		loginWith(t, s, sink, a, w.name, w.agency, w.name+"-password-123", 0)
		join(s, a, w.name, 0)
		s.handleHeartbeat(&HeartbeatPacket{Username: w.name, Flags: HeartbeatFlagCatalog}, a)
		addrs[w.name] = a
	}
	sink.reset()
	return s, sink, addrs
}

func fetchCatalog(t *testing.T, s *Server, sink *secSink, addr *net.UDPAddr, callsign string, req CatalogRequest) *CatalogResponse {
	t.Helper()
	req.Callsign = callsign
	if req.WireLen == 0 {
		req.WireLen = 400
	}
	s.catalog.limiter = nil // tests ask quickly
	// Tests change the maps directly; in the server every such change is
	// saved, and the save bumps the change counter.
	s.catalogChanged()
	s.handleCatalogRequest(&req, addr)
	for _, p := range sink.take(addr) {
		if p[0] == PacketTypeCatalogResponse {
			if len(p) > catalogMaxResponse {
				t.Fatalf("response of %d bytes", len(p))
			}
			resp, err := ParseCatalogResponse(p)
			if err != nil {
				t.Fatal(err)
			}
			return resp
		}
	}
	return nil
}

func TestCatalogPermissionFiltering(t *testing.T) {
	s, sink, addrs := catalogServer(t)
	open := addDir(t, s, dirCreateSpec{Name: "Open", Owner: "a2", ShareAll: true, TxPolicy: txEveryone})
	addDir(t, s, dirCreateSpec{Name: "A2 only", Owner: "a2", TxPolicy: txEveryone})
	ownerOnly := addDir(t, s, dirCreateSpec{Name: "A1 owner", Owner: "a1", TxPolicy: txOwner})
	s.mu.Lock()
	ownerOnly.Agencies = append(ownerOnly.Agencies, "a2")
	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Username: "gwlogin", OwnerAgencyID: "a1", Agencies: []string{"a1"}, Channel: 100, Enabled: true, TxPolicy: LMRTxOwner}
	s.zelloBridges["z1"] = &ZelloBridge{ID: "z1", Name: "Z", Network: "secretnet", Username: "zbot", Password: "pw", AgencyID: "a2", OwnerAgencyID: "a2", Enabled: true,
		Mappings: []ZelloMapping{{ZelloChannel: "Ops", MeshChannel: 150, AgencyID: "a2", ExtraAgencies: []string{"a1"}, TxPolicy: txEveryone}}}
	s.mutualAidLinks["m1"] = &MutualAidLink{ID: "m1", Channel: 50, ChannelName: "Patch", Active: true, Agencies: []string{"a1", "a3"}}
	s.mu.Unlock()

	kinds := func(r *CatalogResponse) map[string]CatalogEntry {
		out := map[string]CatalogEntry{}
		for _, e := range r.Entries {
			out[e.Name] = e
		}
		return out
	}
	a1 := kinds(fetchCatalog(t, s, sink, addrs["alice"], "alice", CatalogRequest{}))
	if len(a1) != 5 || a1["A2 only"].Name != "" {
		t.Fatalf("a1 catalog: %v", a1)
	}
	if a1["Open"].Flags&catalogFlagCanTalk == 0 || a1["A1 owner"].Flags&catalogFlagCanTalk == 0 ||
		a1["Ops"].Flags&catalogFlagCanTalk == 0 || a1["Patch"].Kind != catalogKindMutualAid || a1["LMR Bridge"].Kind != catalogKindLMR {
		t.Fatalf("a1 can-talk / kinds: %v", a1)
	}
	if a1["LMR Bridge"].Flags&catalogFlagOnline != 0 || a1["Open"].Flags&catalogFlagOnline == 0 {
		t.Fatal("online flags wrong")
	}
	g := kinds(fetchCatalog(t, s, sink, addrs["guest"], "guest", CatalogRequest{}))
	if g["Open"].Flags&catalogFlagCanTalk != 0 || g["Ops"].Flags&catalogFlagCanTalk != 0 {
		t.Fatal("a guest may talk where guests are not allowed")
	}
	s.mu.Lock()
	open.AllowGuests = true
	s.mu.Unlock()
	if g := kinds(fetchCatalog(t, s, sink, addrs["guest"], "guest", CatalogRequest{})); g["Open"].Flags&catalogFlagCanTalk == 0 {
		t.Fatal("guest still refused where guests are allowed")
	}
	a2 := kinds(fetchCatalog(t, s, sink, addrs["bob"], "bob", CatalogRequest{}))
	if len(a2) != 4 || a2["A1 owner"].Flags&catalogFlagCanTalk != 0 || a2["Patch"].Name != "" || a2["LMR Bridge"].Name != "" {
		t.Fatalf("a2 catalog: %v", a2)
	}
	// Never a gateway login, a Zello network, credentials or account keys.
	s.handleCatalogRequest(&CatalogRequest{Callsign: "alice", WireLen: 400}, addrs["alice"])
	for _, p := range sink.take(addrs["alice"]) {
		for _, secret := range []string{"gwlogin", "secretnet", "zbot", "a1:alice", "a2:"} {
			if bytes.Contains(p, []byte(secret)) {
				t.Fatalf("catalog carried %q", secret)
			}
		}
	}
	// A request for another callsign from this address: no answer.
	s.catalog.limiter = nil
	s.handleCatalogRequest(&CatalogRequest{Callsign: "bob", WireLen: 400}, addrs["alice"])
	if len(sink.take(addrs["alice"])) != 0 || len(sink.take(addrs["bob"])) != 0 {
		t.Fatal("answered a request naming another phone's callsign")
	}
}

func TestCatalogPagingSearchAndIDs(t *testing.T) {
	s, sink, addrs := catalogServer(t)
	long := strings.Repeat("Ω", 16) // 32 characters of two bytes each
	for i := 0; i < 1000; i++ {
		addDir(t, s, dirCreateSpec{Name: fmt.Sprintf("%s%04d", long[:len(long)-8], i), Area: fmt.Sprintf("County %02d %s", i%37, strings.Repeat("x", 40)),
			Owner: "a1", ShareAll: true, TxPolicy: txEveryone})
	}
	seen := map[string]bool{}
	var order []string
	offset := uint32(0)
	pages := 0
	for {
		r := fetchCatalog(t, s, sink, addrs["bob"], "bob", CatalogRequest{Offset: offset, Limit: 50, WireLen: 500})
		if r == nil || r.Total != 1000 {
			t.Fatalf("page at %d: %+v", offset, r)
		}
		if len(r.Entries) == 0 {
			break
		}
		for _, e := range r.Entries {
			if seen[e.ID] {
				t.Fatalf("entry %s twice", e.ID)
			}
			seen[e.ID] = true
			order = append(order, strings.ToLower(e.Area)+"\x00"+strings.ToLower(e.Name)+"\x00"+e.ID)
		}
		offset += uint32(len(r.Entries))
		pages++
		if offset >= r.Total {
			break
		}
	}
	if len(seen) != 1000 || pages < 20 {
		t.Fatalf("%d entries in %d pages", len(seen), pages)
	}
	for i := 1; i < len(order); i++ {
		if order[i-1] > order[i] {
			t.Fatal("pages not in (area, name, id) order")
		}
	}
	// A small request on a non-secure link gets an answer no larger.
	r := fetchCatalog(t, s, sink, addrs["bob"], "bob", CatalogRequest{Limit: 50, WireLen: 120})
	if b := SerializeCatalogResponse(r); len(b) > 120 {
		t.Fatalf("a 120-byte request got %d bytes", len(b))
	}
	// Search: area, case-insensitive.
	r = fetchCatalog(t, s, sink, addrs["bob"], "bob", CatalogRequest{Search: "COUNTY 05", Limit: 50})
	if r.Total == 0 || r.Total > 30 {
		t.Fatalf("search total %d", r.Total)
	}
	for _, e := range r.Entries {
		if !strings.Contains(e.Area, "County 05") {
			t.Fatalf("search returned %q", e.Area)
		}
	}
	// Kind filter: no LMR here.
	if r := fetchCatalog(t, s, sink, addrs["bob"], "bob", CatalogRequest{Kinds: catalogFilterLMR}); r.Total != 0 {
		t.Fatal("kind filter ignored")
	}
	// Id lookup: two real ids and one unknown.
	var ids []string
	for id := range seen {
		ids = append(ids, id)
		if len(ids) == 2 {
			break
		}
	}
	r = fetchCatalog(t, s, sink, addrs["bob"], "bob", CatalogRequest{IDs: append(ids, "nope"), Search: "zzz"})
	if r.Total != 2 || len(r.Entries) != 2 {
		t.Fatalf("id lookup: %+v", r)
	}
}

func TestCatalogVersion(t *testing.T) {
	s, sink, addrs := catalogServer(t)
	// Each change goes through a save in the server, which bumps the change
	// counter; here the counter is bumped as the save would.
	v := func(agency string) uint32 { return s.catalogVersionFor(agency) }
	base1, base2 := v("a1"), v("a2")
	s.catalogChanged()
	if v("a1") != base1 || v("a2") != base2 {
		t.Fatal("version moved with nothing changed")
	}
	d := addDir(t, s, dirCreateSpec{Name: "A", Owner: "a1", TxPolicy: txNone})
	s.catalogChanged()
	if v("a1") == base1 || v("a2") != base2 {
		t.Fatal("a channel only a1 sees moved a2's version, or not a1's")
	}
	steps := []struct {
		name       string
		do         func()
		bumpA1, a2 bool
	}{
		{"rename a1's channel", func() { d.Name = "B" }, true, false},
		{"share it with a2", func() { d.Agencies = append(d.Agencies, "a2") }, false, true},
		{"who can talk", func() { d.TxPolicy = txEveryone }, true, true},
		{"LMR bridge for a1", func() {
			s.lmrBridges["b"] = &LMRBridge{ID: "b", Username: "gw", OwnerAgencyID: "a1", Agencies: []string{"a1"}, Channel: 101, Enabled: true}
		}, true, false},
		{"mutual aid link a1+a2", func() {
			s.mutualAidLinks["m"] = &MutualAidLink{ID: "m", Channel: 60, Active: true, Agencies: []string{"a1", "a2"}}
		}, true, true},
		{"owner agency renamed", func() { s.agencies["a1"].Name = "Renamed" }, true, true},
		{"an agency no catalog names renamed", func() { s.agencies["a3"].Name = "Other" }, false, false},
		{"user added", func() { s.users[userKey("a1", "zed")] = &UserAccount{Username: "zed", AgencyID: "a1"} }, false, false},
		{"talkgroup renamed", func() { s.agencies["a1"].ChannelNames = map[int]string{0: "Main"} }, false, false},
		{"phone joins channel 3", func() { s.clients[userKey("a1", "alice")].Channel = 3 }, false, false},
		{"disable", func() { d.Enabled = false }, true, true},
	}
	for _, st := range steps {
		b1, b2 := v("a1"), v("a2")
		s.mu.Lock()
		st.do()
		s.mu.Unlock()
		s.catalogChanged()
		if moved := v("a1") != b1; moved != st.bumpA1 {
			t.Errorf("%s: a1 version moved = %v, want %v", st.name, moved, st.bumpA1)
		}
		if moved := v("a2") != b2; moved != st.a2 {
			t.Errorf("%s: a2 version moved = %v, want %v", st.name, moved, st.a2)
		}
	}
	// A response carries the requester's agency version.
	if r := fetchCatalog(t, s, sink, addrs["bob"], "bob", CatalogRequest{}); r.Version != v("a2") {
		t.Fatalf("response version %d, a2's is %d", r.Version, v("a2"))
	}

	// Notices: only to the agencies whose catalog changed, only to capable
	// phones, throttled.
	sink.reset()
	s.catalogTick() // first look: records the versions
	s.catalog.lastNotice = time.Time{}
	s.mu.Lock()
	s.lmrBridges["b"].ChannelName = "Only a1 sees this"
	s.mu.Unlock()
	s.catalogChanged()
	s.catalogTick()
	if sink.countType(addrs["alice"], PacketTypeCatalogChanged) != 1 || sink.countType(addrs["bob"], PacketTypeCatalogChanged) != 0 {
		t.Fatal("CATALOG_CHANGED not sent to (only) the agency whose catalog changed")
	}
	s.mu.Lock()
	s.lmrBridges["b"].ChannelName = "Again"
	s.mu.Unlock()
	s.catalogChanged()
	s.catalogTick()
	if sink.countType(addrs["alice"], PacketTypeCatalogChanged) != 0 {
		t.Fatal("CATALOG_CHANGED not throttled")
	}
	s.catalog.lastNotice = time.Time{}
	s.handleHeartbeat(&HeartbeatPacket{Username: "alice", Flags: 0}, addrs["alice"])
	sink.reset()
	s.catalogTick()
	if sink.countType(addrs["alice"], PacketTypeCatalogChanged) != 0 {
		t.Fatal("CATALOG_CHANGED sent to a phone without the capability")
	}
}

func TestCatalogRateLimit(t *testing.T) {
	s, sink, addrs := catalogServer(t)
	for i := 0; i < 100; i++ {
		s.handleCatalogRequest(&CatalogRequest{Callsign: "alice", WireLen: 400}, addrs["alice"])
	}
	if n := sink.countType(addrs["alice"], PacketTypeCatalogResponse); n > catalogReqBurst+2 {
		t.Fatalf("%d answers to 100 quick requests", n)
	}
	// Unauthenticated: nothing.
	stranger := &net.UDPAddr{IP: net.IPv4(10, 9, 9, 1), Port: 1}
	s.handleCatalogRequest(&CatalogRequest{Callsign: "alice", WireLen: 400}, stranger)
	if len(sink.take(stranger)) != 0 {
		t.Fatal("answered an address that is not signed in")
	}
}
