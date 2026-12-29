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

// testdata/channel_members_vectors.json: the channel members packets
// (docs/CHANNEL_MEMBERS.md) as the server builds them, for the client
// implementations. Regenerate with
// CHANNEL_MEMBERS_VECTORS_WRITE=1 go test -run TestChannelMembersVectors .

type cmDecoded struct {
	Version        int      `json:"version"`
	RequestID      int      `json:"request_id"`
	Channel        int      `json:"channel"`
	Status         *int     `json:"status,omitempty"` // answers only, as everything below
	Flags          *int     `json:"flags,omitempty"`
	TunedTotal     *int     `json:"tuned_total,omitempty"`
	ListeningTotal *int     `json:"listening_total,omitempty"`
	PageIndex      *int     `json:"page_index,omitempty"`
	PageCount      *int     `json:"page_count,omitempty"`
	Tuned          []string `json:"tuned,omitempty"`
	Listening      []string `json:"listening,omitempty"`
}

type cmVector struct {
	Name      string     `json:"name"`
	Direction string     `json:"direction"` // "server->client" or "client->server"
	Hex       string     `json:"hex"`
	Decoded   *cmDecoded `json:"decoded,omitempty"` // absent for a packet that must be ignored
	Expect    string     `json:"expect"`
}

type cmVectorFile struct {
	Spec    string     `json:"spec"`
	Notes   []string   `json:"notes"`
	Vectors []cmVector `json:"vectors"`
}

func buildChannelMembersVectors(t *testing.T) cmVectorFile {
	t.Helper()
	f := cmVectorFile{
		Spec: "docs/CHANNEL_MEMBERS.md (channel members, version 1)",
		Notes: []string{
			"hex is the PLAINTEXT packet (0x4B or 0x4C and its body); on the wire it travels inside the secure session (0x44).",
			"decoded is absent for a packet the receiver must ignore; an empty name list is left out of decoded.",
			"Names keep their order on the wire.",
		},
	}
	req := func(name string, pkt []byte, expect string) {
		v := cmVector{Name: name, Direction: "client->server", Hex: hex.EncodeToString(pkt), Expect: expect}
		if _, body, err := ParsePacket(pkt); err == nil {
			if r := body.(*ChannelMembersRequest); r.Version == membersVersion {
				v.Decoded = &cmDecoded{Version: int(r.Version), RequestID: int(r.ID), Channel: r.Channel}
			}
		}
		f.Vectors = append(f.Vectors, v)
	}
	ans := func(name string, pkt []byte, expect string) {
		v := cmVector{Name: name, Direction: "server->client", Hex: hex.EncodeToString(pkt), Expect: expect}
		if p, err := ParseChannelMembers(pkt); err == nil {
			v.Decoded = &cmDecoded{Version: int(p.Version), RequestID: int(p.ID), Channel: p.Channel,
				Status: intp(int(p.Status)), Flags: intp(int(p.Flags)),
				TunedTotal: intp(p.TunedTotal), ListeningTotal: intp(p.ListeningTotal),
				PageIndex: intp(p.PageIndex), PageCount: intp(p.PageCount), Tuned: p.Tuned, Listening: p.Listening}
		}
		f.Vectors = append(f.Vectors, v)
	}
	one := func(id uint16, ch int, m channelMembers) []byte { return buildChannelMembers(id, ch, m)[0] }

	req("request_talkgroup", SerializeChannelMembersRequest(1, 5), "the server answers for talkgroup 5")
	req("request_shared_channel", SerializeChannelMembersRequest(65535, 25000), "the server answers for shared channel 25000")
	req("request_other_version", []byte{PacketTypeChannelMembersRequest, 2, 0, 1, 0, 0, 0, 5}, "ignored: no answer")
	req("request_short", SerializeChannelMembersRequest(1, 5)[:7], "ignored: no answer")

	basic := one(1, 5, channelMembers{flags: countsChConsole, tuned: []string{"ALPHA"}, listening: []string{"BRAVO"}})
	ans("one_tuned_one_listening", basic, "complete: ALPHA tuned, BRAVO always listening, a console hears the channel")
	ans("nobody", one(2, 0, channelMembers{}), "complete: nobody else is on the channel")
	ans("radio_only", one(3, 100, channelMembers{flags: countsChRadio}), "complete: no units, but a radio would carry the talk")
	ans("partners_and_utf8", one(4, 25000, channelMembers{flags: countsChRadio | countsChConsole,
		tuned: []string{"Unit 1", "Medic 2 (Example Fire)"}, listening: []string{"Équipe 7 (Example Fire)"}}),
		"complete: another agency's units carry its name; names are UTF-8 and lengths count bytes")
	ans("not_available", one(2, 60, channelMembers{status: membersUnavailable}),
		"complete: status 1, the phone cannot ask about this channel (the same answer whether it exists or not)")

	names := func(p string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s-%03d (Example Agency)", p, i)
		}
		return out
	}
	two := buildChannelMembers(5, 25000, channelMembers{tuned: names("T", 30), listening: names("L", 30)})
	if len(two) != 2 {
		t.Fatalf("the two-page example has %d pages", len(two))
	}
	for i, p := range two {
		ans(fmt.Sprintf("two_pages_%d", i), p, "one of 2 pages of request 5: append each page's lists in page_index order, 30 tuned and 30 listening in all")
	}
	cut := buildChannelMembers(6, 25000, channelMembers{tuned: names("T", 400), listening: names("L", 50)})
	if len(cut) != membersMaxPages {
		t.Fatalf("the cut example has %d pages", len(cut))
	}
	ans("cut_last_page", cut[len(cut)-1], "the last of 8 pages: with all 8, fewer names than the totals; show the rest as a number")

	ans("trailing_bytes", append(bytes.Clone(basic), 0xAA, 0xBB), "read as one_tuned_one_listening: bytes after the lists are ignored")
	other := bytes.Clone(basic)
	other[1] = 2
	ans("other_version", other, "ignored")
	ans("truncated", basic[:len(basic)-1], "ignored")
	long := bytes.Clone(basic)
	long[16], long[17] = 0xFF, 0xFF
	ans("name_count_beyond_packet", long, "ignored")
	page := bytes.Clone(basic)
	page[14] = 1
	ans("page_index_not_below_count", page, "ignored")
	return f
}

func TestChannelMembersVectors(t *testing.T) {
	const file = "testdata/channel_members_vectors.json"
	f := buildChannelMembersVectors(t)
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
	if os.Getenv("CHANNEL_MEMBERS_VECTORS_WRITE") != "" {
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

// The example bytes in the document are the server's.
func TestChannelMembersDocExamples(t *testing.T) {
	doc, err := os.ReadFile("docs/CHANNEL_MEMBERS.md")
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(doc)), " ")
	for _, p := range [][]byte{
		SerializeChannelMembersRequest(1, 5),
		buildChannelMembers(1, 5, channelMembers{flags: countsChConsole, tuned: []string{"ALPHA"}, listening: []string{"BRAVO"}})[0],
		buildChannelMembers(2, 60, channelMembers{status: membersUnavailable})[0],
	} {
		if h := fmt.Sprintf("% x", p); !strings.Contains(flat, h) {
			t.Errorf("not in the document: %s", h)
		}
	}
}
