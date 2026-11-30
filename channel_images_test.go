// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- test images -----------------------------------------------------------------------

func testPNG(t *testing.T, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

func noiseJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	r := rand.New(rand.NewSource(1))
	r.Read(img.Pix)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	var b bytes.Buffer
	jpeg.Encode(&b, img, &jpeg.Options{Quality: 95})
	return b.Bytes()
}

// pngWithText inserts a tEXt chunk after IHDR.
func pngWithText(t *testing.T, data []byte, text string) []byte {
	chunk := func(typ string, body []byte) []byte {
		var c bytes.Buffer
		binary.Write(&c, binary.BigEndian, uint32(len(body)))
		c.WriteString(typ)
		c.Write(body)
		binary.Write(&c, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(typ), body...)))
		return c.Bytes()
	}
	ihdrEnd := 8 + 8 + 13 + 4
	out := append([]byte{}, data[:ihdrEnd]...)
	out = append(out, chunk("tEXt", []byte("Comment\x00"+text))...)
	return append(out, data[ihdrEnd:]...)
}

// jpegWithExif inserts an APP1 Exif segment after SOI.
func jpegWithExif(data []byte, text string) []byte {
	body := append([]byte("Exif\x00\x00"), []byte(text)...)
	seg := []byte{0xFF, 0xE1, byte((len(body) + 2) >> 8), byte(len(body) + 2)}
	out := append([]byte{}, data[:2]...)
	out = append(out, seg...)
	out = append(out, body...)
	return append(out, data[2:]...)
}

func pngChunks(data []byte) []string {
	var out []string
	for o := 8; o+8 <= len(data); {
		n := int(binary.BigEndian.Uint32(data[o:]))
		out = append(out, string(data[o+4:o+8]))
		o += 12 + n
	}
	return out
}

// --- the pipeline ------------------------------------------------------------------------

func TestChannelImageProcessing(t *testing.T) {
	for name, data := range map[string][]byte{
		"text":      []byte("hello, not an image"),
		"gif":       []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"),
		"webp":      []byte("RIFF\x1a\x00\x00\x00WEBPVP8 "),
		"svg":       []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"html":      []byte("<html><body onload=alert(1)>"),
		"empty":     {},
		"truncated": testPNG(t, 50, 50, color.White)[:60],
		"polyglot":  append([]byte("\x89PNG\r\n\x1a\n"), []byte("<script>alert(1)</script>")...),
	} {
		if _, _, err := processChannelImage(data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Dimensions are refused before decoding.
	if _, _, err := processChannelImage(testPNG(t, 5000, 1, color.White)); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("5000 px wide: %v", err)
	}
	big := image.NewGray(image.Rect(0, 0, 4096, 3907)) // 16.0 MP + a little
	var bb bytes.Buffer
	png.Encode(&bb, big)
	if _, _, err := processChannelImage(bb.Bytes()); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("over 16 MP: %v", err)
	}

	// A wide PNG with a text chunk: 96x96, aspect kept, centred on
	// transparent, nothing but IHDR/IDAT/IEND.
	src := pngWithText(t, testPNG(t, 200, 100, color.RGBA{200, 0, 0, 255}), "SECRET-TEXT")
	out, typ, err := processChannelImage(src)
	if err != nil || typ != chImgTypePNG {
		t.Fatalf("png: %v %d", err, typ)
	}
	if bytes.Contains(out, []byte("SECRET")) || bytes.Equal(out, src) {
		t.Fatal("metadata survived / bytes stored as uploaded")
	}
	for _, c := range pngChunks(out) {
		if c != "IHDR" && c != "IDAT" && c != "IEND" {
			t.Fatalf("chunk %s in the output", c)
		}
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil || img.Bounds().Dx() != 96 || img.Bounds().Dy() != 96 {
		t.Fatalf("output: %v %v", err, img.Bounds())
	}
	if _, _, _, a := img.At(48, 2).RGBA(); a != 0 {
		t.Fatal("top band of a wide image is not transparent")
	}
	if r, _, _, a := img.At(48, 48).RGBA(); a != 0xffff || r>>8 < 190 {
		t.Fatalf("centre not the picture: r=%d a=%d", r>>8, a)
	}

	// An EXIF JPEG photo: no EXIF out, at most 24 KB (JPEG on grey when the
	// PNG would be too big).
	ph := jpegWithExif(noiseJPEG(t, 96, 96), "SECRET-EXIF-GPS") // noise at full size: no PNG fits 24 KB
	out, typ, err = processChannelImage(ph)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("SECRET")) || bytes.Contains(out, []byte("Exif")) || len(out) > chImgMaxStored {
		t.Fatalf("photo: %d bytes, type %d, metadata kept: %v", len(out), typ, bytes.Contains(out, []byte("Exif")))
	}
	if typ != chImgTypeJPEG || imageTypeOf(out) != chImgTypeJPEG {
		t.Fatalf("a noisy photo should fall back to JPEG: type %d", typ)
	}
	if cfg, err := jpeg.DecodeConfig(bytes.NewReader(out)); err != nil || cfg.Width != 96 || cfg.Height != 96 {
		t.Fatalf("jpeg out: %v %+v", err, cfg)
	}
	// A tiny image is enlarged to fit.
	if out, _, err := processChannelImage(testPNG(t, 8, 8, color.White)); err != nil {
		t.Fatal(err)
	} else if c, _ := png.DecodeConfig(bytes.NewReader(out)); c.Width != 96 {
		t.Fatal("small image not fitted to 96")
	}
}

// --- HTTP: authz, resolution, fetch, GC, delete ------------------------------------------

type imgServer struct {
	s *Server
	h http.Handler
}

func newImgServer(t *testing.T) *imgServer {
	t.Helper()
	s := newWebTestServer(t)
	dir := t.TempDir()
	s.config.ChannelImageDir = filepath.Join(dir, "img")
	s.config.DirChannelFile = filepath.Join(dir, "dir.json")
	addTestSession(s, "emsadmin", "medchief", "agency_admin", "ems")
	addTestSession(s, "emsdispatch", "desk2", "dispatch", "ems")
	addTestSession(s, "defaultdispatch", "desk3", "dispatch", "default")
	s.dirInitLocked()
	return &imgServer{s, s.webHandler()}
}

func (is *imgServer) upload(t *testing.T, tok string, fields map[string]string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	fw, _ := mw.CreateFormFile("image", "x.png")
	fw.Write(data)
	mw.Close()
	req := httptest.NewRequest("POST", "/api/channel-images", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if tok != "" {
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
	}
	rec := httptest.NewRecorder()
	is.h.ServeHTTP(rec, req)
	return rec
}

func (is *imgServer) fetch(tok, id string) *httptest.ResponseRecorder {
	return doReq(is.h, "GET", "/api/channel-image/"+id, tok, "")
}

func uploadedID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &m)
	id, _ := m["image"].(string)
	if rec.Code != http.StatusOK || len(id) != 32 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	return id
}

func imageFiles(t *testing.T, s *Server) []string {
	entries, _ := os.ReadDir(s.imageDir())
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestChannelImageHTTP(t *testing.T) {
	is := newImgServer(t)
	s := is.s
	red, blue := testPNG(t, 64, 64, color.RGBA{255, 0, 0, 255}), testPNG(t, 64, 32, color.RGBA{0, 0, 255, 255})
	d := addDir(t, s, dirCreateSpec{Name: "County 1", Owner: "ems", TxPolicy: txEveryone})
	s.lmrBridges["b"] = &LMRBridge{ID: "b", Username: "gw", OwnerAgencyID: "ems", Agencies: []string{"ems"}, Channel: 100, Enabled: true}
	s.zelloBridges["z"] = &ZelloBridge{ID: "z", Name: "Z", OwnerAgencyID: "fire", AgencyID: "fire", Enabled: true,
		Mappings: []ZelloMapping{{ZelloChannel: "Ops", MeshChannel: 150, AgencyID: "fire"}}}

	// The role table: dispatch may not set; nobody anonymous.
	if r := is.upload(t, "firedispatch", map[string]string{"kind": "logo"}, red); r.Code != http.StatusForbidden {
		t.Fatalf("dispatch upload: %d", r.Code)
	}
	if r := is.upload(t, "", map[string]string{"kind": "logo"}, red); r.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous upload: %d", r.Code)
	}
	// Agency admin: own talkgroups and logo, never another agency's.
	logo := uploadedID(t, is.upload(t, "fireadmin", map[string]string{"kind": "logo", "agency_id": "ems"}, red))
	if s.agencies["fire"].Logo == "" || s.agencies["ems"].Logo != "" {
		t.Fatal("an agency admin's agency_id was honoured")
	}
	tg := uploadedID(t, is.upload(t, "fireadmin", map[string]string{"kind": "talkgroup", "channel": "2"}, blue))
	if r := is.upload(t, "fireadmin", map[string]string{"kind": "talkgroup", "channel": "40"}, blue); r.Code != http.StatusBadRequest {
		t.Fatalf("talkgroup past the count: %d", r.Code)
	}
	// Shared / LMR: only the owner (ems) or the server admin.
	for _, f := range []map[string]string{{"kind": "shared", "id": d.ID}, {"kind": "lmr", "id": "b"}} {
		if r := is.upload(t, "fireadmin", f, red); r.Code != http.StatusForbidden {
			t.Fatalf("%v by another agency: %d", f, r.Code)
		}
	}
	uploadedID(t, is.upload(t, "emsadmin", map[string]string{"kind": "shared", "id": d.ID}, testPNG(t, 30, 60, color.RGBA{90, 90, 0, 255})))
	if r := is.upload(t, "emsadmin", map[string]string{"kind": "zello", "id": "z", "zello_channel": "Ops"}, red); r.Code != http.StatusForbidden {
		t.Fatalf("zello by a non-owner: %d", r.Code)
	}
	uploadedID(t, is.upload(t, "fireadmin", map[string]string{"kind": "zello", "id": "z", "zello_channel": "Ops"}, red))
	uploadedID(t, is.upload(t, "super", map[string]string{"kind": "logo", "agency_id": "ems"}, testPNG(t, 40, 40, color.RGBA{0, 160, 0, 255})))
	if r := is.upload(t, "fireadmin", map[string]string{"kind": "logo"}, []byte("GIF89a")); r.Code != http.StatusBadRequest {
		t.Fatalf("a GIF: %d", r.Code)
	}
	// Body cap.
	if r := is.upload(t, "fireadmin", map[string]string{"kind": "logo"}, bytes.Repeat([]byte{0}, 3<<20)); r.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("3 MB upload: %d", r.Code)
	}

	// Effective images: talkgroup 2 its own, talkgroup 0 the fire logo; the
	// LMR bridge (no own image) the ems logo; the shared channel its own.
	s.mu.RLock()
	a := s.agencies["fire"]
	eff0, eff2 := imageIDHex(s.effTalkgroupImageLocked(a, 0)), imageIDHex(s.effTalkgroupImageLocked(a, 2))
	lmrEff := imageIDHex(s.effLMRImageLocked(s.lmrBridges["b"]))
	emsLogo := imageIDHex(s.agencies["ems"].Logo)
	s.mu.RUnlock()
	if eff0 != logo || eff2 != tg || lmrEff != emsLogo {
		t.Fatalf("resolution: tg0 %s tg2 %s lmr %s (logo %s, ems logo %s)", eff0, eff2, lmrEff, logo, emsLogo)
	}

	// Fetch: the fire console sees its images; ems not the fire talkgroup's.
	r := is.fetch("firedispatch", tg)
	if r.Code != http.StatusOK || r.Header().Get("Content-Type") != "image/png" || r.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(r.Header().Get("Cache-Control"), "immutable") || r.Header().Get("Content-Disposition") != "inline" {
		t.Fatalf("fetch: %d %v", r.Code, r.Header())
	}
	if is.fetch("emsdispatch", tg).Code != http.StatusNotFound {
		t.Fatal("another agency fetched a talkgroup image it does not see")
	}
	for _, bad := range []string{"../../etc/passwd", strings.ToUpper(tg), tg[:31], tg + "0", "zz" + tg[2:]} {
		if r := is.fetch("super", bad); r.Code == http.StatusOK { // 404, or the router's redirect for "../"
			t.Fatalf("bad id %q served", bad)
		}
	}
	// The ems logo reaches fire only once the LMR bridge is shared with it.
	if is.fetch("firedispatch", emsLogo).Code != http.StatusNotFound {
		t.Fatal("fire fetched the ems logo before anything shared")
	}
	s.mu.Lock()
	s.lmrBridges["b"].Agencies = []string{"ems", "fire"}
	s.mu.Unlock()
	s.catalogChanged() // as every save does
	if is.fetch("firedispatch", emsLogo).Code != http.StatusOK {
		t.Fatal("fire could not fetch the logo of a bridge shared with it")
	}
	s.mu.Lock()
	s.lmrBridges["b"].Agencies = []string{"ems"}
	s.mu.Unlock()
	s.catalogChanged()
	if is.fetch("firedispatch", emsLogo).Code != http.StatusNotFound {
		t.Fatal("still fetchable after unshare")
	}
	if is.fetch("super", emsLogo).Code != http.StatusOK {
		t.Fatal("the server admin could not fetch a referenced image")
	}

	// GC: replacing and removing drop the old files.
	before := len(imageFiles(t, s))
	uploadedID(t, is.upload(t, "fireadmin", map[string]string{"kind": "talkgroup", "channel": "2"}, red)) // same as the logo
	if n := len(imageFiles(t, s)); n != before-1 {
		t.Fatalf("replacing an image left %d files, want %d", n, before-1)
	}
	rm := doReq(is.h, "POST", "/api/channel-images/remove", "fireadmin", `{"kind":"talkgroup","channel":2}`)
	if rm.Code != http.StatusOK || s.agencies["fire"].ChannelImages[2] != "" {
		t.Fatalf("remove: %d", rm.Code)
	}
	if n := len(imageFiles(t, s)); n != before-1 {
		t.Fatal("removing a talkgroup image that the logo still uses removed the file")
	}
	// Start-up GC: stray files go, referenced ones stay.
	os.WriteFile(filepath.Join(s.imageDir(), strings.Repeat("ab", 32)), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(s.imageDir(), ".upload-123"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(s.imageDir(), "keep-me.txt"), []byte("x"), 0o600)
	s.gcImages()
	names := strings.Join(imageFiles(t, s), ",")
	if strings.Contains(names, strings.Repeat("ab", 32)) || strings.Contains(names, ".upload-") || !strings.Contains(names, "keep-me.txt") {
		t.Fatalf("gc: %s", names)
	}
	// Directory and file permissions.
	if fi, _ := os.Stat(s.imageDir()); fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Join(s.imageDir(), s.agencies["fire"].Logo)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v", fi.Mode().Perm())
	}
	// Activity log.
	found := false
	for _, e := range s.activityLog.GetRecent(200) {
		found = found || e.Type == "channel_image_set"
	}
	if !found {
		t.Fatal("no activity entry for an image set")
	}
}

func TestChannelImageUploadRateLimit(t *testing.T) {
	is := newImgServer(t)
	img := testPNG(t, 16, 16, color.White)
	limited := false
	for i := 0; i < 15 && !limited; i++ {
		limited = is.upload(t, "fireadmin", map[string]string{"kind": "logo"}, img).Code == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("uploads were never rate limited")
	}
}

func TestAgencyDeleteClearsImages(t *testing.T) {
	is := newImgServer(t)
	s := is.s
	s.agencies["tmp"] = &Agency{ID: "tmp", Name: "TMP"}
	addTestSession(s, "tmpadmin", "tmpchief", "agency_admin", "tmp")
	d := addDir(t, s, dirCreateSpec{Name: "Tmp shared", Owner: "tmp", TxPolicy: txEveryone})
	s.lmrBridges["tb"] = &LMRBridge{ID: "tb", Username: "gw9", OwnerAgencyID: "tmp", Agencies: []string{"tmp"}, Channel: 101, Enabled: true}
	img := testPNG(t, 16, 16, color.RGBA{0, 200, 0, 255})
	uploadedID(t, is.upload(t, "tmpadmin", map[string]string{"kind": "logo"}, img))
	uploadedID(t, is.upload(t, "tmpadmin", map[string]string{"kind": "shared", "id": d.ID}, testPNG(t, 20, 20, color.Black)))
	uploadedID(t, is.upload(t, "tmpadmin", map[string]string{"kind": "lmr", "id": "tb"}, testPNG(t, 24, 24, color.Gray{100})))
	if len(imageFiles(t, s)) != 3 {
		t.Fatalf("files: %v", imageFiles(t, s))
	}
	if r := doReq(is.h, "DELETE", "/api/agencies/tmp", "super", ""); r.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", r.Code, r.Body.String())
	}
	if d.Image != "" || s.lmrBridges["tb"].Image != "" || len(imageFiles(t, s)) != 0 {
		t.Fatalf("after delete: dir %q lmr %q files %v", d.Image, s.lmrBridges["tb"].Image, imageFiles(t, s))
	}
}

// --- phones: table, data, visibility, amplification, catalog, old clients --------------------

func imgPhoneServer(t *testing.T) (*Server, *secSink, *DirChannel, map[string]dirPhone, string, string) {
	t.Helper()
	s, sink, d, ph := dirSetup(t)
	s.config.ChannelImageDir = filepath.Join(t.TempDir(), "img")
	store := func(c color.Color) string {
		data, _, err := processChannelImage(testPNG(t, 32, 32, c))
		if err != nil {
			t.Fatal(err)
		}
		s.images.mu.Lock()
		defer s.images.mu.Unlock()
		h, err := s.storeImageLocked(data)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	logo, dirImg := store(color.RGBA{255, 0, 0, 255}), store(color.RGBA{0, 0, 255, 255})
	s.mu.Lock()
	s.agencies["a1"].Logo = logo
	d.Image = dirImg
	s.catalogChanged()
	s.mu.Unlock()
	for _, p := range ph {
		s.handleHeartbeat(&HeartbeatPacket{Username: p.name, Flags: HeartbeatFlagCatalog | HeartbeatFlagImages}, p.addr)
	}
	sink.reset()
	return s, sink, d, ph, logo, dirImg
}

func tableReq(callsign string, offset uint16, pad int) []byte {
	var b bytes.Buffer
	b.WriteByte(PacketTypeImageTableRequest)
	binary.Write(&b, binary.BigEndian, uint32(9))
	putStr(&b, callsign)
	binary.Write(&b, binary.BigEndian, offset)
	b.Write(make([]byte, pad))
	return b.Bytes()
}

func imageReq(callsign string, id [chImgIDLen]byte, offset uint32, pad int) []byte {
	var b bytes.Buffer
	b.WriteByte(PacketTypeImageRequest)
	binary.Write(&b, binary.BigEndian, uint32(7))
	putStr(&b, callsign)
	b.Write(id[:])
	binary.Write(&b, binary.BigEndian, offset)
	b.Write(make([]byte, pad))
	return b.Bytes()
}

// send parses and dispatches a raw packet as the UDP loop does.
func sendRaw(t *testing.T, s *Server, data []byte, addr *net.UDPAddr) {
	t.Helper()
	typ, pkt, err := ParsePacket(data)
	if err != nil {
		t.Fatal(err)
	}
	switch typ {
	case PacketTypeImageTableRequest:
		s.handleImageTableRequest(pkt.(*ImageTableRequest), addr)
	case PacketTypeImageRequest:
		s.handleImageRequest(pkt.(*ImageRequest), addr)
	}
}

func onlyType(pk [][]byte, typ byte) [][]byte {
	var out [][]byte
	for _, p := range pk {
		if p[0] == typ {
			out = append(out, p)
		}
	}
	return out
}

func TestPhoneImageTableAndFetch(t *testing.T) {
	s, sink, d, ph, logo, dirImg := imgPhoneServer(t)
	alice, bob := ph["alice"], ph["bob"]

	// The table: a1's talkgroups all show the a1 logo.
	sendRaw(t, s, tableReq("alice", 0, 1200), alice.addr)
	tbl := onlyType(sink.take(alice.addr), PacketTypeImageTable)
	if len(tbl) != 1 {
		t.Fatal("no table answer")
	}
	p := tbl[0]
	total := binary.BigEndian.Uint16(p[9:])
	count := binary.BigEndian.Uint16(p[13:])
	if total != 5 || count != 5 || len(p) != chImgTableHeader+5*chImgTableEntry {
		t.Fatalf("table total %d count %d len %d", total, count, len(p))
	}
	if id := imageID(logo); !bytes.Equal(p[chImgTableHeader+4:chImgTableHeader+20], id[:]) {
		t.Fatal("table entry is not the logo id")
	}
	// bob (a2) sees no a1 talkgroup images.
	sendRaw(t, s, tableReq("bob", 0, 1200), bob.addr)
	if p := onlyType(sink.take(bob.addr), PacketTypeImageTable); len(p) != 1 || binary.BigEndian.Uint16(p[0][9:]) != 0 {
		t.Fatal("a2 got a1's talkgroup images")
	}

	// Fetch the logo in chunks (padded requests on a plain link).
	fetchAll := func(addr *net.UDPAddr, who string, h string) ([]byte, byte) {
		var got []byte
		for i := 0; i < 50; i++ {
			sendRaw(t, s, imageReq(who, imageID(h), uint32(len(got)), 1150), addr)
			resp := onlyType(sink.take(addr), PacketTypeImageResponse)
			if len(resp) != 1 {
				t.Fatalf("%s: %d responses", who, len(resp))
			}
			r := resp[0]
			status := r[21]
			if status != chImgStatusOK {
				return nil, status
			}
			tot := int(binary.BigEndian.Uint32(r[23:]))
			n := int(binary.BigEndian.Uint16(r[31:]))
			if len(r) > 1200 || n > chImgChunk {
				t.Fatalf("response %d bytes, chunk %d", len(r), n)
			}
			got = append(got, r[33:33+n]...)
			if len(got) >= tot {
				return got, 0
			}
		}
		t.Fatal("never finished")
		return nil, 0
	}
	want, _ := s.readImage(logo)
	if got, st := fetchAll(alice.addr, "alice", logo); st != 0 || !bytes.Equal(got, want) {
		t.Fatalf("logo fetch: status %d, %d bytes (want %d)", st, len(got), len(want))
	}
	// bob may not fetch the a1 logo; may fetch the shared channel's image.
	if _, st := fetchAll(bob.addr, "bob", logo); st != chImgStatusMissing {
		t.Fatal("bob fetched an image of nothing he sees")
	}
	if _, st := fetchAll(bob.addr, "bob", dirImg); st != 0 {
		t.Fatal("bob could not fetch the image of a shared channel he sees")
	}
	if _, st := fetchAll(ph["eve"].addr, "eve", dirImg); st != chImgStatusMissing {
		t.Fatal("an agency the shared channel does not reach fetched its image")
	}
	// Withdrawal: no longer fetchable.
	s.mu.Lock()
	d.Agencies = []string{"a1"}
	s.saveDirChannelsLocked() // as the unshare API does
	s.mu.Unlock()
	if _, st := fetchAll(bob.addr, "bob", dirImg); st != chImgStatusMissing {
		t.Fatal("image still fetchable after the channel was withdrawn")
	}

	// Plain link, small request: never a bigger answer.
	sink.reset()
	small := imageReq("alice", imageID(logo), 0, 0)
	sendRaw(t, s, small, alice.addr)
	for _, r := range sink.take(alice.addr) {
		if len(r) > len(small) {
			t.Fatalf("answer of %d bytes to a %d-byte plain request", len(r), len(small))
		}
	}
	smallT := tableReq("alice", 0, 0)
	sendRaw(t, s, smallT, alice.addr)
	for _, r := range sink.take(alice.addr) {
		if len(r) > len(smallT) {
			t.Fatalf("table answer of %d bytes to a %d-byte request", len(r), len(smallT))
		}
	}
	// A caller that is not signed in gets nothing.
	stranger := &net.UDPAddr{IP: net.IPv4(10, 9, 9, 9), Port: 9}
	sendRaw(t, s, imageReq("alice", imageID(logo), 0, 1150), stranger)
	if len(sink.take(stranger)) != 0 {
		t.Fatal("an unauthenticated address was answered")
	}
	// Rate limit.
	sink.reset()
	answered := 0
	for i := 0; i < 300; i++ {
		sendRaw(t, s, imageReq("alice", imageID(logo), 0, 1150), alice.addr)
	}
	answered = len(sink.take(alice.addr))
	if answered >= 300 || answered < chImgReqBurst/2 {
		t.Fatalf("rate limit: %d of 300 answered", answered)
	}
}

func TestImagesChangedNotice(t *testing.T) {
	s, sink, _, ph, _, _ := imgPhoneServer(t)
	plain := &net.UDPAddr{IP: net.IPv4(10, 0, 1, 50), Port: 7250}
	addUser(s, "a1", "old", "old-password-123")
	loginWith(t, s, sink, plain, "old", "a1", "old-password-123", 0)
	join(s, plain, "old", 0)
	s.handleHeartbeat(&HeartbeatPacket{Username: "old", Flags: HeartbeatFlagCatalog}, plain)
	s.images.last = time.Time{}
	s.imagesTick() // first look
	sink.reset()
	s.mu.Lock()
	s.agencies["a1"].ChannelImages = map[int]string{1: strings.Repeat("cd", 32)}
	s.mu.Unlock()
	s.images.last = time.Time{}
	s.imagesTick()
	if n := len(onlyType(sink.take(ph["alice"].addr), PacketTypeImagesChanged)); n != 1 {
		t.Fatalf("capable phone got %d IMAGES_CHANGED", n)
	}
	if len(sink.take(plain)) != 0 {
		t.Fatal("a phone without the image capability was sent a notice")
	}
	if len(onlyType(sink.take(ph["bob"].addr), PacketTypeImagesChanged)) != 0 {
		t.Fatal("another agency's phone was told")
	}
}

func TestCatalogImageIDsOnlyForCapable(t *testing.T) {
	s, sink, d, ph, _, dirImg := imgPhoneServer(t)
	_ = d
	bob := ph["bob"]
	get := func() *CatalogResponse {
		s.handleCatalogRequest(&CatalogRequest{RequestID: 3, Callsign: "bob", WireLen: 1200}, bob.addr)
		for _, p := range sink.take(bob.addr) {
			if p[0] == PacketTypeCatalogResponse {
				r, err := ParseCatalogResponse(p)
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
		}
		t.Fatal("no catalog response")
		return nil
	}
	r := get()
	if len(r.Entries) != 1 || r.Entries[0].Flags&catalogFlagImage == 0 || r.Entries[0].Image != imageID(dirImg) {
		t.Fatalf("capable: %+v", r.Entries)
	}
	// Not image-capable: the old entry format, byte for byte.
	s.handleHeartbeat(&HeartbeatPacket{Username: "bob", Flags: HeartbeatFlagCatalog}, bob.addr)
	sink.reset()
	r = get()
	if r.Entries[0].Flags&catalogFlagImage != 0 {
		t.Fatal("image flag for a phone that did not ask")
	}
	e := r.Entries[0]
	e.withImage = false
	var b bytes.Buffer
	e.encode(&b)
	if bytes.Contains(b.Bytes(), func() []byte { id := imageID(dirImg); return id[:] }()) {
		t.Fatal("image id bytes in an old-format entry")
	}
	if catalogMaxEntryImage != 392 || catalogMaxEntry != 376 {
		t.Fatalf("entry sizes %d/%d differ from the doc", catalogMaxEntry, catalogMaxEntryImage)
	}
	_ = hex.EncodeToString
}

// Older apps: an image on everything changes nothing they are sent.
func TestOldClientTranscriptUnchangedWithImages(t *testing.T) {
	want, err := os.ReadFile("testdata/oldclient_v4.11.0.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := oldClientScenario(t, func(s *Server, step int) {
		if step != 0 {
			return
		}
		s.monIndex = map[int]map[string]struct{}{}
		s.config.ChannelImageDir = filepath.Join(t.TempDir(), "img")
		h := strings.Repeat("ef", 32)
		s.agencies["a1"].Logo = h
		s.agencies["a1"].ChannelImages = map[int]string{0: h}
		d := addDir(t, s, dirCreateSpec{Name: "Open County", Owner: "a2", ShareAll: true, TxPolicy: txEveryone})
		d.Image = h
		addDir(t, s, dirCreateSpec{Name: "Second", Owner: "a1", TxPolicy: txEveryone})
		s.imagesTick()
	})
	if got != string(want) {
		t.Fatalf("an older app was sent something different with images set:\n got:\n%s\nwant:\n%s", got, want)
	}
}

// The example bytes in docs/CHANNEL_IMAGES.md are what the code reads and writes.
func TestChannelImagesDocumentExample(t *testing.T) {
	doc, err := os.ReadFile("docs/CHANNEL_IMAGES.md")
	if err != nil {
		t.Fatal(err)
	}
	block := func(label string) []byte {
		i := bytes.Index(doc, []byte("```hex "+label+"\n"))
		if i < 0 {
			t.Fatalf("no hex %s block", label)
		}
		rest := doc[i+len("```hex "+label+"\n"):]
		b, err := hex.DecodeString(strings.Join(strings.Fields(string(rest[:bytes.Index(rest, []byte("```"))])), ""))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	idA, _ := hex.DecodeString("00112233445566778899aabbccddeeff")
	idB, _ := hex.DecodeString("ffeeddccbbaa99887766554433221100")
	hashA, hashB := hex.EncodeToString(idA)+strings.Repeat("0", 32), hex.EncodeToString(idB)+strings.Repeat("0", 32)

	if got, want := tableReq("Engine1", 0, 0), block("table-request"); !bytes.Equal(got, want) {
		t.Fatalf("table request:\n got %x\nwant %x", got, want)
	}
	typ, p, err := ParsePacket(block("table-request"))
	if err != nil || typ != PacketTypeImageTableRequest || p.(*ImageTableRequest).RequestID != 9 || p.(*ImageTableRequest).Callsign != "Engine1" {
		t.Fatalf("table request parse: %v %+v", err, p)
	}
	tbl := buildImageTable(9, 2, []imageTableEntry{{0, hashA}, {100, hashB}}, 0, 1200)
	if want := block("table"); !bytes.Equal(tbl, want) {
		t.Fatalf("table:\n got %x\nwant %x", tbl, want)
	}
	var id [chImgIDLen]byte
	copy(id[:], idA)
	if got, want := imageReq("Engine1", id, 0, 0), block("image-request"); !bytes.Equal(got, want) {
		t.Fatalf("image request:\n got %x\nwant %x", got, want)
	}
	typ, p, err = ParsePacket(append(block("image-request"), make([]byte, 100)...))
	if err != nil || typ != PacketTypeImageRequest || p.(*ImageRequest).ID != id || p.(*ImageRequest).WireLen != len(block("image-request"))+100 {
		t.Fatalf("image request parse: %v", err)
	}
	if got, want := buildImageResponse(7, id, chImgStatusOK, chImgTypePNG, 1500, 0, []byte{0x89, 'P', 'N', 'G'}), block("image-response"); !bytes.Equal(got, want) {
		t.Fatalf("image response:\n got %x\nwant %x", got, want)
	}
	if got := buildImagesChanged(3); !bytes.Equal(got, block("changed")) {
		t.Fatalf("changed: %x", got)
	}
	if PacketTypeImageTableRequest != 0x3B || PacketTypeImageTable != 0x3C || PacketTypeImageRequest != 0x3D ||
		PacketTypeImageResponse != 0x3E || PacketTypeImagesChanged != 0x3F || HeartbeatFlagImages != 0x08 || catalogFlagImage != 0x08 {
		t.Fatal("packet types or flags changed: update docs/CHANNEL_IMAGES.md")
	}
	if chImgRespHeader != 33 || chImgTableHeader != 15 || chImgTableEntry != 20 {
		t.Fatal("header sizes differ from the document")
	}
}
