// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The channel catalog: the channels a phone's agency may use beyond its own
// talkgroups, fetched by the phone a page at a time instead of announced at
// sign-in. docs/SHARED_CHANNELS.md is the wire specification; keep the two
// in step (catalog_test.go decodes the document's example bytes).
//
// Only a phone that declared HeartbeatFlagCatalog is ever sent a catalog
// packet. Its requests are answered; everything else is unchanged for every
// phone, so an older app behaves exactly as before.
//
// Kinds: shared ("directory") channels, LMR bridges, Zello mappings and
// active mutual-aid links that reach the phone's agency. Agency talkgroups
// are not in it. An entry never carries a gateway login, a credential, a
// Zello network name or an account key.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	PacketTypeCatalogRequest  byte = 0x38 // phone -> server
	PacketTypeCatalogResponse byte = 0x39 // server -> phone
	PacketTypeCatalogChanged  byte = 0x3A // server -> phone: the catalog version changed
)

// Kind codes on the wire, and the request's kind-filter bits.
const (
	catalogKindDir       byte = 1
	catalogKindLMR       byte = 2
	catalogKindZello     byte = 3
	catalogKindMutualAid byte = 4

	catalogFilterDir       byte = 0x01
	catalogFilterLMR       byte = 0x02
	catalogFilterZello     byte = 0x04
	catalogFilterMutualAid byte = 0x08
)

// Entry flags.
const (
	catalogFlagCanTalk  byte = 0x01
	catalogFlagOnline   byte = 0x02
	catalogFlagLocation byte = 0x04
	// catalogFlagImage: a 16-byte channel image id follows the entry
	// (after the location when there is one). Only ever set for a client
	// that declared HeartbeatFlagImages (channel_images.go).
	catalogFlagImage byte = 0x08
	// catalogFlagRadio: a shared channel with an LMR radio linked into it
	// (lmr_shared_link.go): the radio's traffic is heard on it. No bytes
	// follow; clients that do not know the bit ignore it.
	catalogFlagRadio byte = 0x10
	// catalogFlagRadioTalk: THIS client's talk on the channel also goes out
	// over that radio: the channel lets it talk (0x01) and the owner turned
	// transmitting over the radio on. The shared channel's own rules decide;
	// the bridge's policy is not consulted. Only with 0x01 and 0x10.
	catalogFlagRadioTalk byte = 0x20
)

const (
	catalogMaxResponse  = 1200 // bytes, whole packet: one datagram, never fragmented
	catalogDefaultLimit = 50
	catalogMaxLimit     = 50
	catalogMaxIDs       = 32
	catalogMaxSearch    = 64 // bytes

	// String caps in an entry (bytes, cut on a UTF-8 boundary).
	catalogMaxID      = 64
	catalogMaxName    = 128
	catalogMaxOwner   = 64
	catalogMaxArea    = 64
	catalogMaxService = 24

	catalogNoticeGap = 5 * time.Second // at most one CATALOG_CHANGED per this
	catalogRecheck   = 2 * time.Second // version recomputed at least this often
)

// CatalogRequest is a parsed 0x38.
type CatalogRequest struct {
	RequestID uint32
	Callsign  string
	Offset    uint32
	Limit     uint16
	Kinds     byte
	Search    string
	IDs       []string
	WireLen   int // whole packet, type byte included (for the size budget)
}

// ParseCatalogRequest parses the body after the type byte:
//
//	u32 request_id | str callsign | u32 offset | u16 limit | u8 kinds |
//	str search | u16 id_count | str id * id_count | padding (ignored)
//
// str = u16 byte length + UTF-8, big-endian like every MeshRelay packet.
func ParseCatalogRequest(data []byte) (*CatalogRequest, error) {
	r := bytes.NewReader(data)
	var req CatalogRequest
	if err := binary.Read(r, binary.BigEndian, &req.RequestID); err != nil {
		return nil, err
	}
	var err error
	if req.Callsign, err = getStr(r); err != nil {
		return nil, err
	}
	if err := binary.Read(r, binary.BigEndian, &req.Offset); err != nil {
		return nil, err
	}
	if err := binary.Read(r, binary.BigEndian, &req.Limit); err != nil {
		return nil, err
	}
	if req.Kinds, err = r.ReadByte(); err != nil {
		return nil, err
	}
	if req.Search, err = getStr(r); err != nil {
		return nil, err
	}
	if len(req.Search) > catalogMaxSearch {
		return nil, errors.New("catalog search too long")
	}
	var n uint16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return nil, err
	}
	if n > catalogMaxIDs {
		return nil, errors.New("too many catalog ids")
	}
	for i := 0; i < int(n); i++ {
		id, err := getStr(r)
		if err != nil {
			return nil, err
		}
		req.IDs = append(req.IDs, id)
	}
	return &req, nil
}

// SerializeCatalogRequest builds a 0x38 (the phone's side; used by tests and
// the protocol document's example).
func SerializeCatalogRequest(req *CatalogRequest) []byte {
	buf := new(bytes.Buffer)
	buf.WriteByte(PacketTypeCatalogRequest)
	binary.Write(buf, binary.BigEndian, req.RequestID)
	putStr(buf, req.Callsign)
	binary.Write(buf, binary.BigEndian, req.Offset)
	binary.Write(buf, binary.BigEndian, req.Limit)
	buf.WriteByte(req.Kinds)
	putStr(buf, req.Search)
	binary.Write(buf, binary.BigEndian, uint16(len(req.IDs)))
	for _, id := range req.IDs {
		putStr(buf, id)
	}
	return buf.Bytes()
}

// CatalogEntry is one channel in a response.
type CatalogEntry struct {
	Kind     byte
	ID       string
	Number   int
	Name     string
	Owner    string
	Area     string
	Service  string
	Flags    byte
	Lat, Lon float64 // only with catalogFlagLocation
	// Image: the effective channel image id (zero = none), on the wire only
	// for an image-capable requester (withImage, set per request).
	Image     [chImgIDLen]byte
	withImage bool

	sortKey string
	// Who may talk, for the per-request can_talk bit (the cached list is per
	// agency; the bit depends on the requesting account). talkAlways: mutual
	// aid. Otherwise rule (slices copied at build time) and guestsOK; noTalk
	// marks a Zello mapping on a number outside the Zello blocks.
	talkAlways bool
	noTalk     bool
	guestsOK   bool
	rule       txRule
	// radio: a shared channel's linked radio, for catalogFlagRadioTalk.
	radio *catalogRadio
}

func (e *CatalogEntry) encode(buf *bytes.Buffer) {
	buf.WriteByte(e.Kind)
	putStr(buf, cutUTF8(e.ID, catalogMaxID))
	binary.Write(buf, binary.BigEndian, int32(e.Number))
	putStr(buf, cutUTF8(e.Name, catalogMaxName))
	putStr(buf, cutUTF8(e.Owner, catalogMaxOwner))
	putStr(buf, cutUTF8(e.Area, catalogMaxArea))
	putStr(buf, cutUTF8(e.Service, catalogMaxService))
	img := e.withImage && e.Image != [chImgIDLen]byte{}
	flags := e.Flags &^ catalogFlagImage
	if img {
		flags |= catalogFlagImage
	}
	buf.WriteByte(flags)
	if e.Flags&catalogFlagLocation != 0 {
		binary.Write(buf, binary.BigEndian, e.Lat)
		binary.Write(buf, binary.BigEndian, e.Lon)
	}
	if img {
		buf.Write(e.Image[:])
	}
}

// CatalogResponse is a 0x39.
type CatalogResponse struct {
	RequestID uint32
	Version   uint32
	Total     uint32
	Offset    uint32
	Entries   []CatalogEntry
}

// SerializeCatalogResponse:
//
//	u32 request_id | u32 version | u32 total | u32 offset | u16 count | entry * count
//	entry: u8 kind | str id | i32 number | str name | str owner | str area |
//	       str service | u8 flags | [f64 lat | f64 lon when flags & 0x04]
func SerializeCatalogResponse(resp *CatalogResponse) []byte {
	buf := new(bytes.Buffer)
	buf.WriteByte(PacketTypeCatalogResponse)
	binary.Write(buf, binary.BigEndian, resp.RequestID)
	binary.Write(buf, binary.BigEndian, resp.Version)
	binary.Write(buf, binary.BigEndian, resp.Total)
	binary.Write(buf, binary.BigEndian, resp.Offset)
	binary.Write(buf, binary.BigEndian, uint16(len(resp.Entries)))
	for i := range resp.Entries {
		resp.Entries[i].encode(buf)
	}
	return buf.Bytes()
}

// ParseCatalogResponse parses a whole 0x39 (type byte included); the phone's
// side, used by tests and to check the protocol document.
func ParseCatalogResponse(data []byte) (*CatalogResponse, error) {
	if len(data) < 1 || data[0] != PacketTypeCatalogResponse {
		return nil, errors.New("not a catalog response")
	}
	r := bytes.NewReader(data[1:])
	var resp CatalogResponse
	var count uint16
	for _, p := range []interface{}{&resp.RequestID, &resp.Version, &resp.Total, &resp.Offset, &count} {
		if err := binary.Read(r, binary.BigEndian, p); err != nil {
			return nil, err
		}
	}
	for i := 0; i < int(count); i++ {
		var e CatalogEntry
		var err error
		if e.Kind, err = r.ReadByte(); err != nil {
			return nil, err
		}
		if e.ID, err = getStr(r); err != nil {
			return nil, err
		}
		var n int32
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return nil, err
		}
		e.Number = int(n)
		for _, p := range []*string{&e.Name, &e.Owner, &e.Area, &e.Service} {
			if *p, err = getStr(r); err != nil {
				return nil, err
			}
		}
		if e.Flags, err = r.ReadByte(); err != nil {
			return nil, err
		}
		if e.Flags&catalogFlagLocation != 0 {
			if err := binary.Read(r, binary.BigEndian, &e.Lat); err != nil {
				return nil, err
			}
			if err := binary.Read(r, binary.BigEndian, &e.Lon); err != nil {
				return nil, err
			}
		}
		if e.Flags&catalogFlagImage != 0 {
			if _, err := io.ReadFull(r, e.Image[:]); err != nil {
				return nil, err
			}
			e.withImage = true
		}
		resp.Entries = append(resp.Entries, e)
	}
	if r.Len() != 0 {
		return nil, errors.New("trailing bytes after catalog entries")
	}
	return &resp, nil
}

// buildCatalogChanged is the 0x3A notice: u32 version.
func buildCatalogChanged(version uint32) []byte {
	b := make([]byte, 5)
	b[0] = PacketTypeCatalogChanged
	binary.BigEndian.PutUint32(b[1:], version)
	return b
}

// cutUTF8 shortens s to at most max bytes without splitting a character.
func cutUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}

// --- building an agency's catalog ---------------------------------------------------

func copyStrings(in []string) []string { return append([]string(nil), in...) }

func copyRule(r txRule) txRule {
	return txRule{policy: r.policy, owner: r.owner, agencies: copyStrings(r.agencies), users: copyStrings(r.users)}
}

// catalogCand is one channel as the global build sees it: its entry (no
// can_talk), who it reaches, and a hash of everything a phone could see of
// it, so an agency's version is cheap to work out.
type catalogCand struct {
	entry    CatalogEntry
	listed   []string // explicit agencies (short lists)
	shareAll bool
	hash     uint64 // what a phone without the image flag sees
	hashImg  uint64 // the same, with the image id (heartbeat flag 0x08)
}

func listedSet(lists ...[]string) []string {
	var out []string
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

// catalogCandidatesLocked builds every enabled channel of the four kinds,
// sorted (area, name, id). Built once per change, shared by every agency.
// Caller holds s.mu (read is enough).
func (s *Server) catalogCandidatesLocked() []catalogCand {
	agencyName := func(id string) string {
		if a := s.agencies[id]; a != nil && a.Name != "" {
			return a.Name
		}
		return id
	}
	var out []catalogCand
	add := func(e CatalogEntry, listed []string, shareAll bool) {
		e.sortKey = strings.ToLower(e.Area) + "\x00" + strings.ToLower(e.Name) + "\x00" + e.ID
		out = append(out, catalogCand{entry: e, listed: listed, shareAll: shareAll})
	}
	for _, d := range s.dirChannels {
		if !d.Enabled {
			continue
		}
		e := CatalogEntry{Kind: catalogKindDir, ID: d.ID, Number: d.Number, Name: d.Name,
			Owner: agencyName(d.OwnerAgencyID), Area: d.Area, Service: d.Service, Flags: catalogFlagOnline,
			rule: copyRule(d.txRule()), guestsOK: d.AllowGuests, Image: imageID(s.effDirImageLocked(d))}
		if r := s.catalogRadioLocked(d); r != nil {
			e.Flags |= catalogFlagRadio
			e.radio = r
		}
		if d.mapMarkerOn() {
			// Its map position (dir_markers.go), so a plugin can check a
			// marker against it.
			e.Flags |= catalogFlagLocation
			e.Lat, e.Lon = *d.Lat, *d.Lon
		}
		add(e, listedSet(d.Agencies), d.ShareAll)
	}
	for _, b := range s.lmrBridges {
		if !b.Enabled {
			continue
		}
		e := CatalogEntry{Kind: catalogKindLMR, ID: b.ID, Number: b.Channel, Name: b.displayName(),
			Owner: agencyName(b.ownerAgency()), rule: copyRule(b.txRule()), guestsOK: b.AllowGuests,
			Image: imageID(s.effLMRImageLocked(b))}
		if s.lmrGatewayOnlineLocked(b) {
			e.Flags |= catalogFlagOnline
		}
		if b.atakMarkerOn() {
			e.Flags |= catalogFlagLocation
			e.Lat, e.Lon = *b.Lat, *b.Lon
		}
		add(e, listedSet(b.Agencies), b.ShareAll)
	}
	for _, b := range s.zelloBridges {
		if !b.Enabled {
			continue
		}
		online := zelloOnline(b)
		maps := b.effectiveMappings()
		for i := range maps {
			m := &maps[i]
			if m.ZelloChannel == "" {
				continue
			}
			e := CatalogEntry{Kind: catalogKindZello, ID: zelloCatalogID(b, m), Number: m.MeshChannel,
				Name: m.ZelloChannel, Owner: agencyName(b.OwnerAgencyID), rule: copyRule(zelloRule(b, m)),
				guestsOK: b.AllowGuests, noTalk: !isZelloChannel(m.MeshChannel), Image: imageID(s.effZelloImageLocked(b, m))}
			if online {
				e.Flags |= catalogFlagOnline
			}
			add(e, listedSet([]string{m.AgencyID}, m.ExtraAgencies), m.ShareAll)
		}
	}
	for _, l := range s.mutualAidLinks {
		if !l.Active {
			continue
		}
		add(CatalogEntry{Kind: catalogKindMutualAid, ID: l.ID, Number: l.Channel,
			Name: nonEmpty(l.ChannelName, "Mutual aid"), Flags: catalogFlagOnline, talkAlways: true}, listedSet(l.Agencies), false)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].entry.sortKey < out[j].entry.sortKey })
	for i := range out {
		out[i].hash = entryHash(&out[i].entry, false)
		out[i].hashImg = entryHash(&out[i].entry, true)
	}
	return out
}

// agencyEntriesLocked: every channel an agency can see, sorted, with the
// online and location flags but WITHOUT can_talk, which depends on the
// requesting account (setCanTalk). Caller holds s.mu (read is enough).
func (s *Server) agencyEntriesLocked(agency string) []CatalogEntry {
	ptrs, _, _ := filterCandidates(s.catalogCandidatesLocked(), agency)
	out := make([]CatalogEntry, len(ptrs))
	for i, e := range ptrs {
		out[i] = *e
	}
	return out
}

// filterCandidates: an agency's entries from the global list, and the hash
// of what it sees (its version moves when this does).
// Two hashes: without and with image ids, so an image-only change moves
// only the version image-capable phones see.
func filterCandidates(cands []catalogCand, agency string) ([]*CatalogEntry, uint64, uint64) {
	var out []*CatalogEntry
	h, hi := fnv.New64a(), fnv.New64a()
	var b [8]byte
	for i := range cands {
		c := &cands[i]
		if (c.shareAll && shareAllReaches(agency)) || containsString(c.listed, agency) {
			out = append(out, &c.entry)
			binary.BigEndian.PutUint64(b[:], c.hash)
			h.Write(b[:])
			binary.BigEndian.PutUint64(b[:], c.hashImg)
			hi.Write(b[:])
		}
	}
	return out, h.Sum64(), hi.Sum64()
}

// applyCanTalk sets can_talk on entries (a copy) for one requesting account.
func applyCanTalk(list []CatalogEntry, agency, acct string, guest bool) []CatalogEntry {
	out := make([]CatalogEntry, len(list))
	copy(out, list)
	for i := range out {
		setCanTalk(&out[i], agency, acct, guest)
	}
	return out
}

func setCanTalk(e *CatalogEntry, agency, acct string, guest bool) {
	e.Flags &^= catalogFlagCanTalk | catalogFlagRadioTalk
	switch {
	case e.talkAlways:
		e.Flags |= catalogFlagCanTalk
	case e.noTalk:
	case e.rule.allows(agency, acct) && (!guest || e.guestsOK):
		e.Flags |= catalogFlagCanTalk
	}
	// The linked radio: wherever the channel lets this client talk and the
	// owner turned transmitting over the radio on (lmr_shared_link.go).
	if r := e.radio; r != nil && r.tx && e.Flags&catalogFlagCanTalk != 0 {
		e.Flags |= catalogFlagRadioTalk
	}
}

// lmrGatewayOnlineLocked: the bridge's own gateway login is connected.
func (s *Server) lmrGatewayOnlineLocked(b *LMRBridge) bool {
	gw := s.clients[userKey(b.ownerAgency(), b.Username)]
	return gw != nil && s.ownLMRBridge(gw) != nil
}

// catalogEntriesLocked: a client's catalog with can_talk for it (agency,
// login account, guest rule), sorted. A radio gateway's login gets nothing.
// Caller holds s.mu (read is enough).
func (s *Server) catalogEntriesLocked(c *Client) []CatalogEntry {
	if c == nil || c.AgencyID == "" || s.isGatewayLogin(c) {
		return nil
	}
	ptrs := s.agencyCatalogLocked(c.AgencyID).entries
	list := make([]CatalogEntry, len(ptrs))
	for i, e := range ptrs {
		list[i] = *e
	}
	return applyCanTalk(list, c.AgencyID, s.accountKeyLocked(c), isGuestAccount(s.accountFor(c), c.AgencyID))
}

// zelloOnline: the bridge is running and its Zello session is up.
func zelloOnline(b *ZelloBridge) bool {
	if atomic.LoadInt32(&b.running) != 1 {
		return false
	}
	b.statusMu.Lock()
	defer b.statusMu.Unlock()
	return b.Status == "connected"
}

// zelloCatalogID: a Zello mapping's stable id, the bridge id and a short
// hash of its Zello channel name (the name itself may be long).
func zelloCatalogID(b *ZelloBridge, m *ZelloMapping) string {
	h := fnv.New32a()
	h.Write([]byte(m.ZelloChannel))
	return fmt.Sprintf("%s/%08x", b.ID, h.Sum32())
}

func catalogKindBit(k byte) byte {
	switch k {
	case catalogKindDir:
		return catalogFilterDir
	case catalogKindLMR:
		return catalogFilterLMR
	case catalogKindZello:
		return catalogFilterZello
	case catalogKindMutualAid:
		return catalogFilterMutualAid
	}
	return 0
}

// filterCatalog applies the request's id list (when given: only those ids,
// kind and search ignored) or its kind bits and search text. The input is
// already sorted (area, name, id) and the order is kept, so paging is stable.
func filterCatalog(all []*CatalogEntry, req *CatalogRequest) []*CatalogEntry {
	var out []*CatalogEntry
	if len(req.IDs) > 0 {
		want := map[string]bool{}
		for _, id := range req.IDs {
			want[id] = true
		}
		for _, e := range all {
			if want[e.ID] {
				out = append(out, e)
			}
		}
		return out
	}
	q := strings.ToLower(strings.TrimSpace(req.Search))
	if req.Kinds == 0 && q == "" {
		return all
	}
	for _, e := range all {
		if req.Kinds != 0 && req.Kinds&catalogKindBit(e.Kind) == 0 {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(e.Name), q) && !strings.Contains(strings.ToLower(e.Area), q) &&
			!strings.Contains(strings.ToLower(e.Owner), q) && !strings.Contains(strings.ToLower(e.Service), q) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// buildCatalogResponse pages a filtered list into one response no larger
// than maxBytes: as many entries as fit, up to the limit. When even the
// first entry does not fit, the page is empty (count 0); with maxBytes of at
// least catalogMaxEntry + the header that cannot happen
// (docs/SHARED_CHANNELS.md section 7).
func buildCatalogResponse(list []CatalogEntry, req *CatalogRequest, version uint32, maxBytes int) []byte {
	ptrs := make([]*CatalogEntry, len(list))
	for i := range list {
		ptrs[i] = &list[i]
	}
	return buildCatalogPage(ptrs, req, version, maxBytes, nil)
}

// buildCatalogPage is buildCatalogResponse with a per-entry step applied to
// the page's entries only (the can_talk bit: it does not change an entry's
// size, so it can be set after the page is cut).
func buildCatalogPage(list []*CatalogEntry, req *CatalogRequest, version uint32, maxBytes int, decorate func(*CatalogEntry)) []byte {
	limit := int(req.Limit)
	if limit == 0 || limit > catalogMaxLimit {
		limit = catalogDefaultLimit
		if req.Limit != 0 {
			limit = catalogMaxLimit
		}
	}
	resp := &CatalogResponse{RequestID: req.RequestID, Version: version, Total: uint32(len(list)), Offset: req.Offset}
	size := len(SerializeCatalogResponse(resp))
	start, ok := catalogPageStart(req.Offset, len(list))
	if !ok {
		return SerializeCatalogResponse(resp) // past the end: an empty page
	}
	for i := start; i < len(list) && len(resp.Entries) < limit; i++ {
		e := *list[i] // a copy: the cached entry is shared
		if decorate != nil {
			decorate(&e) // before sizing: it may add an image id
		}
		var one bytes.Buffer
		e.encode(&one)
		if size+one.Len() > maxBytes {
			break
		}
		size += one.Len()
		resp.Entries = append(resp.Entries, e)
	}
	return SerializeCatalogResponse(resp)
}

// catalogPageStart turns the request's u32 offset into an index, comparing
// in 64 bits first: on a 32-bit build (install.sh supports armv6/armv7)
// int(uint32) of 0x80000000 or more is negative and would index the list.
// ok is false when the offset is at or past the end.
func catalogPageStart(offset uint32, n int) (int, bool) {
	if n <= 0 || uint64(offset) >= uint64(n) {
		return 0, false
	}
	return int(offset), true // < n, so it fits an int
}

// The largest entry and response header on the wire (section 7).
const (
	catalogMaxEntry = 1 + (2 + catalogMaxID) + 4 + (2 + catalogMaxName) + (2 + catalogMaxOwner) + (2 + catalogMaxArea) + (2 + catalogMaxService) + 1 + 16
	// With an image id (an image-capable phone, catalogFlagImage).
	catalogMaxEntryImage = catalogMaxEntry + chImgIDLen
	catalogRespHeader    = 1 + 4 + 4 + 4 + 4 + 2
)

// --- per-agency cache, version and notices ------------------------------------------
//
// Each agency's catalog is built once and kept, sorted, until something it
// is built from changes: catalogChanged() bumps a counter at every mutation
// point (the save of the shared-channel, LMR, Zello, mutual-aid and agency
// files, and the tick's sample of which gateways and Zello sessions are
// online). A request is served from the cache; only the can_talk bit is
// worked out per request. The version a phone sees is its own agency's: it
// moves only when that agency's catalog really changed, and CATALOG_CHANGED
// goes only to the agencies whose catalog changed.

type agencyCatalog struct {
	gen      uint64          // catalogState.gen it was built at
	entries  []*CatalogEntry // into catalogState.cands: never changed once built
	hash     uint64
	version  uint32
	notified uint32 // version last announced with CATALOG_CHANGED
	// The same for image-capable phones (heartbeat flag 0x08): their entries
	// carry image ids, so an image change moves only this version.
	hashImg     uint64
	versionImg  uint32
	notifiedImg uint32
}

type catalogState struct {
	mu         sync.Mutex
	gen        uint64
	online     uint64 // fingerprint of the online sample
	agencies   map[string]*agencyCatalog
	cands      []catalogCand // every channel, built once per gen
	candsGen   uint64
	noticeGen  uint64 // gen the notice pass last looked at
	lastNotice time.Time
	limiter    map[string]*tokenBucket
}

// catalogChanged: something catalogs are built from changed.
func (s *Server) catalogChanged() {
	s.catalog.mu.Lock()
	s.catalog.gen++
	s.catalog.mu.Unlock()
	// Links and shared channels decide who shares an emergency.
	s.emergencyMembersChanged()
	// And who hears whom, and each phone's channel list (channel_counts.go).
	s.countsMarkAll()
}

// catalogTouch is catalogChanged (the name the dashboard handlers use).
func (s *Server) catalogTouch() { s.catalogChanged() }

// agencyCatalogLocked returns the agency's cached catalog, rebuilt when the
// counter moved since it was built. Its version moves only when the content
// (entries, flags, and who may talk) changed. Caller holds s.mu (read).
func (s *Server) agencyCatalogLocked(agency string) *agencyCatalog {
	st := &s.catalog
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.agencies == nil {
		st.agencies = map[string]*agencyCatalog{}
	}
	ac := st.agencies[agency]
	if ac != nil && ac.gen == st.gen && ac.version != 0 {
		return ac
	}
	if st.candsGen != st.gen || st.cands == nil {
		st.cands, st.candsGen = s.catalogCandidatesLocked(), st.gen
	}
	entries, h, hi := filterCandidates(st.cands, agency)
	nac := &agencyCatalog{gen: st.gen, entries: entries, hash: h, version: 1, hashImg: hi, versionImg: 1}
	if ac != nil {
		nac.version, nac.notified = ac.version, ac.notified
		nac.versionImg, nac.notifiedImg = ac.versionImg, ac.notifiedImg
		if h != ac.hash {
			nac.version++
		}
		if hi != ac.hashImg {
			nac.versionImg++
		}
	}
	st.agencies[agency] = nac
	return nac
}

// catalogAllEntriesLocked: every channel of every agency (the super admin
// console's view), from the same cached build. Never changed once built.
// Caller holds s.mu (read is enough).
func (s *Server) catalogAllEntriesLocked() []*CatalogEntry {
	st := &s.catalog
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.candsGen != st.gen || st.cands == nil {
		st.cands, st.candsGen = s.catalogCandidatesLocked(), st.gen
	}
	out := make([]*CatalogEntry, len(st.cands))
	for i := range st.cands {
		out[i] = &st.cands[i].entry
	}
	return out
}

// entryHash fingerprints one entry as a phone could see it, including who
// may talk.
func entryHash(e *CatalogEntry, withImage bool) uint64 {
	h := fnv.New64a()
	var buf bytes.Buffer
	e.encode(&buf) // never with the image (withImage is a per-request field)
	var bits byte
	if e.talkAlways {
		bits |= 1
	}
	if e.noTalk {
		bits |= 2
	}
	if e.guestsOK {
		bits |= 4
	}
	buf.WriteByte(bits)
	if withImage {
		buf.Write(e.Image[:]) // an image change moves only the image-capable version
	}
	putStr(&buf, e.rule.policy)
	putStr(&buf, e.rule.owner)
	for _, list := range [][]string{e.rule.agencies, e.rule.users} {
		binary.Write(&buf, binary.BigEndian, uint16(len(list)))
		for _, v := range list {
			putStr(&buf, v)
		}
	}
	if r := e.radio; r != nil {
		// What decides catalogFlagRadioTalk beyond the entry's own talk
		// rule (hashed above): the transmit switch. The bridge's policy is
		// not part of it, so editing that does not move this version.
		var rb byte = 0x80
		if r.tx {
			rb |= 1
		}
		buf.WriteByte(rb)
	}
	h.Write(buf.Bytes())
	return h.Sum64()
}

// catalogVersionFor is the version a client of this agency sees.
func (s *Server) catalogVersionFor(agency string) uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.agencyCatalogLocked(agency).version
}

// catalogOnlineSampleLocked fingerprints which LMR gateways are connected
// and which Zello sessions are up: O(bridges), not O(channels). Caller holds
// s.mu (read is enough).
func (s *Server) catalogOnlineSampleLocked() uint64 {
	h := fnv.New64a()
	for id, b := range s.lmrBridges {
		if s.lmrGatewayOnlineLocked(b) {
			fmt.Fprint(h, "l", id, ";")
		}
	}
	var sum uint64 = h.Sum64()
	for id, b := range s.zelloBridges {
		if zelloOnline(b) {
			z := fnv.New64a()
			fmt.Fprint(z, "z", id)
			sum += z.Sum64()
		}
	}
	return sum
}

// catalogTick runs on the server's half-second tick: it samples the online
// state (a change counts as a catalog change) and, at most once every
// catalogNoticeGap after a change, tells the catalog-capable phones of each
// agency whose own catalog changed (CATALOG_CHANGED with its new version).
// Never sent to older phones, consoles or radio gateways.
func (s *Server) catalogTick() {
	s.mu.RLock()
	online := s.catalogOnlineSampleLocked()
	st := &s.catalog
	st.mu.Lock()
	if online != st.online {
		st.online = online
		st.gen++
		s.countsMarkAll() // a gateway or Zello session came or went (channel_counts.go)
	}
	due := st.gen != st.noticeGen && time.Since(st.lastNotice) >= catalogNoticeGap
	if due {
		st.noticeGen, st.lastNotice = st.gen, time.Now()
	}
	st.mu.Unlock()
	if !due {
		s.mu.RUnlock()
		return
	}
	// Phones with and without the image flag see different versions
	// (agencyCatalog): each is told only when its own moved.
	byAgency := map[string][]*net.UDPAddr{}
	byAgencyImg := map[string][]*net.UDPAddr{}
	for _, c := range s.clients {
		if c.CatalogAware && c.Addr != nil && !isConsoleAddr(c.Addr) && !s.isGatewayLogin(c) {
			if c.ImagesAware {
				byAgencyImg[c.AgencyID] = append(byAgencyImg[c.AgencyID], c.Addr)
			} else {
				byAgency[c.AgencyID] = append(byAgency[c.AgencyID], c.Addr)
			}
		}
	}
	type notice struct {
		v     uint32
		addrs []*net.UDPAddr
	}
	var notices []notice
	agencies := map[string]bool{}
	for a := range byAgency {
		agencies[a] = true
	}
	for a := range byAgencyImg {
		agencies[a] = true
	}
	check := func(version uint32, notified *uint32) bool {
		changed := version != *notified && *notified != 0
		*notified = version // first look: nothing to announce yet
		return changed
	}
	for agency := range agencies {
		ac := s.agencyCatalogLocked(agency)
		st.mu.Lock()
		plain := check(ac.version, &ac.notified)
		img := check(ac.versionImg, &ac.notifiedImg)
		st.mu.Unlock()
		if plain && len(byAgency[agency]) > 0 {
			notices = append(notices, notice{ac.version, byAgency[agency]})
		}
		if img && len(byAgencyImg[agency]) > 0 {
			notices = append(notices, notice{ac.versionImg, byAgencyImg[agency]})
		}
	}
	s.mu.RUnlock()
	for _, n := range notices {
		pkt := buildCatalogChanged(n.v)
		for _, a := range n.addrs {
			s.sendPacket(pkt, a)
		}
	}
	if len(notices) > 0 {
		log.Printf("Catalog changed for %d agenc(ies); phones told", len(notices))
	}
}

// --- the request ---------------------------------------------------------------------

const (
	catalogReqRate     = 5.0 // per second, per login account (or address)
	catalogReqBurst    = 20
	catalogLimiterSize = 10000
)

// handleCatalogRequest answers a 0x38 from a signed-in client. The
// requester is the client this address is signed in as, with the callsign in
// the request (as handleFloorRequest resolves it). Nothing is answered to
// anyone else, to a malformed request, or past the rate limit. A request is
// consent: it is answered whether or not the phone set the capability flag.
func (s *Server) handleCatalogRequest(req *CatalogRequest, addr *net.UDPAddr) {
	if req == nil || !s.isAuthenticated(addr) {
		return
	}
	s.mu.RLock()
	c := s.senderClient(req.Callsign, addr)
	if c == nil {
		s.mu.RUnlock()
		return
	}
	limitKey := s.authAccounts[addr.String()]
	if limitKey == "" {
		limitKey = "addr:" + addr.String()
	}
	var entries []*CatalogEntry
	var version uint32
	agency := c.AgencyID
	acct := s.accountKeyLocked(c)
	guest := isGuestAccount(s.accountFor(c), agency)
	gateway := agency == "" || s.isGatewayLogin(c)
	images := c.ImagesAware
	s.mu.RUnlock()
	if !s.catalogAllow(limitKey) {
		return
	}
	if !gateway {
		s.mu.RLock()
		ac := s.agencyCatalogLocked(agency)
		entries, version = ac.entries, ac.version // immutable once built
		if images {
			version = ac.versionImg // its entries carry image ids
		}
		s.mu.RUnlock()
	} else {
		version = s.catalogVersionFor(agency)
	}
	// One datagram, never fragmented. On a link without a secure session a
	// forged source address is possible, so the answer is never larger than
	// the request (amplification.go's rule); a phone pads its request to get
	// bigger pages there (docs/SHARED_CHANNELS.md section 7).
	max := catalogMaxResponse
	if !s.addrIsSecure(addr.String()) && req.WireLen < max {
		max = req.WireLen
	}
	s.sendPacket(buildCatalogPage(filterCatalog(entries, req), req, version, max,
		func(e *CatalogEntry) {
			setCanTalk(e, agency, acct, guest)
			e.withImage = images // image ids only for an image-capable phone
		}), addr)
}

// catalogAllow is the per-account rate limit (a token bucket). When the
// table is full the least recently used buckets go, not everyone's.
func (s *Server) catalogAllow(key string) bool {
	st := &s.catalog
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.limiter == nil {
		st.limiter = map[string]*tokenBucket{}
	}
	b := st.limiter[key]
	if b == nil {
		if len(st.limiter) >= catalogLimiterSize {
			evictOldestBuckets(st.limiter, catalogLimiterSize/10)
		}
		b = &tokenBucket{}
		st.limiter[key] = b
	}
	return b.take(time.Now().UnixNano(), catalogReqRate, catalogReqBurst)
}

// evictOldestBuckets drops the n least recently used buckets.
func evictOldestBuckets(m map[string]*tokenBucket, n int) {
	type kv struct {
		k    string
		last int64
	}
	all := make([]kv, 0, len(m))
	for k, b := range m {
		all = append(all, kv{k, b.last})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].last < all[j].last })
	for i := 0; i < n && i < len(all); i++ {
		delete(m, all[i].k)
	}
}
