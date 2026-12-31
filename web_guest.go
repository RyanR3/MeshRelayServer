// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Web guests: the "incident" guest event.
//
// An agency admin (or a server admin naming the agency) picks some of the
// agency's own channels and gets a link /guest#<token> to put in a QR code.
// Whoever opens it types a name and can listen, push to talk and share a GPS
// position on those channels from the phone's browser, with no app. Nothing
// else: no texts, no emergency, no direct talk, no history.
//
// The token is good on /ws/guest only. It is kept in GuestEvent.WebToken,
// never in Token, and is never registered as an enrolment token, so no phone
// sign-in, enrolment, password or dashboard login can use it. The event has
// no account, agency or mutual-aid link of its own: ending it drops its
// guests and nothing else.
//
// A web guest is a client record like a console's (dispatch_audio.go): a
// private loopback address, 127.0.0.5, routes what the server "sends" it to
// its WebSocket. Unlike a console it is a unit: it sits on its channel's
// member list (so it hears and is counted like a phone) and its audio goes
// through the phones' path (relayAudioFrom: floor control, the bridge rules
// with the guest rule, the one-talker interlock). Its callsign is the typed
// name plus " (Guest)".
//
// Wire protocol, /ws/guest:
//
// browser -> server, JSON text frames:
//
//	{"type":"join","token":T,"name":N}   the first message, within 10 s
//	{"type":"channel","channel":C}       tune to one of the event's channels
//	{"type":"ptt","down":true|false}     key / unkey (floor request / release)
//	{"type":"location","lat":..,"lon":..,"acc":..,"speed":..,"heading":..}
//
// browser -> server, binary frames:
//
//	[0xB0][Opus frame]                   the microphone, only while keyed
//
// server -> browser, JSON text frames:
//
//	{"type":"joined","name","event","channel","channels":[{"channel","name"}]}
//	{"type":"tuned","channel"}
//	{"type":"refused","reason"}          a tune, PTT or fix that was not done
//	{"type":"error","reason"}            the join was refused; the socket closes
//	{"type":"closed","reason"}           "ended" (event deleted or expired),
//	                                     "removed" (taken off by the server)
//
// server -> browser, binary frames (the console's layout):
//
//	[0xA0][u32 channel][u16 len|sender][u16 len|""][Opus frame]
//	0x21-0x25 floor packets, verbatim

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
)

const (
	GuestEventTypeIncident = "incident"

	// webGuestMaxPerEvent: web guests of one event at once.
	webGuestMaxPerEvent = 50
	// webGuestMaxChannels: channels one incident event may offer.
	webGuestMaxChannels = 20
	webGuestNameMax     = 32
	webGuestSuffix      = " (Guest)"
	webGuestJoinWait    = 10 * time.Second
	// webGuestReadLimit: the largest message a guest page sends (a join
	// with a 32-character name, a fix), with room; an audio frame is at
	// most 1,501 bytes.
	webGuestReadLimit = 4 << 10
	// Audio frames a second (20 ms Opus is 50) and JSON commands a second
	// (tune, fix; push-to-talk is never counted).
	webGuestFrameRate  = 60.0
	webGuestFrameBurst = 100.0
	webGuestCmdRate    = 5.0
	webGuestCmdBurst   = 20.0
	webGuestFixEvery   = time.Second
	// webGuestPendingPerAddr: sockets from one address that have not
	// joined yet.
	webGuestPendingPerAddr = 8
)

var (
	webGuestIP       = net.IPv4(127, 0, 0, 5)
	webGuestAddrPort uint32
	webGuestByAddr   sync.Map // addr string -> *webGuestConn
)

// isWebGuestAddr: a web guest's loopback address, never a network address.
func isWebGuestAddr(a *net.UDPAddr) bool { return a != nil && a.IP.Equal(webGuestIP) }

// webGuestConn is one joined browser guest.
type webGuestConn struct {
	event, agency string
	key, name     string // client key and callsign
	channels      []int  // the event's channels (an event's never change)
	addrKey       string // the address it is counted under
	addr          *net.UDPAddr
	client        *Client // its record; another record under its key is not its
	channel       atomic.Int64
	send, text    chan []byte
	done          chan struct{}
	doneOnce      sync.Once
	doneWhy       string

	mu      sync.Mutex
	keyed   bool
	frames  tokenBucket
	cmds    tokenBucket
	lastFix time.Time
}

func (g *webGuestConn) end(why string) {
	g.doneOnce.Do(func() {
		g.doneWhy = why
		close(g.done)
	})
}

func (g *webGuestConn) hasChannel(ch int) bool {
	if ch == EmergencyChannel {
		return false // listen-only, and never a guest's (emergency_channel.go)
	}
	for _, c := range g.channels {
		if c == ch {
			return true
		}
	}
	return false
}

func (g *webGuestConn) sendJSON(m map[string]interface{}) {
	data, err := json.Marshal(m)
	if err != nil {
		return
	}
	select {
	case g.text <- data:
	default:
	}
}

// webGuestState: limits on the endpoint itself.
type webGuestState struct {
	once    sync.Once
	mu      sync.Mutex
	pending map[string]int // address -> sockets not joined yet
	fails   *failLimiter   // wrong tokens per address (ratelimit.go)
}

func (s *Server) webGuestLimits() *webGuestState {
	st := &s.wguest
	st.once.Do(func() {
		st.pending = map[string]int{}
		// 10 wrong tokens from one address in 15 minutes lock it out for
		// 15 minutes, as the dashboard login does.
		st.fails = newFailLimiter(10, 0, 15*time.Minute, 15*time.Minute)
	})
	return st
}

func (st *webGuestState) takePending(addr string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.pending[addr] >= webGuestPendingPerAddr {
		return false
	}
	st.pending[addr]++
	return true
}

func (st *webGuestState) dropPending(addr string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.pending[addr]--; st.pending[addr] <= 0 {
		delete(st.pending, addr)
	}
}

// webGuestAddrKey: the "one address" web guests are counted under, as for
// app guests (guestAddrKey): the IPv4 address, or the IPv6 /64.
func webGuestAddrKey(ip string) string {
	return guestAddrKey(net.JoinHostPort(ip, "0"))
}

func newWebGuestAddr() *net.UDPAddr {
	for {
		p := atomic.AddUint32(&webGuestAddrPort, 1)
		a := &net.UDPAddr{IP: webGuestIP, Port: int(1000 + p%60000)}
		if _, taken := webGuestByAddr.Load(a.String()); !taken {
			return a
		}
	}
}

// deliverToWebGuest routes a packet addressed to a web guest's loopback
// address to its WebSocket: channel audio (re-framed as the console's 0xA0)
// and floor packets. Everything else (rosters, texts, emergency alerts,
// channel lists) is dropped: the page shows none of it. Reports whether
// addr belonged to a web guest.
func deliverToWebGuest(data []byte, addr *net.UDPAddr) bool {
	if !isWebGuestAddr(addr) || len(data) == 0 {
		return isWebGuestAddr(addr)
	}
	v, ok := webGuestByAddr.Load(addr.String())
	if !ok {
		return true // a guest that just left: never the UDP socket
	}
	g := v.(*webGuestConn)
	var frame []byte
	switch data[0] {
	case PacketTypeAudioOpus, PacketTypeAudioRtp:
		var p *AudioPacket
		var err error
		if data[0] == PacketTypeAudioOpus {
			p, err = ParseAudioPacket(data[1:])
		} else {
			p, err = ParseAudioRtpPacket(data[1:])
		}
		if err == nil && len(p.AudioData) > 0 {
			// Only its own channel reaches its address (it monitors
			// nothing), so the frame is that channel's.
			frame = dispatchAudioFrame(int(g.channel.Load()), p.Username, "", p.AudioData)
		}
	case PacketTypeFloorGranted, PacketTypeFloorDenied, PacketTypeFloorPreempted,
		PacketTypeFloorIdle, PacketTypeFloorTaken:
		frame = append([]byte(nil), data...)
	}
	if frame != nil {
		select {
		case g.send <- frame:
		default: // its send buffer is full: drop this frame
		}
	}
	return true
}

// --- channels an incident event may offer -------------------------------------

// incidentChannelChoices: the channels of agency a web guest may be given,
// number -> name: its talkgroups, and the mutual-aid, LMR and Zello channels
// it is on (the console's directory). Never the EMERGENCY channel, ad-hoc
// groups or shared channels. Caller must NOT hold s.mu.
func (s *Server) incidentChannelChoices(agency string) ([]int, map[int]string) {
	if agency == "" {
		return nil, nil
	}
	if strings.HasPrefix(agency, "event-") {
		// An event's own agency: its web guests get the event channel,
		// named after the event, while its record stands.
		s.mu.RLock()
		defer s.mu.RUnlock()
		for _, ev := range s.guestEvents {
			if ev != nil && ev.OwnsAgency && ev.AgencyID == agency && s.channels[channelKey(agency, ev.Channel)] != nil {
				return []int{ev.Channel}, map[int]string{ev.Channel: ev.Name}
			}
		}
		return nil, nil
	}
	_, rows := s.dispatchDirectory(agency)
	var order []int
	names := map[int]string{}
	for _, r := range rows {
		if r.Agency != agency || r.Channel == EmergencyChannel {
			continue
		}
		switch r.Kind {
		case "talkgroup", "mutual_aid", "lmr", "zello":
		default:
			continue
		}
		if _, dup := names[r.Channel]; dup {
			continue
		}
		names[r.Channel] = r.Name
		order = append(order, r.Channel)
	}
	return order, names
}

// handleGetGuestEventChannels lists the channels an incident event of an
// agency may offer: the caller's agency for an agency admin, the named one
// (?agency_id=) for a super admin.
func (s *Server) handleGetGuestEventChannels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	agency := session.AgencyID
	if isSuperAdmin(session) {
		agency = r.URL.Query().Get("agency_id")
	}
	s.mu.RLock()
	_, known := s.agencies[agency]
	s.mu.RUnlock()
	if !known || strings.HasPrefix(agency, "event-") {
		writeJSONError(w, http.StatusBadRequest, "choose an agency")
		return
	}
	order, names := s.incidentChannelChoices(agency)
	out := make([]map[string]interface{}, 0, len(order))
	for _, ch := range order {
		out = append(out, map[string]interface{}{"channel": ch, "name": names[ch]})
	}
	json.NewEncoder(w).Encode(out)
}

// hasWebAccess: does the event let browser guests in (a WebToken, and the
// agency they join)?
func (ev *GuestEvent) hasWebAccess() bool {
	return ev != nil && ev.WebToken != "" && ev.WebAgencyID != ""
}

// webAccessPart: the web access of an event that gives app access too
// (createGuestEvent, server.go). With no agency the web guests are members
// of the event's temporary agency, on the event channel only, beside the
// app guests: no agency is patched in for them. With an agency they are its
// members, on its channels, and, with eventChannel, on the event channel
// first, which patches that agency into it.
type webAccessPart struct {
	agency       string
	channels     []int // the agency's channels ticked
	eventChannel bool
	token        string
}

// newWebToken: a web guest token, 256 random bits.
func newWebToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// checkWebChannels: channels, without repeats, if every one is a channel of
// agency a guest may be given and there are at most max. Caller must NOT
// hold s.mu.
func (s *Server) checkWebChannels(agency string, channels []int, max int) ([]int, error) {
	if len(channels) > max {
		return nil, fmt.Errorf("web guests can be given at most %d channels", webGuestMaxChannels)
	}
	_, names := s.incidentChannelChoices(agency)
	var chans []int
	seen := map[int]bool{}
	for _, ch := range channels {
		if seen[ch] {
			continue
		}
		if _, ok := names[ch]; !ok {
			return nil, fmt.Errorf("channel %d is not one of this agency's channels a guest can be given", ch)
		}
		seen[ch] = true
		chans = append(chans, ch)
	}
	return chans, nil
}

// CreateCombinedEvent makes an event that gives both app access (as
// CreateGuestEvent: its temporary agency, channel and included agencies)
// and web access. eventChannel: web guests get the event channel. With no
// channels of agency besides, they join the event's temporary agency on it
// (agency is not needed); with some, they are agency's members on those,
// and agency is patched into the event channel if they get it too. Must be
// called without s.mu held.
func (s *Server) CreateCombinedEvent(name, ownerAgencyID, agency string, channel int, channels []int, eventChannel bool, expiresAt *time.Time, createdBy string, includeAgencies []string) (*GuestEvent, error) {
	part := &webAccessPart{eventChannel: eventChannel}
	switch {
	case len(channels) == 0 && !eventChannel:
		return nil, fmt.Errorf("choose at least one channel for web guests")
	case len(channels) > 0:
		if agency == "" {
			return nil, fmt.Errorf("choose the agency whose channels web guests get")
		}
		max := webGuestMaxChannels
		if eventChannel {
			max--
		}
		chans, err := s.checkWebChannels(agency, channels, max)
		if err != nil {
			return nil, err
		}
		part.agency, part.channels = agency, chans
	}
	tok, err := newWebToken()
	if err != nil {
		return nil, err
	}
	part.token = tok
	return s.createGuestEvent(name, ownerAgencyID, channel, expiresAt, createdBy, includeAgencies, part)
}

// CreateIncidentEvent makes an incident (web-only) event on agency's
// channels. ownerAgencyID: the agency admin's agency, "" for a super admin
// (as for app events). Must be called without s.mu held.
func (s *Server) CreateIncidentEvent(name, ownerAgencyID, agency string, channels []int, expiresAt *time.Time, createdBy string) (*GuestEvent, error) {
	if len(channels) == 0 {
		return nil, fmt.Errorf("choose at least one channel")
	}
	chans, err := s.checkWebChannels(agency, channels, webGuestMaxChannels)
	if err != nil {
		return nil, err
	}

	idBytes := make([]byte, 8)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, err
	}
	tok, err := newWebToken()
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.agencies[agency]; a == nil || strings.HasPrefix(agency, "event-") {
		return nil, fmt.Errorf("unknown agency")
	}
	if err := s.guestEventRoomLocked(ownerAgencyID, time.Now()); err != nil {
		return nil, err // account_limits.go
	}
	ev := &GuestEvent{
		ID:            hex.EncodeToString(idBytes),
		Name:          name,
		AgencyID:      agency,
		Channel:       chans[0],
		Type:          GuestEventTypeIncident,
		Channels:      chans,
		WebToken:      tok,
		WebAgencyID:   agency,
		ExpiresAt:     expiresAt,
		CreatedAt:     time.Now().Format(time.RFC3339),
		CreatedBy:     createdBy,
		OwnerAgencyID: ownerAgencyID,
	}
	s.guestEvents[ev.ID] = ev
	if err := s.saveGuestEvents(); err != nil {
		log.Printf("Warning: failed to save guest events: %v", err)
	}
	log.Printf("Created incident event: %s (%q) agency=%s channels=%v by %q", ev.ID, name, agency, chans, createdBy)
	s.activityLog.Add("guest_event_created", createdBy, fmt.Sprintf("Incident event '%s' created (web guests on %d channels)", name, len(chans)), agency)
	s.noteGuestEventMadeLocked(ownerAgencyID, time.Now()) // account_limits.go
	return ev, nil
}

// deleteIncidentEventLocked ends an incident event: its web guests are
// dropped at once and told so; the agency and its other clients are left
// alone. Called by DeleteGuestEvent with s.mu held; releases it.
func (s *Server) deleteIncidentEventLocked(ev *GuestEvent) error {
	delete(s.guestEvents, ev.ID)
	gone := s.dropWebGuestsLocked(ev.ID, "ended")
	s.mu.Unlock()
	s.finishWebGuestDrops(ev.WebAgencyID, gone)

	s.mu.RLock()
	err := s.saveGuestEvents()
	s.mu.RUnlock()
	if err != nil {
		log.Printf("Warning: failed to save guest events: %v", err)
	}
	log.Printf("Deleted incident event: %s (%q), dropped %d web guests", ev.ID, ev.Name, len(gone))
	s.activityLog.Add("guest_event_deleted", "", fmt.Sprintf("Incident event '%s' ended, %d web guests dropped", ev.Name, len(gone)), ev.WebAgencyID)
	return nil
}

// dropWebGuestsLocked ends every web guest of event: each socket is told
// why and closed, and each record leaves its channel now. Caller holds s.mu
// for writing; call finishWebGuestDrops after releasing it.
func (s *Server) dropWebGuestsLocked(event, why string) []*Client {
	var gone []*Client
	for key, g := range s.webGuests {
		if g.event != event {
			continue
		}
		g.end(why)
		delete(s.webGuests, key)
		if c := s.clients[key]; c != nil && c == g.client {
			s.removeClient(c)
			gone = append(gone, c)
		}
	}
	return gone
}

func (s *Server) finishWebGuestDrops(agency string, gone []*Client) {
	for _, c := range gone {
		s.clientRemovedCleanup(c)
	}
	if len(gone) > 0 {
		s.broadcastRoster(agency)
	}
}

// incidentEventByTokenLocked: the live incident event whose token is tok,
// or nil. Every event is compared, in constant time. Caller holds s.mu.
func (s *Server) incidentEventByTokenLocked(tok string, now time.Time) *GuestEvent {
	var found *GuestEvent
	for _, ev := range s.guestEvents {
		if !ev.hasWebAccess() {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(ev.WebToken), []byte(tok)) == 1 {
			found = ev
		}
	}
	if found != nil && found.ExpiresAt != nil && !now.Before(*found.ExpiresAt) {
		return nil // expired; the cleanup deletes it within a minute
	}
	return found
}

// webGuestNameRefusalLocked: why a guest may not use name ("" = it may).
// The callsign rules for a new phone callsign (callsign_rules.go,
// callsign_skeleton.go), and never the name, or a look-alike, of a unit, an
// account or a dashboard / console login of the agency (and its partners):
// " (Guest)" is added, but the name alone must not pass for anyone.
// Caller holds s.mu.
func (s *Server) webGuestNameRefusalLocked(agency, name string) string {
	if !validCallsign(name) || utf8.RuneCountInString(name) > webGuestNameMax {
		return fmt.Sprintf("use 1 to %d characters, without < > \" ` or \\", webGuestNameMax)
	}
	if why := s.newCallsignProblemLocked(name); why != "" {
		return why
	}
	if why := s.newCallsignProblemLocked(name + webGuestSuffix); why != "" {
		return why
	}
	if why := s.reservedCallsignLocked(name, ""); why != "" {
		return why
	}
	if s.callsignOwnerLocked(agency, name) != "" || s.clientNamedLocked(agency, name) != nil {
		return "it is the name of a unit here"
	}
	if other := s.lookalikeOfLocked(agency, name, "", false); other != "" {
		return "it looks like \"" + other + "\", already in use"
	}
	skel := callsignSkeleton(name)
	for _, a := range s.webAdmins {
		if a != nil && (a.AgencyID == agency || a.AgencyID == "") && skel != "" && callsignSkeleton(a.Username) == skel {
			return "it is the name of a dispatcher or administrator"
		}
	}
	return ""
}

// webGuestNameAgencies: the agencies a web guest's name is checked against.
func webGuestNameAgencies(ev *GuestEvent) []string {
	out := []string{ev.WebAgencyID}
	if ev.OwnsAgency && ev.AgencyID != ev.WebAgencyID {
		out = append(out, ev.AgencyID)
	}
	for _, a := range ev.IncludedAgencies {
		if a != ev.WebAgencyID {
			out = append(out, a)
		}
	}
	return out
}

// webGuestJoin signs a guest in: the event's token, its limits, the name.
// badToken: the refusal is for the token (counted against the address).
func (s *Server) webGuestJoin(token, name, addrKey string) (g *webGuestConn, refusal string, badToken bool) {
	const notValid = "This link is not valid, or the event has ended."
	if len(token) < 20 || len(token) > 128 {
		return nil, notValid, true
	}
	now := time.Now()
	s.mu.RLock()
	ev := s.incidentEventByTokenLocked(token, now)
	agency := ""
	if ev != nil {
		agency = ev.WebAgencyID
	}
	s.mu.RUnlock()
	if ev == nil {
		return nil, notValid, true
	}
	// The channels as they are now (a bridge may have gone since).
	_, live := s.incidentChannelChoices(agency)

	s.mu.Lock()
	ev = s.incidentEventByTokenLocked(token, now)
	if ev == nil || ev.WebAgencyID != agency {
		s.mu.Unlock()
		return nil, notValid, true
	}
	total, same := 0, 0
	for _, o := range s.webGuests {
		if o.event == ev.ID {
			total++
			if o.addrKey == addrKey {
				same++
			}
		}
	}
	if total >= webGuestMaxPerEvent {
		s.mu.Unlock()
		return nil, "This event is full. Try again later.", false
	}
	// Per address, as for an app guest event (account_session_limits.go).
	if s.guestAddrCappedLocked(total, same, webGuestMaxPerEvent) {
		s.mu.Unlock()
		return nil, "Too many guests are using this event from your network. Try again later.", false
	}
	if max := s.config.MaxClients; max > 0 && len(s.clients) >= max {
		s.mu.Unlock()
		return nil, serverFullMessage, false
	}
	// Against every agency whose units share the event's channels: the web
	// guests' own, and the event's agency and the agencies patched in.
	for _, a := range webGuestNameAgencies(ev) {
		if _, ok := s.agencies[a]; !ok {
			continue
		}
		if why := s.webGuestNameRefusalLocked(a, name); why != "" {
			s.mu.Unlock()
			return nil, "That name can't be used: " + why + ".", false
		}
	}
	callsign := name + webGuestSuffix
	key := userKey(agency, callsign)
	if s.clients[key] != nil {
		s.mu.Unlock()
		return nil, "Someone here already uses that name. Choose another.", false
	}
	start, dst := 0, (*Channel)(nil)
	for _, ch := range ev.Channels {
		if _, ok := live[ch]; ok && ch != EmergencyChannel {
			if c := s.channels[channelKey(agency, ch)]; c != nil {
				start, dst = ch, c
				break
			}
		}
	}
	if dst == nil {
		s.mu.Unlock()
		return nil, "None of this event's channels is available now.", false
	}
	addr := newWebGuestAddr()
	c := &Client{Username: callsign, AgencyID: agency, Addr: addr, Channel: start, LastHeartbeat: now, ConnectedAt: now}
	g = &webGuestConn{
		event: ev.ID, agency: agency, key: key, name: callsign,
		channels: append([]int(nil), ev.Channels...), addrKey: addrKey, addr: addr, client: c,
		send: make(chan []byte, 256), text: make(chan []byte, 64), done: make(chan struct{}),
	}
	g.channel.Store(int64(start))
	s.putClientLocked(key, c) // agency_index.go
	s.noteClientCountLocked()
	dst.mu.Lock()
	dst.Clients[key] = c
	dst.mu.Unlock()
	s.emergencyMembersChanged()
	s.countsMark(start)
	if s.webGuests == nil {
		s.webGuests = map[string]*webGuestConn{}
	}
	s.webGuests[key] = g
	webGuestByAddr.Store(addr.String(), g)
	evName := ev.Name
	s.mu.Unlock()

	log.Printf("Web guest %q joined incident event %s [%s] on channel %d", callsign, g.event, g.agency, start)
	s.activityLog.Add("client_connect", callsign, fmt.Sprintf("Web guest of '%s' joined channel %d", evName, start), g.agency)
	s.broadcastRoster(g.agency)
	return g, "", false
}

// webGuestLeave takes a guest off when its socket closes.
func (s *Server) webGuestLeave(g *webGuestConn) {
	s.webGuestPTT(g, false) // never leave a held floor behind
	s.mu.Lock()
	if s.webGuests[g.key] == g {
		delete(s.webGuests, g.key)
	}
	var gone []*Client
	if c := s.clients[g.key]; c != nil && c == g.client {
		s.removeClient(c)
		gone = append(gone, c)
	}
	s.mu.Unlock()
	webGuestByAddr.Delete(g.addr.String())
	s.finishWebGuestDrops(g.agency, gone)
	log.Printf("Web guest %q left incident event %s [%s]", g.name, g.event, g.agency)
}

// webGuestCurrentLocked: the guest's own live record, or nil once it has
// been taken off. Caller holds s.mu.
func (s *Server) webGuestCurrentLocked(g *webGuestConn) *Client {
	if c := s.clients[g.key]; c != nil && c == g.client {
		return c
	}
	return nil
}

// webGuestTune moves the guest to another of the event's channels.
func (s *Server) webGuestTune(g *webGuestConn, ch int) {
	if !g.hasChannel(ch) {
		g.sendJSON(map[string]interface{}{"type": "refused", "reason": "That channel is not part of this event."})
		return
	}
	if _, live := s.incidentChannelChoices(g.agency); live == nil || live[ch] == "" {
		g.sendJSON(map[string]interface{}{"type": "refused", "reason": "That channel is not available now."})
		return
	}
	s.webGuestPTT(g, false) // a tune ends a transmission
	s.mu.Lock()
	c := s.webGuestCurrentLocked(g)
	dst := s.channels[channelKey(g.agency, ch)]
	if c == nil || dst == nil {
		s.mu.Unlock()
		if c != nil {
			g.sendJSON(map[string]interface{}{"type": "refused", "reason": "That channel is not available now."})
		}
		return
	}
	old := c.Channel
	if old != ch {
		if src := s.channels[channelKey(g.agency, old)]; src != nil {
			src.mu.Lock()
			delete(src.Clients, g.key)
			src.mu.Unlock()
		}
		dst.mu.Lock()
		dst.Clients[g.key] = c
		dst.mu.Unlock()
		c.Channel = ch
		g.channel.Store(int64(ch))
		s.emergencyMembersChanged()
		s.countsMark(old, ch)
	}
	s.mu.Unlock()
	g.sendJSON(map[string]interface{}{"type": "tuned", "channel": ch})
	if s.floor != nil && s.floorEnabledForAgency(g.agency) {
		if taken := s.floor.FloorStatusFor(channelKey(g.agency, ch), ch); taken != nil {
			s.sendPacket(taken, g.addr)
		}
	}
}

// webGuestPTT keys or unkeys the guest, as handleFloorRequest does for a
// phone: refused up front where it may not transmit (outside its event's
// channels, the transmit policy of a bridged channel, the guest rule of a
// bridge), then floor control at the default responder priority (or open
// PTT, granted at once).
func (s *Server) webGuestPTT(g *webGuestConn, down bool) {
	g.mu.Lock()
	was := g.keyed
	g.keyed = down
	g.mu.Unlock()
	ch := int(g.channel.Load())
	fkey := channelKey(g.agency, ch)
	if !down {
		if was && s.floor != nil && s.floorEnabledForAgency(g.agency) {
			s.floor.Release(fkey, ch, g.name)
		}
		return
	}
	refuse := func(why string) {
		g.mu.Lock()
		g.keyed = false
		g.mu.Unlock()
		s.sendPacket(buildFloorDenied(ch, FloorDenyNoPermission, 0, why), g.addr)
	}
	if !g.hasChannel(ch) {
		refuse("This channel is not part of the event")
		return
	}
	s.mu.RLock()
	c := s.webGuestCurrentLocked(g)
	var snap Client
	if c != nil {
		snap = *c
	}
	var refused string
	var bridged, guestsOK bool
	if c != nil {
		_, refused = s.txRefusalLocked(&snap)
		bridged, guestsOK, _ = s.bridgeOnChannelLocked(g.agency, ch)
	}
	s.mu.RUnlock()
	switch {
	case c == nil:
		g.mu.Lock()
		g.keyed = false
		g.mu.Unlock()
		return
	case refused != "":
		refuse(refused)
		return
	case bridged && !guestsOK:
		refuse("Guests can't transmit on this bridge")
		return
	}
	if s.floor == nil || !s.floorEnabledForAgency(g.agency) {
		s.sendPacket(buildFloorGranted(ch, g.name, 0, 0), g.addr) // open PTT
		return
	}
	pri := uint8(PriorityResponder)
	allowed, forced := s.groupFloorRules(fkey, g.name, pri)
	if !allowed {
		refuse(s.BroadcastUser(fkey))
		return
	}
	if forced != 0 {
		pri = forced
	}
	s.floor.Request(fkey, &FloorRequest{Channel: ch, User: g.name, Priority: pri}, pri)
}

// webGuestAudioIn relays one Opus frame from the guest's microphone through
// the phones' path (relayAudioFrom): the EMERGENCY channel rule, private
// groups, the bridge rules with the guest rule, floor control and the
// one-talker interlock all apply to it as to a phone's frame.
func (s *Server) webGuestAudioIn(g *webGuestConn, opus []byte) {
	if len(opus) == 0 || len(opus) > 1500 {
		return
	}
	now := time.Now()
	g.mu.Lock()
	keyed := g.keyed
	ok := keyed && g.frames.take(monoNanos(now), webGuestFrameRate, webGuestFrameBurst)
	g.mu.Unlock()
	if !ok {
		return
	}
	s.mu.RLock()
	c := s.webGuestCurrentLocked(g)
	var snap Client
	if c != nil {
		s.noteSeen(c, now)
		snap = *c
	}
	s.mu.RUnlock()
	// Checked for every frame: its record still stands and its channel is
	// one of the event's.
	if c == nil || !g.hasChannel(snap.Channel) {
		return
	}
	pkt := &AudioPacket{Username: snap.Username, AudioData: append([]byte(nil), opus...), Codec: CodecOpus}
	s.relayAudioFrom(&snap, pkt)
}

// webGuestLocation stores a GPS fix as a phone's LOCATION_REPORT is stored
// (handleLocationReport): the console map and everything that reads a
// unit's position see it.
func (s *Server) webGuestLocation(g *webGuestConn, lat, lon, acc, speed, heading float64) bool {
	if !validFix(lat, lon) {
		return false
	}
	now := time.Now()
	g.mu.Lock()
	if now.Sub(g.lastFix) < webGuestFixEvery {
		g.mu.Unlock()
		return true // a fix a second is plenty; quietly dropped
	}
	g.lastFix = now
	g.mu.Unlock()
	clamp := func(v, hi float64) float32 {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return 0
		}
		return float32(math.Min(v, hi))
	}
	s.mu.Lock()
	// Out of service (no emergency of its own): not kept (out_of_service.go).
	if c := s.webGuestCurrentLocked(g); c != nil && !s.positionWithheld(c.AgencyID, c.Username) {
		c.Loc = &UnitLocation{Lat: lat, Lon: lon, Accuracy: clamp(acc, 1e6), Speed: clamp(speed, 1e3),
			Heading: clamp(heading, 360), Battery: -1, At: now}
	}
	s.mu.Unlock()
	s.takPositionsChanged() // into TAK when the agency sends positions (tak_positions.go)
	return true
}

// webGuestCheckLocked: is the guest still wanted? "" = yes, else why it
// goes. Caller holds s.mu.
func (s *Server) webGuestCheckLocked(g *webGuestConn, now time.Time) string {
	ev := s.guestEvents[g.event]
	if ev == nil || (ev.ExpiresAt != nil && !now.Before(*ev.ExpiresAt)) {
		return "ended"
	}
	if s.webGuests[g.key] != g || s.webGuestCurrentLocked(g) == nil {
		return "removed"
	}
	return ""
}

// --- the page and the socket ----------------------------------------------------

// webGuestPublicPath: the guest page and its files, reached without a
// dashboard login.
func webGuestPublicPath(p string) bool {
	return p == "/guest" || strings.HasPrefix(p, "/guest/") || p == "/ws/guest"
}

// webGuestCSP: the page runs only its own files (the audio worklet is a
// file too, not a blob), talks only to this server, and is never framed.
func webGuestCSP(https bool) string {
	connect := "connect-src 'self' ws: wss:; "
	if https {
		connect = "connect-src 'self' wss:; "
	}
	return "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
		connect + "media-src 'self' blob:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}

func (s *Server) webGuestHeaders(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", webGuestCSP(s.requestIsHTTPS(r)))
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Permissions-Policy", "microphone=(self), geolocation=(self), camera=()")
		next(w, r)
	})
}

// registerWebGuestRoutes: the page at /guest (the token is in the URL
// fragment, which the browser never sends), its files, and its socket.
func (s *Server) registerWebGuestRoutes(r *mux.Router) {
	r.Handle("/guest", s.webGuestHeaders(s.webGuestAsset("guest.html"))).Methods("GET", "HEAD")
	r.Handle("/guest/guest.js", s.webGuestHeaders(s.webGuestAsset("guest.js"))).Methods("GET", "HEAD")
	r.Handle("/guest/guest-worklet.js", s.webGuestHeaders(s.webGuestAsset("guest-worklet.js"))).Methods("GET", "HEAD")
	r.Handle("/guest/guest.css", s.webGuestHeaders(s.webGuestAsset("guest.css"))).Methods("GET", "HEAD")
	r.Handle("/guest/logo.png", s.webGuestHeaders(s.webGuestAsset("logo.png"))).Methods("GET", "HEAD")
	r.PathPrefix("/guest/").Handler(s.webGuestHeaders(http.NotFound))
	r.HandleFunc("/ws/guest", s.handleWebGuestSocket)
}

// webGuestAsset serves one file of the page from the web folder.
func (s *Server) webGuestAsset(rel string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(s.config.webDir(), filepath.FromSlash(rel)))
	}
}

// handleWebGuestSocket is /ws/guest.
func (s *Server) handleWebGuestSocket(w http.ResponseWriter, r *http.Request) {
	st := s.webGuestLimits()
	addrKey := webGuestAddrKey(s.clientIP(r))
	if blocked, _ := st.fails.blocked("ip:" + addrKey); blocked {
		http.Error(w, "too many attempts with a wrong link; try again later", http.StatusTooManyRequests)
		return
	}
	if !st.takePending(addrKey) {
		http.Error(w, "too many connections from this address", http.StatusTooManyRequests)
		return
	}
	pending := true
	release := func() {
		if pending {
			pending = false
			st.dropPending(addrKey)
		}
	}
	defer release()

	// The console's upgrader: the same origin check (web.go).
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(webGuestReadLimit)
	fail := func(reason string) {
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		conn.WriteJSON(map[string]string{"type": "error", "reason": reason})
	}

	// The token and name come in the first message, not the URL, so
	// neither is in any request line or log.
	conn.SetReadDeadline(time.Now().Add(webGuestJoinWait))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		return
	}
	var join struct {
		Type  string `json:"type"`
		Token string `json:"token"`
		Name  string `json:"name"`
	}
	if mt != websocket.TextMessage || json.Unmarshal(data, &join) != nil || join.Type != "join" {
		fail("Join first.")
		return
	}
	g, why, badToken := s.webGuestJoin(join.Token, join.Name, addrKey)
	if g == nil {
		if badToken && st.fails.fail("ip:"+addrKey) {
			log.Printf("Web guest: %s locked out after repeated wrong links", addrKey)
		}
		fail(why)
		return
	}
	st.fails.success("ip:" + addrKey)
	release()
	defer s.webGuestLeave(g)

	s.mu.RLock()
	evName := ""
	if ev := s.guestEvents[g.event]; ev != nil {
		evName = ev.Name
	}
	s.mu.RUnlock()
	_, names := s.incidentChannelChoices(g.agency)
	chans := make([]map[string]interface{}, 0, len(g.channels))
	for _, ch := range g.channels {
		if n, ok := names[ch]; ok {
			chans = append(chans, map[string]interface{}{"channel": ch, "name": n})
		}
	}
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := conn.WriteJSON(map[string]interface{}{"type": "joined", "name": g.name, "event": evName,
		"channel": g.channel.Load(), "channels": chans}); err != nil {
		return
	}
	if s.floor != nil && s.floorEnabledForAgency(g.agency) {
		ch := int(g.channel.Load())
		if taken := s.floor.FloorStatusFor(channelKey(g.agency, ch), ch); taken != nil {
			s.sendPacket(taken, g.addr)
		}
	}

	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	go func() {
		defer g.end("")
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.BinaryMessage {
				if len(data) > 1 && data[0] == dispatchFrameAudioIn {
					s.webGuestAudioIn(g, data[1:])
				}
				continue
			}
			var m struct {
				Type    string  `json:"type"`
				Channel int     `json:"channel"`
				Down    bool    `json:"down"`
				Lat     float64 `json:"lat"`
				Lon     float64 `json:"lon"`
				Acc     float64 `json:"acc"`
				Speed   float64 `json:"speed"`
				Heading float64 `json:"heading"`
			}
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			if m.Type != "ptt" {
				// A person's pace; push-to-talk always goes through (a
				// dropped release would hold the floor).
				g.mu.Lock()
				ok := g.cmds.take(monoNanos(time.Now()), webGuestCmdRate, webGuestCmdBurst)
				g.mu.Unlock()
				if !ok {
					g.sendJSON(map[string]interface{}{"type": "refused", "reason": "Too many actions in a short time; wait a moment."})
					continue
				}
			}
			switch m.Type {
			case "channel":
				s.webGuestTune(g, m.Channel)
			case "ptt":
				s.webGuestPTT(g, m.Down)
			case "location":
				if !s.webGuestLocation(g, m.Lat, m.Lon, m.Acc, m.Speed, m.Heading) {
					g.sendJSON(map[string]interface{}{"type": "refused", "reason": "That position was not accepted."})
				}
			}
			// Anything else (texts, emergencies, direct talk) a guest has
			// no way to send: ignored.
		}
	}()

	tick := time.NewTicker(5 * time.Second)
	ping := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	defer ping.Stop()
	for {
		select {
		case <-s.shutdown:
			return
		case <-g.done:
			if g.doneWhy != "" {
				conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				conn.WriteJSON(map[string]string{"type": "closed", "reason": g.doneWhy})
				log.Printf("Web guest %q closed: %s", g.name, g.doneWhy)
			}
			return
		case frame := <-g.send:
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
				return
			}
		case text := <-g.text:
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := conn.WriteMessage(websocket.TextMessage, text); err != nil {
				return
			}
		case <-tick.C:
			// It sends no UDP heartbeats: keep its record alive while the
			// socket is open, and go when the event or the record has.
			now := time.Now()
			s.mu.Lock()
			why := s.webGuestCheckLocked(g, now)
			if why == "" {
				g.client.LastHeartbeat = now
			}
			s.mu.Unlock()
			if why != "" {
				g.end(why)
			}
		case <-ping.C:
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// --- dashboard API ---------------------------------------------------------------

// createIncidentEventHTTP is POST /api/guest-events with type "incident".
// An agency admin's event is on its own agency's channels (agency_id is
// ignored); a super admin must name the agency.
func (s *Server) createIncidentEventHTTP(w http.ResponseWriter, session *WebSession, name, agencyID string, channels []int, expiresAt *time.Time) {
	owner := ""
	agency := agencyID
	if !isSuperAdmin(session) {
		owner, agency = session.AgencyID, session.AgencyID
	}
	if agency == "" {
		writeJSONError(w, http.StatusBadRequest, "choose the agency whose channels the event uses")
		return
	}
	ev, err := s.CreateIncidentEvent(name, owner, agency, channels, expiresAt, session.Username)
	if errors.Is(err, errAgencyLimit) {
		writeJSONError(w, http.StatusConflict, strings.TrimPrefix(err.Error(), errAgencyLimit.Error()+": "))
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp := map[string]interface{}{
		"status":    "ok",
		"id":        ev.ID,
		"name":      ev.Name,
		"type":      ev.Type,
		"web_token": ev.WebToken,
		"channels":  ev.Channels,
		"agency_id": ev.AgencyID,
	}
	if ev.ExpiresAt != nil {
		resp["expires_at"] = ev.ExpiresAt.Format(time.RFC3339)
	}
	json.NewEncoder(w).Encode(resp)
}

// incidentEventJSONLocked: a web-only event as GET /api/guest-events lists
// it. Caller holds s.mu (read).
func (s *Server) incidentEventJSONLocked(ev *GuestEvent) map[string]interface{} {
	agencyName := ev.AgencyID
	if a, ok := s.agencies[ev.AgencyID]; ok {
		agencyName = a.Name
	}
	e := map[string]interface{}{
		"id":          ev.ID,
		"name":        ev.Name,
		"type":        GuestEventTypeIncident,
		"app":         false,
		"agency_id":   ev.AgencyID,
		"agency_name": agencyName,
		"channel":     ev.Channel,
		"created_at":  ev.CreatedAt,
		"created_by":  ev.CreatedBy,
	}
	if ev.ExpiresAt != nil {
		e["expires_at"] = ev.ExpiresAt.Format(time.RFC3339)
	}
	s.addWebAccessJSONLocked(e, ev)
	e["connected"] = e["web_connected"]
	return e
}

// addWebAccessJSONLocked adds an event's web access to its listing: web
// true, the token, the web guests' agency and channels, and how many are
// on; web false when it has none. Caller holds s.mu (read).
func (s *Server) addWebAccessJSONLocked(e map[string]interface{}, ev *GuestEvent) {
	if !ev.hasWebAccess() {
		e["web"] = false
		return
	}
	n := 0
	for _, g := range s.webGuests {
		if g.event == ev.ID {
			n++
		}
	}
	name := ev.WebAgencyID
	if a, ok := s.agencies[ev.WebAgencyID]; ok {
		name = a.Name
	}
	e["web"] = true
	e["web_token"] = ev.WebToken
	e["web_agency_id"] = ev.WebAgencyID
	e["web_agency_name"] = name
	e["channels"] = ev.Channels
	e["web_connected"] = n
	e["max_guests"] = webGuestMaxPerEvent
}

// nameIncidentChannels adds channel_names to the incident events of a
// GET /api/guest-events answer. Caller must NOT hold s.mu.
func (s *Server) nameIncidentChannels(events []map[string]interface{}) {
	names := map[string]map[int]string{}
	for _, e := range events {
		if e["web"] != true {
			continue
		}
		agency, _ := e["web_agency_id"].(string)
		if names[agency] == nil {
			_, names[agency] = s.incidentChannelChoices(agency)
		}
		chans, _ := e["channels"].([]int)
		out := make([]string, 0, len(chans))
		for _, ch := range chans {
			if n, ok := names[agency][ch]; ok {
				out = append(out, n)
			} else {
				out = append(out, fmt.Sprintf("Channel %d (not available now)", ch))
			}
		}
		e["channel_names"] = out
	}
}
