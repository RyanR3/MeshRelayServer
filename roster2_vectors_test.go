// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
)

// testdata/roster2_vectors.json: the roster v2 packets (docs/ROSTER.md) as
// the server builds them, for the client implementations. Regenerate with
// ROSTER2_VECTORS_WRITE=1 go test -run TestRoster2Vectors .

type r2Decoded struct {
	Ver       int      `json:"ver"`
	Kind      string   `json:"kind"`
	Gen       *uint32  `json:"gen,omitempty"`
	PageIndex *int     `json:"page_index,omitempty"`
	PageCount *int     `json:"page_count,omitempty"`
	Names     []string `json:"names,omitempty"`
	BaseGen   *uint32  `json:"base_gen,omitempty"`
	Add       []string `json:"add,omitempty"`
	Remove    []string `json:"remove,omitempty"`
	Count     *int     `json:"count,omitempty"`
	HaveGen   *uint32  `json:"have_gen,omitempty"`
}

type r2ClientState struct {
	Generation uint32   `json:"generation"` // 0 = no roster yet
	Names      []string `json:"names"`
}

type r2Vector struct {
	Name        string         `json:"name"`
	Direction   string         `json:"direction"` // "server->client" or "client->server"
	Hex         string         `json:"hex"`
	Decoded     *r2Decoded     `json:"decoded,omitempty"`      // nil for packets that must be ignored
	ClientState *r2ClientState `json:"client_state,omitempty"` // the receiving client's state before
	Expect      string         `json:"expect"`
	ResultNames []string       `json:"result_names,omitempty"` // the client's roster after, when it changes
	ResultGen   *uint32        `json:"result_generation,omitempty"`
}

type r2VectorFile struct {
	Spec    string     `json:"spec"`
	Notes   []string   `json:"notes"`
	Vectors []r2Vector `json:"vectors"`
}

func u32p(v uint32) *uint32 { return &v }
func intp(v int) *int       { return &v }

func decodedOf(p *Roster2Packet) *r2Decoded {
	d := &r2Decoded{Ver: int(p.Version), Gen: u32p(p.Gen)}
	switch p.Kind {
	case roster2KindFull:
		d.Kind = "full"
		d.PageIndex, d.PageCount = intp(p.PageIndex), intp(p.PageCount)
		d.Names = append([]string{}, p.Names...)
	case roster2KindDelta:
		d.Kind = "delta"
		d.BaseGen = u32p(p.BaseGen)
		d.Add = append([]string{}, p.Add...)
		d.Remove = append([]string{}, p.Remove...)
	case roster2KindDigest:
		d.Kind = "digest"
		d.Count = intp(p.Count)
	}
	return d
}

func buildRoster2Vectors(t *testing.T) r2VectorFile {
	t.Helper()
	f := r2VectorFile{
		Spec: "docs/ROSTER.md (roster v2, version 1)",
		Notes: []string{
			"hex is the PLAINTEXT packet (0x47 or 0x48 and its body); on the wire it travels inside the secure session (0x44).",
			"decoded is absent for a packet the receiver must ignore; expect says what the receiver does.",
			"names inside decoded keep their order on the wire; a client's roster is a set.",
			"Pages of one FULL are produced by the server's own serializer (roster2FullPages), each at most 1100 bytes.",
		},
	}
	add := func(v r2Vector) { f.Vectors = append(f.Vectors, v) }
	srv := func(name string, pkt []byte, st *r2ClientState, expect string, result []string, resultGen *uint32) {
		p, err := ParseRoster2(pkt)
		if err != nil {
			t.Fatalf("%s: own packet does not parse: %v", name, err)
		}
		add(r2Vector{Name: name, Direction: "server->client", Hex: hex.EncodeToString(pkt), Decoded: decodedOf(p),
			ClientState: st, Expect: expect, ResultNames: result, ResultGen: resultGen})
	}
	ignore := func(name string, pkt []byte, st *r2ClientState, expect string) {
		if _, err := ParseRoster2(pkt); !errors.Is(err, errRoster2Ignore) {
			t.Fatalf("%s: must be ignored, parsed (%v)", name, err)
		}
		add(r2Vector{Name: name, Direction: "server->client", Hex: hex.EncodeToString(pkt), ClientState: st, Expect: expect})
	}

	// 1. Empty roster: one page, no names.
	empty := roster2FullPages(1, nil)
	if len(empty) != 1 {
		t.Fatal("empty roster is not one page")
	}
	srv("full_empty", empty[0], &r2ClientState{}, "complete (1 of 1 pages): replace roster with the empty set, generation = 1", []string{}, u32p(1))

	// 2. One page.
	one := roster2FullPages(5, []string{"alpha", "bravo", "charlie (Partner EMS)"})
	srv("full_single_page", one[0], &r2ClientState{Generation: 3, Names: []string{"alpha", "zulu"}},
		"complete: replace roster (any FULL is authoritative, even with a generation the client has not seen), generation = 5",
		[]string{"alpha", "bravo", "charlie (Partner EMS)"}, u32p(5))

	// 3-5. Three pages of one generation.
	var many []string
	for i := 1; i <= 60; i++ {
		many = append(many, fmt.Sprintf("unit-%03d (Example County Fire District)", i))
	}
	pages := roster2FullPages(7, many)
	if len(pages) != 3 {
		t.Fatalf("3-page vector has %d pages", len(pages))
	}
	for i, pg := range pages {
		if len(pg) > roster2MaxPacket {
			t.Fatalf("page %d is %d bytes", i, len(pg))
		}
		st := &r2ClientState{Generation: 5, Names: []string{"alpha"}}
		expect := fmt.Sprintf("page %d of 3 of generation 7: collect; nothing changes until all 3 pages are in", i+1)
		var res []string
		var rg *uint32
		if i == 2 {
			expect = "last page of generation 7 (pages 1 and 2 already collected): replace roster with the union of the 3 pages (60 names), generation = 7"
			res, rg = many, u32p(7)
		}
		srv(fmt.Sprintf("full_3pages_page%d", i+1), pg, st, expect, res, rg)
	}

	// 6. Delta add and remove.
	base := &r2ClientState{Generation: 7, Names: []string{"alpha", "bravo", "charlie"}}
	srv("delta_add_remove", roster2Delta(8, 7, []string{"delta"}, []string{"bravo"}), base,
		"generation 7 == base_gen: add delta, remove bravo, generation = 8", []string{"alpha", "charlie", "delta"}, u32p(8))

	// 7. Coalesced delta: the generation jumps.
	st8 := &r2ClientState{Generation: 8, Names: []string{"alpha", "charlie", "delta"}}
	srv("delta_coalesced_gen_jump", roster2Delta(12, 8, []string{"echo", "foxtrot (Partner EMS)"}, []string{"alpha"}), st8,
		"base_gen 8 == generation: apply; generation = 12 (several changes merged)",
		[]string{"charlie", "delta", "echo", "foxtrot (Partner EMS)"}, u32p(12))

	// 8. Delta for another generation: ignored, request sent.
	srv("delta_base_mismatch", roster2Delta(13, 12, []string{"golf"}, nil), &r2ClientState{Generation: 10, Names: []string{"alpha"}},
		"generation 10 != base_gen 12: ignore the delta (roster unchanged) and send a request (0x48 with have_gen 10)", nil, nil)

	// 9. Delta with no roster yet.
	srv("delta_without_roster", roster2Delta(13, 12, []string{"golf"}, nil), &r2ClientState{},
		"no roster yet: ignore the delta and send a request (0x48 with have_gen 0)", nil, nil)

	// 10. Delta that removes everything and adds nothing (a change undone in between): only the generation moves.
	srv("delta_empty", roster2Delta(14, 13, nil, nil), &r2ClientState{Generation: 13, Names: []string{"alpha"}},
		"base_gen 13 == generation: nothing added or removed, generation = 14", []string{"alpha"}, u32p(14))

	// 11-13. Digests.
	st12 := &r2ClientState{Generation: 12, Names: []string{"charlie", "delta", "echo"}}
	srv("digest_match", roster2Digest(12, 3), st12, "generation 12 and 3 names match: do nothing", nil, nil)
	srv("digest_count_mismatch", roster2Digest(12, 4), st12, "count 4 != 3 names: send a request (have_gen 12)", nil, nil)
	srv("digest_gen_mismatch", roster2Digest(15, 3), st12, "generation 15 != 12: send a request (have_gen 12)", nil, nil)

	// 14-15. Requests.
	for _, g := range []uint32{0, 12} {
		pkt := SerializeRoster2Request(g)
		add(r2Vector{Name: fmt.Sprintf("request_have_%d", g), Direction: "client->server", Hex: hex.EncodeToString(pkt),
			Decoded: &r2Decoded{Ver: 1, Kind: "request", HaveGen: u32p(g)},
			Expect:  "server answers with the FULL pages of the current generation, at most once per 5 s per client (a request inside the window is answered when it ends)"})
	}
	add(r2Vector{Name: "request_unknown_version", Direction: "client->server", Hex: "480200000000",
		Expect: "server ignores a request whose version is not 1"})

	// 16-22. Must be ignored.
	unknownKind := roster2Digest(12, 3)
	unknownKind[2] = 7
	ignore("unknown_kind", unknownKind, st12, "kind 7 is unknown: ignore (no request)")
	v2 := roster2Delta(13, 12, []string{"golf"}, nil)
	v2[1] = 2
	ignore("unknown_version", v2, st12, "version 2: ignore the whole packet (no request)")
	ignore("too_short", []byte{0x47, 0x01, 0x00}, st12, "shorter than the 7-byte header: ignore")
	trFull := roster2FullPages(20, []string{"alpha", "bravo"})[0]
	ignore("truncated_full", trFull[:len(trFull)-3], st12, "FULL cut inside a name: ignore the page")
	cnt := roster2FullPages(20, []string{"alpha"})[0]
	cnt[12] = 5 // n = 5 with one name present
	ignore("full_count_exceeds_bytes", cnt, st12, "n = 5 but the bytes hold 1 name: ignore the page")
	badPage := roster2FullPages(20, []string{"alpha"})[0]
	badPage[8] = 1 // pageIndex 1 of pageCount 1
	ignore("full_page_index_out_of_range", badPage, st12, "pageIndex >= pageCount: ignore the page")
	zeroPages := roster2FullPages(20, []string{"alpha"})[0]
	zeroPages[10] = 0 // pageCount 0
	ignore("full_page_count_zero", zeroPages, st12, "pageCount 0: ignore the page")
	trDelta := roster2Delta(13, 12, []string{"golf"}, nil)
	ignore("truncated_delta", trDelta[:len(trDelta)-2], st12, "DELTA without its nRemove field: ignore (and, as for any delta the client cannot apply, send a request)")
	ignore("truncated_digest", roster2Digest(12, 3)[:8], st12, "DIGEST without its full count: ignore")
	return f
}

func TestRoster2Vectors(t *testing.T) {
	f := buildRoster2Vectors(t)
	if len(f.Vectors) < 12 {
		t.Fatalf("only %d vectors", len(f.Vectors))
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	const path = "testdata/roster2_vectors.json"
	if os.Getenv("ROSTER2_VECTORS_WRITE") == "1" {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, data) {
		t.Fatal("testdata/roster2_vectors.json differs from what the serializer produces (ROSTER2_VECTORS_WRITE=1 to regenerate)")
	}

	// The file, read back: every server->client packet decodes to its
	// "decoded" (or is ignored when it has none), every request parses on
	// the server as it says.
	var back r2VectorFile
	if err := json.Unmarshal(onDisk, &back); err != nil {
		t.Fatal(err)
	}
	for _, v := range back.Vectors {
		pkt, err := hex.DecodeString(v.Hex)
		if err != nil {
			t.Fatalf("%s: bad hex", v.Name)
		}
		if v.Direction == "client->server" {
			typ, payload, err := ParsePacket(pkt)
			if typ != PacketTypeRoster2Request || err != nil {
				t.Fatalf("%s: server does not parse it: %v", v.Name, err)
			}
			req := payload.(*Roster2Request)
			if v.Decoded == nil {
				if req.Version == roster2Version {
					t.Fatalf("%s: should be a version the server ignores", v.Name)
				}
				continue
			}
			if req.Version != roster2Version || req.HaveGen != *v.Decoded.HaveGen {
				t.Fatalf("%s: parsed %+v", v.Name, req)
			}
			if !bytes.Equal(SerializeRoster2Request(req.HaveGen), pkt) {
				t.Fatalf("%s: server serializer differs", v.Name)
			}
			continue
		}
		p, err := ParseRoster2(pkt)
		if v.Decoded == nil {
			if !errors.Is(err, errRoster2Ignore) {
				t.Fatalf("%s: must be ignored", v.Name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		got, _ := json.Marshal(decodedOf(p))
		want, _ := json.Marshal(v.Decoded)
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: decoded %s, file says %s", v.Name, got, want)
		}
		if len(pkt) > roster2MaxPacket {
			t.Fatalf("%s: %d bytes", v.Name, len(pkt))
		}
	}
}
