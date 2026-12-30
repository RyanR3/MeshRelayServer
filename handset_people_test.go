// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A handset of one agency and a person of another.

// hspServer: hsaServer with people in agency a2.
func hspServer(t *testing.T) (*Server, *secSink, http.Handler, *secPhone) {
	t.Helper()
	s, sink, h, p := hsaServer(t)
	s.agencies["a2"].Name = "Example Fire"
	addUser(s, "a2", "mlee", "person-password-3")
	addUser(s, "a2", "jsmith", "person-password-4") // the login name of another person in a1
	s.users["a2:mlee"].Name = "Mia Lee"
	s.users["a2:jsmith"].Name = "Jo Smithson"
	addTestSession(s, "a2admin", "other", "agency_admin", "a2")
	return s, sink, h, p
}

const hspLee = `{"login":"SD7U1","user":"mlee","user_agency":"a2"}`

func TestHandsetPersonOfAnotherAgency(t *testing.T) {
	s, sink, h, p := hspServer(t)
	out, _ := hsaPost(t, h, "a1admin", hspLee, 200)
	if out.Callsign != "SD7U1-LEE" || out.User != "mlee" || out.UserAgency != "a2" || out.Name != "Mia Lee" || out.Why != "" {
		t.Fatalf("assigned: %+v", out)
	}
	// The log: in the handset's agency, not the person's.
	ev := s.activityLog.GetRecentForAgency(50, "a1")
	if len(ev) == 0 || !activityHas(s, "handset_assigned", "mlee (Example Fire) assigned to this handset by chief, shown as SD7U1-LEE") {
		t.Fatal("not in the activity log")
	}
	for _, e := range s.activityLog.GetRecentForAgency(50, "a2") {
		if strings.HasPrefix(e.Type, "handset_") {
			t.Fatalf("logged in the person's agency: %+v", e)
		}
	}
	p.sendInner([]byte{PacketTypeLeave})
	p = hsaSignIn(t, s, sink, 7901, "SD7U1", "handset-password-1", "SD7U1", "SD7U1-LEE")
	hsaReport(s, sink, p)
	r := hsrRow(t, h, "SD7U1")
	if r.Callsign != "SD7U1-LEE" || r.Assigned == nil || r.Assigned.Name != "Mia Lee" || r.Assigned.AgencyID != "a2" || r.Assigned.Agency != "Example Fire" {
		t.Fatalf("page: %+v %+v", r, r.Assigned)
	}
	found := false
	for _, c := range s.GetClients("a1") {
		if a, _ := c["assigned"].(*handsetPersonJSON); a != nil {
			found = c["username"] == "SD7U1-LEE" && a.Username == "mlee" && a.Agency == "Example Fire"
		}
	}
	if !found {
		t.Fatal("console unit list without the person's agency")
	}
	// The same login name in two agencies is two people.
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	if out, _ := hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"jsmith","user_agency":"a2"}`, 200); out.Callsign != "SD7U1-SMITHSON" {
		t.Fatalf("the other jsmith: %+v", out)
	}
	if u := s.users["a1:SD7U1"]; u.HandsetUser != "jsmith" || u.HandsetUserAgency != "a2" {
		t.Fatalf("stored: %+v", u)
	}
	// Naming the handset's own agency is the same as naming none.
	hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"jsmith","user_agency":"a1"}`, 200)
	if u := s.users["a1:SD7U1"]; u.HandsetUserAgency != "" || hsaOffer(s, "SD7U1") != "SD7U1-SMITH" {
		t.Fatalf("own agency: %+v", u)
	}
}

// Renames and moves of either are followed; a delete clears.
func TestHandsetPersonOfAnotherAgencyFollows(t *testing.T) {
	s, _, h, _ := hspServer(t)
	call := func(method, path, body string) {
		t.Helper()
		mustCode(t, doReq(h, method, path, "super", body), 200, path+" "+body)
	}
	link := func(handset, agency, person, cs string) {
		t.Helper()
		u := s.users[handset]
		if u == nil || u.HandsetUser != person || u.HandsetUserAgency != agency || u.HandsetUserPast != (person == "") {
			t.Fatalf("%s: %+v, want %s [%s]", handset, u, person, agency)
		}
		if got, _ := pcsOf(s, u.AgencyID, u.Username); got != cs {
			t.Fatalf("%s offered %q, want %s", handset, got, cs)
		}
	}
	hsaPost(t, h, "a1admin", hspLee, 200)
	call("PUT", "/api/users/mlee?agency=a2", `{"new_username":"mlee2"}`)
	link("a1:SD7U1", "a2", "mlee2", "SD7U1-LEE")
	call("PUT", "/api/users/mlee2?agency=a2", `{"new_agency_id":"a1"}`) // to the handset's agency
	link("a1:SD7U1", "", "mlee2", "SD7U1-LEE")
	call("PUT", "/api/users/SD7U1?agency=a1", `{"new_agency_id":"a2"}`) // the handset leaves it
	link("a2:SD7U1", "a1", "mlee2", "SD7U1-LEE")
	call("PUT", "/api/users/mlee2?agency=a1", `{"new_agency_id":"a2","new_username":"mlee"}`)
	link("a2:SD7U1", "", "mlee", "SD7U1-LEE")
	call("PUT", "/api/users/SD7U1?agency=a2", `{"new_agency_id":"a1"}`)
	link("a1:SD7U1", "a2", "mlee", "SD7U1-LEE")
	// Another person of the same login name is not taken for them.
	hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"jsmith","user_agency":"a2"}`, 200)
	call("DELETE", "/api/users/jsmith?agency=a1", "")
	link("a1:SD7U1", "a2", "jsmith", "SD7U1-SMITHSON")
	// Saved: a restart reads the same.
	s2, _ := newSecTestServer(t)
	s2.config.UsersFile = s.config.UsersFile
	s2.loadUsers()
	if u := s2.users["a1:SD7U1"]; u == nil || u.HandsetUser != "jsmith" || u.HandsetUserAgency != "a2" {
		t.Fatalf("after a restart: %+v", u)
	}
	// Disabled: shown, kept. Deleted, with their agency after them: cleared.
	s.users["a2:jsmith"].Disabled = &AccountDisabled{At: time.Now().UTC().Format(time.RFC3339)}
	if r := hsrRow(t, h, "SD7U1"); r.Assigned == nil || !r.Assigned.Disabled || r.Assigned.Agency != "Example Fire" {
		t.Fatalf("disabled: %+v", r.Assigned)
	}
	for k, u := range s.users {
		if u.AgencyID == "a2" {
			name := strings.TrimPrefix(k, "a2:")
			call("DELETE", "/api/users/"+name+"?agency=a2", "")
		}
	}
	call("DELETE", "/api/agencies/a2", "")
	link("a1:SD7U1", "", "", "SD7U1")
	if !activityHas(s, "handset_unassigned", "jsmith (Example Fire) is no longer assigned to this handset: the account was deleted") ||
		activityHas(s, "handset_unassigned", "deleted by") {
		t.Fatal("delete not logged, or it names the other agency's admin")
	}
}

// The list of people: who gets it and exactly what is in it.
func TestHandsetPeopleList(t *testing.T) {
	s, _, h, _ := hspServer(t)
	addTestSession(s, "desk", "desk1", "dispatch", "a1")
	exp := time.Now().Add(time.Hour)
	s.users["a2:guest7"] = &UserAccount{Username: "guest7", AgencyID: "a2", InvitedBy: "mlee", GuestExpiresAt: &exp}
	s.agencies["event-1"] = &Agency{ID: "event-1", Name: "Event"}
	s.users["event-1:guest-1"] = &UserAccount{Username: "guest-1", AgencyID: "event-1"}
	s.users["a2:bigboss"] = &UserAccount{Username: "bigboss", Name: "Big Boss", AgencyID: "a2", Role: "super_admin"}
	u := s.users["a2:mlee"]
	u.Role, u.ExternalSource, u.ExternalID, u.DirectoryManaged = "admin", dirSyncUserSource, "ext-secret-1", true

	for _, tok := range []string{"", "desk"} {
		if rec := doReq(h, "GET", "/api/my-agency/handsets/people", tok, ""); rec.Code < 400 || strings.Contains(rec.Body.String(), "mlee") {
			t.Fatalf("%q got the list: %d %s", tok, rec.Code, rec.Body.String())
		}
	}
	list := func(tok string) map[string]bool {
		t.Helper()
		rec := doReq(h, "GET", "/api/my-agency/handsets/people", tok, "")
		mustCode(t, rec, 200, "people")
		var out []map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, x := range out {
			for k := range x {
				if k != "agency_id" && k != "agency" && k != "username" && k != "name" {
					t.Fatalf("exposes %q: %v", k, x)
				}
			}
			got[x["agency_id"].(string)+":"+x["username"].(string)] = true
			if x["username"] == "mlee" && (x["name"] != "Mia Lee" || x["agency"] != "Example Fire") {
				t.Fatalf("entry: %v", x)
			}
		}
		return got
	}
	a, sup := list("a1admin"), list("super")
	for k, want := range map[string]bool{"a1:jsmith": true, "a2:mlee": true, "a2:jsmith": true, "a1:SD7U1": false,
		"a2:guest7": false, "event-1:guest-1": false} {
		if a[k] != want || sup[k] != want {
			t.Errorf("%s: agency admin %v, super admin %v, want %v", k, a[k], sup[k], want)
		}
	}
	if a["a2:bigboss"] || !sup["a2:bigboss"] {
		t.Error("a super admin's account: for super admins only")
	}
	// Assigning says no more than the list does.
	for _, who := range []string{"bigboss", "guest7", "nobody"} {
		if _, b := hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"`+who+`","user_agency":"a2"}`, 404); !strings.Contains(b, "user not found") {
			t.Fatalf("%s: %s", who, b)
		}
	}
	hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"guest-1","user_agency":"event-1"}`, 404)
	hsaPost(t, h, "a2admin", hspLee, 404) // the handset is not the person's admin's
	hsaPost(t, h, "desk", hspLee, 403)
	if out, _ := hsaPost(t, h, "super", `{"agency_id":"a1","login":"SD7U1","user":"bigboss","user_agency":"a2"}`, 200); out.Callsign != "SD7U1-BOSS" {
		t.Fatalf("super admin: %+v", out)
	}
}

// The assignment is a label: nobody can see, hear or do more than before.
func TestHandsetPersonOfAnotherAgencyGivesNoAccess(t *testing.T) {
	s, sink, h, p := hspServer(t)
	signIn := func(port int, agency, login, pw string) *secPhone {
		t.Helper()
		q := &secPhone{t: t, s: s, sink: sink, addr: udp(port)}
		if st := q.signIn(login, agency, pw); st != 1 {
			t.Fatalf("sign-in of %s: %d %q", login, st, q.msg)
		}
		return q
	}
	lee := signIn(7911, "a2", "mlee", "person-password-3")
	join(s, lee.addr, "mlee", 1)
	p.sendInner([]byte{PacketTypeLeave})
	view := func() string {
		var b strings.Builder
		for _, tok := range []string{"a1admin", "a2admin"} {
			var us []map[string]interface{}
			json.Unmarshal(doReq(h, "GET", "/api/users", tok, "").Body.Bytes(), &us)
			for _, u := range us {
				b.WriteString(tok + " user " + u["agency_id"].(string) + "\n")
			}
		}
		for _, a := range []string{"a1", "a2"} {
			ags, _ := json.Marshal(s.mutualAidAgencies(a))
			b.WriteString(a + string(ags) + "\n")
			for _, c := range s.GetClients(a) {
				b.WriteString(a + " unit of " + c["agency_id"].(string) + "\n")
			}
		}
		return b.String()
	}
	handset := func(port int, want string) *secPhone {
		q := hsaSignIn(t, s, sink, port, "SD7U1", "handset-password-1", "SD7U1", want)
		return q
	}
	p = handset(7912, "")
	before := view()
	p.sendInner([]byte{PacketTypeLeave})
	hsaPost(t, h, "a1admin", hspLee, 200)
	p = handset(7913, "SD7U1-LEE")
	if after := view(); after != before {
		t.Fatalf("visible before:\n%s\nafter:\n%s", before, after)
	}
	c, l := s.clients["a1:SD7U1-LEE"], s.clients["a2:mlee"]
	if c == nil || c.AgencyID != "a1" || s.authenticatedAddrs[p.addr.String()] != "a1" || s.clients["a2:SD7U1-LEE"] != nil {
		t.Fatal("the handset is not in its own agency only")
	}
	// Neither reaches the other, on a channel or directly.
	heard := func(from, to *secPhone, name, dest string) bool {
		to.recv(to.addr)
		d, _ := CreateDirectAudioPacket(&DirectAudioPacket{Sender: name, Recipient: dest, AudioData: []byte{0xF8, 1, 2}})
		for i := 0; i < 3; i++ {
			from.sendInner(append([]byte{PacketTypeAudioOpus}, SerializeAudioPacket(&AudioPacket{Username: name, AudioData: []byte{0xF8, 1, 2}, Codec: CodecOpus})...))
			from.sendInner(d)
		}
		pkts, _ := to.recv(to.addr)
		for _, x := range pkts {
			switch x[0] {
			case PacketTypeAudioOpus, PacketTypeAudioRtp, PacketTypeDirectAudio:
				return true
			}
		}
		return false
	}
	if heard(p, lee, "SD7U1-LEE", "mlee") || heard(lee, p, "mlee", "SD7U1-LEE") {
		t.Fatal("audio between the two agencies")
	}
	s.mu.RLock()
	if s.peerClient("a1", "mlee") != nil || s.peerClient("a2", "SD7U1-LEE") != nil || s.mayActAs(c, lee.addr) || s.mayActAs(l, p.addr) {
		s.mu.RUnlock()
		t.Fatal("one may reach or act as the other")
	}
	s.mu.RUnlock()
	// The name is the handset's in its own agency, and free in the other.
	free := signIn(7914, "a2", "jsmith", "person-password-4")
	join(s, free.addr, "SD7U1-LEE", 1)
	if s.clients["a2:SD7U1-LEE"] == nil {
		t.Fatal("the callsign is held in the person's agency")
	}
	if !heard(lee, free, "mlee", "SD7U1-LEE") { // the check itself: two units of one agency
		t.Fatal("test: nothing is heard at all")
	}
	mustCode(t, doReq(h, "DELETE", "/api/users/mlee?agency=a2", "a1admin", ""), doReq(h, "DELETE", "/api/users/nobody?agency=a2", "a1admin", "").Code, "a1's admin on the person's account")
	if s.users["a2:mlee"] == nil {
		t.Fatal("the handset's admin deleted the person")
	}
}

// Export and import: the person's agency there, under another letter case,
// without them, or missing.
func TestHandsetPersonOfAnotherAgencyImport(t *testing.T) {
	s, _, h, _ := hspServer(t)
	hsaPost(t, h, "a1admin", hspLee, 200)
	for _, c := range []struct {
		name, scope, there string // there: the person's key already on the new server
		want, agency       string
	}{
		{"both agencies", "", "", "mlee", "a2"},
		{"the handset's only, person there", "a1", "a2:mlee", "mlee", "a2"},
		{"the handset's only, other case", "a1", "a2:MLee", "MLee", "a2"},
		{"the handset's only, agency missing", "a1", "", "", ""},
	} {
		p, err := s.buildExport(c.scope, false, "root")
		if err != nil {
			t.Fatal(err)
		}
		dst, _ := newSecTestServer(t)
		delete(dst.agencies, "a1")
		if c.there == "" {
			delete(dst.agencies, "a2")
		} else {
			name := strings.TrimPrefix(c.there, "a2:")
			dst.agencies["a2"] = &Agency{ID: "a2", Name: "Example Fire"}
			dst.users[c.there] = &UserAccount{Username: name, Name: "Mia Lee", AgencyID: "a2"}
		}
		if _, _, err := dst.applyImport(p, allOn, "", "admin"); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		u := dst.users["a1:SD7U1"]
		if u == nil || u.HandsetUser != c.want || u.HandsetUserAgency != c.agency || u.HandsetUserPast != (c.want == "") {
			t.Fatalf("%s: %+v", c.name, u)
		}
		noted := activityHas(dst, "handset_unassigned", "mlee (a2) is no longer assigned to this handset: the account is not on this server")
		if noted != (c.want == "") {
			t.Fatalf("%s: noted %v", c.name, noted)
		}
	}
	if u := s.users["a1:SD7U1"]; u.HandsetUser != "mlee" || u.HandsetUserAgency != "a2" {
		t.Fatal("the export changed the server")
	}
	for _, bad := range []UserAccount{{HandsetUser: "x", HandsetUserAgency: "a b|"}, {HandsetUserAgency: "a2"}} {
		bad.Username, bad.AgencyID = "SD7U1", "a1"
		if _, err := checkImportUser(&bad); err == nil {
			t.Errorf("imported %+v", bad)
		}
	}
}

// A directory person's login name loses their own agency's abbreviation.
func TestHandsetPersonAbbreviationOfTheirAgency(t *testing.T) {
	s, _, h := pcsServer(t)
	pcsManaged(s, "a1", "sd7u1acfd", "handset-password-1")
	pcsManaged(s, "a2", "mleeacso", "person-password-1")
	s.handsets.put("a1", &handsetEntry{Login: "sd7u1acfd", Callsign: "ACFD-SD7U1", Report: *hsReport(0), At: time.Now()})
	if out, _ := hsaPost(t, h, "a1admin", `{"login":"sd7u1acfd","user":"mleeacso","user_agency":"a2"}`, 200); out.Callsign != "SD7U1ACFD-MLEE" {
		t.Fatalf("assigned: %+v", out)
	}
	if cs, _ := pcsOf(s, "a2", "mleeacso"); cs != "ACSO-MLEE" {
		t.Fatalf("the person's own phone: %q", cs)
	}
}
