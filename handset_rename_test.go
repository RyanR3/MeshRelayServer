// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"
)

// What everything that shows a handset's name says after its callsign changed.

// hsrRow is the Handsets page's row of login.
func hsrRow(t *testing.T, h http.Handler, login string) handsetJSON {
	t.Helper()
	var ags []agencyHandsetsJSON
	if err := json.Unmarshal(doReq(h, "GET", "/api/my-agency/handsets", "a1admin", "").Body.Bytes(), &ags); err != nil || len(ags) != 1 {
		t.Fatalf("handsets: %v %+v", err, ags)
	}
	var out []handsetJSON
	for _, x := range ags[0].Handsets {
		if x.Login == login {
			out = append(out, x)
		}
	}
	if len(out) != 1 {
		t.Fatalf("%d rows of %s: %+v", len(out), login, ags)
	}
	return out[0]
}

// hsrUnits: the callsigns account has in the unit list and the roster's records.
func hsrUnits(s *Server, account string) string {
	var out []string
	for _, c := range s.GetClients("a1") {
		if c["account"] == account || c["username"] == account {
			out = append(out, fmt.Sprint(c["username"]))
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// hsrTalk: p transmits as name; the talkers the console was told of.
func hsrTalk(s *Server, dc *DispatchConn, p *secPhone, names ...string) string {
	drainText(dc)
	talkNoteMu.Lock()
	talkNoteAt = map[string]time.Time{} // another run's
	talkNoteMu.Unlock()
	for i := 0; i < 6; i++ {
		for _, n := range names {
			p.sendInner(append([]byte{PacketTypeAudioOpus}, SerializeAudioPacket(&AudioPacket{Username: n, AudioData: []byte{0xF8, byte(i), 2, 3}, Codec: CodecOpus})...))
		}
	}
	seen := map[string]bool{}
	for _, m := range drainText(dc) {
		if m["type"] == "talk" {
			seen[fmt.Sprint(m["user"])] = true
		}
	}
	var out []string
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// Assign, then clear or change the person, with and without the AGENCY-NAME
// setting, with and without a new handset report, with the LEAVE lost or
// not: the page, the unit list and the talker show the current name, once.
func TestHandsetRenameLeavesNoOldName(t *testing.T) {
	for _, agencyName := range []bool{false, true} {
		for _, next := range []string{"", "pjones"} {
			for _, report := range []bool{true, false} {
				for _, leave := range []bool{true, false} {
					t.Run(fmt.Sprintf("agencyName=%v/next=%s/report=%v/leave=%v", agencyName, next, report, leave), func(t *testing.T) {
						s, sink, h := pcsServer(t)
						if !agencyName {
							pcsSetting(s, phoneCSLogin)
						}
						const login, pw = "sd7u1acfd", "handset-password-1"
						pcsManaged(s, "a1", login, pw)
						for n, name := range map[string]string{"jsmith": "Jane Smith", "pjones": "Pat Jones"} {
							pcsManaged(s, "a1", n, "person-password-1")
							s.users["a1:"+n].Name = name
						}
						_, dc := directConsole(t, &ltxFixture{s: s}, "a1", "desk")
						plain, offered := "SD7U1ACFD", ""
						if agencyName {
							plain, offered = "ACFD-SD7U1", "ACFD-SD7U1"
						}
						assign := func(user, want string) {
							t.Helper()
							if out, _ := hsaPost(t, h, "a1admin", `{"login":"`+login+`","user":"`+user+`"}`, 200); out.Callsign != want {
								t.Fatalf("assign %q: %+v, want %s", user, out, want)
							}
						}
						now, port := time.Now(), 7800
						var p *secPhone
						signIn := func(cur, want string) {
							t.Helper()
							if p != nil {
								now = now.Add(time.Hour)
								s.handsetCallsignTick(now)
								if m := revokedNotice(t, sink, p.addr, p); m != handsetSignInAgain {
									t.Fatalf("not asked to sign in again: %q", m)
								}
								if leave {
									p.sendInner([]byte{PacketTypeLeave})
								}
							}
							port++
							p = hsaSignIn(t, s, sink, port, login, pw, cur, want)
						}
						signIn(plain, offered)
						hsaReport(s, sink, p)
						assign("jsmith", "SD7U1ACFD-SMITH")
						signIn(plain, "SD7U1ACFD-SMITH")
						if report {
							hsaReport(s, sink, p)
						}
						want := "SD7U1ACFD-JONES"
						if next == "" {
							want = plain
						}
						assign(next, want)
						signIn("SD7U1ACFD-SMITH", want)
						if report {
							hsaReport(s, sink, p)
						}

						if r := hsrRow(t, h, login); r.Callsign != want || !r.Online || (r.Assigned != nil) != (next != "") {
							t.Errorf("Handsets page: %q online=%v assigned=%+v, want %s", r.Callsign, r.Online, r.Assigned, want)
						}
						if u := hsrUnits(s, login); u != want {
							t.Errorf("units: %q, want %s", u, want)
						}
						// An app that kept the old name somewhere is still one talker.
						if u := hsrTalk(s, dc, p, want, "SD7U1ACFD-SMITH"); u != want {
							t.Errorf("talkers: %q, want %s", u, want)
						}
						// Nor does its heartbeat bring the old name back.
						p.sendInner(CreateHeartbeatPacketFlags("SD7U1ACFD-SMITH", 0))
						if u := hsrUnits(s, login); u != want {
							t.Errorf("units after an old name's heartbeat: %q, want %s", u, want)
						}
					})
				}
			}
		}
	}
}

// The page while the change is not at the handset yet, and with it off.
func TestHandsetRowWhileCallsignChanges(t *testing.T) {
	s, sink, h, p := hsaServer(t)
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	p.sendInner([]byte{PacketTypeLeave})
	p = hsaSignIn(t, s, sink, 7820, "SD7U1", "handset-password-1", "SD7U1", "SD7U1-SMITH")
	hsaReport(s, sink, p)
	hsaAssign(t, h, "", "SD7U1")
	if r := hsrRow(t, h, "SD7U1"); r.Callsign != "SD7U1-SMITH" || !r.Online || r.CallsignOffered != "SD7U1" || r.Assigned != nil {
		t.Fatalf("still on under the old name: %+v", r)
	}
	p.sendInner([]byte{PacketTypeLeave})
	if r := hsrRow(t, h, "SD7U1"); r.Callsign != "SD7U1" || r.Online {
		t.Fatalf("off: %+v", r)
	}
}

// A handset that comes back under the name of a person it no longer has (an
// app that kept it in its settings) is brought to its own name, once.
func TestHandsetBackUnderFormerAssignedName(t *testing.T) {
	s, sink, h, p := hsaServer(t)
	again := func(port int, cur, want string) {
		t.Helper()
		p.sendInner([]byte{PacketTypeLeave})
		p = hsaSignIn(t, s, sink, port, "SD7U1", "handset-password-1", cur, want)
	}
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	again(7830, "SD7U1", "SD7U1-SMITH")
	hsaAssign(t, h, "", "SD7U1")
	again(7831, "SD7U1-SMITH", "SD7U1")
	hsaReport(s, sink, p)
	again(7832, "SD7U1-SMITH", "") // restarted, nothing offered any more; no report
	now := time.Now()
	s.handsetCallsignTick(now)
	if m := revokedNotice(t, sink, p.addr, p); m != handsetSignInAgain {
		t.Fatalf("not asked to sign in again: %q", m)
	}
	// One that keeps the name all the same (its device management) is left alone.
	p.sendInner([]byte{PacketTypeLeave})
	p = &secPhone{t: t, s: s, sink: sink, addr: udp(7833)}
	p.signIn("SD7U1", "a1", "handset-password-1")
	join(s, p.addr, "SD7U1-SMITH", 1)
	p.recv(p.addr)
	for i := 1; i < 5; i++ {
		s.handsetCallsignTick(now.Add(time.Duration(i) * time.Hour))
	}
	if m := revokedNotice(t, sink, p.addr, p); m != "" {
		t.Fatalf("asked again and again: %q", m)
	}
	again(7834, "SD7U1-SMITH", "SD7U1")
	hsaReport(s, sink, p)
	if hsaOffer(s, "SD7U1") != "" || hsrRow(t, h, "SD7U1").Callsign != "SD7U1" {
		t.Fatal("not back on its own name")
	}
	// A name of its own typed on the handset stays.
	again(7835, "ENGINE-7", "")
	hsaReport(s, sink, p)
	s.handsetCallsignTick(now.Add(9 * time.Hour))
	if m := revokedNotice(t, sink, p.addr, p); m != "" || hsrRow(t, h, "SD7U1").Callsign != "ENGINE-7" {
		t.Fatalf("a typed callsign: %q", m)
	}
}

// Two phones on one login: a change that reaches one does not sign out the
// other, and a unit of another account is never touched.
func TestHandsetRenameKeepsOtherPhones(t *testing.T) {
	s, sink, h, p := hsaServer(t)
	p.sendInner([]byte{PacketTypeLeave})
	a, keyA := enrollSecure(t, s, sink, 7840, "SD7U1", "a1")
	join(s, a.addr, "SD7U1", 1)
	b, _ := enrollSecure(t, s, sink, 7841, "SD7U1", "a1")
	other := hsaSignIn(t, s, sink, 7842, "pjones", "person-password-2", "pjones", "")
	join(s, b.addr, "SD7U1ALT", 1)
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	hsaSignIn(t, s, sink, 7843, "SD7U1", keyA, "SD7U1", "SD7U1-SMITH")
	if s.isAuthenticated(a.addr) || s.clients["a1:SD7U1"] != nil {
		t.Fatal("the same phone's old session stayed")
	}
	if !s.isAuthenticated(b.addr) || !s.isAuthenticated(other.addr) || s.clients["a1:SD7U1ALT"] == nil || s.clients["a1:pjones"] == nil {
		t.Fatal("another phone was signed out")
	}
	// The second phone on the old name itself: another device key, kept.
	c, _ := enrollSecure(t, s, sink, 7844, "SD7U1", "a1")
	join(s, c.addr, "SD7U1", 1)
	hsaSignIn(t, s, sink, 7845, "SD7U1", keyA, "SD7U1", "SD7U1-SMITH")
	if !s.isAuthenticated(c.addr) || s.clients["a1:SD7U1"] == nil {
		t.Fatal("another phone of the login was signed out")
	}
	// A name that is not the account's own is not taken for it.
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.senderClient("pjones", c.addr) != nil || s.senderClient("SD7U1-SMITH", other.addr) != nil {
		t.Fatal("acts as another account")
	}
}
