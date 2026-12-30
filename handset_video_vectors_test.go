// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// testdata/handset_video_vectors.json: the handset video packets
// (docs/HANDSET_VIDEO.md) as the server builds and reads them, for the
// client implementations. Regenerate with
// HANDSET_VIDEO_VECTORS_WRITE=1 go test -run TestHandsetVideoVectors .

type hvVector struct {
	Name      string                 `json:"name"`
	Direction string                 `json:"direction"` // "server->client" or "client->server"
	Hex       string                 `json:"hex"`
	Decoded   map[string]interface{} `json:"decoded,omitempty"` // absent for a packet that must be ignored
	Expect    string                 `json:"expect"`
}

type hvVectorFile struct {
	Spec    string     `json:"spec"`
	Notes   []string   `json:"notes"`
	Vectors []hvVector `json:"vectors"`
}

const (
	hvExURL   = "https://dashboard.example.org/handset-upload"
	hvExToken = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
)

func hvExPin() []byte { p := sha256.Sum256([]byte("example key")); return p[:] }

var hvExFiles = []HandsetVideoFile{
	{ID: "r12", Name: "SD7U1_20261229_101500.mp4", Start: 1798557300000, Duration: 1830, Size: 912345678},
	{ID: "r11", Name: "Équipe 7.mp4", Size: 5000000000},
}

func decodeHv(pkt []byte) map[string]interface{} {
	if p, err := ParseHandsetVideo(pkt); err == nil {
		d := map[string]interface{}{"version": p.Version, "op": p.Op, "access": p.Access}
		switch p.Op {
		case hvOpAsk:
			d["answer_seconds"], d["access_minutes"], d["who"], d["agency"] = p.AnswerS, p.GrantMin, p.Who, p.Agency
		case hvOpState:
			d["state"], d["reason"], d["seconds_left"] = p.State, p.Reason, p.SecondsLeft
		case hvOpList:
			d["list"], d["want"] = p.List, p.Want
		case hvOpFetch:
			d["order"], d["id"], d["size"], d["start_seconds"], d["pin"], d["url"], d["token"] =
				p.Order, p.ID, p.Size, p.StartS, hex.EncodeToString(p.Pin), p.URL, p.Token
		case hvOpCancel:
			d["order"] = p.Order
		}
		return d
	}
	if len(pkt) == 0 || pkt[0] != PacketTypeHandsetVideoReply {
		return nil
	}
	p, err := ParseHandsetVideoReply(pkt[1:])
	if err != nil || p.Version != handsetVideoVersion {
		return nil
	}
	d := map[string]interface{}{"version": p.Version, "op": p.Op, "access": p.Access}
	switch p.Op {
	case hvOpAnswer:
		d["answer"] = p.Answer
	case hvOpFiles:
		files := []map[string]interface{}{}
		for _, f := range p.Files {
			files = append(files, map[string]interface{}{"id": f.ID, "name": f.Name, "start_ms": f.Start, "duration": f.Duration, "size": f.Size})
		}
		d["list"], d["page"], d["pages"], d["total"], d["flags"], d["files"] = p.List, p.Page, p.Pages, p.Total, p.FileFlags, files
	case hvOpUpload:
		d["order"], d["status"], d["reason"] = p.Order, p.Status, p.Reason
	}
	return d
}

func buildHvVectors() hvVectorFile {
	f := hvVectorFile{
		Spec: "docs/HANDSET_VIDEO.md (handset video access, version 1)",
		Notes: []string{
			"hex is the PLAINTEXT packet (0x4F or 0x50 and its body); on the wire it travels inside the secure session (0x44).",
			"decoded is absent for a packet the receiver must ignore. pin is hex, \"\" when there is none.",
			"A phone must build each client->server packet with a decoded part byte for byte.",
			"token is an example; real ones are random and never logged.",
		},
	}
	add := func(name, dir string, pkt []byte, expect string) {
		f.Vectors = append(f.Vectors, hvVector{Name: name, Direction: dir, Hex: hex.EncodeToString(pkt), Decoded: decodeHv(pkt), Expect: expect})
	}
	const down, up = "server->client", "client->server"
	const id = 0x1A2B3C4D
	ask := buildHandsetVideoAsk(id, 120, 60, "Jane Doe", "Example Fire")
	add("ask", down, ask, "show the question and send answer_shown")
	add("ask_super_admin_utf8", down, buildHandsetVideoAsk(id, 95, 60, "Équipe", "Server administrator"), "95 seconds are left; lengths count bytes")
	add("state_open", down, buildHandsetVideoState(id, hvStateOpen, 0, 3600), "the access is open for 3600 seconds; stop repeating the answer")
	add("state_over_admin", down, buildHandsetVideoState(id, hvStateOver, hvOverAdmin, 0), "over: take the question or the access sign away, stop any upload")
	add("state_over_time", down, buildHandsetVideoState(id, hvStateOver, hvOverTime, 0), "over: a running upload may finish, nothing else")
	add("state_over_unknown", down, buildHandsetVideoState(id, hvStateOver, hvOverUnknown, 0), "over: the server does not know this access")
	add("list_all", down, buildHandsetVideoList(id, 7, handsetVideoAllPages), "send every page of list 7")
	add("list_pages_1_and_3", down, buildHandsetVideoList(id, 7, 0b1010), "send pages 1 and 3 of list 7 again, the same bytes")
	fetch := buildHandsetVideoFetch(id, 0x01020304, "r12", 912345678, 60, hvExPin(), hvExURL, hvExToken)
	add("fetch", down, fetch, "send upload_starts, then PUT the file")
	add("fetch_no_pin", down, buildHandsetVideoFetch(id, 0x01020305, "r11", 5000000000, 60, nil, "https://192.0.2.7:8443/handset-upload", hvExToken), "no pin: ordinary certificate checks only")
	add("cancel", down, buildHandsetVideoCancel(id, 0x01020304), "break this upload off")
	other := bytes.Clone(ask)
	other[1] = 2
	add("other_version", down, other, "ignored")
	unknown := bytes.Clone(ask)
	unknown[2] = 99
	add("unknown_op", down, unknown, "ignored")
	add("truncated", down, fetch[:len(fetch)-1], "ignored")
	add("trailing_bytes", down, append(bytes.Clone(ask), 0xAA, 0xBB), "read as ask: bytes after the last field are ignored")

	rep := func(p HandsetVideoReply) []byte { p.Access = id; return SerializeHandsetVideoReply(&p) }
	for _, a := range []struct {
		name, expect string
		v            byte
	}{{"answer_shown", "the server stops repeating ASK", hvAnswerShown}, {"answer_yes", "the server answers state_open, then list", hvAnswerYes},
		{"answer_no", "the server answers state over", hvAnswerNo}, {"answer_busy", "the server answers state over", hvAnswerBusy}} {
		add(a.name, up, rep(HandsetVideoReply{Op: hvOpAnswer, Answer: a.v}), a.expect)
	}
	files := rep(HandsetVideoReply{Op: hvOpFiles, List: 7, Pages: 1, Total: 2, Files: hvExFiles})
	add("files", up, files, "the whole list: two recordings, the second without time and length")
	add("files_none", up, rep(HandsetVideoReply{Op: hvOpFiles, List: 8, Pages: 1}), "an empty list is one page")
	add("files_page_1_of_3_cut", up, rep(HandsetVideoReply{Op: hvOpFiles, List: 7, Page: 1, Pages: 3, Total: 40, FileFlags: hvFilesCut, Files: hvExFiles[:1]}),
		"one page of three; the handset has older recordings that are not listed")
	add("upload_starts", up, rep(HandsetVideoReply{Op: hvOpUpload, Order: 0x01020304, Status: hvUploadStarts}), "the server stops repeating FETCH")
	add("upload_failed_certificate", up, rep(HandsetVideoReply{Op: hvOpUpload, Order: 0x01020304, Status: hvUploadFailed, Reason: hvFailCertificate}), "the page shows why")
	add("end", up, rep(HandsetVideoReply{Op: hvOpEnd}), "the server answers state over")
	add("check", up, rep(HandsetVideoReply{Op: hvOpCheck}), "the server answers state, or ask when it still waits for an answer")
	add("files_truncated", up, files[:len(files)-1], "ignored by the server")
	return f
}

func TestHandsetVideoVectors(t *testing.T) {
	const path = "testdata/handset_video_vectors.json"
	js, err := json.MarshalIndent(buildHvVectors(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	js = append(js, '\n')
	if os.Getenv("HANDSET_VIDEO_VECTORS_WRITE") != "" {
		if err := os.WriteFile(path, js, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	have, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(have, js) {
		t.Fatal("testdata/handset_video_vectors.json does not match the code: HANDSET_VIDEO_VECTORS_WRITE=1 go test -run TestHandsetVideoVectors .")
	}
	names := map[string]bool{}
	for _, v := range buildHvVectors().Vectors {
		ignored := strings.HasPrefix(v.Expect, "ignored")
		if names[v.Name] || ignored != (v.Decoded == nil) {
			t.Errorf("%s: decoded %v, expect %q", v.Name, v.Decoded, v.Expect)
		}
		names[v.Name] = true
	}
	// The document shows these packets byte for byte.
	doc, err := os.ReadFile("docs/HANDSET_VIDEO.md")
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(doc)), "")
	for _, v := range buildHvVectors().Vectors {
		switch v.Name {
		case "ask", "state_open", "list_all", "fetch", "cancel", "answer_yes", "files", "upload_starts", "end":
			if !strings.Contains(flat, v.Hex) {
				t.Errorf("docs/HANDSET_VIDEO.md lacks the %s example %s", v.Name, v.Hex)
			}
		}
	}
}
