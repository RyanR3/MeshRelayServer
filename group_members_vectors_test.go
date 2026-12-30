// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// testdata/group_members_vectors.json: the group members packets
// (docs/GROUP_MEMBERS.md) as the server builds them, for the client
// implementations. Regenerate with
// GROUP_MEMBERS_VECTORS_WRITE=1 go test -run TestGroupMembersVectors .

type gmUnitJSON struct {
	Flags int    `json:"flags"`
	Name  string `json:"name"`
}

type gmDecoded struct {
	Version    int          `json:"version"`
	RequestID  int          `json:"request_id"`
	Op         int          `json:"op"`
	Channel    int          `json:"channel"`
	Names      []string     `json:"names,omitempty"`  // requests only
	Status     *int         `json:"status,omitempty"` // answers only, as everything below
	Flags      *int         `json:"flags,omitempty"`
	UnitsTotal *int         `json:"units_total,omitempty"`
	PageIndex  *int         `json:"page_index,omitempty"`
	PageCount  *int         `json:"page_count,omitempty"`
	Results    []int        `json:"results,omitempty"`
	Units      []gmUnitJSON `json:"units,omitempty"`
}

type gmVector struct {
	Name      string     `json:"name"`
	Direction string     `json:"direction"` // "server->client" or "client->server"
	Hex       string     `json:"hex"`
	Decoded   *gmDecoded `json:"decoded,omitempty"` // absent for a packet that must be ignored
	Expect    string     `json:"expect"`
}

type gmVectorFile struct {
	Spec    string     `json:"spec"`
	Notes   []string   `json:"notes"`
	Vectors []gmVector `json:"vectors"`
}

// The document's examples.
var (
	gmAlpha   = groupUnit{groupUnitMaker | groupUnitOnline | groupUnitSelf, "ALPHA"}
	gmExList  = groupMembers{flags: groupFlagMaker, units: []groupUnit{gmAlpha, {0, "BRAVO"}}}
	gmExAdded = groupMembers{flags: groupFlagMaker, results: []byte{groupResultDone, groupResultMember},
		units: []groupUnit{gmAlpha, {0, "BRAVO"}, {groupUnitWaiting | groupUnitOnline, "CHARLIE"}}}
	gmExNone = groupMembers{status: groupStatusUnavailable}
)

func buildGroupMembersVectors(t *testing.T) gmVectorFile {
	t.Helper()
	f := gmVectorFile{
		Spec: "docs/GROUP_MEMBERS.md (group members, version 1)",
		Notes: []string{
			"hex is the PLAINTEXT packet (0x4D or 0x4E and its body); on the wire it travels inside the secure session (0x44).",
			"decoded is absent for a packet the receiver must ignore; an empty list is left out of decoded.",
			"Names, results and units keep their order on the wire. A client must build each request with a decoded part byte for byte.",
		},
	}
	req := func(name string, pkt []byte, expect string) {
		v := gmVector{Name: name, Direction: "client->server", Hex: hex.EncodeToString(pkt), Expect: expect}
		if _, body, err := ParsePacket(pkt); err == nil {
			if r := body.(*GroupMembersRequest); r.Version == groupMembersVersion {
				v.Decoded = &gmDecoded{Version: int(r.Version), RequestID: int(r.ID), Op: int(r.Op), Channel: r.Channel, Names: r.Names}
			}
		}
		f.Vectors = append(f.Vectors, v)
	}
	ans := func(name string, pkt []byte, expect string) {
		v := gmVector{Name: name, Direction: "server->client", Hex: hex.EncodeToString(pkt), Expect: expect}
		if p, err := ParseGroupMembers(pkt); err == nil {
			d := &gmDecoded{Version: int(pkt[1]), RequestID: int(p.ID), Op: int(p.Op), Channel: p.Channel,
				Status: intp(int(p.Status)), Flags: intp(int(p.Flags)), UnitsTotal: intp(p.Total),
				PageIndex: intp(p.PageIndex), PageCount: intp(p.PageCount)}
			for _, r := range p.Results {
				d.Results = append(d.Results, int(r))
			}
			for _, u := range p.Units {
				d.Units = append(d.Units, gmUnitJSON{int(u.flags), u.name})
			}
			v.Decoded = d
		}
		f.Vectors = append(f.Vectors, v)
	}
	one := func(id uint16, op byte, ch int, m groupMembers) []byte { return buildGroupMembers(id, op, ch, m)[0] }

	req("request_list", SerializeGroupMembersRequest(1, groupOpList, 60), "the server lists the group on channel 60")
	invite := SerializeGroupMembersRequest(2, groupOpInvite, 60, "CHARLIE", "BRAVO")
	req("request_invite", invite, "the server invites the two units")
	req("request_invite_partner_and_utf8", SerializeGroupMembersRequest(65535, groupOpInvite, 10000, "Medic 2 (Example Fire)", "Équipe 7"),
		"a partner agency's unit carries its name; lengths count bytes")
	req("request_remove", SerializeGroupMembersRequest(4, groupOpRemove, 60, "BRAVO"), "the server takes BRAVO out")
	other := bytes.Clone(invite)
	other[1] = 2
	req("request_other_version", other, "ignored: no answer")
	req("request_truncated", invite[:len(invite)-1], "ignored: no answer")
	many := bytes.Clone(invite)
	many[9] = groupReqNames + 1
	req("request_too_many_names", many, "ignored: no answer")

	basic := one(1, groupOpList, 60, gmExList)
	ans("list_for_the_maker", basic, "complete: this phone, ALPHA, made the group; BRAVO is in it and offline")
	ans("list_for_a_member", one(7, groupOpList, 60, groupMembers{units: []groupUnit{
		{groupUnitMaker | groupUnitOnline, "ALPHA (Example Fire)"}, {groupUnitOnline | groupUnitSelf, "Équipe 7"}}}),
		"complete: no MAKER flag, so no adding or removing; the maker is of another agency")
	ans("invited", one(2, groupOpInvite, 60, gmExAdded), "complete: CHARLIE was invited and is waiting, BRAVO is a member already")
	ans("every_invite_result", one(8, groupOpInvite, 60, groupMembers{flags: groupFlagMaker,
		results: []byte{groupResultDone, groupResultMember, groupResultWaiting, groupResultNotThere}, units: []groupUnit{gmAlpha}}),
		"complete: invited, a member already, asked a moment ago, not available")
	ans("every_remove_result", one(9, groupOpRemove, 60, groupMembers{flags: groupFlagMaker,
		results: []byte{groupResultDone, groupResultNotThere, groupResultIsMaker}, units: []groupUnit{gmAlpha}}),
		"complete: taken out, not in the group, made the group")
	ans("not_available", one(3, groupOpList, 61, gmExNone), "complete: status 1, no live group there that this phone is in")
	ans("not_the_maker", one(5, groupOpInvite, 60, groupMembers{status: groupStatusNotMaker}), "complete: status 2, only the maker can invite")

	var units []groupUnit
	for i := 0; i < 50; i++ {
		units = append(units, groupUnit{groupUnitOnline, fmt.Sprintf("U-%03d (Example Agency)", i)})
	}
	two := buildGroupMembers(6, groupOpInvite, 60, groupMembers{flags: groupFlagMaker, results: []byte{groupResultDone}, units: units})
	if len(two) != 2 {
		t.Fatalf("the two-page example has %d pages", len(two))
	}
	for i, p := range two {
		ans(fmt.Sprintf("two_pages_%d", i), p, "one of 2 pages of request 6: the same result on both, 50 units in all; append them in page_index order")
	}

	ans("trailing_bytes", append(bytes.Clone(basic), 0xAA, 0xBB), "read as list_for_the_maker: bytes after the units are ignored")
	other = bytes.Clone(basic)
	other[1] = 2
	ans("other_version", other, "ignored")
	ans("truncated", basic[:len(basic)-1], "ignored")
	bad := func(name string, at int, v byte) {
		b := bytes.Clone(basic)
		b[at] = v
		ans(name, b, "ignored")
	}
	bad("results_beyond_packet", 15, 0xFF)
	bad("unit_count_beyond_packet", 16, 0xFF)
	bad("page_index_not_below_count", 13, 1)
	return f
}

func TestGroupMembersVectors(t *testing.T) {
	const file = "testdata/group_members_vectors.json"
	f := buildGroupMembersVectors(t)
	for _, v := range f.Vectors {
		if ignored := strings.HasPrefix(v.Expect, "ignored"); ignored != (v.Decoded == nil) {
			t.Errorf("%s: decoded %v but expect %q", v.Name, v.Decoded != nil, v.Expect)
		}
	}
	want, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if os.Getenv("GROUP_MEMBERS_VECTORS_WRITE") != "" {
		if err := os.WriteFile(file, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is not what the server builds; regenerate it (see the top of this file)", file)
	}
}

// A very big group: at most membersMaxPages pages within the size limit, and
// the total still says how many units there are.
func TestGroupMembersPagesAreBounded(t *testing.T) {
	m := groupMembers{results: make([]byte, groupReqNames)}
	for i := 0; i < 2000; i++ {
		m.units = append(m.units, groupUnit{0, fmt.Sprintf("unit-%04d (Agency)", i)})
	}
	pages := buildGroupMembers(1, groupOpInvite, 60, m)
	next := 0
	for i, p := range pages {
		a, err := ParseGroupMembers(p)
		if err != nil || len(p) > membersMaxPacket || a.Total != 2000 || a.PageIndex != i || a.PageCount != len(pages) || len(a.Results) != groupReqNames {
			t.Fatalf("page %d: %v, %d bytes", i, err, len(p))
		}
		for _, u := range a.Units {
			if u != m.units[next] {
				t.Fatalf("page %d: %q out of order", i, u.name)
			}
			next++
		}
	}
	if len(pages) != membersMaxPages || next == 0 {
		t.Fatalf("%d pages, %d units", len(pages), next)
	}
}

// The example bytes in the document are the server's.
func TestGroupMembersDocExamples(t *testing.T) {
	doc, err := os.ReadFile("docs/GROUP_MEMBERS.md")
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(doc)), " ")
	for _, p := range [][]byte{
		SerializeGroupMembersRequest(1, groupOpList, 60),
		buildGroupMembers(1, groupOpList, 60, gmExList)[0],
		SerializeGroupMembersRequest(2, groupOpInvite, 60, "CHARLIE", "BRAVO"),
		buildGroupMembers(2, groupOpInvite, 60, gmExAdded)[0],
		buildGroupMembers(3, groupOpList, 61, gmExNone)[0],
	} {
		if h := fmt.Sprintf("% x", p); !strings.Contains(flat, h) {
			t.Errorf("not in the document: %s", h)
		}
	}
}
