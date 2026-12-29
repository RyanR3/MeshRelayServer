// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Channel listener counts (CHANNEL_COUNTS, 0x46; docs/CHANNEL_COUNTS.md).
//
// A phone that sets heartbeat flag 0x10 is told, for each channel in its
// list, how many OTHER signed-in phones would hear it if it talked there now,
// and whether a radio (an LMR gateway or a Zello session) or a dispatch
// console would. The numbers follow the relay path (relayAudioOn): the same
// channel records, always-listen index, partner agencies, ad-hoc groups,
// blocked and paused gateways and console rules. Nothing about transmitting
// changes: an empty channel can still be talked on.
//
// Work is driven by events, never by audio: a JOIN, an always-listen list, a
// client leaving, a console tuning, and every configuration save
// (catalogChanged) mark channels (or everything) dirty, and the 500 ms tick
// recomputes only what is dirty, for subscribed phones only, then sends what
// changed. A normal phone gets at most one packet every countsMinGap; a
// low-power phone is never woken for counts: its changes wait for the next
// packet the server sends it anyway (its keepalive ping, a roster, audio) and
// go out right behind it. A count that goes down (or a flag that clears) is
// held for countsLeaveDebounce first, so a phone that reconnects or switches
// channel does not make the number flap. The one exception to the gap and
// to the low-power rule is the phone's own JOIN: it has just sent a packet,
// is awake and is about to talk, so its own counts (a FULL when its channel
// list changed) go out at once, behind the JOIN's answer. Other phones'
// numbers that the JOIN changes still follow the gap and the debounce.
//
// Lock order: s.mu, then a channel's mu or groupMgr.mu, then counts.mu.
// counts.mu is never held while taking any other lock or sending.

import (
	"encoding/binary"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// HeartbeatFlagCounts: the client shows listener counts and handles
// CHANNEL_COUNTS (0x46). Without it the server never sends one.
const HeartbeatFlagCounts byte = 0x10

// PacketTypeChannelCounts: server -> phone, listener counts per channel.
const PacketTypeChannelCounts byte = 0x46

const (
	countsVersion byte = 1
	// countsFlagFull: the packet lists every channel the phone is given
	// counts for (a channel not in it has none); otherwise only the listed
	// channels changed.
	countsFlagFull byte = 0x01
	// Per-channel flags.
	countsChRadio   byte = 0x01 // an LMR radio or Zello channel would carry this phone's talk
	countsChConsole byte = 0x02 // a dispatch console hears the channel

	countsHeaderLen = 5 // type, version, flags, u16 n
	countsEntryLen  = 7 // i32 channel, u16 count, u8 flags
	// countsMaxEntries: the most entries in one packet (1,055 bytes), and the
	// most channels a phone is given counts for, so a FULL list is always
	// one datagram.
	countsMaxEntries = 150

	countsMinGap        = 3 * time.Second  // a normal phone: at most one packet per gap
	countsLeaveDebounce = 6 * time.Second  // a lower count waits this long first
	countsSweepEvery    = 30 * time.Second // a full recompute, a safety net for missed events
	countsSweepSlots    = 60               // ...done a sixtieth at a time (every 500 ms)
	countsChunk         = 256              // phones worked out per hold of s.mu
)

// countVal is one channel's count and flags as a phone sees them.
type countVal struct {
	n uint16
	f byte
}

type countEntry struct {
	ch int
	v  countVal
}

// buildChannelCounts serializes one CHANNEL_COUNTS packet.
func buildChannelCounts(full bool, es []countEntry) []byte {
	b := make([]byte, countsHeaderLen+countsEntryLen*len(es))
	b[0], b[1] = PacketTypeChannelCounts, countsVersion
	if full {
		b[2] = countsFlagFull
	}
	binary.BigEndian.PutUint16(b[3:5], uint16(len(es)))
	o := countsHeaderLen
	for _, e := range es {
		binary.BigEndian.PutUint32(b[o:], uint32(int32(e.ch)))
		binary.BigEndian.PutUint16(b[o+4:], e.v.n)
		b[o+6] = e.v.f
		o += countsEntryLen
	}
	return b
}

// --- per-phone state -------------------------------------------------------------

type countsSub struct {
	addr     *net.UDPAddr
	lowPower bool
	setDirty bool  // its channel list must be worked out again
	chans    []int // the channels it is given counts for, in order; nil until worked out
	actual   map[int]countVal
	sent     map[int]countVal // what the phone has; nil until the first FULL
	// dropSince: when a channel's count went below (or a flag cleared from)
	// what the phone has; the drop is sent once it has lasted the debounce.
	dropSince map[int]time.Time
	needFull  bool // its channel list changed since the last FULL
	fullNow   bool // send a FULL now (a new subscription or sign-in), gap or not
	joinNow   bool // its own JOIN: send what it is owed now, gap or low power or not
	lastSent  time.Time
	lpAddr    string // its key in countsState.lp while registered there
	slot      int    // its share of the safety-net sweep (countsSweepSlots)
}

type countsState struct {
	runMu sync.Mutex // one pass at a time, so an older pass never lands last
	mu    sync.Mutex
	subs  map[string]*countsSub // client key -> state
	n     atomic.Int32          // len(subs): hooks return at once while 0
	// What changed since the last pass.
	dirtyAll  bool
	setsAll   bool
	dirty     map[int]bool
	active    map[string]bool // subs that may have something to send
	lastSweep time.Time
	sweepIdx  int // the slot the next sweep step works out
	nextSlot  int // given to the next new sub
	// Low-power phones with something to send, by address, for the
	// piggyback in sendPacket. lpN = len(lp), read lock-free per packet.
	lp  map[string]string
	lpN atomic.Int32
}

// countsMark: listeners on these channel numbers may have changed.
func (s *Server) countsMark(chs ...int) {
	st := &s.counts
	if st.n.Load() == 0 {
		return
	}
	st.mu.Lock()
	if st.dirty == nil {
		st.dirty = map[int]bool{}
	}
	for _, ch := range chs {
		st.dirty[ch] = true
	}
	st.mu.Unlock()
}

// countsMarkAll: something that can change any count or any phone's channel
// list changed (a configuration save, a gateway or console, a pause).
func (s *Server) countsMarkAll() {
	st := &s.counts
	if st.n.Load() == 0 {
		return
	}
	st.mu.Lock()
	st.dirtyAll, st.setsAll = true, true
	st.mu.Unlock()
}

// countsTouch: this phone's own channel list may have changed (its JOIN or
// its always-listen list).
func (s *Server) countsTouch(key string) {
	st := &s.counts
	if st.n.Load() == 0 {
		return
	}
	st.mu.Lock()
	if sub := st.subs[key]; sub != nil {
		sub.setDirty = true
	}
	st.mu.Unlock()
}

// countsForget drops a phone's state (its record left the server).
func (s *Server) countsForget(key string) {
	st := &s.counts
	if st.n.Load() == 0 {
		return
	}
	st.mu.Lock()
	st.removeLocked(key)
	st.mu.Unlock()
}

func (st *countsState) removeLocked(key string) {
	sub := st.subs[key]
	if sub == nil {
		return
	}
	st.lpOffLocked(sub)
	delete(st.subs, key)
	delete(st.active, key)
	st.n.Add(-1)
}

func (st *countsState) lpOnLocked(key string, sub *countsSub) {
	if sub.addr == nil {
		return
	}
	a := sub.addr.String()
	if sub.lpAddr == a {
		return
	}
	st.lpOffLocked(sub)
	if st.lp == nil {
		st.lp = map[string]string{}
	}
	st.lp[a] = key
	sub.lpAddr = a
	st.lpN.Store(int32(len(st.lp)))
}

func (st *countsState) lpOffLocked(sub *countsSub) {
	if sub.lpAddr == "" {
		return
	}
	delete(st.lp, sub.lpAddr)
	sub.lpAddr = ""
	st.lpN.Store(int32(len(st.lp)))
}

// countsHeartbeat follows a phone's heartbeat flags: subscribe (with a FULL
// right away, behind the heartbeat's answer), stay subscribed (low-power
// mode and address kept current), or unsubscribe. Called without s.mu.
func (s *Server) countsHeartbeat(key string, addr *net.UDPAddr, aware, wasAware, lowPower bool) {
	st := &s.counts
	if !aware {
		if wasAware {
			s.countsForget(key)
		}
		return
	}
	st.mu.Lock()
	sub := st.subs[key]
	full := sub == nil || !wasAware
	if sub == nil {
		sub = &countsSub{setDirty: true, slot: st.nextSlot}
		st.nextSlot = (st.nextSlot + 1) % countsSweepSlots
		if st.subs == nil {
			st.subs = map[string]*countsSub{}
		}
		st.subs[key] = sub
		st.n.Add(1)
	}
	if sub.addr == nil || sub.addr.String() != addr.String() {
		st.lpOffLocked(sub)
		sub.addr = addr
	}
	sub.lowPower = lowPower
	if full {
		sub.fullNow, sub.setDirty = true, true
	}
	st.mu.Unlock()
	if full {
		s.countsRun(time.Now(), key)
	}
}

// countsSignIn: a subscribed phone's first JOIN of a new sign-in gets a FULL
// at once. Called without s.mu.
func (s *Server) countsSignIn(key string) {
	st := &s.counts
	if st.n.Load() == 0 {
		return
	}
	st.mu.Lock()
	sub := st.subs[key]
	if sub != nil {
		sub.fullNow, sub.setDirty = true, true
	}
	st.mu.Unlock()
	if sub != nil {
		s.countsRun(time.Now(), key)
	}
}

// countsJoined: a subscribed phone's JOIN (a channel switch, or the same
// channel again): its channel list is worked out again and whatever it is
// owed (a FULL when the list changed, else a delta of what changed, else
// nothing) goes out now, not after countsMinGap, and to a low-power phone
// too (it has just sent the JOIN, so it is awake). Called without s.mu,
// after the JOIN's answer has been sent.
func (s *Server) countsJoined(key string) {
	st := &s.counts
	if st.n.Load() == 0 {
		return
	}
	st.mu.Lock()
	sub := st.subs[key]
	if sub != nil {
		sub.joinNow, sub.setDirty = true, true
	}
	st.mu.Unlock()
	if sub != nil {
		s.countsRun(time.Now(), key)
	}
}

// countsPiggyback: a packet just went to addr; a low-power phone there with
// counts waiting gets them now, behind it. sendPacket calls it only while
// some low-power phone has something waiting (lpN > 0).
func (s *Server) countsPiggyback(addr *net.UDPAddr) {
	st := &s.counts
	a := addr.String()
	st.mu.Lock()
	key, ok := st.lp[a]
	if !ok {
		st.mu.Unlock()
		return
	}
	sub := st.subs[key]
	if sub == nil {
		delete(st.lp, a)
		st.lpN.Store(int32(len(st.lp)))
		st.mu.Unlock()
		return
	}
	st.lpOffLocked(sub) // first: the packets below come back through here
	pkts, more := st.buildLocked(sub, time.Now())
	if more {
		st.lpOnLocked(key, sub)
	}
	if len(sub.dropSince) > 0 {
		if st.active == nil {
			st.active = map[string]bool{}
		}
		st.active[key] = true // a held drop matures on the tick
	}
	st.mu.Unlock()
	for _, p := range pkts {
		s.sendPacket(p, addr)
	}
}

// countsTick runs from the server's 500 ms tick.
func (s *Server) countsTick(now time.Time) { s.countsRun(now, "") }

// --- the pass ----------------------------------------------------------------------

type countsJob struct {
	key   string
	sub   *countsSub
	set   bool  // work out the channel list too (then every channel)
	chans []int // otherwise these channels
}

type countsResult struct {
	countsJob
	gone     bool
	addr     *net.UDPAddr
	lowPower bool
	newSet   []int
	vals     []countEntry
}

type countsOut struct {
	addr *net.UDPAddr
	pkts [][]byte
}

// countsRun recomputes what is dirty (only = one phone, for its FULL), then
// decides and sends.
func (s *Server) countsRun(now time.Time, only string) {
	st := &s.counts
	if st.n.Load() == 0 {
		return
	}

	st.runMu.Lock()
	defer st.runMu.Unlock()

	// 1. What to work out.
	st.mu.Lock()
	var dirtyAll, setsAll bool
	var dirty map[int]bool
	if only == "" {
		dirtyAll, setsAll, dirty = st.dirtyAll, st.setsAll, st.dirty
		st.dirtyAll, st.setsAll, st.dirty = false, false, nil
	}
	// The safety net: every phone's list and counts are worked out again
	// every countsSweepEvery, a slice of the phones at a time (one slot per
	// countsSweepEvery/countsSweepSlots), never all at once: the whole
	// sweep at 10,000 phones held the main lock for 100-600 ms.
	sweepSlot := -1
	if only == "" && now.Sub(st.lastSweep) >= countsSweepEvery/countsSweepSlots {
		st.lastSweep = now
		sweepSlot = st.sweepIdx
		st.sweepIdx = (st.sweepIdx + 1) % countsSweepSlots
	}
	var jobs []countsJob
	for key, sub := range st.subs {
		if only != "" && key != only {
			continue
		}
		j := countsJob{key: key, sub: sub}
		switch {
		case sub.setDirty || setsAll || sub.chans == nil || sub.slot == sweepSlot:
			j.set = true
		case dirtyAll:
			j.chans = append([]int(nil), sub.chans...)
		case len(dirty) > 0:
			for _, ch := range sub.chans {
				if dirty[ch] {
					j.chans = append(j.chans, ch)
				}
			}
		}
		if j.set || len(j.chans) > 0 {
			sub.setDirty = false
			jobs = append(jobs, j)
		}
	}
	st.mu.Unlock()

	// 2. Work it out, under s.mu only, at most countsChunk phones per hold
	// of the lock (a pass over every phone, after a configuration change,
	// would otherwise stall heartbeats and audio for its whole length).
	var results []countsResult
	if len(jobs) > 0 {
		results = make([]countsResult, 0, len(jobs))
	}
	// One pass for all the chunks: what a channel reaches is worked out
	// once, not once per chunk. A change that lands between two chunks is
	// marked dirty and worked out again on the next run.
	var p *countsPass
	for len(jobs) > 0 {
		chunk := jobs
		if len(chunk) > countsChunk {
			chunk = chunk[:countsChunk]
		}
		jobs = jobs[len(chunk):]
		s.mu.RLock()
		if p == nil {
			p = s.newCountsPassLocked(now)
		}
		for _, j := range chunk {
			r := countsResult{countsJob: j}
			c := s.clients[j.key]
			if c == nil || !c.CountsAware || c.Addr == nil || isConsoleAddr(c.Addr) {
				r.gone = true
				results = append(results, r)
				continue
			}
			r.addr, r.lowPower = c.Addr, c.LowPower
			chans := j.chans
			if j.set {
				r.newSet = s.countsChannelsLocked(c, p)
				chans = r.newSet
			}
			r.vals = make([]countEntry, 0, len(chans))
			for _, ch := range chans {
				r.vals = append(r.vals, countEntry{ch, p.value(c, ch)})
			}
			results = append(results, r)
		}
		s.mu.RUnlock()
	}

	// 3. Apply, decide, send.
	var outs []countsOut
	st.mu.Lock()
	if st.active == nil {
		st.active = map[string]bool{}
	}
	for _, r := range results {
		sub := st.subs[r.key]
		if sub != r.sub {
			continue // replaced or gone meanwhile
		}
		if r.gone {
			st.removeLocked(r.key)
			continue
		}
		if sub.addr == nil || sub.addr.String() != r.addr.String() {
			st.lpOffLocked(sub)
			sub.addr = r.addr
		}
		sub.lowPower = r.lowPower
		if sub.actual == nil {
			sub.actual = map[int]countVal{}
		}
		if r.newSet != nil || r.set {
			if !sameInts(sub.chans, r.newSet) {
				if sub.sent != nil {
					sub.needFull = true
				}
				keep := make(map[int]bool, len(r.newSet))
				for _, ch := range r.newSet {
					keep[ch] = true
				}
				for ch := range sub.actual {
					if !keep[ch] {
						delete(sub.actual, ch)
						delete(sub.dropSince, ch)
					}
				}
			}
			sub.chans = r.newSet
			if sub.chans == nil {
				sub.chans = []int{}
			}
		}
		for _, e := range r.vals {
			sub.actual[e.ch] = e.v
		}
		st.active[r.key] = true
	}
	for key := range st.active {
		if only != "" && key != only {
			continue
		}
		sub := st.subs[key]
		if sub == nil {
			delete(st.active, key)
			continue
		}
		pkts, settled := st.decideLocked(key, sub, now)
		if settled {
			delete(st.active, key)
		}
		if len(pkts) > 0 {
			outs = append(outs, countsOut{sub.addr, pkts})
		}
	}
	st.mu.Unlock()
	for _, o := range outs {
		for _, p := range o.pkts {
			s.sendPacket(p, o.addr)
		}
	}
}

// effLocked: the value the phone should have now for ch: the actual one,
// except that a drop is held (the old count, the old flags kept) until it
// has lasted countsLeaveDebounce. A rise is never held.
func (sub *countsSub) effLocked(ch int, now time.Time) countVal {
	a := sub.actual[ch]
	old, had := sub.sent[ch]
	if !had || (a.n >= old.n && old.f&^a.f == 0) {
		delete(sub.dropSince, ch)
		return a
	}
	t, held := sub.dropSince[ch]
	if !held {
		if sub.dropSince == nil {
			sub.dropSince = map[int]time.Time{}
		}
		sub.dropSince[ch], t = now, now
	}
	if now.Sub(t) >= countsLeaveDebounce {
		return a
	}
	v := countVal{n: old.n, f: a.f | old.f}
	if a.n > old.n {
		v.n = a.n
	}
	return v
}

// buildLocked makes what the phone should be sent now: a FULL when its list
// changed (or it has none yet), else a delta of what changed, at most
// countsMaxEntries (more = true: the rest waits). It records them as sent.
func (st *countsState) buildLocked(sub *countsSub, now time.Time) (pkts [][]byte, more bool) {
	if sub.chans == nil {
		return nil, false
	}
	if sub.fullNow || sub.needFull || sub.sent == nil {
		es := make([]countEntry, 0, len(sub.chans))
		sent := make(map[int]countVal, len(sub.chans))
		for _, ch := range sub.chans {
			v := sub.effLocked(ch, now)
			es = append(es, countEntry{ch, v})
			sent[ch] = v
		}
		sub.sent, sub.fullNow, sub.needFull, sub.lastSent = sent, false, false, now
		for ch := range sub.dropSince {
			if _, ok := sent[ch]; !ok {
				delete(sub.dropSince, ch)
			}
		}
		return [][]byte{buildChannelCounts(true, es)}, false
	}
	var es []countEntry
	for _, ch := range sub.chans {
		v := sub.effLocked(ch, now)
		if old, ok := sub.sent[ch]; ok && old == v {
			continue
		}
		if len(es) == countsMaxEntries {
			more = true
			break
		}
		es = append(es, countEntry{ch, v})
	}
	if len(es) == 0 {
		return nil, false
	}
	for _, e := range es {
		sub.sent[e.ch] = e.v
	}
	sub.lastSent = now
	return [][]byte{buildChannelCounts(false, es)}, more
}

// pendingLocked: does the phone have something to be sent now?
func (sub *countsSub) pendingLocked(now time.Time) bool {
	if sub.chans == nil {
		return false
	}
	if sub.fullNow || sub.needFull || sub.sent == nil {
		return true
	}
	for _, ch := range sub.chans {
		if old, ok := sub.sent[ch]; !ok || old != sub.effLocked(ch, now) {
			return true
		}
	}
	return false
}

// decideLocked: send now, wait (gap), or hand over to the piggyback
// (low power). settled: nothing more for the tick to do for this phone.
func (st *countsState) decideLocked(key string, sub *countsSub, now time.Time) (pkts [][]byte, settled bool) {
	if sub.fullNow {
		// A new subscription or sign-in: the phone has just sent us
		// something and is awake, low power or not.
		st.lpOffLocked(sub)
		sub.joinNow = false
		pkts, _ = st.buildLocked(sub, now)
		return pkts, len(sub.dropSince) == 0
	}
	if sub.joinNow {
		// Its own JOIN: awake and about to talk, so now, low power or not.
		sub.joinNow = false
		st.lpOffLocked(sub)
		if !sub.pendingLocked(now) {
			return nil, len(sub.dropSince) == 0
		}
		pkts, more := st.buildLocked(sub, now)
		if more && sub.lowPower {
			st.lpOnLocked(key, sub)
		}
		return pkts, !more && len(sub.dropSince) == 0
	}
	if !sub.pendingLocked(now) {
		st.lpOffLocked(sub)
		return nil, len(sub.dropSince) == 0
	}
	if sub.lowPower {
		// Never a wake-up of its own: the next packet to it carries these.
		st.lpOnLocked(key, sub)
		return nil, len(sub.dropSince) == 0
	}
	st.lpOffLocked(sub)
	if now.Sub(sub.lastSent) < countsMinGap {
		return nil, false
	}
	pkts, more := st.buildLocked(sub, now)
	return pkts, !more && len(sub.dropSince) == 0
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) || (a == nil) != (b == nil) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// --- who would hear it --------------------------------------------------------------

// countsPass caches, for one recompute, what each (agency, channel) reaches.
// Built and used under s.mu (read).
type countsPass struct {
	s     *Server
	now   time.Time
	gw    map[string]*LMRBridge // gateway login key -> its bridge
	adhoc map[int]bool          // channel numbers with an ad-hoc group
	aud   map[string]*countsAudience
	mon   map[int]map[string][]*Client // channel -> agency -> always-listen clients
}

// countsAudience: who a frame on (agency, channel) reaches, the talker not
// yet left out (relayAudioOn leaves it out by name).
type countsAudience struct {
	none     bool                  // no channel record: nothing is relayed at all
	people   map[string]struct{}   // client keys of phones that count
	gateways map[string]*LMRBridge // radio gateways it reaches (not people)
	// consoles that hear it (not people), worked out on first use.
	consoles     []countsConsole
	consolesDone bool
}

type countsConsole struct{ user, agency string }

func (s *Server) newCountsPassLocked(now time.Time) *countsPass {
	p := &countsPass{s: s, now: now, gw: map[string]*LMRBridge{}, aud: map[string]*countsAudience{},
		mon: map[int]map[string][]*Client{}}
	for _, b := range s.lmrBridges {
		if b.Username != "" {
			p.gw[userKey(b.ownerAgency(), b.Username)] = b
		}
	}
	if s.groupMgr != nil {
		s.groupMgr.mu.Lock()
		for _, a := range s.groupMgr.adhoc {
			if p.adhoc == nil {
				p.adhoc = map[int]bool{}
			}
			p.adhoc[a.channel] = true
		}
		s.groupMgr.mu.Unlock()
	}
	return p
}

// gateway: the bridge c is the gateway login of (ownLMRBridge's rule), or nil.
func (p *countsPass) gateway(c *Client) *LMRBridge {
	k := userKey(c.AgencyID, c.Username)
	if b := p.gw[k]; b != nil && (c.Account == "" || c.Account == k) {
		return b
	}
	return nil
}

// person: does c count as someone listening? Not a console, a gateway (the
// caller sorts those out first), a paused gateway, a disabled account (or a
// guest of a disabled inviter), or an invited guest past its expiry. Those
// are normally signed out already; this keeps a count honest meanwhile.
func (p *countsPass) person(c *Client) bool {
	s := p.s
	if c == nil || c.Addr == nil || isConsoleAddr(c.Addr) || s.gatewayPaused(c) {
		return false
	}
	u := s.users[s.accountKeyLocked(c)]
	if s.userDisabledLocked(u) {
		return false
	}
	if u != nil && u.GuestExpiresAt != nil && !p.now.Before(*u.GuestExpiresAt) {
		return false
	}
	return true
}

func (p *countsPass) addPhone(au *countsAudience, c *Client) {
	if c == nil || c.Addr == nil || p.s.gatewayPaused(c) {
		return
	}
	k := userKey(c.AgencyID, c.Username)
	if b := p.gateway(c); b != nil {
		au.gateways[k] = b
		return
	}
	if p.person(c) {
		au.people[k] = struct{}{}
	}
}

// monitors: the clients always-listening to ch, by agency, from the index,
// once per pass.
func (p *countsPass) monitors(ch int) map[string][]*Client {
	if m, ok := p.mon[ch]; ok {
		return m
	}
	m := map[string][]*Client{}
	p.s.monitorsOfLocked(ch, func(mc *Client) { m[mc.AgencyID] = append(m[mc.AgencyID], mc) })
	p.mon[ch] = m
	return m
}

// audience walks what relayAudioOn walks for a talker of agency on ch: the
// channel record, the agency's always-listen phones, and the partner
// agencies' records and always-listen phones.
func (p *countsPass) audience(agency string, ch int) *countsAudience {
	key := channelKey(agency, ch)
	if au := p.aud[key]; au != nil {
		return au
	}
	s := p.s
	au := &countsAudience{people: map[string]struct{}{}, gateways: map[string]*LMRBridge{}}
	p.aud[key] = au
	channel := s.channels[key]
	if channel == nil || ch == EmergencyChannel {
		au.none = true
		return au
	}
	channel.mu.RLock()
	for _, c := range channel.Clients {
		p.addPhone(au, c)
	}
	channel.mu.RUnlock()
	mons := p.monitors(ch)
	for _, mc := range mons[agency] {
		p.addPhone(au, mc)
	}
	for _, a := range s.getMutualAidPartners(agency, ch) {
		if a == agency {
			continue
		}
		if pc := s.channels[channelKey(a, ch)]; pc != nil {
			pc.mu.RLock()
			for _, c := range pc.Clients {
				p.addPhone(au, c)
			}
			pc.mu.RUnlock()
		}
		for _, mc := range mons[a] {
			p.addPhone(au, mc)
		}
	}
	if isDirChannel(ch) {
		// A shared channel reaches a radio only as its linked radio.
		au.gateways = map[string]*LMRBridge{}
	}
	return au
}

// consoles: the consoles a frame on (agency, ch) reaches
// (fanOutToDispatchSkip), worked out once per pass.
func (p *countsPass) consoles(au *countsAudience, agency string, ch int) []countsConsole {
	if au.consolesDone {
		return au.consoles
	}
	au.consolesDone = true
	s := p.s
	if au.none {
		return nil
	}
	var d *DirChannel
	if isDirChannel(ch) {
		if d = s.dirChannelForNumberLocked(ch); d == nil || !d.servesAgency(agency) {
			return nil
		}
	}
	for k := range s.dispatchConns {
		c := s.clients[k]
		if c == nil {
			continue
		}
		if (d != nil && s.consoleListensDirLocked(c, d)) || (d == nil && consoleHears(c, agency, ch)) {
			au.consoles = append(au.consoles, countsConsole{c.Username, c.AgencyID})
		}
	}
	return au.consoles
}

// value: the count and flags for phone r on channel ch.
func (p *countsPass) value(r *Client, ch int) countVal {
	if ch == EmergencyChannel {
		return countVal{}
	}
	au := p.audience(r.AgencyID, ch)
	if au.none {
		return countVal{}
	}
	self := userKey(r.AgencyID, r.Username)
	n := len(au.people)
	if _, in := au.people[self]; in {
		n--
	}
	var extraGw []*LMRBridge
	if p.adhoc[ch] {
		extra, gws := p.adhocExtra(r, ch, au, self)
		n += extra
		extraGw = gws
	}
	if n > 0xFFFF {
		n = 0xFFFF
	}
	if n < 0 {
		n = 0
	}
	return countVal{n: uint16(n), f: p.flags(r, ch, au, extraGw, self)}
}

// flags: the RADIO and CONSOLE flags for phone r on channel ch, whose
// audience is au (extraGw: gateways r's ad-hoc group there adds).
func (p *countsPass) flags(r *Client, ch int, au *countsAudience, extraGw []*LMRBridge, self string) byte {
	rc := *r
	rc.Channel = ch
	var f byte
	if p.s.countsMayTalkLocked(&rc) && p.radio(&rc, au, extraGw, self) {
		f |= countsChRadio
	}
	for _, c := range p.consoles(au, r.AgencyID, ch) {
		if c.user == r.Username && (!isDirChannel(ch) || c.agency == r.AgencyID || c.agency == "") {
			continue // a console never hears its own callsign's talk
		}
		f |= countsChConsole
		break
	}
	return f
}

// adhocExtra: members of r's ad-hoc group on ch that the channel walk did
// not reach (relayAudioOn's group pass).
func (p *countsPass) adhocExtra(r *Client, ch int, au *countsAudience, self string) (int, []*LMRBridge) {
	s := p.s
	gkey := s.countsAdhocKeyLocked(r.Username, r.AgencyID, ch)
	if gkey == "" {
		return 0, nil
	}
	members := s.groupMgr.adhocMembersOf(gkey)
	if a := s.groupMgr.adhocInfo(gkey); a != nil {
		members = append(members, a.createdBy)
	}
	groupAgency := agencyFromKey(gkey)
	reach := s.mutualAidAgenciesLocked(groupAgency)
	seen := map[string]bool{}
	extra := 0
	var gws []*LMRBridge
	for _, u := range members {
		if u == "" || u == r.Username {
			continue
		}
		mc := s.findClientInAgencies(u, reach, groupAgency)
		if mc == nil || mc.Addr == nil || s.gatewayPaused(mc) {
			continue
		}
		k := userKey(mc.AgencyID, mc.Username)
		if k == self || seen[k] {
			continue
		}
		seen[k] = true
		if _, in := au.people[k]; in {
			continue
		}
		if b := p.gateway(mc); b != nil {
			if au.gateways[k] == nil {
				gws = append(gws, b)
			}
			continue
		}
		if p.person(mc) {
			extra++
		}
	}
	return extra, gws
}

// radio: would r's talk on its channel (rc.Channel) go out over a radio or
// into Zello? r may talk there (the caller checked).
func (p *countsPass) radio(rc *Client, au *countsAudience, extra []*LMRBridge, self string) bool {
	s := p.s
	if isDirChannel(rc.Channel) {
		// A linked radio, only while this talker's talk keys it.
		b, _ := s.radioTxLinkLocked(rc)
		return b != nil
	}
	acct := s.accountKeyLocked(rc)
	ok := func(b *LMRBridge) bool { return b.TxPolicy == LMRTxEveryone || b.mayTransmit(rc.AgencyID, acct) }
	for k, b := range au.gateways {
		if k != self && ok(b) {
			return true
		}
	}
	for _, b := range extra {
		if ok(b) {
			return true
		}
	}
	if isZelloChannel(rc.Channel) {
		for _, b := range s.zelloBridges {
			if !b.Enabled || atomic.LoadInt32(&b.running) != 1 {
				continue
			}
			maps := b.effectiveMappings()
			for i := range maps {
				if maps[i].servesAgency(rc.AgencyID) && maps[i].MeshChannel == rc.Channel {
					allowed, _, _ := s.zelloSendAllowedLocked(b, &maps[i], rc)
					return allowed
				}
			}
		}
	}
	return false
}

// countsMayTalkLocked: the permission part of bridgeTxAllowed (who may
// transmit, the guest rule), without the time limit or any logging. Caller
// holds s.mu.
func (s *Server) countsMayTalkLocked(c *Client) bool {
	bridged, guestsOK, _ := s.bridgeOnChannelLocked(c.AgencyID, c.Channel)
	if !bridged || s.isOwnBridgeChannelLocked(c) {
		return true
	}
	if _, refused := s.txRefusalLocked(c); refused != "" {
		return false
	}
	return guestsOK || !isGuestAccount(s.accountFor(c), c.AgencyID)
}

// countsAdhocKeyLocked is findAdhocForSpeaker for a caller holding s.mu.
func (s *Server) countsAdhocKeyLocked(user, agencyID string, channel int) string {
	if s.groupMgr == nil {
		return ""
	}
	in := func(key string) bool {
		a := s.groupMgr.adhocInfo(key)
		if a == nil {
			return false
		}
		if a.createdBy == user {
			return true
		}
		for _, m := range s.groupMgr.adhocMembersOf(key) {
			if m == user {
				return true
			}
		}
		return false
	}
	if own := channelKey(agencyID, channel); in(own) {
		return own
	}
	for agency := range s.mutualAidAgenciesLocked(agencyID) {
		if agency == agencyID {
			continue
		}
		if k := channelKey(agency, channel); in(k) {
			return k
		}
	}
	return ""
}

// --- which channels a phone is given ------------------------------------------------

// countsChannelsLocked: the channels phone c gets counts for, in order of
// importance, at most countsMaxEntries: the one it is tuned to, those it
// always listens to, its agency's talkgroups, ad-hoc groups it is in, its
// mutual-aid channels, then the LMR bridges and Zello channels it is
// announced. Shared channels: those it is tuned to or always listens to
// (the server is not told which others the phone keeps). Never EMERGENCY.
func (s *Server) countsChannelsLocked(c *Client, p *countsPass) []int {
	out := make([]int, 0, 64)
	seen := map[int]bool{EmergencyChannel: true}
	add := func(ch int) {
		if seen[ch] || len(out) >= countsMaxEntries {
			return
		}
		seen[ch] = true
		out = append(out, ch)
	}
	reach := func(ch int) bool {
		if !monitorableChannel(ch) {
			return false
		}
		if isDirChannel(ch) {
			d := s.dirChannelForNumberLocked(ch)
			return d != nil && d.servesAgency(c.AgencyID)
		}
		return true
	}
	// A gateway login is announced its own bridge only (joinAnnouncements).
	if b := p.gateway(c); b != nil {
		if b.Enabled && b.servesAgency(c.AgencyID) {
			add(b.Channel)
		}
		return out
	}
	if reach(c.Channel) {
		add(c.Channel)
	}
	for _, ch := range c.MonitoredChannels {
		if reach(ch) {
			add(ch)
		}
	}
	if a := s.agencies[c.AgencyID]; a != nil {
		for ch, n := 0, a.talkgroupCount(); ch < n; ch++ {
			add(ch)
		}
	}
	var extra []int
	if s.groupMgr != nil {
		visible := s.mutualAidAgenciesLocked(c.AgencyID)
		s.groupMgr.mu.Lock()
		for key, g := range s.groupMgr.adhoc {
			if visible[agencyFromKey(key)] && (g.createdBy == c.Username || g.members[c.Username]) {
				extra = append(extra, g.channel)
			}
		}
		s.groupMgr.mu.Unlock()
		sort.Ints(extra)
		for _, ch := range extra {
			add(ch)
		}
	}
	extra = extra[:0]
	for _, l := range s.mutualAidLinks {
		if l.Active && containsString(l.Agencies, c.AgencyID) {
			extra = append(extra, l.Channel)
		}
	}
	sort.Ints(extra)
	for _, ch := range extra {
		add(ch)
	}
	extra = extra[:0]
	for _, b := range s.lmrBridges {
		if b.Enabled && b.servesAgency(c.AgencyID) {
			extra = append(extra, b.Channel)
		}
	}
	sort.Ints(extra)
	for _, ch := range extra {
		add(ch)
	}
	extra = extra[:0]
	for _, b := range s.zelloBridges {
		if !b.Enabled || !b.announced {
			continue
		}
		for _, m := range b.effectiveMappings() {
			if m.ZelloChannel != "" && m.servesAgency(c.AgencyID) {
				extra = append(extra, m.MeshChannel)
			}
		}
	}
	sort.Ints(extra)
	for _, ch := range extra {
		add(ch)
	}
	return out
}

// --- dispatch console rows ---------------------------------------------------------

// consoleListening: phones listening on a console row (agency, ch), and
// whether a radio gateway or Zello session is on it. A console is not a
// person, so nobody is left out. Caller holds s.mu.
func (p *countsPass) consoleListening(agency string, ch int) (*int, bool) {
	if ch == EmergencyChannel {
		return nil, false
	}
	au := p.audience(agency, ch)
	n := len(au.people)
	radio := len(au.gateways) > 0
	if !radio && isZelloChannel(ch) {
		for _, b := range p.s.zelloBridges {
			if !b.Enabled || atomic.LoadInt32(&b.running) != 1 {
				continue
			}
			for _, m := range b.effectiveMappings() {
				if m.servesAgency(agency) && m.MeshChannel == ch {
					radio = true
				}
			}
		}
	}
	return &n, radio
}

// countsClientGoneLocked: client c (key) is leaving the server: its own
// state goes, and the channel it was on changes. A console or a gateway can
// change flags anywhere. Caller holds s.mu for writing.
func (s *Server) countsClientGoneLocked(key string, c *Client) {
	if s.counts.n.Load() == 0 {
		return
	}
	s.countsForget(key)
	s.countsMark(c.Channel)
	if isConsoleAddr(c.Addr) || s.isGatewayLogin(c) {
		s.countsMarkAll()
	}
}

// dirAnyRecordAgencyLocked: an agency with a record for shared channel d that
// d still reaches (the owner first, else the lowest id), or "" for none.
// Caller holds s.mu.
func (s *Server) dirAnyRecordAgencyLocked(d *DirChannel) string {
	if d.recAgencies[d.OwnerAgencyID] && d.servesAgency(d.OwnerAgencyID) && s.channels[channelKey(d.OwnerAgencyID, d.Number)] != nil {
		return d.OwnerAgencyID
	}
	best := ""
	for a := range d.recAgencies {
		if d.servesAgency(a) && s.channels[channelKey(a, d.Number)] != nil && (best == "" || a < best) {
			best = a
		}
	}
	return best
}
