// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// A person assigned to a handset (docs/HANDSETS.md, "Assigning a person").
//
// A handset signs in with a login of its own (SD7U1). An admin may assign
// one of the server's accounts to it on the Handsets page, of any agency (the
// handsets may belong to one agency and the people to others); the handset is
// then shown as SD7U1-SMITH. This is a second source of the callsign the
// server offers at sign-in (phone_callsign.go), before the directory's
// ABBR-NAME one: the same collision rules, the same reservation (the account
// may JOIN with it or with its login, nobody else with it or a look-alike)
// and the same "|callsign=" field.
//
// The assignment is a label. It makes the callsign, in the handset's own
// agency, and nothing else: neither the handset nor the person gets any
// access in the other's agency.
//
// Stored on the handset's account: HandsetUser, the login name of the
// person, and HandsetUserAgency, their agency when it is not the handset's.
// It follows a rename and a move of either account; a delete of the person
// clears it. A disabled person stays assigned (the handset has a login of its own, and
// directory outages must not rename handsets).
//
// The name: the handset's login in capitals (A-Z, 0-9 and '-' kept), '-',
// and the last name in the person's display name, else its login name, in
// capitals with only A-Z and 0-9; at most phoneCallsignMaxLen characters,
// the end cut.
//
// Clearing: an app keeps the callsign it was given when a sign-in offers
// none. HandsetUserPast marks a handset that had a person: it is offered its
// own login name until it reports under the callsign it is offered. What is
// known of a handset by its callsign follows it: handset_rename.go.
//
// Delivery: a sign-in is the only thing that sets an app's callsign, so a
// handset that is signed in with another offer than today's is asked to sign
// in again (handsetCallsignTick): one "session ended" notice (0x09, revoked),
// at which the app leaves, connects again about 3 seconds later on the
// channel it was on, and takes the callsign before it JOINs. The server does
// not end the session itself: if the notice is lost nothing has changed and
// it is sent again. Never while the handset transmits, is in a call or has
// an emergency, and not (for a while) while somebody talks on its channel.
// Whatever a sign-in offered is kept with the session, so a handset that
// does not take it (a callsign set by its device management) is not asked
// again and again.

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// handsetTellEvery, handsetTellMax: the notice to sign in again is
	// repeated this far apart, at most this many times per session.
	handsetTellEvery = 20 * time.Second
	handsetTellMax   = 3
	// handsetQuiet: a unit is transmitting when its audio is newer than this.
	handsetQuiet = 2 * time.Second
	// handsetListenWait: the longest the notice waits for the others on the
	// handset's channel to stop talking.
	handsetListenWait = time.Minute
	// handsetCheckEvery: how often every session is looked at when nothing
	// changed; handsetWaitEvery: while one is waiting.
	handsetCheckEvery = 30 * time.Second
	handsetWaitEvery  = time.Second

	handsetSignInAgain = "The callsign of this handset was changed. Signing in again."

	handsetWhyGone = "person not found"
	handsetWhyLong = "login name too long"
)

// handsetWhyText: a reason (phone_callsign.go, above) in words, for the page.
func handsetWhyText(cs, why string) string {
	switch why {
	case "":
		return ""
	case handsetWhyGone:
		return "the assigned person's account no longer exists"
	case handsetWhyLong:
		return "the handset's login name leaves no room for a name"
	case phoneCSWhyNoName:
		return "no callsign can be made of these names (letters A-Z and digits only)"
	}
	if cs != "" {
		cs += " "
	}
	switch why {
	case phoneCSWhySame:
		return cs + "is already another account's callsign"
	case phoneCSWhyLooksLike:
		return cs + "is, or looks like, another account's login name"
	case phoneCSWhyReserved:
		return cs + "is a reserved name"
	}
	return why
}

// --- the name -------------------------------------------------------------------

// latinFold: the accented Latin letters names are commonly written with, as
// a callsign spells them.
var latinFold = strings.NewReplacer(
	"À", "A", "Á", "A", "Â", "A", "Ã", "A", "Ä", "A", "Å", "A", "Ā", "A", "Ă", "A", "Ą", "A", "Æ", "AE",
	"Ç", "C", "Ć", "C", "Č", "C", "Ď", "D", "Đ", "D", "Ð", "D",
	"È", "E", "É", "E", "Ê", "E", "Ë", "E", "Ē", "E", "Ė", "E", "Ę", "E", "Ě", "E", "Ğ", "G",
	"Ì", "I", "Í", "I", "Î", "I", "Ï", "I", "Ī", "I", "Į", "I", "İ", "I", "Ł", "L", "Ľ", "L",
	"Ñ", "N", "Ń", "N", "Ň", "N", "Ò", "O", "Ó", "O", "Ô", "O", "Õ", "O", "Ö", "O", "Ø", "O", "Ō", "O", "Ő", "O", "Œ", "OE",
	"Ŕ", "R", "Ř", "R", "Ś", "S", "Š", "S", "Ş", "S", "Ș", "S", "ß", "SS", "ẞ", "SS", "Ť", "T", "Ţ", "T", "Ț", "T", "Þ", "TH",
	"Ù", "U", "Ú", "U", "Û", "U", "Ü", "U", "Ū", "U", "Ů", "U", "Ű", "U", "Ų", "U",
	"Ý", "Y", "Ÿ", "Y", "Ź", "Z", "Ż", "Z", "Ž", "Z",
	"\u0300", "", "\u0301", "", "\u0302", "", "\u0303", "", "\u0308", "", "\u030a", "", "\u030c", "", "\u0327", "")

// lastNameCallsign: the last name in a display name, in capitals with only
// A-Z and 0-9, or "". "Jane Smith", "Smith, Jane" and "Jane Smith Jr. (Fire)"
// all give SMITH.
func lastNameCallsign(name string) string {
	var b strings.Builder
	depth := 0
	for _, r := range name {
		switch {
		case r == '(' || r == '[':
			depth++
			b.WriteByte(' ')
		case (r == ')' || r == ']') && depth > 0:
			depth--
		case depth == 0:
			b.WriteRune(r)
		}
	}
	name = b.String()
	word := func(w string) string { return upperAlnum(latinFold.Replace(strings.ToUpper(w))) }
	suffix := map[string]bool{"JR": true, "SR": true, "II": true, "III": true, "IV": true}
	if last, rest, ok := strings.Cut(name, ","); ok && word(last) != "" && !suffix[word(rest)] {
		name = last // "Smith, Jane"
	}
	words := strings.Fields(strings.ReplaceAll(name, ",", " "))
	for i := len(words) - 1; i >= 0; i-- {
		w := word(words[i])
		if w != "" && (i == 0 || !suffix[w]) {
			return w
		}
	}
	return ""
}

// handsetLoginCallsign: a handset's login name as a callsign: capitals, A-Z,
// 0-9 and '-' only. "" when nothing is left.
func handsetLoginCallsign(login string) string {
	var b strings.Builder
	for i := 0; i < len(login); i++ {
		if c := login[i]; c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteString(upperAlnum(login[i : i+1]))
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > phoneCallsignMaxLen {
		out = strings.TrimRight(out[:phoneCallsignMaxLen], "-")
	}
	return out
}

// deriveHandsetCallsign: the callsign of handset login with the person
// assigned to it (its display name and login name); abbr: the person's agency's
// abbreviation in the directory (upperAlnum), taken off the login name like
// in an ABBR-NAME callsign. "" and why when there is none.
func deriveHandsetCallsign(login, name, person, abbr string) (string, string) {
	h := handsetLoginCallsign(login)
	n := lastNameCallsign(name)
	if n == "" {
		n = loginNamePart(abbr, person)
	}
	if h == "" || n == "" {
		return "", phoneCSWhyNoName
	}
	if len(h)+2 > phoneCallsignMaxLen {
		return "", handsetWhyLong
	}
	out := h + "-" + n
	if len(out) > phoneCallsignMaxLen {
		out = out[:phoneCallsignMaxLen]
	}
	return out, ""
}

// validHandsetCallsign: what the apps adopt: A-Z, 0-9 and '-', at most
// phoneCallsignMaxLen, here not starting or ending with '-'.
func validHandsetCallsign(cs string) bool {
	return cs != "" && len(cs) <= phoneCallsignMaxLen && handsetLoginCallsign(cs) == cs
}

// handsetPersonLocked: the account assigned to handset account u, or nil.
// Caller holds s.mu.
func (s *Server) handsetPersonLocked(u *UserAccount) *UserAccount {
	if u == nil || u.HandsetUser == "" {
		return nil
	}
	return s.users[handsetUserKey(u)]
}

// handsetUserKey: the key of the account assigned to handset account u.
func handsetUserKey(u *UserAccount) string {
	if u.HandsetUserAgency != "" {
		return userKey(u.HandsetUserAgency, u.HandsetUser)
	}
	return userKey(u.AgencyID, u.HandsetUser)
}

// handsetCallsignLocked: deriveHandsetCallsign for handset account u (which
// has a person assigned); abbrs: the directory's abbreviations by agency.
// Caller holds s.mu.
func (s *Server) handsetCallsignLocked(u *UserAccount, abbrs map[string]string) (string, string) {
	p := s.handsetPersonLocked(u)
	if p == nil {
		return "", handsetWhyGone
	}
	return deriveHandsetCallsign(u.Username, p.Name, p.Username, upperAlnum(abbrs[p.AgencyID]))
}

// --- keeping the link right -----------------------------------------------------

// setHandsetUser assigns person, of agency, to handset account u ("" clears).
// A handset that had one is marked, so it goes back to its login name.
func setHandsetUser(u *UserAccount, agency, person string) {
	u.HandsetUserPast = person == "" && (u.HandsetUser != "" || u.HandsetUserPast)
	u.HandsetUser, u.HandsetUserAgency = person, ""
	if person != "" && agency != u.AgencyID {
		u.HandsetUserAgency = agency
	}
}

// handsetPersonLabelLocked: the person assigned to u for the activity log:
// the login name, and the agency when it is not the handset's. Caller holds
// s.mu.
func (s *Server) handsetPersonLabelLocked(u *UserAccount) string {
	if a := u.HandsetUserAgency; a != "" && u.HandsetUser != "" {
		return u.HandsetUser + " (" + s.agencyNameLocked(a) + ")"
	}
	return u.HandsetUser
}

// dropHandsetPersonLocked clears every assignment of person (agency's) and
// says why in the activity log of the handset's agency; by: who did it, left
// out for a handset of another agency. The caller saves the users. Caller
// holds s.mu for writing.
func (s *Server) dropHandsetPersonLocked(agency, person, why, by string) {
	key := userKey(agency, person)
	for _, u := range s.users {
		if u == nil || u.HandsetUser == "" || handsetUserKey(u) != key {
			continue
		}
		if u.AgencyID != agency {
			by = ""
		}
		s.activityLog.Add("handset_unassigned", u.Username, fmt.Sprintf("%s is no longer assigned to this handset: %s%s", s.handsetPersonLabelLocked(u), why, by), u.AgencyID)
		setHandsetUser(u, "", "")
	}
}

// renameHandsetLinksLocked: account u was renamed from oldName in oldAgency
// or moved (its record has the new name and agency). Assignments follow: its
// own, and those of it. The caller saves the users. Caller holds s.mu for
// writing.
func (s *Server) renameHandsetLinksLocked(u *UserAccount, oldAgency, oldName string) {
	if u.HandsetUser != "" && u.HandsetUserAgency == "" {
		u.HandsetUserAgency = oldAgency
	}
	key := userKey(oldAgency, oldName)
	for _, h := range s.users {
		if h == nil || h.HandsetUser == "" {
			continue
		}
		if handsetUserKey(h) == key {
			h.HandsetUser, h.HandsetUserAgency = u.Username, u.AgencyID
		}
		if h.HandsetUserAgency == h.AgencyID {
			h.HandsetUserAgency = ""
		}
	}
}

// importedUnassigned is an assignment an import had to clear.
type importedUnassigned struct{ agency, login, person string }

// importHandsetLinks makes the assignments in users (an import's result)
// right: one follows its person replaced under another letter case, and one
// whose person is not there is cleared. Accounts are copied before a change.
// Returns the cleared ones, for the activity log.
func importHandsetLinks(users map[string]*UserAccount) []importedUnassigned {
	var gone []importedUnassigned
	byFold := map[string]*UserAccount{}
	for k, u := range users {
		byFold[strings.ToLower(k)] = u
	}
	for k, u := range users {
		if u.HandsetUser == "" || users[handsetUserKey(u)] != nil {
			continue
		}
		cp := *u
		if now := byFold[strings.ToLower(handsetUserKey(u))]; now != nil {
			setHandsetUser(&cp, now.AgencyID, now.Username)
		} else {
			person := u.HandsetUser
			if u.HandsetUserAgency != "" {
				person += " (" + u.HandsetUserAgency + ")"
			}
			gone = append(gone, importedUnassigned{u.AgencyID, u.Username, person})
			setHandsetUser(&cp, "", "")
		}
		users[k] = &cp
	}
	return gone
}

// handsetReportedAsLocked: a handset signed in to account u reported under
// callsign, or a phone that is no handset JOINed under it. Once a handset that had a person is back on the callsign it is
// offered, the mark is gone. Caller holds s.mu for writing.
func (s *Server) handsetReportedAsLocked(u *UserAccount, callsign string) {
	if u == nil || !u.HandsetUserPast || u.HandsetUser != "" ||
		s.phoneCSLocked().of(userKey(u.AgencyID, u.Username)) != callsign {
		return
	}
	u.HandsetUserPast = false
	if err := s.saveUsers(); err != nil {
		u.HandsetUserPast = true
		s.phoneCallsignsChanged()
		log.Printf("Handset %q [%s]: could not save that it is back on its login name: %v", u.Username, u.AgencyID, err)
	}
}

// --- telling a handset ----------------------------------------------------------

// handsetTalk is when a handset last sent or got one-to-one audio (a call,
// direct talk): Client.direct, made at its first report.
type handsetTalk struct{ last, talk atomic.Int64 }

// note: a one-to-one packet. Single ones are messages, positions and
// receipts; two close together are audio.
func (h *handsetTalk) note(now time.Time) {
	if h == nil {
		return
	}
	if n := now.UnixNano(); n-h.last.Swap(n) < int64(300*time.Millisecond) {
		h.talk.Store(n)
	}
}

func (h *handsetTalk) active(now time.Time) bool {
	return h != nil && now.UnixNano()-h.talk.Load() < int64(2*handsetQuiet)
}

type handsetTold struct {
	sid   uint64    // the sign-in told
	n     int       // notices sent
	at    time.Time // the last one
	since time.Time // waiting for the channel to be quiet since
}

// handsetTeller is what handsetCallsignTick keeps between two looks.
type handsetTeller struct {
	mu   sync.Mutex
	gen  uint64
	next time.Time
	told map[string]*handsetTold // by address
}

// heardLocked: c's audio reached the server in the last handsetQuiet.
// Caller holds s.mu.
func (s *Server) heardLocked(c *Client, now time.Time) bool {
	v, ok := s.seen.Load(c)
	return ok && now.UnixNano()-v.(*atomic.Int64).Load() < int64(handsetQuiet)
}

// handsetCallsignTick asks the handsets whose sign-in offered another
// callsign than today's to sign in again (the header). Runs on the server's
// 500 ms tick; looks at the sessions only when something changed, one is
// waiting, or now and then.
func (s *Server) handsetCallsignTick(now time.Time) {
	t := &s.handsetTeller
	t.mu.Lock()
	defer t.mu.Unlock()
	gen := s.phoneCS.gen.Load()
	if gen == t.gen && now.Before(t.next) {
		return
	}
	t.gen, t.next = gen, now.Add(handsetCheckEvery)

	type notice struct {
		addr          *net.UDPAddr
		login, agency string
		callsign      string
		text          string
		sid           uint64
	}
	var send []notice
	keep := map[string]*handsetTold{}
	s.mu.RLock()
	v := s.phoneCSLocked()
	if v == nil || len(v.handset) == 0 {
		s.mu.RUnlock()
		t.told = nil
		return
	}
	agencies := map[string]bool{}
	for key := range v.handset {
		if u := s.users[key]; u != nil {
			agencies[u.AgencyID] = true
		}
	}
	s.eachClientOfLocked(agencies, func(c *Client) {
		if c.Addr == nil || !v.handset[c.Account] || !s.handsetHereLocked(c) && !s.customCallsignLocked(c.Account) {
			return
		}
		addr := c.Addr.String()
		offer := v.of(c.Account)
		sess, ok := s.authSessions[addr]
		if !ok || keep[addr] != nil || s.authAccounts[addr] != c.Account ||
			offer == "" || offer == c.Username || offer == sess.offered || !c.HandsetReported && !signsInAgain(sess.client) {
			return
		}
		e := t.told[addr]
		if e == nil || e.sid != sess.sid {
			e = &handsetTold{sid: sess.sid, since: now}
		}
		keep[addr] = e
		if e.n >= handsetTellMax {
			return // its next sign-in brings the callsign
		}
		t.next = now.Add(handsetWaitEvery)
		if e.n > 0 && now.Sub(e.at) < handsetTellEvery {
			return
		}
		if s.heardLocked(c, now) || c.direct.active(now) || s.emergencyActiveFor(c.AgencyID, c.Username) {
			e.since = now
			return
		}
		if now.Sub(e.since) < handsetListenWait && s.channelTalkingLocked(c, now) {
			return
		}
		e.n, e.at, e.since = e.n+1, now, now
		text := handsetSignInAgain
		if !c.HandsetReported && !s.handsets.has(c.AgencyID, strings.TrimPrefix(c.Account, c.AgencyID+":"), now) {
			text = phoneSignInAgain
		}
		send = append(send, notice{c.Addr, c.Account, c.AgencyID, offer, text, sess.sid})
	})
	s.mu.RUnlock()
	t.told = keep
	if len(send) > 0 {
		s.mu.Lock()
		for _, n := range send {
			if sess, ok := s.authSessions[n.addr.String()]; ok && sess.sid == n.sid {
				sess.told = true
				s.authSessions[n.addr.String()] = sess
			}
		}
		s.mu.Unlock()
	}
	for _, n := range send {
		log.Printf("Phone %q [%s] at %s asked to sign in again: its callsign is now %q", strings.TrimPrefix(n.login, n.agency+":"), n.agency, n.addr, n.callsign)
		s.sendPacket(SerializeAuthResponse(&AuthResponsePacket{Success: false, Revoked: true, Message: n.text}), n.addr)
	}
}

// channelTalkingLocked: somebody else's audio is coming in on c's channel.
// Caller holds s.mu.
func (s *Server) channelTalkingLocked(c *Client, now time.Time) bool {
	ch := s.channels[channelKey(c.AgencyID, c.Channel)]
	if ch == nil {
		return false
	}
	ch.mu.RLock()
	defer ch.mu.RUnlock()
	for _, o := range ch.Clients {
		if o != c && s.heardLocked(o, now) {
			return true
		}
	}
	return false
}

// --- dashboard API --------------------------------------------------------------
//
// GET  /api/my-agency/handsets/people  [{agency_id, agency, username, name}]
//      Who may be picked: the people of every agency on the server. An agency
//      admin sees people of other agencies nowhere else, so an entry holds
//      only what the picker needs (docs/HANDSETS.md, "What agency admins see").
// POST /api/my-agency/handsets/assign  {agency_id (super admin), login, user, user_agency, preview}
//      user: the login name of the person, "" clears; user_agency: their
//      agency, "" = the handset's. preview: true answers what it would be and
//      changes nothing.
//      -> {agency_id, login, user, user_agency, name, callsign, why}

type handsetAssignJSON struct {
	AgencyID string `json:"agency_id"`
	Login    string `json:"login"`
	User     string `json:"user"`
	// UserAgency: the person's agency when it is not the handset's.
	UserAgency string `json:"user_agency,omitempty"`
	Name       string `json:"name"`
	// Callsign: what the handset is shown as; Why: why the person's name is
	// not in it ("" when it is, or nobody is assigned).
	Callsign string `json:"callsign"`
	Why      string `json:"why"`
	// Custom: the custom callsign in effect (it is Callsign then), and what
	// the name is without it (custom_callsign.go).
	Custom    string `json:"custom,omitempty"`
	Automatic string `json:"automatic,omitempty"`
}

// handsetAssignmentLocked: what the page shows for handset account u.
// Caller holds s.mu.
func (s *Server) handsetAssignmentLocked(u *UserAccount, v *phoneCSView) handsetAssignJSON {
	key := userKey(u.AgencyID, u.Username)
	out := handsetAssignJSON{AgencyID: u.AgencyID, Login: u.Username, User: u.HandsetUser, UserAgency: u.HandsetUserAgency, Callsign: v.of(key)}
	if p := s.handsetPersonLocked(u); p != nil {
		out.Name = p.Name
	}
	if u.CustomCallsign != "" && v != nil && v.customWhy[key] == "" {
		out.Custom, out.Automatic = u.CustomCallsign, v.automatic(key)
	}
	switch {
	case v == nil:
	case u.HandsetUser != "":
		out.Why = handsetWhyText(v.handsetCS[key], v.handsetWhy[key])
	case u.HandsetUserPast && out.Callsign == "":
		out.Why = "its login name can't be sent as a callsign: the handset keeps the callsign it has until it is changed on the handset"
	}
	return out
}

// handsetPickableLocked: account p (key) may be assigned to a handset: a
// person, not a guest, a guest event's login or a radio gateway. gateways:
// gatewayKeysLocked. Caller holds s.mu.
func (s *Server) handsetPickableLocked(key string, p *UserAccount, gateways map[string]bool) bool {
	return p != nil && p.GuestExpiresAt == nil && p.InvitedBy == "" && !gateways[key] &&
		!strings.HasPrefix(p.AgencyID, "event-")
}

type handsetPickJSON struct {
	AgencyID string `json:"agency_id"`
	Agency   string `json:"agency"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

func (s *Server) handleHandsetPeople(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, isSuper := s.callerAgency(r)
	now := time.Now()
	s.mu.RLock()
	gateways := s.gatewayKeysLocked()
	out := []handsetPickJSON{}
	for key, p := range s.users {
		if !s.handsetPickableLocked(key, p, gateways) || p.HandsetUser != "" || s.handsets.has(p.AgencyID, p.Username, now) ||
			!isSuper && s.isSuperAdminAccountLocked(p) {
			continue // the handsets themselves are not people
		}
		out = append(out, handsetPickJSON{p.AgencyID, s.agencyNameLocked(p.AgencyID), p.Username, p.Name})
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].AgencyID != out[j].AgencyID {
			return out[i].AgencyID < out[j].AgencyID
		}
		return out[i].Username < out[j].Username
	})
	json.NewEncoder(w).Encode(out)
}

func (s *Server) handleAssignHandset(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	by := ""
	if sess := s.getSession(r); sess != nil {
		by = sess.Username
	}
	var req struct {
		AgencyID   string `json:"agency_id"` // super admin only: the handset's
		Login      string `json:"login"`
		User       string `json:"user"`
		UserAgency string `json:"user_agency"` // "" = the handset's
		Preview    bool   `json:"preview"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if isSuper && req.AgencyID != "" {
		agencyID = req.AgencyID
	}
	reported := s.handsets.has(agencyID, req.Login, time.Now())

	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[userKey(agencyID, req.Login)]
	if u == nil || u.AgencyID != agencyID || !reported && u.HandsetUser == "" && !u.HandsetUserPast {
		writeJSONError(w, http.StatusNotFound, "handset not found")
		return
	}
	if u.GuestExpiresAt != nil || u.InvitedBy != "" || s.gatewayKeysLocked()[userKey(agencyID, u.Username)] {
		writeJSONError(w, http.StatusBadRequest, "a guest or radio gateway login can't have a person assigned")
		return
	}
	var p *UserAccount
	if req.User != "" {
		if req.UserAgency == "" {
			req.UserAgency = agencyID
		}
		key := userKey(req.UserAgency, req.User)
		p = s.users[key]
		pickable := s.handsetPickableLocked(key, p, s.gatewayKeysLocked())
		// Not said to an agency admin: that there is a super admin's account
		// (GetUsers) or, in another agency, a login that is no person's.
		if p == nil || p.AgencyID != req.UserAgency ||
			!isSuper && (p != s.handsetPersonLocked(u) && s.isSuperAdminAccountLocked(p) || !pickable && p.AgencyID != agencyID) {
			writeJSONError(w, http.StatusNotFound, "user not found")
			return
		}
		if p == u || !pickable {
			writeJSONError(w, http.StatusBadRequest, "pick a person: not the handset itself, a guest or a radio gateway")
			return
		}
	}

	// Try it: the callsigns worked out with the assignment in place.
	oldUser, oldAgency, oldPast, oldLabel := u.HandsetUser, u.HandsetUserAgency, u.HandsetUserPast, s.handsetPersonLabelLocked(u)
	setHandsetUser(u, req.UserAgency, req.User)
	undo := func() { u.HandsetUser, u.HandsetUserAgency, u.HandsetUserPast = oldUser, oldAgency, oldPast }
	s.phoneCallsignsChanged()
	v := s.phoneCSLocked()
	out := s.handsetAssignmentLocked(u, v)
	if out.Callsign == "" {
		out.Callsign = u.Username // nothing is offered: it keeps its login name
	}
	if p != nil && out.Why == "" {
		// A unit online under it now would keep the handset off its channel.
		key := userKey(agencyID, u.Username)
		s.eachClientOfLocked(map[string]bool{agencyID: true}, func(c *Client) {
			if strings.EqualFold(c.Username, out.Callsign) && c.Account != key {
				out.Why = "another unit is online as " + out.Callsign + " now"
			}
		})
	}
	if req.Preview {
		undo()
		s.phoneCallsignsChanged()
		json.NewEncoder(w).Encode(out)
		return
	}
	if p != nil && out.Why != "" {
		undo()
		s.phoneCallsignsChanged()
		writeJSONError(w, http.StatusConflict, "not assigned: "+out.Why)
		return
	}
	if oldUser != u.HandsetUser || oldAgency != u.HandsetUserAgency {
		if err := s.saveUsers(); err != nil {
			undo()
			s.phoneCallsignsChanged()
			writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
			return
		}
		if p != nil {
			s.activityLog.Add("handset_assigned", u.Username, fmt.Sprintf("%s assigned to this handset by %s, shown as %s", s.handsetPersonLabelLocked(u), by, out.Callsign), agencyID)
		} else {
			s.activityLog.Add("handset_unassigned", u.Username, fmt.Sprintf("%s is no longer assigned to this handset: cleared by %s", oldLabel, by), agencyID)
		}
		log.Printf("Handset %q [%s]: assigned to %q (was %q) by %q, callsign %q", u.Username, agencyID, s.handsetPersonLabelLocked(u), oldLabel, by, out.Callsign)
	}
	json.NewEncoder(w).Encode(out)
}

// addAssignmentsLocked fills in the person assigned to each listed handset
// of agency, and adds the handsets with one that have not reported since the
// server started. Caller holds s.mu.
func (s *Server) addAssignmentsLocked(agency string, list []handsetJSON) []handsetJSON {
	v := s.phoneCSLocked()
	set := func(h *handsetJSON, u *UserAccount) {
		a := s.handsetAssignmentLocked(u, v)
		h.CallsignOffered = a.Callsign
		if u.CustomCallsign != "" {
			h.Custom, h.Automatic = u.CustomCallsign, v.automatic(userKey(agency, u.Username))
			h.CustomWhy = handsetWhyText(u.CustomCallsign, v.customWhy[userKey(agency, u.Username)])
		}
		if !h.Online && a.Callsign != "" && (u.HandsetUser != "" || u.HandsetUserPast || u.CustomCallsign != "") {
			h.Callsign = a.Callsign // what it gets at its next sign-in
		}
		h.AssignedWhy = a.Why
		if u.HandsetUser != "" {
			h.Assigned = s.handsetPersonJSONLocked(u)
		}
	}
	listed := map[string]bool{}
	for i := range list {
		listed[list[i].Login] = true
		if u := s.users[userKey(agency, list[i].Login)]; u != nil {
			set(&list[i], u)
		}
	}
	var more []handsetJSON
	for _, u := range s.users {
		if u != nil && u.AgencyID == agency && u.HandsetUser != "" && !listed[u.Username] {
			h := handsetJSON{Login: u.Username, Callsign: u.Username, NoReport: true}
			set(&h, u)
			more = append(more, h)
		}
	}
	sort.Slice(more, func(i, j int) bool { return more[i].Login < more[j].Login })
	return append(list, more...)
}

// handsetPersonJSON is the person assigned to a handset, for the Handsets
// page and the console's unit list.
type handsetPersonJSON struct {
	Username string `json:"username"`
	Name     string `json:"name"`
	// Their agency, only when it is not the handset's.
	AgencyID string `json:"agency_id,omitempty"`
	Agency   string `json:"agency,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
}

// handsetPersonJSONLocked: the person assigned to handset account u (which
// has one). Caller holds s.mu.
func (s *Server) handsetPersonJSONLocked(u *UserAccount) *handsetPersonJSON {
	out := &handsetPersonJSON{Username: u.HandsetUser, AgencyID: u.HandsetUserAgency}
	if out.AgencyID != "" {
		out.Agency = s.agencyNameLocked(out.AgencyID)
	}
	if p := s.handsetPersonLocked(u); p != nil {
		out.Name, out.Disabled = p.Name, p.Disabled != nil
	}
	return out
}

// assignedPersonLocked: the person assigned to the handset account c is
// signed in to, nil for anybody else. Caller holds s.mu.
func (s *Server) assignedPersonLocked(c *Client) *handsetPersonJSON {
	u := s.accountFor(c)
	if s.handsetPersonLocked(u) == nil {
		return nil
	}
	return s.handsetPersonJSONLocked(u)
}
