// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// imgTargets puts an image on all five target kinds, as the server admin.
func imgTargets(t *testing.T, is *imgServer) map[string]string {
	t.Helper()
	s := is.s
	d := addDir(t, s, dirCreateSpec{Name: "County 1", Owner: "ems", TxPolicy: txEveryone})
	s.mu.Lock()
	s.lmrBridges["b"] = &LMRBridge{ID: "b", Username: "gw", OwnerAgencyID: "ems", Agencies: []string{"ems"}, Channel: 100, Enabled: true}
	s.zelloBridges["z"] = &ZelloBridge{ID: "z", Name: "Z", OwnerAgencyID: "fire", AgencyID: "fire", Enabled: false,
		Mappings: []ZelloMapping{{ZelloChannel: "Ops", MeshChannel: 150, AgencyID: "fire"}}}
	s.mu.Unlock()
	if err := s.saveLMRBridges(); err != nil {
		t.Fatal(err)
	}
	if err := s.saveZelloBridges(); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for i, f := range []map[string]string{
		{"kind": "logo", "agency_id": "fire"},
		{"kind": "talkgroup", "agency_id": "fire", "channel": "1"},
		{"kind": "shared", "id": d.ID},
		{"kind": "lmr", "id": "b"},
		{"kind": "zello", "id": "z", "zello_channel": "Ops"},
	} {
		ids[f["kind"]] = uploadedID(t, is.upload(t, "super", f, testPNG(t, 20+i, 20, color.RGBA{uint8(40 * i), 90, 200, 255})))
	}
	return ids
}

// H1: a restart keeps every image (the clean-up ran before the Zello bridges
// were loaded and deleted their images), and serves them.
func TestImagesSurviveRestart(t *testing.T) {
	is := newImgServer(t)
	ids := imgTargets(t, is)
	files := imageFiles(t, is.s)
	if len(files) != 5 {
		t.Fatalf("files before: %v", files)
	}
	t.Chdir(t.TempDir()) // the few stores with fixed relative paths

	restart := func() *imgServer {
		s2 := newWebTestServer(t)
		s2.config = is.s.config
		s2.agencies = map[string]*Agency{}
		s2.loadStores()
		addTestSession(s2, "super", "root", "super_admin", "")
		return &imgServer{s2, s2.webHandler()}
	}
	r := restart()
	if got := imageFiles(t, r.s); len(got) != 5 {
		t.Fatalf("files after restart: %v (before %v)", got, files)
	}
	for kind, id := range ids {
		if c := r.fetch("super", id).Code; c != http.StatusOK {
			t.Fatalf("%s image not served after restart: %d", kind, c)
		}
	}

	// A store that does not load: no clean-up at all.
	os.WriteFile(is.s.config.ZelloBridgesFile, []byte("{not json"), 0o600)
	r = restart()
	if got := imageFiles(t, r.s); len(got) != 5 {
		t.Fatalf("files after a failed load: %v", got)
	}
	// Every store loads but refers to nothing while files exist: kept too.
	for _, p := range []string{is.s.config.ZelloBridgesFile, is.s.config.LMRBridgeFile, is.s.config.DirChannelFile} {
		os.Remove(p)
	}
	os.WriteFile(is.s.config.AgenciesFile, []byte("[]"), 0o600)
	r = restart()
	if got := imageFiles(t, r.s); len(got) != 5 {
		t.Fatalf("files when nothing refers to any: %v", got)
	}
}

// M1: tighter limits, scan count, 16-bit PNG, the queue.
func TestImageDecodeLimits(t *testing.T) {
	if _, _, err := processChannelImage(testPNG(t, 2049, 1, color.White)); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("2049 px: %v", err)
	}
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, 2048, 1954))) // 4.0018 MP
	if _, _, err := processChannelImage(b.Bytes()); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("over 4 MP: %v", err)
	}
	b.Reset()
	png.Encode(&b, image.NewRGBA64(image.Rect(0, 0, 8, 8)))
	if _, _, err := processChannelImage(b.Bytes()); err == nil || !strings.Contains(err.Error(), "16-bit") {
		t.Fatalf("16-bit PNG: %v", err)
	}
	// A JPEG with 21 scans is refused before decoding; a baseline JPEG has 1.
	many := []byte{0xFF, 0xD8}
	for i := 0; i < 21; i++ {
		many = append(many, 0xFF, 0xDA, 0x00, 0x02, 0x12, 0x34)
	}
	many = append(many, 0xFF, 0xD9)
	if _, _, err := processChannelImage(many); err == nil || !strings.Contains(err.Error(), "too many scans") {
		t.Fatalf("21 scans: %v", err)
	}
	if n := jpegScanCount(noiseJPEG(t, 32, 32)); n != 1 {
		t.Fatalf("baseline JPEG scans: %d", n)
	}
	if n := jpegScanCount([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0xFF, 0xFF}); n != -1 {
		t.Fatalf("broken segment length: %d", n)
	}
	// The queue: full is 503-busy; a cancelled wait leaves the queue.
	img := testPNG(t, 16, 16, color.White)
	imageProcessing <- struct{}{} // the decoder is busy
	imageWaiting.Store(chImgMaxWaiting)
	if _, _, err := processChannelImage(img); err != errImageBusy {
		t.Fatalf("full queue: %v", err)
	}
	imageWaiting.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, _, err := processChannelImageCtx(ctx, img); done <- err }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-done; err != context.Canceled || imageWaiting.Load() != 0 {
		t.Fatalf("cancelled wait: %v, waiting %d", err, imageWaiting.Load())
	}
	<-imageProcessing
	if _, _, err := processChannelImage(img); err != nil {
		t.Fatalf("after the queue drained: %v", err)
	}
	// A body that is not a multipart form: 400, not 413.
	is := newImgServer(t)
	// (A form-encoded body never reaches the handler: web_csrf.go refuses it.)
	req := httptest.NewRequest("POST", "/api/channel-images", strings.NewReader("kind=logo"))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.AddCookie(&http.Cookie{Name: "session", Value: "fireadmin"})
	rec := httptest.NewRecorder()
	is.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-multipart: %d", rec.Code)
	}
}

// M2: an owner's admins preview images on their own disabled targets.
func TestOwnerPreviewsDisabledTargets(t *testing.T) {
	is := newImgServer(t)
	s := is.s
	s.mu.Lock()
	s.lmrBridges["off"] = &LMRBridge{ID: "off", Username: "gw", OwnerAgencyID: "fire", Agencies: []string{"fire"}, Channel: 101, Enabled: false}
	s.zelloBridges["zo"] = &ZelloBridge{ID: "zo", Name: "Z", OwnerAgencyID: "fire", AgencyID: "ems", Enabled: true,
		Mappings: []ZelloMapping{{ZelloChannel: "Theirs", MeshChannel: 151, AgencyID: "ems"}}}
	s.mu.Unlock()
	lmr := uploadedID(t, is.upload(t, "fireadmin", map[string]string{"kind": "lmr", "id": "off"}, testPNG(t, 30, 30, color.Black)))
	zel := uploadedID(t, is.upload(t, "fireadmin", map[string]string{"kind": "zello", "id": "zo", "zello_channel": "Theirs"}, testPNG(t, 31, 30, color.Black)))
	for _, id := range []string{lmr, zel} {
		if c := is.fetch("fireadmin", id).Code; c != http.StatusOK {
			t.Fatalf("owner admin preview: %d", c)
		}
	}
	if is.fetch("firedispatch", lmr).Code != http.StatusNotFound {
		t.Fatal("a dispatch account fetched the image of a disabled bridge")
	}
	if is.fetch("emsadmin", lmr).Code != http.StatusNotFound {
		t.Fatal("another agency's admin fetched it")
	}
	// The Zello mapping reaches ems: its consoles see it, by the normal rule.
	if is.fetch("emsdispatch", zel).Code != http.StatusOK {
		t.Fatal("the mapping's agency could not fetch its image")
	}
	// Phones never get the owner preview.
	s.mu.RLock()
	got := s.hashForIDLocked("fire", imageID(s.lmrBridges["off"].Image))
	s.mu.RUnlock()
	if got != "" {
		t.Fatal("the phone rule includes a disabled bridge's image")
	}
}

// L1: live recording events for a burst from before an agency's grant.
func TestLiveRecordingEventsRespectGrant(t *testing.T) {
	s, _, d, _, cons := consoleServer(t)
	s.consoleKeepShared(cons["d2"].key, []string{d.ID})
	s.consoleKeepShared(cons["d1"].key, []string{d.ID})
	consoleTexts(cons["d1"])
	consoleTexts(cons["d2"])
	build := func(row, label string) map[string]interface{} {
		return map[string]interface{}{"type": "recording", "agency": row}
	}
	s.sendDirToConsoles("a1", d.Number, "alice", time.Now().Add(-time.Hour).UnixMilli(), build)
	if len(consoleTexts(cons["d2"])) != 0 {
		t.Fatal("a recording from before the grant reached the newly granted console")
	}
	if len(consoleTexts(cons["d1"])) != 1 {
		t.Fatal("the talker's own agency did not get it")
	}
	s.sendDirToConsoles("a1", d.Number, "alice", time.Now().UnixMilli()+1000, build)
	if len(consoleTexts(cons["d2"])) != 1 {
		t.Fatal("a recording after the grant did not reach the console")
	}
}

// L2: images cleared by an agency delete are saved even when nothing else changed.
func TestAgencyDeleteSavesClearedImages(t *testing.T) {
	is := newImgServer(t)
	s := is.s
	s.agencies["tmp"] = &Agency{ID: "tmp", Name: "TMP"}
	s.lmrBridges["tb"] = &LMRBridge{ID: "tb", Username: "gw9", OwnerAgencyID: "tmp", Agencies: []string{"tmp"}, Channel: 101, Enabled: true}
	uploadedID(t, is.upload(t, "super", map[string]string{"kind": "lmr", "id": "tb"}, testPNG(t, 24, 24, color.White)))
	if r := doReq(is.h, "DELETE", "/api/agencies/tmp", "super", ""); r.Code != http.StatusOK {
		t.Fatalf("delete: %d", r.Code)
	}
	data, _ := os.ReadFile(s.config.LMRBridgeFile)
	var list []*LMRBridge
	json.Unmarshal(data, &list)
	if len(list) != 1 || list[0].Image != "" {
		t.Fatalf("the saved bridge kept its image: %s", data)
	}
}

// L3: deleting a channel removes its image file.
func TestDeletingChannelsRemovesImages(t *testing.T) {
	is := newImgServer(t)
	imgTargets(t, is)
	s := is.s
	var dirID string
	for id := range s.dirChannels {
		dirID = id
	}
	n := len(imageFiles(t, s))
	for _, del := range []string{"/api/dir-channels/" + dirID, "/api/lmr-bridges/b", "/api/zello-bridges/z"} {
		if r := doReq(is.h, "DELETE", del, "super", ""); r.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", del, r.Code, r.Body.String())
		}
		n--
		if got := len(imageFiles(t, s)); got != n {
			t.Fatalf("after %s: %d files, want %d", del, got, n)
		}
	}
}

// L4: a damaged file is not served, and the next upload repairs it.
func TestDamagedImageRepairedByUpload(t *testing.T) {
	is := newImgServer(t)
	img := testPNG(t, 40, 40, color.RGBA{10, 200, 10, 255})
	id := uploadedID(t, is.upload(t, "fireadmin", map[string]string{"kind": "logo"}, img))
	path := filepath.Join(is.s.imageDir(), is.s.agencies["fire"].Logo)
	data, _ := os.ReadFile(path)
	os.WriteFile(path, data[:len(data)/2], 0o600)
	is.s.images.cache.Delete(is.s.agencies["fire"].Logo)
	if is.fetch("fireadmin", id).Code != http.StatusNotFound {
		t.Fatal("a truncated image was served")
	}
	uploadedID(t, is.upload(t, "fireadmin", map[string]string{"kind": "talkgroup", "channel": "0"}, img))
	if r := is.fetch("fireadmin", id); r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), data) {
		t.Fatalf("not repaired: %d", r.Code)
	}
}

// L5: a superseded tab that holds the floor releases it at once.
func TestSupersededConsoleReleasesFloor(t *testing.T) {
	s := newWebTestServer(t)
	s.networkTimeSeries = NewNetworkTimeSeries()
	s.floor = NewFloorController(s)
	s.agencies["fire"].FloorControl = true
	s.floorOn.Store("fire", floorModeBusy)
	srv := httptest.NewServer(s.webHandler())
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/dispatch"
	hdr := http.Header{"Cookie": {"session=firedispatch"}}
	first, _, err := websocket.DefaultDialer.Dial(url, hdr)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	time.Sleep(100 * time.Millisecond)
	first.WriteJSON(map[string]interface{}{"type": "channel", "channel": 0})
	first.WriteJSON(map[string]interface{}{"type": "ptt", "down": true})
	deadline := time.Now().Add(3 * time.Second)
	for !s.floor.HasFloor("fire:0", "desk1") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !s.floor.HasFloor("fire:0", "desk1") {
		t.Fatal("the first tab never got the floor")
	}
	second, _, err := websocket.DefaultDialer.Dial(url, hdr)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	time.Sleep(200 * time.Millisecond)
	if s.floor.HasFloor("fire:0", "desk1") {
		t.Fatal("the superseded tab still holds the floor")
	}
}

// L6: the table version does not start at 1.
func TestImageTableVersionSeeded(t *testing.T) {
	s := &Server{}
	if v := s.imageTableVersion("a", nil); v < uint32(time.Now().Add(-time.Minute).Unix()) {
		t.Fatalf("first version %d", v)
	}
}

// L7: an image change sends no CATALOG_CHANGED to a phone without the image
// flag; one with it is told.
func TestCatalogImageChangeOnlyToImagePhones(t *testing.T) {
	s, sink, d, ph, _, _ := imgPhoneServer(t)
	// bob: catalog only; mon (same agency): catalog + images.
	s.handleHeartbeat(&HeartbeatPacket{Username: "bob", Flags: HeartbeatFlagCatalog}, ph["bob"].addr)
	tick := func() {
		s.catalog.lastNotice = time.Time{}
		s.catalogTick()
	}
	tick() // first look
	sink.reset()
	s.mu.Lock()
	d.Image = strings.Repeat("9a", 32)
	s.mu.Unlock()
	s.catalogChanged()
	tick()
	if n := len(onlyType(sink.take(ph["bob"].addr), PacketTypeCatalogChanged)); n != 0 {
		t.Fatalf("a phone without the image flag got %d CATALOG_CHANGED for an image change", n)
	}
	if n := len(onlyType(sink.take(ph["mon"].addr), PacketTypeCatalogChanged)); n != 1 {
		t.Fatalf("the image phone got %d", n)
	}
	// A real change reaches both.
	s.mu.Lock()
	d.Name = "Renamed"
	s.mu.Unlock()
	s.catalogChanged()
	tick()
	if len(onlyType(sink.take(ph["bob"].addr), PacketTypeCatalogChanged)) != 1 || len(onlyType(sink.take(ph["mon"].addr), PacketTypeCatalogChanged)) != 1 {
		t.Fatal("a rename did not reach both")
	}
	// The response version matches what each was told.
	s.handleCatalogRequest(&CatalogRequest{RequestID: 1, Callsign: "bob", WireLen: 1200}, ph["bob"].addr)
	for _, p := range onlyType(sink.take(ph["bob"].addr), PacketTypeCatalogResponse) {
		r, _ := ParseCatalogResponse(p)
		s.mu.RLock()
		want := s.agencyCatalogLocked("a2").version
		s.mu.RUnlock()
		if r.Version != want {
			t.Fatalf("plain phone version %d, want %d", r.Version, want)
		}
	}
}

// L7: an older app is sent nothing when an image is set or removed.
func TestOldClientTranscriptUnchangedByImageChanges(t *testing.T) {
	want, err := os.ReadFile("testdata/oldclient_v4.11.0.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := oldClientScenario(t, func(s *Server, step int) {
		switch step {
		case 0:
			s.monIndex = map[int]map[string]struct{}{}
			s.config.ChannelImageDir = filepath.Join(t.TempDir(), "img")
		case 1, 2:
			s.mu.Lock()
			if step == 1 {
				s.agencies["a1"].Logo = strings.Repeat("ab", 32)
				s.agencies["a1"].ChannelImages = map[int]string{0: strings.Repeat("cd", 32)}
			} else {
				s.agencies["a1"].Logo, s.agencies["a1"].ChannelImages = "", nil
			}
			s.mu.Unlock()
			s.catalogChanged()
			s.catalog.lastNotice = time.Time{}
			s.catalogTick()
			s.images.last = time.Time{}
			s.imagesTick()
		}
	})
	if got != string(want) {
		t.Fatalf("an older app was sent something on an image change:\n got:\n%s\nwant:\n%s", got, want)
	}
}

// Owner decision: a Zello bridge nobody owns falls back to the mapping's
// primary agency's logo.
func TestZelloOwnerlessFallsBackToPrimaryAgencyLogo(t *testing.T) {
	s := newWebTestServer(t)
	s.agencies["fire"].Logo = strings.Repeat("12", 32)
	b := &ZelloBridge{ID: "z", Mappings: []ZelloMapping{{ZelloChannel: "Ops", MeshChannel: 150, AgencyID: "fire"}}}
	s.mu.RLock()
	got := s.effZelloImageLocked(b, &b.Mappings[0])
	s.mu.RUnlock()
	if got != s.agencies["fire"].Logo {
		t.Fatalf("ownerless bridge: %q", got)
	}
	b.OwnerAgencyID = "ems" // owned: the owner's logo (none) wins
	s.mu.RLock()
	got = s.effZelloImageLocked(b, &b.Mappings[0])
	s.mu.RUnlock()
	if got != "" {
		t.Fatalf("owned bridge without a logo fell back to the mapping agency: %q", got)
	}
}

// L8: effectiveMappings never writes (readers hold s.mu for reading).
func TestEffectiveMappingsDoesNotWrite(t *testing.T) {
	b := &ZelloBridge{ZelloChannel: "Ops", MeshChannel: 150, AgencyID: "fire"}
	if m := b.effectiveMappings(); len(m) != 1 || m[0].AgencyID != "fire" || b.Mappings != nil {
		t.Fatalf("legacy bridge: %+v, stored %+v", m, b.Mappings)
	}
	b = &ZelloBridge{AgencyID: "fire", Mappings: []ZelloMapping{{ZelloChannel: "A", MeshChannel: 151}}}
	if m := b.effectiveMappings(); m[0].AgencyID != "fire" || b.Mappings[0].AgencyID != "" {
		t.Fatal("effectiveMappings wrote the default agency")
	}
	b.normalizeMappings()
	if b.Mappings[0].AgencyID != "fire" || &b.effectiveMappings()[0] != &b.Mappings[0] {
		t.Fatal("a normalized bridge's mappings are not returned in place")
	}
}
