// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Handset video access (docs/HANDSET_VIDEO.md): an admin asks a handset for
// its body cam recordings, the user answers yes or no on the handset, and
// with a yes the admin picks recordings and downloads them.
//
//	admin asks       ASK    ->  the handset shows the question
//	                 ANSWER <-  yes: the access is open for an hour
//	                 LIST   ->  FILES <- (pages): what is on the handset
//	admin picks      FETCH  ->  one at a time, each with a one-time token
//	                 HTTPS upload (handset_video_web.go) into the spool
//	admin downloads  from the spool, which is then emptied
//
// Nothing here survives a restart: accesses and lists are memory only, and
// the spool is emptied at start. The access belongs to the handset (its
// login and the phone key that signed in) and to whoever has it: it ends
// when the handset moves, changes hands or stays away. A phone can only be
// told ids it listed itself, and an admin only reaches handsets of an agency
// they administer.
//
// Lock order: s.hv.mu is taken without s.mu held, and s.mu is never taken
// under it (hvLook answers first). Packets are sent after it is released.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	hvAnswerTime   = 2 * time.Minute  // the question stands this long
	hvAskEvery     = 30 * time.Second // between two questions to one handset
	hvGrantTime    = 60 * time.Minute // how long a yes lasts
	hvAwayMax      = 5 * time.Minute  // signed out longer than this ends it
	hvAskResend    = 5 * time.Second  // until the handset shows it
	hvResend       = 3 * time.Second  // LIST and FETCH, until answered
	hvListTries    = 8
	hvListEvery    = 3 * time.Second // between two refreshes of the list
	hvFetchTries   = 10
	hvStartTime    = 60 * time.Second // from "starting" to the first byte
	hvTokenTime    = 2 * time.Minute  // a token's life, from the first FETCH
	hvKeep         = 24 * time.Hour   // an uploaded copy nobody downloaded
	hvKeepAfter    = 10 * time.Minute // and one that was: a failed save can be repeated
	hvItemsPerDev  = 200
	hvFilesMax     = 1000
	hvForget       = time.Hour // an idle handset's record
	hvDiskMargin   = int64(1) << 30
	hvFarewells    = 3 // times "over" is sent
	hvDefFileMaxMB = 2048
	hvDefSpoolMB   = 8192
)

type hvStore struct {
	mu     sync.Mutex
	devs   map[string]*hvDev             // userKey(agency, login)
	items  map[string]*hvItem            // by item id
	tokens map[[sha256.Size]byte]*hvItem // live upload tokens, by their hash
}

// hvDev is what the server knows about one handset's videos.
type hvDev struct {
	agency, login string
	askedAt       time.Time
	access        *hvAccess // the open question or access, nil none
	last          string    // how the last one ended, for the page
	list          *hvList
	items         []*hvItem // oldest first
	bye           *hvBye
}

type hvAccess struct {
	id       uint32
	open     bool
	by       string // the admin's login, for the page and the activity log
	who      string // as the handset shows it
	whoOf    string
	cred     string // the phone key (or password) it is bound to
	person   string // who had the handset then ("" nobody assigned)
	callsign string
	askedAt  time.Time
	until    time.Time // of the question, then of the access
	shown    bool
	addr     string // where the last packet went
	sentAt   time.Time
	awayAt   time.Time // since when no session of it is there
}

// hvBye: an "over" that is repeated a few times.
type hvBye struct {
	pkt  []byte
	cred string
	n    int
	at   time.Time
}

type hvList struct {
	id     uint32
	state  string // "loading", "ready", "failed"
	pages  map[int][]HandsetVideoFile
	of     int
	cut    bool
	total  int
	tries  int
	sentAt time.Time
	at     time.Time
	by     string
	files  []HandsetVideoFile
}

// States of an item, as the API gives them.
const (
	hvQueued    = "queued"
	hvSent      = "asked"     // FETCH is out
	hvUploading = "uploading" // bytes are coming
	hvReady     = "ready"
	hvFailed    = "failed"
)

type hvItem struct {
	id            string
	order         uint32
	access        uint32
	agency, login string
	callsign      string
	file          HandsetVideoFile
	by            string
	url           string // where the handset uploads it
	pin           []byte
	state         string
	why           string // failed: the reason, for the page
	at            time.Time
	got           int64
	gotAt         time.Time // when the last bytes came

	token    [sha256.Size]byte
	pkt      []byte // the FETCH, repeated as it is
	tries    int
	firstAt  time.Time
	sentAt   time.Time
	accepted time.Time
	abort    func() // breaks the upload's connection off

	path       string
	doneAt     time.Time
	downloads  int // running
	downloaded time.Time
	downloadBy string
}

func (it *hvItem) active() bool  { return it.state == hvSent || it.state == hvUploading }
func (it *hvItem) pending() bool { return it.state == hvQueued || it.active() }

// hvOut is a packet to send once the lock is released.
type hvOut struct {
	pkt  []byte
	addr *net.UDPAddr
}

// --- settings -------------------------------------------------------------------

func (s *Server) hvDir() string {
	if s.config != nil && s.config.HandsetVideoDir != "" {
		return s.config.HandsetVideoDir
	}
	return "handset_video"
}

func hvMB(v, def int) int64 {
	if v <= 0 {
		v = def
	}
	return int64(v) << 20
}

// hvLimits: the most bytes of one file and of the whole spool.
func (s *Server) hvLimits() (file, spool int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	file, spool = hvMB(s.config.HandsetVideoFileMaxMB, hvDefFileMaxMB), hvMB(s.config.HandsetVideoSpoolMaxMB, hvDefSpoolMB)
	if file > spool {
		file = spool
	}
	return file, spool
}

func init() {
	configEditable["handset_video_file_max_mb"] = setNonNegInt(func(c *Config) *int { return &c.HandsetVideoFileMaxMB }, 1<<20)
	configEditable["handset_video_spool_max_mb"] = setNonNegInt(func(c *Config) *int { return &c.HandsetVideoSpoolMaxMB }, 1<<24)
}

var hvSpoolName = regexp.MustCompile(`^hv-[0-9a-f]{32}\.part$`)

// hvEmptySpool removes what an earlier run left in the spool: its records
// went with that run. Only files named like the spool's own are touched.
func (s *Server) hvEmptySpool() {
	entries, err := os.ReadDir(s.hvDir())
	if err != nil {
		return // not made yet
	}
	n := 0
	for _, e := range entries {
		if e.Type().IsRegular() && hvSpoolName.MatchString(e.Name()) && os.Remove(filepath.Join(s.hvDir(), e.Name())) == nil {
			n++
		}
	}
	if n > 0 {
		log.Printf("Handset videos: %d file(s) of the last run removed from %s", n, s.hvDir())
	}
}

// --- the handset now ------------------------------------------------------------

// hvLook is a handset as the server sees it at this moment.
type hvLook struct {
	exists   bool   // its account is in the agency and not disabled
	person   string // who has it (users key), "" nobody
	online   bool   // a session of it (cred) is there
	addr     *net.UDPAddr
	cred     string
	callsign string
	agencyOK bool // the agency exists
	signedIn bool // it is signed in, though it has not reported yet
}

// hvSession finds a handset's session. With cred "" that is the session of
// its last report; otherwise the newest one signed in with cred, so that a
// second phone on the same login is never taken for it.
func (s *Server) hvSession(agency, login, cred string) hvLook {
	entry, listed := s.handsets.get(agency, login)
	s.mu.RLock()
	defer s.mu.RUnlock()
	var l hvLook
	l.agencyOK = s.agencies[agency] != nil
	u := s.users[userKey(agency, login)]
	if u == nil || u.Username != login || u.Disabled != nil {
		return l
	}
	l.exists = true
	if u.HandsetUser != "" {
		l.person = handsetUserKey(u)
	}
	if cred == "" {
		if listed && s.handsetOnlineLocked(agency, entry) {
			c := s.clients[userKey(agency, entry.Callsign)]
			if c.HandsetReported && s.accountFor(c) == u {
				l.online, l.addr, l.cred, l.callsign = true, c.Addr, s.authSessions[entry.addr].cred, c.Username
			}
		}
		if c := s.clients[userKey(agency, entry.Callsign)]; listed && c != nil && c.Addr != nil && s.accountFor(c) == u {
			_, l.signedIn = s.authenticatedAddrs[c.Addr.String()]
		}
		return l
	}
	var sid uint64
	s.eachClientOfLocked(map[string]bool{agency: true}, func(c *Client) {
		if c.Addr == nil || isConsoleAddr(c.Addr) || s.accountFor(c) != u {
			return
		}
		a := c.Addr.String()
		if _, ok := s.authenticatedAddrs[a]; !ok {
			return
		}
		if as := s.authSessions[a]; as.cred == cred && (!l.online || as.sid > sid) {
			l.online, l.addr, l.cred, l.callsign, sid = true, c.Addr, cred, c.Username, as.sid
		}
	})
	return l
}

// hvRandom: a random number other than 0.
func hvRandom() uint32 {
	var b [4]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			panic(err) // no random source: nothing here may go on
		}
		if n := binary.BigEndian.Uint32(b[:]); n != 0 {
			return n
		}
	}
}

func (s *Server) hvSend(out []hvOut) {
	for _, o := range out {
		if o.addr != nil {
			s.sendPacket(o.pkt, o.addr) // inside the session only (sendPacket)
		}
	}
}

func hvNote(s *Server, typ, login, agency, format string, args ...interface{}) {
	s.activityLog.Add(typ, login, fmt.Sprintf(format, args...), agency)
}

// hvShown is a name from the handset as it goes into messages.
func hvShown(f HandsetVideoFile) string {
	if n := printable(f.Name, 80); n != "" {
		return n
	}
	return "recording " + f.ID
}

func hvSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", (n+1023)>>10)
}

// --- the access -----------------------------------------------------------------

var (
	errHvOpen    = errors.New("this handset has an open request or access already")
	errHvSpacing = errors.New("this handset was asked a moment ago: wait 30 seconds between requests")
	errHvNone    = errors.New("there is no open video access to this handset")
)

// hvAsk puts the question to the handset l.
func (s *Server) hvAsk(agency, login string, l hvLook, by, who, whoOf string, now time.Time) error {
	s.hv.mu.Lock()
	if s.hv.devs == nil {
		s.hv.devs, s.hv.items, s.hv.tokens = map[string]*hvDev{}, map[string]*hvItem{}, map[[sha256.Size]byte]*hvItem{}
	}
	key := userKey(agency, login)
	d := s.hv.devs[key]
	if d == nil {
		d = &hvDev{agency: agency, login: login}
		s.hv.devs[key] = d
	}
	var err error
	switch {
	case d.access != nil:
		err = errHvOpen
	case !d.askedAt.IsZero() && now.Sub(d.askedAt) < hvAskEvery:
		err = errHvSpacing
	}
	if err != nil {
		s.hv.mu.Unlock()
		return err
	}
	d.askedAt, d.last, d.list, d.bye = now, "", nil, nil
	d.access = &hvAccess{id: hvRandom(), by: by, who: who, whoOf: whoOf, cred: l.cred, person: l.person,
		callsign: l.callsign, askedAt: now, until: now.Add(hvAnswerTime)}
	out := s.hvStepLocked(d, l, now)
	hvNote(s, "handset_video_request", login, agency, "Video access asked for by %s", by)
	s.hv.mu.Unlock()
	s.hvSend(out)
	return nil
}

// hvEndLocked ends d's question or access. reason is what the handset is
// told, last what the page says. Uploads end with it, except that one that
// is running may finish when only the time is up.
func (s *Server) hvEndLocked(d *hvDev, reason byte, last string, now time.Time) {
	a := d.access
	if a == nil {
		return
	}
	d.access, d.last, d.list = nil, last, nil
	d.bye = &hvBye{pkt: buildHandsetVideoState(a.id, hvStateOver, reason, 0), cred: a.cred}
	for _, it := range d.items {
		if it.pending() && !(it.state == hvUploading && reason == hvOverTime) {
			s.hvFailLocked(it, "the video access ended", now)
		}
	}
	hvNote(s, "handset_video_end", d.login, d.agency, "%s (asked by %s)", strings.ToUpper(last[:1])+last[1:], a.by)
}

// hvFailLocked: an item will not come. Its token dies, its upload is broken
// off and what came of it is deleted (by the upload itself when one runs).
func (s *Server) hvFailLocked(it *hvItem, why string, now time.Time) {
	running := it.state == hvUploading
	it.state, it.why, it.doneAt, it.pkt = hvFailed, why, now, nil
	delete(s.hv.tokens, it.token)
	if running && it.abort != nil {
		it.abort()
	}
	hvNote(s, "handset_video_upload", it.login, it.agency, "Video %q (%s) for %s did not arrive: %s", hvShown(it.file), hvSize(int64(it.file.Size)), it.by, why)
}

func (d *hvDev) running() *hvItem {
	for _, it := range d.items {
		if it.active() {
			return it
		}
	}
	return nil
}

// hvStepLocked moves one handset on: resends what was not answered, ends
// what is over, starts the next upload. l is the handset as it is now, looked
// up with the access's cred (or the farewell's). Returns what to send.
func (s *Server) hvStepLocked(d *hvDev, l hvLook, now time.Time) (out []hvOut) {
	send := func(p []byte) { out = append(out, hvOut{p, l.addr}) }

	if a := d.access; a != nil {
		if l.online {
			a.awayAt = time.Time{}
			if l.callsign != "" {
				a.callsign = l.callsign
			}
		} else if a.awayAt.IsZero() {
			a.awayAt = now
		}
		switch {
		case !l.exists:
			s.hvEndLocked(d, hvOverHandset, "the access ended: the handset's account was moved, disabled or removed", now)
		case l.person != a.person:
			s.hvEndLocked(d, hvOverHandset, "the access ended: another person is assigned to the handset", now)
		case !a.open && !now.Before(a.until):
			if a.shown {
				s.hvEndLocked(d, hvOverTime, "no answer", now)
			} else {
				s.hvEndLocked(d, hvOverTime, "no answer: the handset did not confirm that it showed the question", now)
			}
		case a.open && !now.Before(a.until):
			s.hvEndLocked(d, hvOverTime, "the access ended: the time is up", now)
		case a.open && !a.awayAt.IsZero() && now.Sub(a.awayAt) > hvAwayMax:
			s.hvEndLocked(d, hvOverHandset, "the access ended: the handset was signed out for more than 5 minutes", now)
		}
	}

	if a := d.access; a != nil && l.online {
		addr := l.addr.String()
		if !a.open && ((!a.shown && now.Sub(a.sentAt) >= hvAskResend) || a.addr != addr) {
			// Shown on an address it has left: the app may have started anew.
			a.shown = a.shown && a.addr == addr
			a.addr, a.sentAt = addr, now
			left := int(a.until.Sub(now)/time.Second) + 1
			send(buildHandsetVideoAsk(a.id, left, int(hvGrantTime/time.Minute), a.who, a.whoOf))
		}
		if li := d.list; a.open && li != nil && li.state == "loading" && now.Sub(li.sentAt) >= hvResend {
			if li.tries >= hvListTries {
				li.state, li.at = "failed", now
			} else {
				li.tries++
				li.sentAt = now
				want := uint32(handsetVideoAllPages)
				if li.of > 0 {
					want = 0
					for i := 0; i < li.of; i++ {
						if _, ok := li.pages[i]; !ok {
							want |= 1 << i
						}
					}
				}
				// With the state each time: the phone may have lost it.
				send(buildHandsetVideoState(a.id, hvStateOpen, 0, int(a.until.Sub(now)/time.Second)))
				send(buildHandsetVideoList(a.id, li.id, want))
			}
		}
		it := d.running()
		if it != nil && it.state == hvSent {
			switch {
			case !it.accepted.IsZero() && now.Sub(it.accepted) > hvStartTime:
				s.hvFailLocked(it, "the handset did not start the upload", now)
				send(buildHandsetVideoCancel(it.access, it.order))
				it = nil
			case it.accepted.IsZero() && now.Sub(it.sentAt) >= hvResend:
				if it.tries >= hvFetchTries {
					s.hvFailLocked(it, "the handset did not answer", now)
					it = nil
				} else {
					it.tries++
					it.sentAt = now
					send(it.pkt)
				}
			}
		}
		if it == nil && a.open && !hvEmergency(d.agency, a.callsign) { // the queue waits for its end
			for _, q := range d.items {
				if q.state != hvQueued {
					continue
				}
				if why := s.hvDiskShortLocked(); why != "" {
					s.hvFailLocked(q, why, now)
					continue
				}
				send(s.hvIssueLocked(q, now))
				break
			}
		}
	}
	if it := d.running(); it != nil && it.state == hvSent && now.Sub(it.firstAt) > hvTokenTime {
		s.hvFailLocked(it, "the handset did not start the upload", now)
	}

	if b := d.bye; b != nil && d.access == nil {
		if l.online && l.cred == b.cred && now.Sub(b.at) >= hvResend {
			send(b.pkt)
			b.n++
			b.at = now
		}
		if b.n >= hvFarewells || (!l.online && now.Sub(d.askedAt) > hvForget) {
			d.bye = nil
		}
	}

	kept := d.items[:0]
	for _, it := range d.items {
		gone := !l.agencyOK
		switch it.state {
		case hvFailed:
			gone = gone || now.Sub(it.doneAt) > hvKeep
		case hvReady:
			gone = gone || (it.downloads == 0 && (now.Sub(it.doneAt) > hvKeep ||
				(!it.downloaded.IsZero() && now.Sub(it.downloaded) > hvKeepAfter)))
		default:
			gone = false // its access has just been ended above
		}
		if gone {
			if it.state == hvReady && it.downloaded.IsZero() {
				hvNote(s, "handset_video_upload", it.login, it.agency, "Video %q deleted from the server: nobody downloaded it", hvShown(it.file))
			}
			s.hvDropLocked(it)
			continue
		}
		kept = append(kept, it)
	}
	d.items = kept
	return out
}

// hvDropLocked forgets an item that is not pending and deletes its copy.
func (s *Server) hvDropLocked(it *hvItem) {
	delete(s.hv.items, it.id)
	delete(s.hv.tokens, it.token)
	if it.path != "" {
		if err := os.Remove(it.path); err != nil && !os.IsNotExist(err) {
			log.Printf("Handset videos: could not delete %s: %v", it.path, err)
		}
		it.path = ""
	}
}

// hvIssueLocked makes an item's one-time token and its FETCH.
func (s *Server) hvIssueLocked(it *hvItem, now time.Time) []byte {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic(err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	it.order, it.token = hvRandom(), sha256.Sum256([]byte(token))
	it.state, it.tries, it.firstAt, it.sentAt, it.accepted = hvSent, 1, now, now, time.Time{}
	it.pkt = buildHandsetVideoFetch(it.access, it.order, it.file.ID, it.file.Size, int(hvStartTime/time.Second), it.pin, it.url, token)
	s.hv.tokens[it.token] = it
	return it.pkt
}

// hvSpoolLocked: the bytes the spool holds or has promised to hold (of one
// agency, "" all), and how many of them are still to be written.
func (s *Server) hvSpoolLocked(agency string) (held, toWrite int64) {
	for _, it := range s.hv.items {
		if it.state == hvFailed || (agency != "" && it.agency != agency) {
			continue
		}
		held += int64(it.file.Size)
		if it.state != hvReady {
			toWrite += int64(it.file.Size) - it.got
		}
	}
	return held, toWrite
}

// hvDiskShortLocked: why the disk cannot take what is on its way, "" it can.
func (s *Server) hvDiskShortLocked() string {
	_, toWrite := s.hvSpoolLocked("")
	return s.hvDiskShort(toWrite)
}

func (s *Server) hvDiskShort(toWrite int64) string {
	dir := s.hvDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("Handset videos: %v", err)
		return "the server cannot write to its video folder"
	}
	if free, ok := hvDiskFree(dir); ok && free-toWrite < hvDiskMargin {
		return "the server's disk is too full"
	}
	return ""
}

var hvDiskFree = diskFree // replaced by tests

// hvTick moves every handset with something going on.
func (s *Server) hvTick(now time.Time) {
	s.hv.mu.Lock()
	if len(s.hv.devs) == 0 {
		s.hv.mu.Unlock()
		return
	}
	type look struct{ key, agency, login, cred string }
	var looks []look
	for k, d := range s.hv.devs {
		cred := ""
		if d.access != nil {
			cred = d.access.cred
		} else if d.bye != nil {
			cred = d.bye.cred
		}
		looks = append(looks, look{k, d.agency, d.login, cred})
	}
	s.hv.mu.Unlock()
	for _, k := range looks {
		l := s.hvSession(k.agency, k.login, k.cred)
		s.hv.mu.Lock()
		d := s.hv.devs[k.key]
		var out []hvOut
		// Asked anew in between: its next turn.
		if d != nil && (d.access == nil || d.access.cred == k.cred) {
			out = s.hvStepLocked(d, l, now)
			if d.access == nil && d.bye == nil && len(d.items) == 0 && now.Sub(d.askedAt) > hvForget {
				delete(s.hv.devs, k.key)
			}
		}
		s.hv.mu.Unlock()
		s.hvSend(out)
	}
}

// --- what the handset says ------------------------------------------------------

func (s *Server) handleHandsetVideoReply(p *HandsetVideoReply, addr *net.UDPAddr) {
	if p == nil || p.Version != handsetVideoVersion || !s.isAuthenticated(addr) {
		return
	}
	s.mu.RLock()
	c, _ := s.findClientByAddr(addr)
	u := s.accountFor(c)
	if c == nil || u == nil || c.AgencyID == "" || isConsoleAddr(addr) {
		s.mu.RUnlock()
		return
	}
	agency, login, cred := u.AgencyID, u.Username, s.authSessions[addr.String()].cred
	s.mu.RUnlock()
	now := time.Now()
	l := s.hvSession(agency, login, cred)
	if !l.exists {
		return
	}
	l.online, l.addr, l.cred = true, addr, cred // where it is right now

	s.hv.mu.Lock()
	d := s.hv.devs[userKey(agency, login)]
	if d == nil || d.access == nil || d.access.id != p.Access || d.access.cred != cred {
		s.hv.mu.Unlock()
		// A question that comes on the screen late, an answer, END or CHECK is
		// told that this one is over. The rest needs no answer.
		if p.Op == hvOpCheck || p.Op == hvOpEnd || p.Op == hvOpAnswer {
			s.sendPacket(buildHandsetVideoState(p.Access, hvStateOver, hvOverUnknown, 0), addr)
		}
		return
	}
	a := d.access
	var out []hvOut
	state := func() {
		if a.open {
			out = append(out, hvOut{buildHandsetVideoState(a.id, hvStateOpen, 0, int(a.until.Sub(now)/time.Second)), addr})
		}
	}
	// Whatever is over by now ends first, so a late yes opens nothing.
	out = s.hvStepLocked(d, l, now)
	if d.access != a {
		s.hv.mu.Unlock()
		s.hvSend(out)
		return
	}
	switch p.Op {
	case hvOpAnswer:
		switch {
		case p.Answer == hvAnswerShown:
			if !a.open {
				a.shown = true
			}
		case a.open:
			state() // the answer again: ours was lost
		case p.Answer == hvAnswerYes:
			a.open, a.shown, a.until = true, true, now.Add(hvGrantTime)
			hvNote(s, "handset_video_answer", login, agency, "The handset's user allowed video access for %d minutes (asked by %s)", int(hvGrantTime/time.Minute), a.by)
			d.list = &hvList{id: hvRandom(), state: "loading", by: a.by}
			out = append(out, s.hvStepLocked(d, l, now)...) // STATE and LIST
		case p.Answer == hvAnswerNo:
			s.hvEndLocked(d, hvOverUser, "the handset's user said no", now)
		case p.Answer == hvAnswerBusy:
			s.hvEndLocked(d, hvOverHandset, "the handset is busy with an emergency or a call: ask again later", now)
		}
	case hvOpEnd:
		s.hvEndLocked(d, hvOverUser, "the access ended: the handset's user ended it", now)
	case hvOpCheck:
		state()
		if !a.open {
			a.shown, a.sentAt = false, time.Time{} // it lost the question: again
		}
	case hvOpFiles:
		if a.open {
			s.hvFilesLocked(d, p, now)
		}
	case hvOpUpload:
		if it := d.running(); it != nil && it.order == p.Order {
			switch {
			case p.Status == hvUploadFailed:
				why := hvFailText(p.Reason)
				if p.Reason == hvFailBroken && (hvEmergency(agency, a.callsign) || (it.state == hvSent && it.accepted.IsZero())) {
					why = hvWhyEmergency // before "starts" the phone says so for nothing else
				}
				s.hvFailLocked(it, why, now)
			case p.Status == hvUploadStarts && it.state == hvSent && it.accepted.IsZero():
				it.accepted = now
			}
		}
	}
	out = append(out, s.hvStepLocked(d, l, now)...)
	s.hv.mu.Unlock()
	s.hvSend(out)
}

const (
	hvWhyBroken    = "the connection broke off"
	hvWhyEmergency = "stopped by an emergency on the handset"
)

// hvEmergency: the unit has an emergency on right now.
func hvEmergency(agency, callsign string) bool {
	activeEmergMu.Lock()
	defer activeEmergMu.Unlock()
	return activeEmerg[agency+"|"+callsign] != nil
}

func hvFailText(reason byte) string {
	switch reason {
	case hvFailGone:
		return "the recording is no longer on the handset"
	case hvFailConnect:
		return "the handset could not reach the server's dashboard address"
	case hvFailCertificate:
		return "the handset did not accept the server's certificate"
	case hvFailRefused:
		return "the server refused the upload"
	case hvFailBroken:
		return hvWhyBroken
	case hvFailStopped:
		return "stopped on the handset"
	case hvFailRead:
		return "the handset could not read the recording"
	}
	return "the handset could not send it"
}

// hvFilesLocked takes one page of the list; the last one completes it.
func (s *Server) hvFilesLocked(d *hvDev, p *HandsetVideoReply, now time.Time) {
	li := d.list
	if li == nil || li.id != p.List || li.state != "loading" {
		return
	}
	if li.of != 0 && li.of != p.Pages {
		return // not of the same list
	}
	if li.pages == nil {
		li.pages = map[int][]HandsetVideoFile{}
	}
	li.of, li.total, li.cut = p.Pages, p.Total, li.cut || p.FileFlags&hvFilesCut != 0
	li.pages[p.Page] = p.Files
	if len(li.pages) < li.of {
		return
	}
	seen := map[string]bool{}
	for i := 0; i < li.of; i++ {
		for _, f := range li.pages[i] {
			if !seen[f.ID] && len(li.files) < hvFilesMax {
				seen[f.ID] = true
				li.files = append(li.files, f)
			}
		}
	}
	sort.SliceStable(li.files, func(i, j int) bool { return li.files[i].Start > li.files[j].Start })
	li.state, li.at, li.pages = "ready", now, nil
	hvNote(s, "handset_video_list", d.login, d.agency, "List of %d recording(s) read by %s", len(li.files), li.by)
}

func hvNewID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
