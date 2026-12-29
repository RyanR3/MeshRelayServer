// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Roster v2: the list of who is online, as paged full lists and coalesced
// changes (docs/ROSTER.md is the wire specification; the vectors are in
// testdata/roster2_vectors.json).
//
// The old roster (0x11) is one datagram with the whole list, sent to every
// unit of the agency on every join and leave and every 10 s. That is O(N^2)
// bytes per join, and above about 900 units (macOS) or 6,500 (Linux) it
// cannot be sent at all. A client that sets HeartbeatFlagRoster2 gets instead:
//
//   - FULL: the list in pages of at most roster2MaxPacket bytes, after it
//     declares the flag, and when it asks (0x48, at most once per 5 s).
//   - DELTA: names added and removed since the last generation, at most one
//     per second per agency view (changes in between are merged).
//   - DIGEST: "at generation g you have n names", every minute (low-power
//     clients: on a packet sent anyway, and at least every 5 minutes).
//
// Every agency has one view: its own units bare, mutual-aid partners' units
// as "callsign (Agency name)", exactly the names of the old roster. The view's
// generation counts its changes; FULL and DIGEST describe the PUBLISHED state
// (the one the last delta brought clients to), so a client that has just been
// sent a FULL can apply the next delta.
//
// Clients without the flag keep the old 0x11 (server.go sendRoster), with one
// change: a list too long for one datagram is cut to the longest prefix that
// fits (own agency first, then alphabetical) instead of failing for everyone.

import (
	"encoding/binary"
	"errors"
	"log"
	"net"
	"sort"
	"sync"
	"time"
)

const (
	PacketTypeRoster2        byte = 0x47 // server -> client
	PacketTypeRoster2Request byte = 0x48 // client -> server

	// HeartbeatFlagRoster2: the client understands 0x47 and sends 0x48.
	HeartbeatFlagRoster2 byte = 0x20

	roster2Version    byte = 1
	roster2KindFull   byte = 0
	roster2KindDelta  byte = 1
	roster2KindDigest byte = 2

	// roster2MaxPacket: the largest 0x47 before sealing, so that the sealed
	// datagram (25 bytes more) never fragments on a 1,280-byte path.
	roster2MaxPacket = 1100

	roster2DigestEvery         = time.Minute     // normal clients
	roster2LowPowerDigestEvery = time.Minute     // low-power: on a packet sent anyway, at most this often
	roster2LowPowerDigestMax   = 5 * time.Minute // low-power: at least this often
	roster2RequestWindow       = 5 * time.Second // FULLs per client
	roster2MaxNames            = 20000           // the spec's client cap; the server never builds more
)

// roster2DeltaEvery: at most one delta per view per this
// (roster2State.deltaEvery replaces it in tests).
const roster2DeltaEvery = time.Second

const (
	roster2FullHead   = 7 + 6 // type ver kind gen | page count n
	roster2DeltaHead  = 7 + 8 // type ver kind gen | base nAdd nRemove
	roster2DigestSize = 7 + 2 // type ver kind gen | count
	roster2ReqSize    = 1 + 5 // type ver haveGen
	roster2NameMax    = 1100 - roster2FullHead - 2
)

// --- wire ------------------------------------------------------------------------

func roster2Header(kind byte, gen uint32, size int) []byte {
	b := make([]byte, 7, size)
	b[0], b[1], b[2] = PacketTypeRoster2, roster2Version, kind
	binary.BigEndian.PutUint32(b[3:7], gen)
	return b
}

func appendRosterName(b []byte, name string) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(len(name)))
	return append(b, name...)
}

// roster2FullPages splits names (in the order given) into FULL pages of at
// most roster2MaxPacket bytes. A name too long for any page is left out
// (callsigns and agency names are far shorter). An empty list is one page.
func roster2FullPages(gen uint32, names []string) [][]byte {
	var groups [][]string
	var cur []string
	size := roster2FullHead
	for _, n := range names {
		if len(n) > roster2NameMax {
			continue
		}
		if size+2+len(n) > roster2MaxPacket && len(cur) > 0 {
			groups = append(groups, cur)
			cur, size = nil, roster2FullHead
		}
		cur = append(cur, n)
		size += 2 + len(n)
	}
	if len(cur) > 0 || len(groups) == 0 {
		groups = append(groups, cur)
	}
	pages := make([][]byte, len(groups))
	for i, g := range groups {
		sz := roster2FullHead
		for _, n := range g {
			sz += 2 + len(n)
		}
		b := roster2Header(roster2KindFull, gen, sz)
		b = binary.BigEndian.AppendUint16(b, uint16(i))
		b = binary.BigEndian.AppendUint16(b, uint16(len(groups)))
		b = binary.BigEndian.AppendUint16(b, uint16(len(g)))
		for _, n := range g {
			b = appendRosterName(b, n)
		}
		pages[i] = b
	}
	return pages
}

// roster2Delta builds a DELTA; nil when it would be larger than
// roster2MaxPacket (the caller sends a FULL instead).
func roster2Delta(gen, base uint32, add, remove []string) []byte {
	sz := roster2DeltaHead
	for _, n := range add {
		sz += 2 + len(n)
	}
	for _, n := range remove {
		sz += 2 + len(n)
	}
	if sz > roster2MaxPacket {
		return nil
	}
	b := roster2Header(roster2KindDelta, gen, sz)
	b = binary.BigEndian.AppendUint32(b, base)
	b = binary.BigEndian.AppendUint16(b, uint16(len(add)))
	for _, n := range add {
		b = appendRosterName(b, n)
	}
	b = binary.BigEndian.AppendUint16(b, uint16(len(remove)))
	for _, n := range remove {
		b = appendRosterName(b, n)
	}
	return b
}

func roster2Digest(gen uint32, count int) []byte {
	b := roster2Header(roster2KindDigest, gen, roster2DigestSize)
	return binary.BigEndian.AppendUint16(b, uint16(count))
}

// SerializeRoster2Request is what a client sends (tests, vectors).
func SerializeRoster2Request(haveGen uint32) []byte {
	b := []byte{PacketTypeRoster2Request, roster2Version}
	return binary.BigEndian.AppendUint32(b, haveGen)
}

// Roster2Request is a parsed 0x48.
type Roster2Request struct {
	Version byte
	HaveGen uint32
}

// ParseRoster2Request parses a 0x48 body (after the type byte). A request of
// another version parses (the handler ignores it); a short one is an error.
func ParseRoster2Request(body []byte) (*Roster2Request, error) {
	if len(body) < 1 {
		return nil, errors.New("roster request too short")
	}
	r := &Roster2Request{Version: body[0]}
	if r.Version != roster2Version {
		return r, nil
	}
	if len(body) < 5 {
		return nil, errors.New("roster request too short")
	}
	r.HaveGen = binary.BigEndian.Uint32(body[1:5])
	return r, nil
}

// Roster2Packet is a parsed 0x47, as a client reads it (tests, vectors).
type Roster2Packet struct {
	Version   byte
	Kind      byte
	Gen       uint32
	PageIndex int
	PageCount int
	Names     []string // FULL
	BaseGen   uint32   // DELTA
	Add       []string // DELTA
	Remove    []string // DELTA
	Count     int      // DIGEST
}

var errRoster2Ignore = errors.New("roster2: ignore")

// ParseRoster2 parses a whole 0x47 packet the way the spec tells a client to:
// any version other than 1, any unknown kind and anything malformed or
// truncated is errRoster2Ignore (wrapped), never a panic.
func ParseRoster2(pkt []byte) (*Roster2Packet, error) {
	if len(pkt) < 7 || pkt[0] != PacketTypeRoster2 {
		return nil, errRoster2Ignore
	}
	p := &Roster2Packet{Version: pkt[1], Kind: pkt[2], Gen: binary.BigEndian.Uint32(pkt[3:7])}
	if p.Version != roster2Version {
		return p, errRoster2Ignore
	}
	r := pkt[7:]
	u16 := func() (int, bool) {
		if len(r) < 2 {
			return 0, false
		}
		v := int(binary.BigEndian.Uint16(r))
		r = r[2:]
		return v, true
	}
	names := func() ([]string, bool) {
		n, ok := u16()
		if !ok || n > len(r)/2 { // every name takes at least 2 bytes
			return nil, false
		}
		out := make([]string, 0, n)
		for i := 0; i < n; i++ {
			l, ok := u16()
			if !ok || l > len(r) {
				return nil, false
			}
			out = append(out, string(r[:l]))
			r = r[l:]
		}
		return out, true
	}
	switch p.Kind {
	case roster2KindFull:
		var ok1, ok2, ok3 bool
		p.PageIndex, ok1 = u16()
		p.PageCount, ok2 = u16()
		p.Names, ok3 = names()
		if !ok1 || !ok2 || !ok3 || p.PageCount < 1 || p.PageIndex >= p.PageCount {
			return p, errRoster2Ignore
		}
	case roster2KindDelta:
		if len(r) < 4 {
			return p, errRoster2Ignore
		}
		p.BaseGen = binary.BigEndian.Uint32(r)
		r = r[4:]
		var ok1, ok2 bool
		p.Add, ok1 = names()
		p.Remove, ok2 = names()
		if !ok1 || !ok2 {
			return p, errRoster2Ignore
		}
	case roster2KindDigest:
		var ok bool
		if p.Count, ok = u16(); !ok {
			return p, errRoster2Ignore
		}
	default:
		return p, errRoster2Ignore
	}
	return p, nil
}

// --- server state ------------------------------------------------------------------

// r2Client is one client's roster v2 bookkeeping (Client.r2), under s.mu.
type r2Client struct {
	gen        uint32    // the generation the server last brought it to
	lastFull   time.Time // last FULL sent (the request window)
	reqPending bool      // a request inside the window, answered at its end
	lastDigest time.Time
}

// r2View is one agency's view.
type r2View struct {
	mu        sync.Mutex
	gen       uint32              // generation of cur (counts every change seen)
	genSeq    uint32              // the last generation number given out (nextGen)
	cur       map[string]struct{} // the names now
	published bool
	pubGen    uint32
	pub       map[string]struct{} // the names clients were last brought to
	pages     [][]byte            // FULL pages of pub (built on first use)
	lastPub   time.Time
	timer     bool // a delayed publish is scheduled
	// extra: states newer than pub that a client was sent as a FULL
	// (roster2SendFull), by generation, until the next publish.
	extra      map[uint32]map[string]struct{}
	extraPages map[uint32][][]byte
}

type roster2State struct {
	mu    sync.Mutex
	views map[string]*r2View
	// truncNoted: agency -> when "old clients see a truncated roster" was
	// last logged (sendRoster).
	truncNoted map[string]time.Time
	deltaEvery time.Duration // 0 = roster2DeltaEvery (tests set it)
	// oldBursts: agency -> the last join/leave 0x11 burst (broadcastOldRoster).
	oldBursts map[string]*oldRosterBurst
}

type oldRosterBurst struct {
	last    time.Time
	pending bool
}

func (st *roster2State) deltaWindow() time.Duration {
	if st.deltaEvery > 0 {
		return st.deltaEvery
	}
	return roster2DeltaEvery
}

func (s *Server) r2ViewFor(agencyID string) *r2View {
	s.r2.mu.Lock()
	defer s.r2.mu.Unlock()
	if s.r2.views == nil {
		s.r2.views = map[string]*r2View{}
	}
	v := s.r2.views[agencyID]
	if v == nil {
		v = &r2View{}
		s.r2.views[agencyID] = v
	}
	return v
}

// rosterNamesLocked is the agency's roster: every online unit of the agency
// and of the agencies linked to it by mutual aid (dispatch consoles and radio
// gateways are not units), partners' units labelled with their agency's name.
// Own-agency names come first, each part sorted. Caller holds s.mu.
//
// A radio gateway (the login of an LMR bridge, ownLMRBridge) is reached on
// its channel only: listed, phones showed it in Contacts with call and text
// buttons and sent it their position every few seconds, all refused
// (handleDirectAudioPacket). Leaving it out of the names works for every
// app version. Its name stays reserved (the bridge's account).
func (s *Server) rosterNamesLocked(agencyID string) (names []string, own int) {
	visible := s.mutualAidAgenciesLocked(agencyID)
	gateways := s.gatewayKeysLocked()
	var partners []string
	s.eachClientOfLocked(visible, func(c *Client) {
		if isConsoleAddr(c.Addr) {
			return
		}
		if gateways[userKey(c.AgencyID, c.Username)] && s.isGatewayLogin(c) {
			return
		}
		if c.AgencyID == agencyID {
			names = append(names, c.Username)
			return
		}
		partners = append(partners, s.partnerLabelLocked(c))
	})
	sort.Strings(names)
	sort.Strings(partners)
	own = len(names)
	return append(names, partners...), own
}

// partnerLabelLocked: how a phone of another agency is shown c: "callsign
// (Agency name)", or the agency's id when it has no name. Caller holds s.mu.
func (s *Server) partnerLabelLocked(c *Client) string {
	return c.Username + rosterAgencySuffix + s.agencyNameLocked(c.AgencyID) + ")"
}

// gatewayKeysLocked: the client keys (userKey) of every LMR bridge's
// gateway login, nil when there are no bridges. A quick filter before
// isGatewayLogin, which also checks the account. Caller holds s.mu.
func (s *Server) gatewayKeysLocked() map[string]bool {
	if len(s.lmrBridges) == 0 {
		return nil
	}
	keys := make(map[string]bool, len(s.lmrBridges))
	for _, b := range s.lmrBridges {
		keys[userKey(b.ownerAgency(), b.Username)] = true
	}
	return keys
}

// lmrGatewaysChanged: a bridge was created or deleted, so a login that may be
// online became, or stopped being, a radio gateway, which the roster leaves
// out (rosterNamesLocked). The owner agency's roster and its mutual-aid
// partners' views are sent again now rather than at the next 10 s refresh.
// Call WITHOUT s.mu held.
func (s *Server) lmrGatewaysChanged(owner string) {
	if owner == "" {
		return
	}
	s.mu.RLock()
	linked := s.mutualAidAgenciesLocked(owner) // the owner included
	s.mu.RUnlock()
	// Partners' old (0x11) clients list the owner's units too.
	for a := range linked {
		s.broadcastOldRoster(a)
	}
	s.roster2RefreshLinked(owner)
}

// r2Target is a v2 client to send to.
type r2Target struct {
	addr *net.UDPAddr
	c    *Client
	gen  uint32 // c.r2.gen when the list was made (read under s.mu)
}

// r2RecipientsLocked: the agency's clients on roster v2. Caller holds s.mu.
func (s *Server) r2RecipientsLocked(agencyID string) []r2Target {
	var out []r2Target
	s.eachClientOfLocked(map[string]bool{agencyID: true}, func(c *Client) {
		if c.Roster2 && !isConsoleAddr(c.Addr) {
			out = append(out, r2Target{c.Addr, c, c.r2.gen})
		}
	})
	return out
}

func nameSet(names []string) map[string]struct{} {
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		if len(m) >= roster2MaxNames {
			break
		}
		m[n] = struct{}{}
	}
	return m
}

func sameNames(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for n := range a {
		if _, ok := b[n]; !ok {
			return false
		}
	}
	return true
}

func sortedNames(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for n := range m {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// nextGen: a new generation number for this view, never 0 (0 means "none"
// in a request) and never repeated in a server run. Caller holds v.mu.
func (v *r2View) nextGen() uint32 {
	v.genSeq++
	if v.genSeq == 0 {
		v.genSeq = 1
	}
	return v.genSeq
}

// fullPagesLocked: the FULL pages of the published state. Caller holds v.mu.
func (v *r2View) fullPagesLocked() [][]byte {
	if v.pages == nil {
		v.pages = roster2FullPages(v.pubGen, sortedNames(v.pub))
	}
	return v.pages
}

// diffNames: what turns from into to.
func diffNames(from, to map[string]struct{}) (add, remove []string) {
	for n := range to {
		if _, ok := from[n]; !ok {
			add = append(add, n)
		}
	}
	for n := range from {
		if _, ok := to[n]; !ok {
			remove = append(remove, n)
		}
	}
	sort.Strings(add)
	sort.Strings(remove)
	return add, remove
}

// roster2Refresh brings an agency's view up to date and tells its v2 clients:
// a delta at most once per roster2DeltaEvery (a change inside that time is
// published when it ends), or FULL pages when the change does not fit in one
// delta. Call it WITHOUT s.mu held.
func (s *Server) roster2Refresh(agencyID string) {
	if agencyID == "" {
		return
	}
	v := s.r2ViewFor(agencyID)
	v.mu.Lock()
	defer v.mu.Unlock()
	s.roster2UpdateLocked(v, agencyID)
}

// roster2UpdateLocked is roster2Refresh with v.mu held.
func (s *Server) roster2UpdateLocked(v *r2View, agencyID string) {
	s.mu.RLock()
	names, _ := s.rosterNamesLocked(agencyID)
	var targets []r2Target
	if v.published {
		targets = s.r2RecipientsLocked(agencyID)
	}
	s.mu.RUnlock()
	set := nameSet(names)
	if v.cur == nil || !sameNames(set, v.cur) {
		v.gen = v.nextGen()
		v.cur = set
	}
	now := time.Now()
	if !v.published {
		// Nobody has been sent this view yet: it is published as it is.
		v.published, v.pubGen, v.pub, v.pages, v.lastPub = true, v.gen, v.cur, nil, now
		return
	}
	if v.gen == v.pubGen {
		return
	}
	if wait := s.r2.deltaWindow() - now.Sub(v.lastPub); wait > 0 {
		s.roster2Later(v, agencyID, wait)
		return
	}
	// Publish: everything pending when it fits in one delta; otherwise the
	// departures and then the arrivals that fit, the rest in the next
	// window. A change too big for one delta used to go as FULL pages to
	// every v2 client of the view (about 46 pages each at 5,000 units), and
	// steady churn in a big agency made that happen every second.
	target, targetGen := v.cur, v.gen
	if add, remove := diffNames(v.pub, v.cur); roster2Delta(v.gen, v.pubGen, add, remove) == nil {
		chosenAdd, chosenRemove := fitDelta(add, remove)
		if len(chosenAdd)+len(chosenRemove) > 0 {
			target = make(map[string]struct{}, len(v.pub)+len(chosenAdd))
			for n := range v.pub {
				target[n] = struct{}{}
			}
			for _, n := range chosenRemove {
				delete(target, n)
			}
			for _, n := range chosenAdd {
				target[n] = struct{}{}
			}
			targetGen = v.nextGen()
			v.gen = v.nextGen() // the rest is still pending, under a newer number
		}
	}
	// Clients at the published generation get one delta; a client sent a
	// FULL of a newer, not yet published state (roster2SendFull) gets its
	// own delta from that state (none when it is already current).
	oldGen, oldPub, extra := v.pubGen, v.pub, v.extra
	v.pubGen, v.pub, v.pages, v.extra, v.extraPages, v.lastPub = targetGen, target, nil, nil, nil, now
	if v.gen != v.pubGen {
		s.roster2Later(v, agencyID, s.r2.deltaWindow())
	}
	build := func(base uint32, from map[string]struct{}) [][]byte {
		add, remove := diffNames(from, target)
		delta := roster2Delta(targetGen, base, add, remove)
		if delta == nil {
			return v.fullPagesLocked()
		}
		// A delta larger than the whole list goes as the list.
		if pages := v.fullPagesLocked(); len(pages) == 1 && len(pages[0]) < len(delta) {
			return pages
		}
		return [][]byte{delta}
	}
	if len(targets) == 0 {
		return
	}
	common := build(oldGen, oldPub)
	perGen := map[uint32][][]byte{}
	var fulls []*Client
	for _, t := range targets {
		out := common
		if t.gen == 0 {
			// It has declared the flag but its first FULL is still on
			// its way (roster2SendFull): a delta now could only make it
			// ask for another.
			continue
		}
		if g := t.gen; g != oldGen {
			if g == targetGen {
				continue // its FULL was of exactly this state
			}
			if from, ok := extra[g]; ok {
				o, done := perGen[g]
				if !done {
					o = build(g, from)
					perGen[g] = o
				}
				out = o
			}
		}
		for _, p := range out {
			s.sendPacket(p, t.addr)
		}
		if out[0][2] == roster2KindFull {
			fulls = append(fulls, t.c)
		}
	}
	s.mu.Lock()
	for _, t := range targets {
		if t.gen != 0 && t.c.r2.gen == t.gen { // not reset or re-sent meanwhile
			t.c.r2.gen = targetGen
		}
	}
	for _, c := range fulls {
		c.r2.lastFull = now
	}
	s.mu.Unlock()
}

// roster2Later publishes the view's pending change after wait (once; a
// publish already scheduled covers it). Caller holds v.mu.
func (s *Server) roster2Later(v *r2View, agencyID string, wait time.Duration) {
	if v.timer {
		return
	}
	v.timer = true
	time.AfterFunc(wait, func() {
		v.mu.Lock()
		v.timer = false
		v.mu.Unlock()
		s.roster2Refresh(agencyID)
	})
}

// fitDelta: the departures, then the arrivals, that fit in one delta.
func fitDelta(add, remove []string) (chosenAdd, chosenRemove []string) {
	size := roster2DeltaHead
	for _, n := range remove {
		if size+2+len(n) > roster2MaxPacket {
			break
		}
		size += 2 + len(n)
		chosenRemove = append(chosenRemove, n)
	}
	if len(chosenRemove) == len(remove) {
		for _, n := range add {
			if size+2+len(n) > roster2MaxPacket {
				break
			}
			size += 2 + len(n)
			chosenAdd = append(chosenAdd, n)
		}
	}
	return chosenAdd, chosenRemove
}

// roster2RefreshLinked refreshes the agency's view and the views of every
// agency linked to it (their views list its units).
func (s *Server) roster2RefreshLinked(agencyID string) {
	if agencyID == "" {
		return
	}
	s.mu.RLock()
	linked := s.mutualAidAgenciesLocked(agencyID)
	s.mu.RUnlock()
	s.roster2Refresh(agencyID)
	for a := range linked {
		if a != agencyID {
			s.roster2Refresh(a)
		}
	}
}

// roster2SendFull sends one client (it declared the flag, or asked) a FULL
// of the view as it is now, with the same names a 0x11 sent now would carry
// (the joining unit itself included), and starts its request window. When
// that state is not published yet (a change inside the delta window), the
// next publish brings this client on with a delta from it. Call WITHOUT s.mu
// held.
func (s *Server) roster2SendFull(c *Client) int {
	s.mu.RLock()
	agencyID, addr := c.AgencyID, c.Addr
	s.mu.RUnlock()
	if agencyID == "" || addr == nil {
		return 0
	}
	v := s.r2ViewFor(agencyID)
	v.mu.Lock()
	s.roster2UpdateLocked(v, agencyID)
	var pages [][]byte
	if v.gen == v.pubGen {
		pages = v.fullPagesLocked()
	} else {
		if v.extra == nil {
			v.extra = map[uint32]map[string]struct{}{}
			v.extraPages = map[uint32][][]byte{}
		}
		v.extra[v.gen] = v.cur
		pages = v.extraPages[v.gen]
		if pages == nil {
			pages = roster2FullPages(v.gen, sortedNames(v.cur))
			v.extraPages[v.gen] = pages
		}
	}
	gen := v.gen
	sent := 0
	for _, p := range pages {
		s.sendPacket(p, addr)
		sent += len(p)
	}
	// The client's generation is set before v.mu is released, so the next
	// publish sees it.
	s.mu.Lock()
	c.r2.gen = gen
	c.r2.lastFull = time.Now()
	c.r2.lastDigest = c.r2.lastFull // a FULL says all a digest would
	s.mu.Unlock()
	v.mu.Unlock()
	return sent
}

// handleRoster2Request answers a 0x48: the FULL at once, or at the end of the
// client's request window when it had one within roster2RequestWindow.
func (s *Server) handleRoster2Request(req *Roster2Request, addr *net.UDPAddr) {
	if req == nil || req.Version != roster2Version || !s.isAuthenticated(addr) {
		return
	}
	// The requesting record: found among its own agency's records, under
	// the read lock (a scan of every client under the write lock, per
	// request, stalled the whole server when many phones asked at once).
	var c *Client
	s.mu.RLock()
	s.eachClientAtLocked(addr.String(), func(x *Client) {
		if c == nil && x.Roster2 && sameUDPAddr(x.Addr, addr) {
			c = x
		}
	})
	s.mu.RUnlock()
	if c == nil {
		return
	}
	s.mu.Lock()
	if !c.Roster2 || s.clients[userKey(c.AgencyID, c.Username)] != c {
		s.mu.Unlock()
		return
	}
	// The account's budget for requested FULLs (large_replies.go).
	account := c.Account
	if account == "" {
		account = userKey(c.AgencyID, c.Username)
	}
	// Its session's and its account's budgets (large_replies.go): past
	// them the FULL waits until they have refilled, as within the 5 s
	// window below.
	session := addr.String()
	wait := roster2RequestWindow - time.Since(c.r2.lastFull)
	if bw := s.largeReplies.wait(session, account, time.Now()); bw > 0 && bw > wait {
		wait = bw
		s.logEvery("r2req#"+account, "Roster request from %q [%s] at %s delayed %v: the phone's or its account's budget for large replies is spent",
			c.Username, c.AgencyID, addr, bw.Round(time.Second))
	}
	if wait > 0 {
		if !c.r2.reqPending {
			c.r2.reqPending = true
			time.AfterFunc(wait, func() {
				s.mu.Lock()
				c.r2.reqPending = false
				live := c.Roster2 && s.clients[userKey(c.AgencyID, c.Username)] == c
				s.mu.Unlock()
				if live {
					s.largeReplies.charge(session, account, s.roster2SendFull(c), time.Now())
				}
			})
		}
		s.mu.Unlock()
		return
	}
	c.r2.lastFull = time.Now() // claimed now: a second request right behind waits
	s.mu.Unlock()
	s.largeReplies.charge(session, account, s.roster2SendFull(c), time.Now())
}

// roster2Digests is the safety net, from the 10 s tick: a DIGEST every
// roster2DigestEvery to normal v2 clients, and to low-power ones when
// roster2LowPowerDigestMax passed without one riding on another packet.
func (s *Server) roster2Digests(now time.Time) {
	type due struct {
		addr   *net.UDPAddr
		agency string
	}
	var list []due
	s.mu.Lock()
	for _, c := range s.clients {
		if !c.Roster2 || isConsoleAddr(c.Addr) {
			continue
		}
		every := roster2DigestEvery
		if c.LowPower {
			every = roster2LowPowerDigestMax
		}
		if now.Sub(c.r2.lastDigest) >= every {
			c.r2.lastDigest = now
			list = append(list, due{c.Addr, c.AgencyID})
		}
	}
	s.mu.Unlock()
	digests := map[string][]byte{}
	for _, d := range list {
		p, ok := digests[d.agency]
		if !ok {
			p = s.roster2DigestFor(d.agency)
			digests[d.agency] = p
		}
		if p != nil {
			s.sendPacket(p, d.addr)
		}
	}
}

// roster2DigestFor: the DIGEST of an agency's published view (nil if none).
func (s *Server) roster2DigestFor(agencyID string) []byte {
	v := s.r2ViewFor(agencyID)
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.published {
		return nil
	}
	return roster2Digest(v.pubGen, len(v.pub))
}

// roster2Piggyback: a low-power v2 client is being sent a packet anyway (its
// keepalive, its heartbeat answer): a DIGEST rides along at most once per
// roster2LowPowerDigestEvery. Call WITHOUT s.mu held.
func (s *Server) roster2Piggyback(c *Client, now time.Time) {
	s.mu.Lock()
	if !c.Roster2 || now.Sub(c.r2.lastDigest) < roster2LowPowerDigestEvery {
		s.mu.Unlock()
		return
	}
	c.r2.lastDigest = now
	agencyID, addr := c.AgencyID, c.Addr
	s.mu.Unlock()
	if p := s.roster2DigestFor(agencyID); p != nil {
		s.sendPacket(p, addr)
	}
}

// --- old clients (0x11) -----------------------------------------------------------

// broadcastOldRoster sends the agency's old clients the 0x11 after a join or
// leave: at once when none went out in the last second, else once when that
// second ends, for all the changes in it. Each one goes to every old client
// of the agency, so a sign-in storm sent one per join: O(N^2) bytes (10 MB
// per join at 1,000 units). The list a client ends with is the same.
func (s *Server) broadcastOldRoster(agencyID string) {
	window := s.r2.deltaWindow()
	now := time.Now()
	s.r2.mu.Lock()
	if s.r2.oldBursts == nil {
		s.r2.oldBursts = map[string]*oldRosterBurst{}
	}
	b := s.r2.oldBursts[agencyID]
	if b == nil {
		b = &oldRosterBurst{}
		s.r2.oldBursts[agencyID] = b
	}
	if wait := window - now.Sub(b.last); wait > 0 {
		if !b.pending {
			b.pending = true
			time.AfterFunc(wait, func() {
				s.r2.mu.Lock()
				b.pending = false
				b.last = time.Now()
				s.r2.mu.Unlock()
				s.sendRoster(agencyID, true)
			})
		}
		s.r2.mu.Unlock()
		return
	}
	b.last = now
	s.r2.mu.Unlock()
	s.sendRoster(agencyID, true)
}

// maxDatagramPayload is the largest UDP payload this system sends.
// Linux (IPv4): 65,507. macOS limits datagrams to 9,216 by default
// (net.inet.udp.maxdgram).
var maxDatagramPayload = func() int {
	if goosDarwin {
		return 9216
	}
	return 65507
}()

// secOverhead: what sealing adds (0x44, session, counter, tag).
const secOverhead = 9 + 16

// oldRosterPacket builds the 0x11 for names (own agency first), cut to the
// longest prefix that one datagram carries once sealed. truncated reports a
// cut.
func oldRosterPacket(names []string) (pkt []byte, truncated bool) {
	return oldRosterPacketFor(names, maxDatagramPayload)
}

// oldRosterPacketFor is oldRosterPacket for a datagram payload of maxPayload.
func oldRosterPacketFor(names []string, maxPayload int) (pkt []byte, truncated bool) {
	limit := maxPayload - secOverhead
	size := 3
	n := 0
	for _, name := range names {
		if size+2+len(name) > limit || n >= 32767 {
			truncated = true
			break
		}
		size += 2 + len(name)
		n++
	}
	return SerializeRosterPacket(names[:n]), truncated
}

// noteOldRosterTruncated logs, once per agency per 10 minutes, that its old
// clients see a cut roster.
func (s *Server) noteOldRosterTruncated(agencyID string, shown, total int) {
	now := time.Now()
	s.r2.mu.Lock()
	if s.r2.truncNoted == nil {
		s.r2.truncNoted = map[string]time.Time{}
	}
	last, ok := s.r2.truncNoted[agencyID]
	if ok && now.Sub(last) < 10*time.Minute {
		s.r2.mu.Unlock()
		return
	}
	s.r2.truncNoted[agencyID] = now
	s.r2.mu.Unlock()
	log.Printf("Roster of agency %s: %d units online, too many for one datagram; apps without roster v2 see the first %d (own agency first, alphabetical). Update the apps (roster v2) for the full list.",
		agencyID, total, shown)
}
