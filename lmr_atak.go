// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// LMR bridge markers on the ATAK map.
//
// An administrator gives an LMR bridge a location and switches on "Show in
// ATAK". The server then publishes one CoT marker for the bridge's channel on
// the TAK connection (tak.go) of every agency in the bridge, and on the master
// TAK connection (tak_master.go) when an agency in the bridge shares with it
// and its own connection is not to that same server. ATAK users with
// the MeshRelay plugin tap it to listen through their own MeshRelay login.
//
// The marker carries the channel number and name, nothing else: no stream
// address and no secret. Hearing the channel still needs a MeshRelay login
// with access to it; the marker only says where the radio is.
//
// Lifecycle:
//   - shown: sent at once when switched on, moved or renamed, then every 60 s
//     with a stale time 180 s ahead, and again right after a TAK reconnect;
//   - withdrawn (switched off, location removed, bridge paused or deleted, or
//     an agency removed from the bridge): the affected TAK connections get the
//     marker once more with a stale time of now, then the standard t-x-d-d
//     delete, so it leaves ATAK maps at once rather than after 180 s.
//
// Locking: the publisher reads the bridge store under s.mu (read lock) into a
// plain snapshot, releases it, and only then looks up TAK connections and
// writes. It never holds s.mu, the TAK manager's lock or a connection's lock
// while writing to the network (takConn.send writes with no lock held).

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/gorilla/mux"
)

// Marker type and ATAK icon, agreed with the ATAK plugin. The plugin
// recognises the marker by its <__meshrelay kind="lmr"> detail; these two
// only decide how ATAK draws it: the radio-tower icon of ATAK's stock
// "Responder Icons" iconset, whose own type is a-n-G (a neutral ground point
// with the normal marker radial menu). An empty icon leaves out <usericon>.
const (
	LMRMarkerType = "a-n-G"
	LMRMarkerIcon = "de450cbf-2ffc-47fb-bd2b-ba2db89b035e/Incident/Communication-Ops-Generic.png"
)

const (
	lmrMarkerUIDPrefix = "MeshRelay-LMR-"
	lmrMarkerInterval  = 60 * time.Second  // re-send period
	lmrMarkerStale     = 180 * time.Second // stale = now + this
	// A withdrawal that cannot be delivered (TAK connection down) is retried
	// on each pass for this long, then dropped: by then the TAK server's copy
	// has long gone stale.
	lmrWithdrawKeep = time.Hour

	lmrMarkerRemarks = "Radio channel bridged by MeshRelay. Listen with the MeshRelay ATAK plugin."
)

// lmrMarker is everything a marker needs, copied out of the bridge store so
// no lock is held while it is built and sent.
type lmrMarker struct {
	BridgeID string
	Channel  int
	Name     string
	Lat, Lon float64
}

func lmrMarkerUID(bridgeID string) string { return lmrMarkerUIDPrefix + bridgeID }

// validLMRLocation checks a marker location: finite, latitude -90..90,
// longitude -180..180.
func validLMRLocation(lat, lon float64) error {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || math.IsNaN(lon) || math.IsInf(lon, 0) {
		return errors.New("latitude and longitude must be numbers")
	}
	if lat < -90 || lat > 90 {
		return errors.New("latitude must be between -90 and 90")
	}
	if lon < -180 || lon > 180 {
		return errors.New("longitude must be between -180 and 180")
	}
	return nil
}

// atakMarkerOn reports whether this bridge's marker should be on the map: the
// switch is on, it has a valid location, and the bridge is not paused (a
// paused bridge's channel is withdrawn from phones, so there is nothing to
// listen to).
func (b *LMRBridge) atakMarkerOn() bool {
	return b.Enabled && b.ShowInATAK && b.Lat != nil && b.Lon != nil &&
		validLMRLocation(*b.Lat, *b.Lon) == nil
}

// --- CoT builders -------------------------------------------------------------

func cotStamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func cotCoord(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// lmrMarkerCoT builds the marker event. server is the MeshRelay server's
// identity (hex public key) or "" to leave the attribute out. A stale time of
// now (stale == 0) is the "withdraw" copy.
func lmrMarkerCoT(m lmrMarker, server string, now time.Time, stale time.Duration) string {
	icon := ""
	if LMRMarkerIcon != "" {
		icon = `<usericon iconsetpath="` + xmlEsc(LMRMarkerIcon) + `"/>`
	}
	srv := ""
	if server != "" {
		srv = ` server="` + xmlEsc(server) + `"`
	}
	ts := cotStamp(now)
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>`+
		`<event version="2.0" uid="%s" type="%s" how="h-g-i-g-o" time="%s" start="%s" stale="%s">`+
		`<point lat="%s" lon="%s" hae="9999999.0" ce="9999999.0" le="9999999.0"/>`+
		`<detail><contact callsign="%s"/>%s`+
		`<__meshrelay kind="lmr" channel="%d" name="%s"%s/>`+
		`<remarks>%s</remarks></detail></event>`,
		xmlEsc(lmrMarkerUID(m.BridgeID)), xmlEsc(LMRMarkerType), ts, ts, cotStamp(now.Add(stale)),
		cotCoord(m.Lat), cotCoord(m.Lon),
		xmlEsc(m.Name), icon,
		m.Channel, xmlEsc(m.Name), srv,
		xmlEsc(lmrMarkerRemarks))
}

// lmrMarkerDeleteCoT is ATAK's own delete message (t-x-d-d): ATAK removes the
// map item named by the link uid. tak.go handles incoming deletes the same way.
func lmrMarkerDeleteCoT(bridgeID string, now time.Time) string {
	return cotDeleteCoT(lmrMarkerUID(bridgeID), now)
}

// cotDeleteCoT: the t-x-d-d delete for the map item uid.
func cotDeleteCoT(uid string, now time.Time) string {
	ts := cotStamp(now)
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>`+
		`<event version="2.0" uid="%s" type="t-x-d-d" how="h-g-i-g-o" time="%s" start="%s" stale="%s">`+
		`<point lat="0" lon="0" hae="9999999.0" ce="9999999.0" le="9999999.0"/>`+
		`<detail><link uid="%s" relation="none" type="none"/><__forcedelete/></detail></event>`,
		newUUID(), ts, ts, cotStamp(now.Add(20*time.Second)), xmlEsc(uid))
}

// lmrMarkerWithdrawCoT: the marker once more with stale = now (so the TAK
// server's latest-copy cache no longer hands it to clients that connect
// later), followed by the delete that takes it off maps right away.
func lmrMarkerWithdrawCoT(m lmrMarker, server string, now time.Time) string {
	return lmrMarkerCoT(m, server, now, 0) + lmrMarkerDeleteCoT(m.BridgeID, now)
}

// --- publisher ------------------------------------------------------------------

// takMarkerItem is one map marker a publisher keeps on TAK connections: the
// LMR publisher's are lmrItem values, the shared-channel publisher's
// *dirMarker (dir_markers.go). Items are immutable once built.
type takMarkerItem interface {
	// markerKey is compared between passes: a different key is a change,
	// sent at once.
	markerKey() string
	// markerLog names the marker in the log ("ATAK marker for ...").
	markerLog() string
	markerCoT(now time.Time, stale time.Duration) string
	// markerWithdrawCoT: the stale-now copy followed by the t-x-d-d delete.
	markerWithdrawCoT(now time.Time) string
}

type takMarkerShown struct {
	item   takMarkerItem
	key    string
	sentAt time.Time
}

type takMarkerPending struct {
	item  takMarkerItem
	since time.Time
}

// paceBucket is a token bucket of TAK events for one target.
type paceBucket struct {
	tokens float64
	at     time.Time
}

// takMarkerPublisher keeps a set of map markers on TAK connections: it sends
// what is wanted and withdraws what no longer is. One goroutine runs it (or a
// test calling pass directly); it holds no lock while it writes.
//
// Two kinds run: the LMR publisher (resendAll: every pass sends every marker
// again, every 60 s, unpaced, exactly as before shared channels existed) and
// the shared-channel publisher (paced: new and changed markers and
// withdrawals first, then re-sends when their interval is due, at most rate
// events a second per target with a burst).
type takMarkerPublisher struct {
	s     *Server
	label string // log prefix
	kick  chan struct{}

	// deliver writes a CoT document on a target's TAK connection (an agency
	// ID or takMasterTarget) and reports whether it went out (false: no
	// connection, not connected, or the write failed). Tests may replace it.
	deliver func(target, cot string) bool
	now     func() time.Time
	// desired: target -> marker id -> marker. Takes s.mu itself.
	desired func() map[string]map[string]takMarkerItem

	interval  time.Duration // re-send period
	stale     time.Duration // stale = now + this
	resendAll bool          // every pass re-sends everything (LMR)
	rate      float64       // paced: events per second per target (0 = unpaced)
	burst     float64       // paced: bucket size
	refresh   time.Duration // paced: the wanted set is rebuilt at least this often

	// sameServer(a, b): target b is connected and goes to the same TAK server
	// as target a. A withdrawal on a is then skipped while b still wants the
	// marker: the delete would take b's copy off that server's maps too. nil
	// (LMR): never.
	sameServer func(a, b string) bool
	// sameAudience(a, b): one copy on a reaches the same people as one on b
	// (both connected, same TAK server, same explicit TAK groups), so only
	// one of them carries the marker. nil (LMR): never.
	sameAudience func(a, b string) bool

	// Owned by the publishing goroutine.
	shown   map[string]map[string]takMarkerShown   // target -> id -> marker last delivered there
	pending map[string]map[string]takMarkerPending // target -> id -> withdrawal not yet delivered
	buckets map[string]*paceBucket
	wasDown map[string]bool                     // paced: delivery to the target failed on the last step
	want    map[string]map[string]takMarkerItem // the wanted set of the last full pass (paced)
	wantAt  time.Time
}

// lmrMarkerPublisher is the LMR instance's type (kept for its callers).
type lmrMarkerPublisher = takMarkerPublisher

func newTakMarkerPublisher(s *Server, label string) *takMarkerPublisher {
	return &takMarkerPublisher{
		s:       s,
		label:   label,
		kick:    make(chan struct{}, 1),
		deliver: s.takDeliver,
		now:     time.Now,
		shown:   map[string]map[string]takMarkerShown{},
		pending: map[string]map[string]takMarkerPending{},
		buckets: map[string]*paceBucket{},
		wasDown: map[string]bool{},
	}
}

// lmrItem is an LMR bridge marker as the generic publisher carries it.
type lmrItem struct {
	m      lmrMarker
	server string
}

func (i lmrItem) markerKey() string { return fmt.Sprintf("%#v", i) }
func (i lmrItem) markerLog() string {
	return fmt.Sprintf("ATAK marker for %q (ch %d)", i.m.Name, i.m.Channel)
}
func (i lmrItem) markerCoT(now time.Time, stale time.Duration) string {
	return lmrMarkerCoT(i.m, i.server, now, stale)
}
func (i lmrItem) markerWithdrawCoT(now time.Time) string {
	return lmrMarkerWithdrawCoT(i.m, i.server, now)
}

func (s *Server) lmrMarkers() *lmrMarkerPublisher {
	s.lmrPubOnce.Do(func() {
		p := newTakMarkerPublisher(s, "LMR")
		p.interval, p.stale, p.resendAll = lmrMarkerInterval, lmrMarkerStale, true
		p.desired = s.lmrDesiredItems
		s.lmrPub = p
	})
	return s.lmrPub
}

// lmrDesiredItems is lmrDesiredMarkers in the publisher's form.
func (s *Server) lmrDesiredItems() map[string]map[string]takMarkerItem {
	server := s.lmrServerID()
	out := map[string]map[string]takMarkerItem{}
	for target, ms := range s.lmrDesiredMarkers() {
		out[target] = make(map[string]takMarkerItem, len(ms))
		for id, m := range ms {
			out[target][id] = lmrItem{m: m, server: server}
		}
	}
	return out
}

// takMarkersChanged asks both marker publishers (LMR bridges, shared channels)
// for a pass now: a bridge or shared channel changed, or a TAK connection came
// up. Never blocks; requests coalesce. Safe to call holding s.mu.
func (s *Server) takMarkersChanged() {
	for _, p := range []*takMarkerPublisher{s.lmrMarkers(), s.dirMarkers()} {
		select {
		case p.kick <- struct{}{}:
		default:
		}
	}
}

// lmrMarkersChanged is takMarkersChanged (the name the bridge code uses).
func (s *Server) lmrMarkersChanged() { s.takMarkersChanged() }

// startLMRMarkers runs the publisher until the server shuts down.
func (s *Server) startLMRMarkers() {
	p := s.lmrMarkers()
	go p.run(s.shutdown)
}

func (p *takMarkerPublisher) run(stop <-chan struct{}) {
	if p.resendAll {
		p.pass()
		tick := time.NewTicker(p.interval)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			case <-p.kick:
			}
			p.pass()
		}
	}
	timer := time.NewTimer(p.pass())
	defer timer.Stop()
	for {
		var wait time.Duration
		select {
		case <-stop:
			return
		case <-p.kick:
			wait = p.pass()
		case <-timer.C:
			wait = p.drain()
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
	}
}

// takDeliver sends on the agency's TAK connection (or, for takMasterTarget,
// on the master) if it is connected.
func (s *Server) takDeliver(agency, cot string) bool {
	var tc *takConn
	if agency == takMasterTarget {
		tc = s.takMasterConn()
	} else {
		tc = s.takConnFor(agency) // takes and releases the manager lock
	}
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	up := tc.status == "connected" && tc.conn != nil
	tc.mu.Unlock()
	if !up {
		return false
	}
	return tc.send(cot) // writes with no lock held
}

// lmrDesiredMarkers snapshots which markers belong on which agency's TAK
// connection (and on the master, under takMasterTarget). Takes s.mu for
// reading and returns plain values.
func (s *Server) lmrDesiredMarkers() map[string]map[string]lmrMarker {
	viaMaster := map[string]bool{}
	for _, a := range s.takMasterOutboundAgencies() { // before s.mu: it takes the TAK locks
		viaMaster[a] = true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string]map[string]lmrMarker{}
	var pl *dirMapPlan
	for _, b := range s.lmrBridges {
		if !b.atakMarkerOn() {
			continue
		}
		m := lmrMarker{BridgeID: b.ID, Channel: b.Channel, Name: b.displayName(), Lat: *b.Lat, Lon: *b.Lon}
		// A bridge linked into a shared channel whose own marker is shown
		// at the same place: that marker stands for the radio where it is
		// published (lmr_shared_link.go), unless the owner keeps both.
		var covered map[string]bool
		masterCovered := false
		if s.linkedDirOfLocked(b) != nil {
			if pl == nil {
				p := s.dirMapPlanLocked()
				pl = &p
			}
			covered, masterCovered = s.radioMarkerCoveredLocked(b, *pl, viaMaster)
		}
		for _, a := range s.lmrBridgeAgenciesLocked(b) { // listed, or every agency (share-all)
			if covered[a] {
				continue
			}
			if out[a] == nil {
				out[a] = map[string]lmrMarker{}
			}
			out[a][b.ID] = m
			if viaMaster[a] && !masterCovered {
				if out[takMasterTarget] == nil {
					out[takMasterTarget] = map[string]lmrMarker{}
				}
				out[takMasterTarget][b.ID] = m
			}
		}
	}
	return out
}

// lmrTargetName names a publisher target in the log.
func lmrTargetName(agency string) string {
	if agency == takMasterTarget {
		return "the master TAK server"
	}
	return "agency " + agency
}

// lmrServerID is the value of the marker's server attribute: the server's
// permanent identity public key in hex, which phones already pin from the
// enrollment QR ("spk") or their first secure sign-in. "" when there is none.
func (s *Server) lmrServerID() string {
	pub := s.identityPublic() // set once at start-up, never changed
	if len(pub) == 0 {
		return ""
	}
	return hex.EncodeToString(pub)
}

// pass rebuilds the wanted set and brings every TAK connection up to date:
// withdraw what should no longer be shown, (re)send what should. No lock is
// held while sending. Returns how long the paced publisher may sleep.
func (p *takMarkerPublisher) pass() time.Duration {
	now := p.now()
	want := p.desired()
	if p.sameAudience != nil {
		want = p.dedupe(want)
	}
	p.want, p.wantAt = want, now
	return p.step(now)
}

// drain continues a paced publisher between full passes: re-sends that came
// due and what pacing held back. The wanted set is rebuilt every refresh.
func (p *takMarkerPublisher) drain() time.Duration {
	now := p.now()
	if p.want == nil || p.resendAll || now.Sub(p.wantAt) >= p.refresh {
		return p.pass()
	}
	return p.step(now)
}

// dedupe drops a marker from a target when an earlier target (in sorted
// order) with the same audience carries it.
func (p *takMarkerPublisher) dedupe(want map[string]map[string]takMarkerItem) map[string]map[string]takMarkerItem {
	targets := make([]string, 0, len(want))
	for t := range want {
		targets = append(targets, t)
	}
	sort.Strings(targets)
	for i, t := range targets {
		for _, r := range targets[:i] {
			if !p.sameAudience(r, t) {
				continue
			}
			for id := range want[t] {
				if _, ok := want[r][id]; ok {
					delete(want[t], id)
				}
			}
		}
		if len(want[t]) == 0 {
			delete(want, t)
		}
	}
	return want
}

// take spends n events of target's bucket; always true when unpaced.
func (p *takMarkerPublisher) take(target string, now time.Time, n float64) bool {
	if p.rate <= 0 {
		return true
	}
	b := p.buckets[target]
	if b == nil {
		b = &paceBucket{tokens: p.burst, at: now}
		p.buckets[target] = b
	}
	if now.After(b.at) {
		b.tokens = math.Min(p.burst, b.tokens+now.Sub(b.at).Seconds()*p.rate)
		b.at = now
	}
	if b.tokens < n {
		return false
	}
	b.tokens -= n
	return true
}

func (p *takMarkerPublisher) refund(target string, n float64) {
	if b := p.buckets[target]; b != nil {
		b.tokens = math.Min(p.burst, b.tokens+n)
	}
}

// step brings every target (agency, or takMasterTarget) up to date with p.want.
func (p *takMarkerPublisher) step(now time.Time) time.Duration {
	want := p.want
	same := map[[2]string]bool{}
	keptElsewhere := func(agency, id string) bool {
		if p.sameServer == nil {
			return false
		}
		for other, ms := range want {
			if other == agency {
				continue
			}
			if _, ok := ms[id]; !ok {
				continue
			}
			k := [2]string{agency, other}
			v, ok := same[k]
			if !ok {
				v = p.sameServer(agency, other)
				same[k] = v
			}
			if v {
				return true
			}
		}
		return false
	}
	backlog := false
	down := map[string]bool{}
	// The paced publisher can move thousands of markers in a step: it logs
	// one line per target, the LMR publisher one per marker as before.
	type tally struct{ published, withdrawn, kept int }
	counts := map[string]*tally{}
	count := func(agency string) *tally {
		if counts[agency] == nil {
			counts[agency] = &tally{}
		}
		return counts[agency]
	}

	// Shown but no longer wanted -> withdraw.
	for agency, ms := range p.shown {
		for id, sh := range ms {
			if _, ok := want[agency][id]; ok {
				continue
			}
			delete(ms, id)
			if keptElsewhere(agency, id) {
				count(agency).kept++
				continue
			}
			if p.pending[agency] == nil {
				p.pending[agency] = map[string]takMarkerPending{}
			}
			p.pending[agency][id] = takMarkerPending{item: sh.item, since: now}
		}
		if len(ms) == 0 {
			delete(p.shown, agency)
		}
	}

	for agency, ws := range p.pending {
		for id, w := range ws {
			_, wanted := want[agency][id]
			switch {
			case wanted:
				delete(ws, id) // wanted again: the send below replaces it
			case keptElsewhere(agency, id):
				delete(ws, id)
			case down[agency]:
				if now.Sub(w.since) > lmrWithdrawKeep {
					delete(ws, id)
				}
			case !p.take(agency, now, 2):
				backlog = true
			case p.deliver(agency, w.item.markerWithdrawCoT(now)):
				if p.resendAll {
					log.Printf("%s: %s withdrawn from %s", p.label, w.item.markerLog(), lmrTargetName(agency))
				} else {
					count(agency).withdrawn++
				}
				delete(ws, id)
			default:
				if p.rate > 0 {
					p.refund(agency, 2)
					down[agency] = true
				}
				if now.Sub(w.since) > lmrWithdrawKeep {
					delete(ws, id)
				}
			}
		}
		if len(ws) == 0 {
			delete(p.pending, agency)
		}
	}

	for agency, ms := range want {
		if p.resendAll {
			for id, it := range ms {
				if !p.deliver(agency, it.markerCoT(now, p.stale)) {
					continue // not connected: a reconnect triggers a pass
				}
				p.markShown(agency, id, it, now, true)
			}
			continue
		}
		if down[agency] {
			continue
		}
		if p.wasDown[agency] {
			// Back after a failed delivery (a reconnect, say): everything
			// shown there is due again, so the TAK server has it all.
			for id, sh := range p.shown[agency] {
				sh.sentAt = time.Time{}
				p.shown[agency][id] = sh
			}
		}
		var fresh, due []string
		for id, it := range ms {
			sh, ok := p.shown[agency][id]
			switch {
			case !ok || sh.key != it.markerKey():
				fresh = append(fresh, id)
			case now.Sub(sh.sentAt) >= p.interval:
				due = append(due, id)
			}
		}
		sort.Strings(fresh)
		sort.Slice(due, func(i, j int) bool {
			a, b := p.shown[agency][due[i]].sentAt, p.shown[agency][due[j]].sentAt
			if !a.Equal(b) {
				return a.Before(b)
			}
			return due[i] < due[j]
		})
		for _, id := range append(fresh, due...) {
			if !p.take(agency, now, 1) {
				backlog = true
				break
			}
			it := ms[id]
			if !p.deliver(agency, it.markerCoT(now, p.stale)) {
				p.refund(agency, 1)
				down[agency] = true // not connected: a reconnect triggers a pass
				break
			}
			if prev, ok := p.shown[agency][id]; !ok || prev.key != it.markerKey() {
				count(agency).published++
			}
			p.markShown(agency, id, it, now, false)
		}
	}
	for agency, c := range counts {
		log.Printf("%s: %s: %d ATAK marker(s) published or changed, %d withdrawn, %d left to another connection to the same TAK server",
			p.label, lmrTargetName(agency), c.published, c.withdrawn, c.kept)
	}

	// Remember which targets failed, and forget buckets of targets with
	// nothing left.
	if !p.resendAll {
		for agency := range want {
			if down[agency] {
				p.wasDown[agency] = true
			} else {
				delete(p.wasDown, agency)
			}
		}
	}
	for t := range p.wasDown {
		if want[t] == nil {
			delete(p.wasDown, t)
		}
	}
	for t := range p.buckets {
		if want[t] == nil && p.shown[t] == nil && p.pending[t] == nil {
			delete(p.buckets, t)
		}
	}
	return p.nextWake(now, backlog, down)
}

func (p *takMarkerPublisher) markShown(agency, id string, it takMarkerItem, now time.Time, logChange bool) {
	if p.shown[agency] == nil {
		p.shown[agency] = map[string]takMarkerShown{}
	}
	key := it.markerKey()
	if prev, ok := p.shown[agency][id]; logChange && (!ok || prev.key != key) {
		log.Printf("%s: %s published to %s", p.label, it.markerLog(), lmrTargetName(agency))
	}
	p.shown[agency][id] = takMarkerShown{item: it, key: key, sentAt: now}
}

// nextWake: how long a paced publisher may sleep: soon while pacing holds
// markers back, else until the next re-send is due, at most until the next
// refresh of the wanted set.
func (p *takMarkerPublisher) nextWake(now time.Time, backlog bool, down map[string]bool) time.Duration {
	if p.resendAll {
		return p.interval
	}
	if backlog {
		return time.Second
	}
	wake := p.refresh - now.Sub(p.wantAt)
	for target, ms := range p.shown {
		if down[target] {
			continue
		}
		for _, sh := range ms {
			if d := sh.sentAt.Add(p.interval).Sub(now); d < wake {
				wake = d
			}
		}
	}
	if wake < time.Second {
		wake = time.Second
	}
	return wake
}

// --- dashboard state ------------------------------------------------------------

// takLinkState says whether an agency's TAK connection can carry a marker:
// "connected", "down" (configured and switched on, not connected now),
// "off" (configured, switched off) or "none" (no TAK connection configured).
// Takes the TAK manager's lock and the connection's lock, one at a time; the
// caller must not hold s.mu.
func (s *Server) takLinkState(agency string) string {
	m := s.tak()
	m.mu.Lock()
	cfg, configured := m.cfgs[agency]
	tc := m.conns[agency]
	m.mu.Unlock()
	if !configured {
		return "none"
	}
	if !cfg.Enabled || tc == nil {
		return "off"
	}
	tc.mu.Lock()
	up := tc.status == "connected" && tc.conn != nil
	tc.mu.Unlock()
	if up {
		return "connected"
	}
	return "down"
}

// takMasterLinkState says whether the master TAK connection carries an
// agency's markers, matching what lmrDesiredMarkers and takDeliver do:
//
//	"none"        no master TAK connection is set up
//	"not_shared"  set up, but the agency does not take part (switch off, not the home agency)
//	"off"         the agency takes part, the master connection is switched off
//	"same_server" the agency's own connection goes to the master's TAK server,
//	              so its markers go out once, on its own connection
//	"connecting"  the master runs but is not connected now
//	"connected"   the master carries the agency's markers
//
// Only states, never the master's address. Takes the TAK manager's lock, s.mu
// and connection locks, one at a time; the caller must hold none of them.
func (s *Server) takMasterLinkState(agency string) string {
	m := s.tak()
	m.mu.Lock()
	configured, mc, own := m.masterCfg != nil, m.master, m.conns[agency]
	m.mu.Unlock()
	switch {
	case !configured:
		return "none"
	case !s.agencySharesMaster(agency):
		return "not_shared"
	case mc == nil:
		return "off"
	case own != nil && takSameServer(own, mc):
		return "same_server"
	}
	mc.mu.Lock()
	up := mc.status == "connected" && mc.conn != nil
	mc.mu.Unlock()
	if up {
		return "connected"
	}
	return "connecting"
}

// lmrAtakAgencyState is one row of "where is this marker being sent" for one
// agency in the bridge: its own TAK link, the master's, and where the marker
// goes right now.
type lmrAtakAgencyState struct {
	AgencyID string `json:"agency_id"`
	Name     string `json:"name"`
	TAK      string `json:"tak"`    // own connection: takLinkState
	Master   string `json:"master"` // takMasterLinkState
	Sent     string `json:"sent"`   // "own", "master", "both" or "none"
}

// lmrAtakSent combines the two link states into where the marker goes now.
func lmrAtakSent(own, master string) string {
	o, m := own == "connected", master == "connected"
	switch {
	case o && m:
		return "both"
	case o:
		return "own"
	case m:
		return "master"
	}
	return "none"
}

// lmrAtakDelivery: where agency's copy of a shown marker goes. Same locking
// as takLinkState.
func (s *Server) lmrAtakDelivery(agency string) lmrAtakAgencyState {
	st := lmrAtakAgencyState{AgencyID: agency, TAK: s.takLinkState(agency), Master: s.takMasterLinkState(agency)}
	st.Sent = lmrAtakSent(st.TAK, st.Master)
	return st
}

// --- API --------------------------------------------------------------------------

// handleLMRBridgeATAK sets a bridge's ATAK marker: the switch and the location,
// replaced as a whole. The owning agency or a super admin, like every other
// change to a bridge (pause, guests, sharing).
//
//	PUT {"show_in_atak": true, "lat": 41.65, "lon": -74.69}
//	PUT {"show_in_atak": false, "lat": null, "lon": null}   (clears the location)
func (s *Server) handleLMRBridgeATAK(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper := s.callerAgency(r)

	var req struct {
		ShowInATAK bool     `json:"show_in_atak"`
		Lat        *float64 `json:"lat"`
		Lon        *float64 `json:"lon"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if (req.Lat == nil) != (req.Lon == nil) {
		writeJSONError(w, http.StatusBadRequest, "enter both latitude and longitude, or neither")
		return
	}
	if req.Lat != nil {
		if err := validLMRLocation(*req.Lat, *req.Lon); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.ShowInATAK && req.Lat == nil {
		writeJSONError(w, http.StatusBadRequest, "set the bridge's location before showing it in ATAK")
		return
	}

	s.mu.Lock()
	b := s.lmrBridges[id]
	if b == nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "bridge not found")
		return
	}
	if !b.ownedBy(mine) && !isSuper {
		s.mu.Unlock()
		writeJSONError(w, http.StatusForbidden, "only the owning agency can change this bridge")
		return
	}
	b.ShowInATAK = req.ShowInATAK
	b.Lat, b.Lon = nil, nil
	if req.Lat != nil {
		lat, lon := *req.Lat, *req.Lon
		b.Lat, b.Lon = &lat, &lon
	}
	agencies := s.lmrBridgeAgenciesLocked(b)
	name, enabled := b.displayName(), b.Enabled
	s.mu.Unlock()

	s.lmrMarkersChanged()
	if err := s.saveLMRBridges(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	log.Printf("LMR: bridge %s (%q) ATAK marker %s by %s", id, name,
		map[bool]string{true: "ON", false: "off"}[req.ShowInATAK], nonEmpty(mine, "super admin"))

	// An agency admin sees its own TAK link only; a super admin sees all.
	states := make([]lmrAtakAgencyState, 0, len(agencies))
	for _, a := range agencies {
		if isSuper || a == mine {
			st := s.lmrAtakDelivery(a)
			st.Name = nonEmpty(s.agencyDisplayName(a), a)
			states = append(states, st)
		}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok", "show_in_atak": req.ShowInATAK, "lat": req.Lat, "lon": req.Lon,
		"enabled": enabled, "atak_marker": states,
	})
}

func copyFloat(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
