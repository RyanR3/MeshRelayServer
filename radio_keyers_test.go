// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Who can key a radio linked into a shared channel (radio_keyers.go): the
// words, and the confirmation a widening change needs on every route.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
)

// dirCallAs runs one dir-channel handler as token.
func dirCallAs(t *testing.T, s *Server, token, method, id, body string, h http.HandlerFunc) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, "/api/dir-channels/x", bytes.NewBufferString(body))
	req = mux.SetURLVars(req, map[string]string{"id": id})
	req.AddCookie(&http.Cookie{Name: "session", Value: token})
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec.Code, rec.Body.String()
}

func TestRadioKeyersWords(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s
	words := func(viewer string) string {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.describeKeyersLocked(s.radioKeyersLocked(f.d), f.d.OwnerAgencyID, viewer)
	}
	set := func(fn func()) {
		s.mu.Lock()
		fn()
		s.mu.Unlock()
	}
	if w := words("a1"); w != "your agency and Agency a2" {
		t.Fatalf("everyone it is shared with: %q", w)
	}
	set(func() { f.d.TxPolicy = txOwner })
	if w := words("a1"); w != "only your agency" {
		t.Fatalf("owner only: %q", w)
	}
	if w := words(""); w != "only Agency a1" {
		t.Fatalf("owner only, log: %q", w)
	}
	set(func() {
		f.d.TxPolicy, f.d.TxAgencies, f.d.TxUsers = txSelected, []string{"a2"}, []string{userKey("a1", "alice")}
	})
	if w := words("a1"); w != "Agency a2 and 1 named user" {
		t.Fatalf("chosen: %q", w)
	}
	set(func() { f.d.TxPolicy, f.d.ShareAll, f.d.AllowGuests = txEveryone, true, true })
	if w := words("a1"); w != "every agency on this server, guests included" {
		t.Fatalf("every agency with guests: %q", w)
	}
	set(func() { f.d.TxPolicy = txNone })
	if w := words("a1"); w != "nobody" {
		t.Fatalf("talk nobody: %q", w)
	}
	set(func() { f.d.TxPolicy, f.d.RadioTx = txEveryone, false })
	if w := words("a1"); w != "nobody" {
		t.Fatalf("transmit off: %q", w)
	}
	// The Radio tab's lines: now, and with transmit on.
	s.mu.RLock()
	v := s.dirViewLocked(f.d, "a1", false, nil)
	s.mu.RUnlock()
	if v.Radio == nil || v.Radio.CanKey != "nobody" || v.Radio.CanKeyIfOn != "every agency on this server, guests included" || !v.Radio.KeyEveryAgency {
		t.Fatalf("radio view: %+v", v.Radio)
	}
}

// Every route that can widen who keys a linked radio (transmit on) refuses
// without the confirmation (409 naming the field) and goes ahead with it.
func TestRadioKeyersWideningNeedsConfirmation(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	addTestSession(s, "a1admin", "a1admin", "admin", "a1")
	addTestSession(s, "root", "root", "super_admin", "")
	f.link(t, "b1", true)
	transmit := func(token, body string) (int, string) {
		return dirCallAs(t, s, token, "PUT", f.d.ID, body, s.handleDirChannelTransmit)
	}
	want409 := func(what string, code int, body, field string) {
		t.Helper()
		if code != http.StatusConflict || !strings.Contains(body, `"confirm":"`+field+`"`) || !strings.Contains(body, "County VHF") {
			t.Fatalf("%s: want 409 %s naming the radio, got %d %s", what, field, code, body)
		}
	}

	// Narrowing never asks: talk owner only.
	if code, body := transmit("a1admin", `{"tx_policy":"owner"}`); code != http.StatusOK {
		t.Fatalf("narrowing: %d %s", code, body)
	}
	if !activityHas(s, "dir_channel_radio", "narrowed: Agency a1 and Agency a2 -> only Agency a1") {
		t.Fatal("narrowing not logged")
	}
	// A wider talk policy asks.
	code, body := transmit("a1admin", `{"tx_policy":"everyone"}`)
	want409("wider talk policy", code, body, "confirm_radio")
	if f.d.TxPolicy != txOwner {
		t.Fatal("a refused change was applied")
	}
	if code, body := transmit("a1admin", `{"tx_policy":"everyone","confirm_radio":true}`); code != http.StatusOK {
		t.Fatalf("wider talk policy confirmed: %d %s", code, body)
	}
	if !activityHas(s, "dir_channel_radio", "widened: only Agency a1 -> Agency a1 and Agency a2") {
		t.Fatal("widening not logged")
	}
	// Chosen agencies: adding one asks; the same list again does not.
	if code, body := transmit("root", `{"tx_policy":"selected","tx_agencies":["a1"]}`); code != http.StatusOK {
		t.Fatalf("narrow to chosen: %d %s", code, body)
	}
	code, body = transmit("root", `{"tx_policy":"selected","tx_agencies":["a1","a2"]}`)
	want409("another chosen agency", code, body, "confirm_radio")
	if code, body := transmit("root", `{"tx_policy":"selected","tx_agencies":["a1","a2"],"confirm_radio":true}`); code != http.StatusOK {
		t.Fatalf("chosen confirmed: %d %s", code, body)
	}
	if code, body := transmit("root", `{"tx_policy":"selected","tx_agencies":["a1","a2"]}`); code != http.StatusOK {
		t.Fatalf("same list again: %d %s", code, body)
	}
	// Share with every agency, talk = everyone: the every-agency
	// confirmation; confirm_radio alone is not enough.
	transmit("root", `{"tx_policy":"everyone","confirm_radio":true}`)
	code, body = transmit("root", `{"share_all":true,"confirm_radio":true}`)
	want409("every agency", code, body, "confirm_every_agency")
	if code, body := transmit("root", `{"share_all":true,"confirm_every_agency":true}`); code != http.StatusOK || !f.d.ShareAll {
		t.Fatalf("every agency confirmed: %d %s", code, body)
	}
	transmit("root", `{"share_all":false}`)

	// Access: adding an agency that may then talk asks.
	share := func(body string) (int, string) {
		return dirCallAs(t, s, "root", "POST", f.d.ID, body, s.handleShareDirChannel)
	}
	code, body = share(`{"agency_id":"a3"}`)
	want409("add an agency", code, body, "confirm_radio")
	if f.d.listsAgency("a3") {
		t.Fatal("a refused share was applied")
	}
	if code, body := share(`{"agency_id":"a3","confirm_radio":true}`); code != http.StatusOK || !f.d.listsAgency("a3") {
		t.Fatalf("add an agency confirmed: %d %s", code, body)
	}
	// Removing it narrows (logged, no question).
	if code, body := dirCallAs(t, s, "root", "POST", f.d.ID, `{"agency_id":"a3"}`, s.handleUnshareDirChannel); code != http.StatusOK {
		t.Fatalf("unshare: %d %s", code, body)
	}
	if !activityHas(s, "dir_channel_radio", "narrowed: Agency a1, Agency a2 and Agency a3 -> Agency a1 and Agency a2") {
		t.Fatal("unshare not logged as narrowing")
	}
	// Adding an agency that may only listen (talk = owner only) does not ask.
	transmit("a1admin", `{"tx_policy":"owner"}`)
	if code, body := share(`{"agency_id":"a3"}`); code != http.StatusOK {
		t.Fatalf("add a listen-only agency: %d %s", code, body)
	}
	transmit("a1admin", `{"tx_policy":"everyone","confirm_radio":true}`)

	// Guests: letting them talk asks.
	update := func(body string) (int, string) {
		return dirCallAs(t, s, "a1admin", "PUT", f.d.ID, body, s.handleUpdateDirChannel)
	}
	code, body = update(`{"allow_guests":true}`)
	want409("guests", code, body, "confirm_radio")
	if f.d.AllowGuests {
		t.Fatal("a refused guest change was applied")
	}
	if code, body := update(`{"allow_guests":true,"confirm_radio":true}`); code != http.StatusOK || !f.d.AllowGuests {
		t.Fatalf("guests confirmed: %d %s", code, body)
	}
	if !activityHas(s, "dir_channel_radio", "guests included") {
		t.Fatal("guest widening not logged")
	}

	// With transmit off nothing asks: the same changes key no radio.
	f.link(t, "b1", false)
	if code, body := update(`{"allow_guests":false}`); code != http.StatusOK {
		t.Fatalf("guests off: %d %s", code, body)
	}
	if code, body := update(`{"allow_guests":true}`); code != http.StatusOK {
		t.Fatalf("transmit off, guests on: %d %s", code, body)
	}
	if code, body := transmit("root", `{"share_all":true}`); code != http.StatusOK {
		t.Fatalf("transmit off, share-all: %d %s", code, body)
	}
}

// The bridge's card names who keys it from the shared channel.
func TestRadioKeyersBridgeCard(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	s.mu.RLock()
	v := s.radioFeedsLocked(f.b, "a1")
	s.mu.RUnlock()
	if v == nil || v.KeyedBy != "" {
		t.Fatalf("listen-only link: %+v", v)
	}
	f.link(t, "b1", true)
	s.mu.Lock()
	f.d.Agencies = append(f.d.Agencies, "a3")
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	s.mu.RLock()
	v = s.radioFeedsLocked(f.b, "a1")
	s.mu.RUnlock()
	if v == nil || v.KeyedBy != "your agency, Agency a2 and Agency a3" {
		t.Fatalf("bridge card: %+v", v)
	}
}

// A guest event agency on the channel, guests kept listen only, is not among
// those who key the radio; letting guests talk adds it (and asks first).
func TestRadioKeyersGuestEventAgency(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	f.link(t, "b1", true)
	s.mu.Lock()
	s.agencies["event-x"] = &Agency{ID: "event-x", Name: "Event X"}
	f.d.Agencies = append(f.d.Agencies, "event-x")
	k := s.radioKeyersLocked(f.d)
	nd := *f.d
	nd.AllowGuests = true
	ask := s.radioWidenCheckLocked(k, &nd, false, false)
	s.mu.Unlock()
	if k.coversAgency("event-x") || k.guests {
		t.Fatalf("guest event counted with guests listen only: %+v", k)
	}
	if ask == nil || ask.field != "confirm_radio" || !strings.Contains(ask.keyers, "Event X") {
		t.Fatalf("letting guests talk: %+v", ask)
	}
}
