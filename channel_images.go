// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Channel images: a small picture (a shield, an agency logo) per channel.
// The wire format and the HTTP API are specified in docs/CHANNEL_IMAGES.md.
//
//   - What has one: an agency's talkgroups, shared ("directory") channels,
//     LMR bridges, Zello mappings, and one default logo per agency.
//   - The EFFECTIVE image of a channel is resolved here, never by clients:
//     its own image, else the logo of the agency that owns it (for a
//     talkgroup its agency, for a shared channel, LMR bridge or Zello mapping
//     the owner agency), else none.
//   - Uploads are hostile input: only PNG and JPEG (by content), dimensions
//     checked before decoding, always re-encoded to a 96x96 PNG (or a JPEG
//     when that is too big) by this file's own scaler; the uploaded bytes are
//     never stored or served. Files are named by the SHA-256 of what WE wrote
//     (hex only), in their own directory, and removed when nothing refers to
//     them any more.
//   - Who may fetch an image: an account whose agency can see something that
//     has it as its effective image (a super admin: any referenced image).
//     Ids are not treated as secrets.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"
)

// Limits (docs/CHANNEL_IMAGES.md, "Limits").
const (
	chImgUploadMax  = 2 << 20 // request body
	chImgMaxSide    = 2048    // px, either side, checked before decoding
	chImgMaxPixels  = 4_000_000
	chImgMaxScans   = 20 // JPEG scans (SOS); a baseline JPEG has 1, a progressive one about 10
	chImgMaxWaiting = 4  // uploads waiting for the decoder before the next is refused (503)
	chImgSize       = 96 // px: every stored image is 96x96
	chImgMaxStored  = 24 << 10
	chImgJPEGQ      = 80
	chImgTypePNG    = 1
	chImgTypeJPEG   = 2
	chImgIDLen      = 16      // bytes on the wire: the first 16 of the SHA-256
	chImgUploadRate = 1.0 / 6 // per second per account: 10 a minute
	chImgUploadBurs = 10
)

// Packet types (docs/CHANNEL_IMAGES.md).
const (
	PacketTypeImageTableRequest byte = 0x3B // phone -> server
	PacketTypeImageTable        byte = 0x3C // server -> phone
	PacketTypeImageRequest      byte = 0x3D // phone -> server
	PacketTypeImageResponse     byte = 0x3E // server -> phone
	PacketTypeImagesChanged     byte = 0x3F // server -> phone

	// HeartbeatFlagImages: the client shows channel images; only such a
	// client is sent anything of this file, and image ids in catalog
	// entries (catalog.go).
	HeartbeatFlagImages byte = 0x08

	chImgChunk         = 1100 // image bytes per IMAGE_RESPONSE at most
	chImgRespHeader    = 1 + 4 + chImgIDLen + 1 + 1 + 4 + 4 + 2
	chImgTableHeader   = 1 + 4 + 4 + 2 + 2 + 2
	chImgTableEntry    = 4 + chImgIDLen
	chImgStatusOK      = 0
	chImgStatusMissing = 1 // not found, or not an image this client may see
	chImgStatusOffset  = 2 // offset at or past the end
	chImgNoticeGap     = 5 * time.Second
	chImgReqRate       = 50.0 // image requests per second per account (chunks)
	chImgReqBurst      = 100
)

var hexHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
var hexID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// imageID is the wire id of a stored image (its hash, hex): the first 16 bytes.
func imageID(hash string) (id [chImgIDLen]byte) {
	if len(hash) >= 2*chImgIDLen {
		hex.Decode(id[:], []byte(hash[:2*chImgIDLen]))
	}
	return
}

func imageIDHex(hash string) string {
	if len(hash) < 2*chImgIDLen {
		return ""
	}
	return hash[:2*chImgIDLen]
}

// --- the upload pipeline -----------------------------------------------------------

var (
	errImageType = errors.New("only PNG and JPEG images are accepted")
	errImageBusy = errors.New("the server is busy with other images, try again in a moment")
)

// imageProcessing allows one decode at a time. The worst case at the limits
// (4 megapixels) is about 40 MB: the decoded image (up to 16 MB for an 8-bit
// RGBA PNG, about 6 MB for a JPEG), the premultiplied RGBA copy the scaler
// reads (16 MB), and its float row buffer (2048 rows x 96 x 4 x 8 bytes, 6 MB).
// At most chImgMaxWaiting uploads wait for it; a cancelled request leaves
// the queue.
var (
	imageProcessing = make(chan struct{}, 1)
	imageWaiting    atomic.Int32
)

// processChannelImage is processChannelImageCtx without a request.
func processChannelImage(data []byte) ([]byte, byte, error) {
	return processChannelImageCtx(context.Background(), data)
}

// jpegScanCount counts the scans (SOS markers) of a JPEG by walking its
// markers, without decoding. -1 when the structure is broken.
func jpegScanCount(data []byte) int {
	scans := 0
	i := 2 // after SOI
	for i+4 <= len(data) {
		if data[i] != 0xFF {
			return -1
		}
		m := data[i+1]
		switch {
		case m == 0xFF: // fill byte
			i++
			continue
		case m == 0xD9: // EOI
			return scans
		case m >= 0xD0 && m <= 0xD7, m == 0x01: // no length
			i += 2
			continue
		}
		n := int(data[i+2])<<8 | int(data[i+3])
		if n < 2 || i+2+n > len(data) {
			return -1
		}
		i += 2 + n
		if m != 0xDA {
			continue
		}
		scans++
		if scans > chImgMaxScans {
			return scans
		}
		// Entropy-coded data up to the next marker that is not a stuffed
		// zero or a restart marker.
		for i+1 < len(data) {
			if data[i] == 0xFF && data[i+1] != 0x00 && !(data[i+1] >= 0xD0 && data[i+1] <= 0xD7) {
				break
			}
			i++
		}
	}
	return scans
}

// processChannelImageCtx turns an upload into what is stored: a 96x96 PNG,
// the picture fitted inside, centred on transparent, or (when that PNG is
// over chImgMaxStored) a JPEG on a neutral grey background. Nothing of the
// upload but its pixels survives. Returns the bytes and their type.
func processChannelImageCtx(ctx context.Context, data []byte) ([]byte, byte, error) {
	var decodeConfig func(io.Reader) (image.Config, error)
	var decode func(io.Reader) (image.Image, error)
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		decodeConfig, decode = png.DecodeConfig, png.Decode
		// IHDR is the first chunk: bit depth at byte 24. 16 bits per
		// channel doubles the decode for no visible gain at 96 px.
		if len(data) > 24 && data[24] == 16 {
			return nil, 0, errors.New("16-bit PNG images are not accepted: save it as 8-bit")
		}
	case bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}):
		decodeConfig, decode = jpeg.DecodeConfig, jpeg.Decode
		// Progressive JPEGs (common for logos saved from web pages) are
		// accepted, with a bounded number of scans: each scan is a pass over
		// the whole image.
		if n := jpegScanCount(data); n < 0 {
			return nil, 0, errors.New("the image could not be read")
		} else if n > chImgMaxScans {
			return nil, 0, fmt.Errorf("the JPEG has too many scans (at most %d): save it as a baseline JPEG or PNG", chImgMaxScans)
		}
	default:
		return nil, 0, errImageType
	}
	cfg, err := decodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, 0, errors.New("the image could not be read")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > chImgMaxSide || cfg.Height > chImgMaxSide ||
		int64(cfg.Width)*int64(cfg.Height) > chImgMaxPixels {
		return nil, 0, fmt.Errorf("the image is too large (at most %d x %d pixels, %d megapixels)", chImgMaxSide, chImgMaxSide, chImgMaxPixels/1_000_000)
	}
	if imageWaiting.Add(1) > chImgMaxWaiting {
		imageWaiting.Add(-1)
		return nil, 0, errImageBusy
	}
	select {
	case imageProcessing <- struct{}{}:
		imageWaiting.Add(-1)
	case <-ctx.Done():
		imageWaiting.Add(-1)
		return nil, 0, ctx.Err()
	}
	defer func() { <-imageProcessing }()
	src, err := decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, errors.New("the image could not be read")
	}
	b := src.Bounds()
	if b.Dx() != cfg.Width || b.Dy() != cfg.Height {
		return nil, 0, errors.New("the image could not be read")
	}
	canvas := fitImage(src, chImgSize)
	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&out, canvas); err != nil {
		return nil, 0, err
	}
	if out.Len() <= chImgMaxStored {
		return out.Bytes(), chImgTypePNG, nil
	}
	// Too detailed for a small PNG (a photo): a JPEG on neutral grey.
	flat := image.NewRGBA(canvas.Bounds())
	draw.Draw(flat, flat.Bounds(), &image.Uniform{color.RGBA{128, 128, 128, 255}}, image.Point{}, draw.Src)
	draw.Draw(flat, flat.Bounds(), canvas, image.Point{}, draw.Over)
	out.Reset()
	if err := jpeg.Encode(&out, flat, &jpeg.Options{Quality: chImgJPEGQ}); err != nil {
		return nil, 0, err
	}
	if out.Len() > chImgMaxStored {
		return nil, 0, errors.New("the image could not be made small enough")
	}
	return out.Bytes(), chImgTypeJPEG, nil
}

// fitImage scales src to fit size x size (aspect kept) by area averaging and
// centres it on a transparent size x size canvas.
func fitImage(src image.Image, size int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	tw, th := size, size
	if w >= h {
		th = int(float64(h)*float64(size)/float64(w) + 0.5)
	} else {
		tw = int(float64(w)*float64(size)/float64(h) + 0.5)
	}
	if tw < 1 {
		tw = 1
	}
	if th < 1 {
		th = 1
	}
	// Premultiplied pixels, so transparent edges do not darken.
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	scaled := areaScale(rgba, tw, th)
	canvas := image.NewRGBA(image.Rect(0, 0, size, size))
	off := image.Pt((size-tw)/2, (size-th)/2)
	draw.Draw(canvas, scaled.Bounds().Add(off), scaled, image.Point{}, draw.Src)
	return canvas
}

// axisWeights: for each destination index, the source indices it covers and
// how much of each (area averaging; also correct when enlarging).
type axisSpan struct {
	first int
	w     []float64
}

func axisWeights(srcN, dstN int) []axisSpan {
	out := make([]axisSpan, dstN)
	scale := float64(srcN) / float64(dstN)
	for d := 0; d < dstN; d++ {
		lo, hi := float64(d)*scale, float64(d+1)*scale
		first := int(lo)
		var ws []float64
		for s := first; float64(s) < hi && s < srcN; s++ {
			a, z := float64(s), float64(s+1)
			if a < lo {
				a = lo
			}
			if z > hi {
				z = hi
			}
			ws = append(ws, (z-a)/scale)
		}
		out[d] = axisSpan{first, ws}
	}
	return out
}

func areaScale(src *image.RGBA, tw, th int) *image.RGBA {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	xs, ys := axisWeights(w, tw), axisWeights(h, th)
	// Horizontal pass into float rows, then vertical.
	tmp := make([]float64, h*tw*4)
	for y := 0; y < h; y++ {
		row := src.Pix[y*src.Stride:]
		for x, sp := range xs {
			var acc [4]float64
			for i, wt := range sp.w {
				p := (sp.first + i) * 4
				acc[0] += float64(row[p]) * wt
				acc[1] += float64(row[p+1]) * wt
				acc[2] += float64(row[p+2]) * wt
				acc[3] += float64(row[p+3]) * wt
			}
			o := (y*tw + x) * 4
			copy(tmp[o:o+4], acc[:])
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	for y, sp := range ys {
		for x := 0; x < tw; x++ {
			var acc [4]float64
			for i, wt := range sp.w {
				o := ((sp.first+i)*tw + x) * 4
				acc[0] += tmp[o] * wt
				acc[1] += tmp[o+1] * wt
				acc[2] += tmp[o+2] * wt
				acc[3] += tmp[o+3] * wt
			}
			p := y*dst.Stride + x*4
			for c := 0; c < 4; c++ {
				v := acc[c] + 0.5
				if v > 255 {
					v = 255
				}
				dst.Pix[p+c] = uint8(v)
			}
			// Premultiplied: no colour above its alpha after rounding.
			for c := 0; c < 3; c++ {
				if dst.Pix[p+c] > dst.Pix[p+3] {
					dst.Pix[p+c] = dst.Pix[p+3]
				}
			}
		}
	}
	return dst
}

// imageTypeOf: the type of stored bytes (they are ours, so the magic is enough).
func imageTypeOf(data []byte) byte {
	if bytes.HasPrefix(data, []byte("\x89PNG")) {
		return chImgTypePNG
	}
	if bytes.HasPrefix(data, []byte{0xFF, 0xD8}) {
		return chImgTypeJPEG
	}
	return 0
}

// --- storage ---------------------------------------------------------------------------

type imageStore struct {
	mu    sync.Mutex // serialises write+reference and garbage collection
	cache sync.Map   // hash -> []byte (small files; bounded by what is referenced)
	limit map[string]*tokenBucket
	lmu   sync.Mutex
	// phones: per-agency table version (images table, 0x3C/0x3F)
	vmu    sync.Mutex
	tables map[string]*imageTableState
	seed   uint32 // first table version of this run (imageTableVersion)
	last   time.Time
	// visible: per agency ("" = super admin), the wire id -> hash of every
	// image it may fetch, built once per catalog generation (every change
	// to what an agency sees bumps it: catalogChanged).
	visMu  sync.Mutex
	visGen uint64
	vis    map[string]map[[chImgIDLen]byte]string
	// loadFailed: stores that refer to images and did not load at start;
	// the start-up clean-up is skipped then (startupGCImages).
	loadFailed []string
}

// noteLoadFailure records that a store referring to channel images (agencies,
// shared channels, LMR or Zello bridges) could not be read or parsed.
func (s *Server) noteLoadFailure(what string) {
	s.images.lmu.Lock()
	s.images.loadFailed = append(s.images.loadFailed, what)
	s.images.lmu.Unlock()
}

// startupGCImages is the clean-up at start, run after every store is loaded.
// It never runs when a store failed to load (its references are unknown), and
// never deletes every file when nothing refers to any image (an empty or
// missing store is more likely than a server where every image went).
func (s *Server) startupGCImages() {
	s.images.lmu.Lock()
	failed := append([]string(nil), s.images.loadFailed...)
	s.images.lmu.Unlock()
	if len(failed) > 0 {
		log.Printf("Channel images: start-up clean-up skipped: %s did not load", strings.Join(failed, ", "))
		return
	}
	s.images.mu.Lock()
	defer s.images.mu.Unlock()
	s.mu.RLock()
	none := len(s.imageRefsLocked()) == 0
	s.mu.RUnlock()
	if none {
		if entries, err := os.ReadDir(s.imageDir()); err == nil {
			for _, e := range entries {
				if hexHash.MatchString(e.Name()) {
					log.Printf("Channel images: start-up clean-up skipped: image files exist but nothing refers to any")
					return
				}
			}
		}
	}
	s.gcImagesLocked()
}

type imageTableState struct {
	hash     uint64
	version  uint32
	notified uint32
}

func (s *Server) imageDir() string {
	if s.config != nil && s.config.ChannelImageDir != "" {
		return s.config.ChannelImageDir
	}
	return "channel_images"
}

// imagePath: the file of a stored image. Only a 64-hex name ever reaches the
// file system, so no path can leave the directory.
func (s *Server) imagePath(hash string) (string, bool) {
	if !hexHash.MatchString(hash) {
		return "", false
	}
	return filepath.Join(s.imageDir(), hash), true
}

// storeImage writes processed bytes under their hash (0600, directory 0700)
// and returns the hash. Caller holds s.images.mu.
func (s *Server) storeImageLocked(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	path, _ := s.imagePath(hash)
	if err := os.MkdirAll(s.imageDir(), 0o700); err != nil {
		return "", err
	}
	if old, err := os.ReadFile(path); err == nil && len(old) == len(data) && sha256.Sum256(old) == sum {
		return hash, nil // the same picture is already stored, intact
	}
	// Missing, or damaged (truncated, overwritten): written again.
	s.images.cache.Delete(hash)
	tmp, err := os.CreateTemp(s.imageDir(), ".upload-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err == nil {
		err = tmp.Chmod(0o600)
	}
	if err == nil {
		err = tmp.Sync() // the bytes are on disk before the name points at them
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		os.Remove(name)
		return "", err
	}
	if d, err := os.Open(s.imageDir()); err == nil {
		d.Sync() // and the rename itself survives a power cut
		d.Close()
	}
	return hash, nil
}

// readImage returns a stored image's bytes.
func (s *Server) readImage(hash string) ([]byte, bool) {
	if v, ok := s.images.cache.Load(hash); ok {
		return v.([]byte), true
	}
	path, ok := s.imagePath(hash)
	if !ok {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 || len(data) > chImgMaxStored {
		return nil, false
	}
	// Served only when the file is what its name says: a damaged file is
	// "not available" until the next upload of the picture rewrites it.
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != hash {
		log.Printf("Channel images: %s is damaged; not served until uploaded again", hash[:16])
		return nil, false
	}
	s.images.cache.Store(hash, data)
	return data, true
}

// imageRefsLocked: every stored image something refers to. Caller holds s.mu.
func (s *Server) imageRefsLocked() map[string]bool {
	refs := map[string]bool{}
	add := func(h string) {
		if h != "" {
			refs[h] = true
		}
	}
	for _, a := range s.agencies {
		add(a.Logo)
		for _, h := range a.ChannelImages {
			add(h)
		}
	}
	for _, d := range s.dirChannels {
		add(d.Image)
	}
	for _, b := range s.lmrBridges {
		add(b.Image)
	}
	for _, b := range s.zelloBridges {
		for _, m := range b.Mappings {
			add(m.Image)
		}
	}
	return refs
}

// gcImages removes stored images nothing refers to (and leftover partial
// uploads). Run after every change and at start.
func (s *Server) gcImages() {
	s.images.mu.Lock()
	defer s.images.mu.Unlock()
	s.gcImagesLocked()
}

func (s *Server) gcImagesLocked() {
	s.mu.RLock()
	refs := s.imageRefsLocked()
	s.mu.RUnlock()
	entries, err := os.ReadDir(s.imageDir())
	if err != nil {
		return
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		if strings.HasPrefix(name, ".upload-") || (hexHash.MatchString(name) && !refs[name]) {
			if os.Remove(filepath.Join(s.imageDir(), name)) == nil {
				removed++
			}
			s.images.cache.Delete(name)
		}
	}
	if removed > 0 {
		log.Printf("Channel images: removed %d unused file(s)", removed)
	}
}

// --- effective images and who may see them -----------------------------------------

func (s *Server) agencyLogoLocked(id string) string {
	if a := s.agencies[id]; a != nil {
		return a.Logo
	}
	return ""
}

func (s *Server) effTalkgroupImageLocked(a *Agency, ch int) string {
	if h := a.ChannelImages[ch]; h != "" {
		return h
	}
	return a.Logo
}

func (s *Server) effDirImageLocked(d *DirChannel) string {
	if d.Image != "" {
		return d.Image
	}
	return s.agencyLogoLocked(d.OwnerAgencyID)
}

func (s *Server) effLMRImageLocked(b *LMRBridge) string {
	if b.Image != "" {
		return b.Image
	}
	return s.agencyLogoLocked(b.ownerAgency())
}

func (s *Server) effZelloImageLocked(b *ZelloBridge, m *ZelloMapping) string {
	if m.Image != "" {
		return m.Image
	}
	if b.OwnerAgencyID != "" {
		return s.agencyLogoLocked(b.OwnerAgencyID)
	}
	return s.agencyLogoLocked(m.AgencyID) // a bridge nobody owns: the mapping's primary agency
}

// imageTableEntry is one channel and its effective image, for phones.
type imageTableEntry struct {
	channel int
	hash    string
}

// imageTableLocked: the effective image of every channel of the agency that
// has one, other than shared channels (the catalog carries those): its
// talkgroups, the LMR bridges and the Zello mappings that reach it. Sorted
// by channel. Caller holds s.mu.
func (s *Server) imageTableLocked(agency string) []imageTableEntry {
	a := s.agencies[agency]
	if a == nil {
		return nil
	}
	var out []imageTableEntry
	seen := map[int]bool{}
	add := func(ch int, h string) {
		if h != "" && !seen[ch] {
			seen[ch] = true
			out = append(out, imageTableEntry{ch, h})
		}
	}
	for ch := 0; ch < a.talkgroupCount(); ch++ {
		add(ch, s.effTalkgroupImageLocked(a, ch))
	}
	for _, b := range s.lmrBridges {
		if b.Enabled && b.servesAgency(agency) {
			add(b.Channel, s.effLMRImageLocked(b))
		}
	}
	for _, b := range s.zelloBridges {
		if !b.Enabled {
			continue
		}
		maps := b.effectiveMappings()
		for i := range maps {
			if maps[i].servesAgency(agency) {
				add(maps[i].MeshChannel, s.effZelloImageLocked(b, &maps[i]))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].channel < out[j].channel })
	return out
}

// visibleImagesLocked: every image agency may fetch ("" = a super admin:
// any referenced image), as wire id -> hash, in one pass: its table (its
// talkgroups, the LMR bridges and Zello mappings that reach it) and the
// enabled shared channels that reach it. Caller holds s.mu.
func (s *Server) visibleImagesLocked(agency string) map[[chImgIDLen]byte]string {
	set := map[[chImgIDLen]byte]string{}
	if agency == "" {
		for h := range s.imageRefsLocked() {
			set[imageID(h)] = h
		}
		return set
	}
	for _, e := range s.imageTableLocked(agency) {
		set[imageID(e.hash)] = e.hash
	}
	for _, d := range s.dirChannels {
		if d.Enabled && d.servesAgency(agency) {
			if h := s.effDirImageLocked(d); h != "" {
				set[imageID(h)] = h
			}
		}
	}
	return set
}

// editableImagesLocked: the images on targets an agency's admins may edit
// (imageSlotLocked's ownership rules), enabled or not: its logo and
// talkgroups, the shared channels, LMR bridges and Zello bridges it owns. A
// dashboard admin may preview these even where no phone sees them yet.
func (s *Server) editableImagesLocked(agency string) map[[chImgIDLen]byte]string {
	set := map[[chImgIDLen]byte]string{}
	add := func(h string) {
		if h != "" {
			set[imageID(h)] = h
		}
	}
	if a := s.agencies[agency]; a != nil {
		add(a.Logo)
		for _, h := range a.ChannelImages {
			add(h)
		}
	}
	for _, d := range s.dirChannels {
		if d.OwnerAgencyID == agency {
			add(d.Image)
		}
	}
	for _, b := range s.lmrBridges {
		if b.ownedBy(agency) {
			add(b.Image)
		}
	}
	for _, b := range s.zelloBridges {
		if b.ownedBy(agency) {
			for _, m := range b.Mappings {
				add(m.Image)
			}
		}
	}
	return set
}

// hashForIDLocked: the stored hash a wire id stands for, among what agency
// may see ("" = super admin). Caller holds s.mu (read is enough).
func (s *Server) hashForIDLocked(agency string, id [chImgIDLen]byte) string {
	return s.cachedImageSetLocked(agency, false)[id]
}

// editableHashForIDLocked: hashForIDLocked for a dashboard admin, who may
// also preview images on targets it may edit (editableImagesLocked).
func (s *Server) editableHashForIDLocked(agency string, id [chImgIDLen]byte) string {
	if h := s.cachedImageSetLocked(agency, false)[id]; h != "" {
		return h
	}
	return s.cachedImageSetLocked(agency, true)[id]
}

// cachedImageSetLocked returns an agency's visible (or editable) set, built
// lazily, in one pass, once per catalog generation (every change to what an
// agency sees passes catalogChanged). Caller holds s.mu (read is enough).
func (s *Server) cachedImageSetLocked(agency string, editable bool) map[[chImgIDLen]byte]string {
	key := "v:" + agency
	if editable {
		key = "e:" + agency
	}
	s.catalog.mu.Lock()
	gen := s.catalog.gen
	s.catalog.mu.Unlock()
	st := &s.images
	st.visMu.Lock()
	defer st.visMu.Unlock()
	if st.vis == nil || st.visGen != gen {
		st.vis, st.visGen = map[string]map[[chImgIDLen]byte]string{}, gen
	}
	set := st.vis[key]
	if set == nil {
		if editable {
			set = s.editableImagesLocked(agency)
		} else {
			set = s.visibleImagesLocked(agency)
		}
		if len(st.vis) > 4096 {
			st.vis = map[string]map[[chImgIDLen]byte]string{} // bounded: rebuilt on demand
		}
		st.vis[key] = set
	}
	return set
}

// --- HTTP: set, remove, serve -----------------------------------------------------------

// imageTarget names what an image is set on.
type imageTarget struct {
	Kind         string `json:"kind"` // talkgroup | logo | shared | lmr | zello
	AgencyID     string `json:"agency_id"`
	Channel      int    `json:"channel"` // talkgroup, 0-based
	ID           string `json:"id"`      // shared channel / LMR bridge / Zello bridge id
	ZelloChannel string `json:"zello_channel"`
}

// imageSlotLocked returns a pointer to where the target's image is stored,
// after checking that the caller may change it (exactly who may edit that
// channel today), and a name for the activity log. Caller holds s.mu for
// writing.
func (s *Server) imageSlotLocked(t imageTarget, mine string, isSuper bool) (slot func(string), cur string, what, agency string, code int, msg string) {
	switch t.Kind {
	case "talkgroup", "logo":
		agency = mine
		if isSuper && t.AgencyID != "" {
			agency = t.AgencyID
		}
		a := s.agencies[agency]
		if a == nil || agency == "" {
			return nil, "", "", "", http.StatusNotFound, "agency not found"
		}
		if t.Kind == "logo" {
			return func(h string) { a.Logo = h }, a.Logo, "agency logo", agency, 0, ""
		}
		if t.Channel < 0 || t.Channel >= a.talkgroupCount() {
			return nil, "", "", "", http.StatusBadRequest, "no such channel"
		}
		ch := t.Channel
		return func(h string) {
			m := make(map[int]string, len(a.ChannelImages)+1) // a new map, as for names
			for k, v := range a.ChannelImages {
				m[k] = v
			}
			if h == "" {
				delete(m, ch)
			} else {
				m[ch] = h
			}
			a.ChannelImages = m
		}, a.ChannelImages[ch], "channel " + strconv.Itoa(ch+1), agency, 0, ""
	case "shared":
		d, code, msg := s.dirForCallerLocked(t.ID, mine, isSuper)
		if d == nil {
			return nil, "", "", "", code, msg
		}
		return func(h string) { d.Image = h }, d.Image, "shared channel " + d.Name, d.OwnerAgencyID, 0, ""
	case "lmr":
		b := s.lmrBridges[t.ID]
		if b == nil {
			return nil, "", "", "", http.StatusNotFound, "bridge not found"
		}
		if !isSuper && !b.ownedBy(mine) {
			return nil, "", "", "", http.StatusForbidden, "only the owning agency can change this bridge"
		}
		return func(h string) { b.Image = h }, b.Image, "LMR bridge " + b.displayName(), b.ownerAgency(), 0, ""
	case "zello":
		b := s.zelloBridges[t.ID]
		if b == nil {
			return nil, "", "", "", http.StatusNotFound, "bridge not found"
		}
		if !isSuper && !b.ownedBy(mine) {
			return nil, "", "", "", http.StatusForbidden, "only the owning agency can change this bridge"
		}
		maps := b.normalizeMappings() // written below (write lock held)
		for i := range maps {
			if maps[i].ZelloChannel == t.ZelloChannel {
				m := &b.Mappings[i]
				return func(h string) { m.Image = h }, m.Image, "Zello channel " + m.ZelloChannel, b.OwnerAgencyID, 0, ""
			}
		}
		return nil, "", "", "", http.StatusNotFound, "that Zello channel is not mapped on this bridge"
	}
	return nil, "", "", "", http.StatusBadRequest, "unknown kind"
}

// saveForImageKind persists what an image change touched.
func (s *Server) saveForImageKind(kind string) error {
	switch kind {
	case "talkgroup", "logo":
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.saveAgencies()
	case "shared":
		return s.saveDirChannels()
	case "lmr":
		return s.saveLMRBridges()
	case "zello":
		return s.saveZelloBridges()
	}
	return nil
}

// imageUploadAllow: uploads per account (10 a minute).
func (s *Server) imageUploadAllow(key string) bool {
	st := &s.images
	st.lmu.Lock()
	defer st.lmu.Unlock()
	if st.limit == nil {
		st.limit = map[string]*tokenBucket{}
	}
	k := "up:" + key
	b := st.limit[k]
	if b == nil {
		if len(st.limit) >= catalogLimiterSize {
			evictOldestBuckets(st.limit, catalogLimiterSize/10)
		}
		b = &tokenBucket{}
		st.limit[k] = b
	}
	return b.take(time.Now().UnixNano(), chImgUploadRate, chImgUploadBurs)
}

// imageRequestAllow: phone image and table requests per account.
func (s *Server) imageRequestAllow(key string) bool {
	st := &s.images
	st.lmu.Lock()
	defer st.lmu.Unlock()
	if st.limit == nil {
		st.limit = map[string]*tokenBucket{}
	}
	k := "rq:" + key
	b := st.limit[k]
	if b == nil {
		if len(st.limit) >= catalogLimiterSize {
			evictOldestBuckets(st.limit, catalogLimiterSize/10)
		}
		b = &tokenBucket{}
		st.limit[k] = b
	}
	return b.take(time.Now().UnixNano(), chImgReqRate, chImgReqBurst)
}

// handleSetChannelImage: POST /api/channel-images, multipart form: kind,
// agency_id, channel, id, zello_channel, and the file "image".
func (s *Server) handleSetChannelImage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !s.imageUploadAllow(session.adminKey + "|" + userKey(session.AgencyID, session.Username)) {
		writeJSONError(w, http.StatusTooManyRequests, "too many uploads, try again in a minute")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, chImgUploadMax)
	if err := r.ParseMultipartForm(chImgUploadMax); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "the upload must be at most 2 MB")
		} else {
			writeJSONError(w, http.StatusBadRequest, "the upload must be a multipart form with the image")
		}
		return
	}
	defer r.MultipartForm.RemoveAll()
	f, _, err := r.FormFile("image")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "no image in the upload")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(f, chImgUploadMax+1))
	f.Close()
	if err != nil || len(raw) > chImgUploadMax {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "the image must be at most 2 MB")
		return
	}
	ch, _ := strconv.Atoi(r.FormValue("channel"))
	t := imageTarget{Kind: r.FormValue("kind"), AgencyID: r.FormValue("agency_id"), Channel: ch,
		ID: r.FormValue("id"), ZelloChannel: r.FormValue("zello_channel")}
	mine, isSuper := session.AgencyID, session.Role == "super_admin"

	// Check the caller may change the target before doing any image work.
	s.mu.Lock()
	_, _, _, _, code, msg := s.imageSlotLocked(t, mine, isSuper)
	s.mu.Unlock()
	if code != 0 {
		writeJSONError(w, code, msg)
		return
	}
	data, typ, err := processChannelImageCtx(r.Context(), raw)
	switch {
	case errors.Is(err, errImageBusy):
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	case r.Context().Err() != nil:
		return // the caller went away
	case err != nil:
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.images.mu.Lock()
	hash, err := s.storeImageLocked(data)
	if err != nil {
		s.images.mu.Unlock()
		log.Printf("Channel images: store failed: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "the image could not be stored")
		return
	}
	s.mu.Lock()
	slot, _, what, agency, code, msg := s.imageSlotLocked(t, mine, isSuper) // again: it may have changed
	if code == 0 {
		slot(hash)
	}
	s.mu.Unlock()
	s.gcImagesLocked() // the new file is referenced now (or removed if the target went)
	s.images.mu.Unlock()
	if code != 0 {
		writeJSONError(w, code, msg)
		return
	}
	s.imageChanged(t.Kind)
	s.addActivity("channel_image_set", session.Username, "Image set on "+what, agency)
	log.Printf("Channel images: %q set the image of %s [%s]", session.Username, what, agency)
	json.NewEncoder(w).Encode(map[string]interface{}{"image": imageIDHex(hash), "type": typ, "bytes": len(data)})
}

// handleRemoveChannelImage: POST /api/channel-images/remove, JSON target.
func (s *Server) handleRemoveChannelImage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var t imageTarget
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&t); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	s.images.mu.Lock()
	s.mu.Lock()
	slot, cur, what, agency, code, msg := s.imageSlotLocked(t, session.AgencyID, session.Role == "super_admin")
	if code == 0 {
		slot("")
	}
	s.mu.Unlock()
	if code == 0 && cur != "" {
		s.gcImagesLocked()
	}
	s.images.mu.Unlock()
	if code != 0 {
		writeJSONError(w, code, msg)
		return
	}
	if cur != "" {
		s.imageChanged(t.Kind)
		s.addActivity("channel_image_removed", session.Username, "Image removed from "+what, agency)
		log.Printf("Channel images: %q removed the image of %s [%s]", session.Username, what, agency)
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// imageChanged saves what changed and tells phones: catalogs carry image ids
// (catalog.go), the images table is re-checked by the tick.
func (s *Server) imageChanged(kind string) {
	if err := s.saveForImageKind(kind); err != nil {
		log.Printf("Channel images: save failed: %v", err)
	}
	s.catalogChanged()
}

// handleChannelImage: GET /api/channel-image/{id}: the image, to an account
// whose agency may see it (super admin: any referenced image).
func (s *Server) handleChannelImage(w http.ResponseWriter, r *http.Request) {
	session := s.getSession(r)
	idHex := mux.Vars(r)["id"]
	if session == nil || !hexID.MatchString(idHex) {
		http.NotFound(w, r)
		return
	}
	var id [chImgIDLen]byte
	hex.Decode(id[:], []byte(idHex))
	scope := session.AgencyID
	if session.Role == "super_admin" {
		scope = ""
	}
	s.mu.RLock()
	var hash string
	if session.Role == "agency_admin" {
		hash = s.editableHashForIDLocked(scope, id) // its own targets, even disabled ones
	} else {
		hash = s.hashForIDLocked(scope, id)
	}
	s.mu.RUnlock()
	data, ok := s.readImage(hash)
	if hash == "" || !ok {
		http.NotFound(w, r)
		return
	}
	ct := "image/png"
	if imageTypeOf(data) == chImgTypeJPEG {
		ct = "image/jpeg"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	h.Set("Content-Disposition", "inline")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

// --- phones: the images table, image data, change notices -------------------------------

// ImageTableRequest is a 0x3B.
type ImageTableRequest struct {
	RequestID uint32
	Callsign  string
	Offset    uint16
	WireLen   int
}

func ParseImageTableRequest(p []byte) (*ImageTableRequest, error) {
	r := bytes.NewReader(p)
	var q ImageTableRequest
	if err := binary.Read(r, binary.BigEndian, &q.RequestID); err != nil {
		return nil, err
	}
	cs, err := getStr(r)
	if err != nil {
		return nil, err
	}
	q.Callsign = cs
	if err := binary.Read(r, binary.BigEndian, &q.Offset); err != nil {
		return nil, err
	}
	return &q, nil // padding after this is ignored
}

// ImageRequest is a 0x3D.
type ImageRequest struct {
	RequestID uint32
	Callsign  string
	ID        [chImgIDLen]byte
	Offset    uint32
	WireLen   int
}

func ParseImageRequest(p []byte) (*ImageRequest, error) {
	r := bytes.NewReader(p)
	var q ImageRequest
	if err := binary.Read(r, binary.BigEndian, &q.RequestID); err != nil {
		return nil, err
	}
	cs, err := getStr(r)
	if err != nil {
		return nil, err
	}
	q.Callsign = cs
	if _, err := io.ReadFull(r, q.ID[:]); err != nil {
		return nil, err
	}
	if err := binary.Read(r, binary.BigEndian, &q.Offset); err != nil {
		return nil, err
	}
	return &q, nil
}

func buildImageTable(reqID, version uint32, list []imageTableEntry, offset, maxBytes int) []byte {
	var buf bytes.Buffer
	buf.WriteByte(PacketTypeImageTable)
	binary.Write(&buf, binary.BigEndian, reqID)
	binary.Write(&buf, binary.BigEndian, version)
	binary.Write(&buf, binary.BigEndian, uint16(len(list)))
	binary.Write(&buf, binary.BigEndian, uint16(offset))
	n := 0
	if offset < len(list) {
		n = (maxBytes - chImgTableHeader) / chImgTableEntry
		if n < 0 {
			n = 0
		}
		if offset+n > len(list) {
			n = len(list) - offset
		}
	}
	binary.Write(&buf, binary.BigEndian, uint16(n))
	for _, e := range list[min(offset, len(list)) : min(offset, len(list))+n] {
		binary.Write(&buf, binary.BigEndian, int32(e.channel))
		id := imageID(e.hash)
		buf.Write(id[:])
	}
	return buf.Bytes()
}

func buildImageResponse(reqID uint32, id [chImgIDLen]byte, status, typ byte, total, offset int, chunk []byte) []byte {
	var buf bytes.Buffer
	buf.WriteByte(PacketTypeImageResponse)
	binary.Write(&buf, binary.BigEndian, reqID)
	buf.Write(id[:])
	buf.WriteByte(status)
	buf.WriteByte(typ)
	binary.Write(&buf, binary.BigEndian, uint32(total))
	binary.Write(&buf, binary.BigEndian, uint32(offset))
	binary.Write(&buf, binary.BigEndian, uint16(len(chunk)))
	buf.Write(chunk)
	return buf.Bytes()
}

func buildImagesChanged(version uint32) []byte {
	return []byte{PacketTypeImagesChanged, byte(version >> 24), byte(version >> 16), byte(version >> 8), byte(version)}
}

// imageRequester resolves the signed-in phone behind a request, as the
// catalog does: nil for anyone else (no answer), and the rate-limit key.
func (s *Server) imageRequester(callsign string, addr *net.UDPAddr) (agency, limitKey string, ok bool) {
	if !s.isAuthenticated(addr) {
		return "", "", false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.senderClient(callsign, addr)
	if c == nil || c.AgencyID == "" || s.isGatewayLogin(c) {
		return "", "", false
	}
	limitKey = s.authAccounts[addr.String()]
	if limitKey == "" {
		limitKey = "addr:" + addr.String()
	}
	return c.AgencyID, limitKey, true
}

// replyBudget: the largest answer allowed. One datagram; on a plain link
// never larger than the request (amplification.go's rule).
func (s *Server) replyBudget(addr *net.UDPAddr, wireLen int) int {
	max := catalogMaxResponse
	if !s.addrIsSecure(addr.String()) && wireLen < max {
		max = wireLen
	}
	return max
}

func (s *Server) handleImageTableRequest(q *ImageTableRequest, addr *net.UDPAddr) {
	if q == nil {
		return
	}
	agency, key, ok := s.imageRequester(q.Callsign, addr)
	if !ok || !s.imageRequestAllow(key) {
		return
	}
	max := s.replyBudget(addr, q.WireLen)
	if max < chImgTableHeader {
		return
	}
	s.mu.RLock()
	list := s.imageTableLocked(agency)
	s.mu.RUnlock()
	version := s.imageTableVersion(agency, list)
	s.sendPacket(buildImageTable(q.RequestID, version, list, int(q.Offset), max), addr)
}

func (s *Server) handleImageRequest(q *ImageRequest, addr *net.UDPAddr) {
	if q == nil {
		return
	}
	agency, key, ok := s.imageRequester(q.Callsign, addr)
	if !ok || !s.imageRequestAllow(key) {
		return
	}
	max := s.replyBudget(addr, q.WireLen)
	if max < chImgRespHeader {
		return // the client pads its request (docs/CHANNEL_IMAGES.md)
	}
	s.mu.RLock()
	hash := s.hashForIDLocked(agency, q.ID)
	s.mu.RUnlock()
	data, found := s.readImage(hash)
	if hash == "" || !found {
		s.sendPacket(buildImageResponse(q.RequestID, q.ID, chImgStatusMissing, 0, 0, int(q.Offset), nil), addr)
		return
	}
	typ := imageTypeOf(data)
	if int64(q.Offset) >= int64(len(data)) {
		s.sendPacket(buildImageResponse(q.RequestID, q.ID, chImgStatusOffset, typ, len(data), int(q.Offset), nil), addr)
		return
	}
	n := max - chImgRespHeader
	if n > chImgChunk {
		n = chImgChunk
	}
	off := int(q.Offset)
	end := off + n
	if end > len(data) {
		end = len(data)
	}
	s.sendPacket(buildImageResponse(q.RequestID, q.ID, chImgStatusOK, typ, len(data), off, data[off:end]), addr)
}

// imageTableVersion: the agency's table version; it moves when the table's
// content does.
func (s *Server) imageTableVersion(agency string, list []imageTableEntry) uint32 {
	h := fnv.New64a()
	for _, e := range list {
		fmt.Fprintf(h, "%d:%s;", e.channel, e.hash)
	}
	sum := h.Sum64()
	st := &s.images
	st.vmu.Lock()
	defer st.vmu.Unlock()
	if st.tables == nil {
		st.tables = map[string]*imageTableState{}
	}
	t := st.tables[agency]
	if t == nil {
		// Seeded from the clock (seconds), not 1, so a version a phone saw
		// before a restart does not come back after it (clients compare for
		// inequality only).
		if st.seed == 0 {
			st.seed = uint32(time.Now().Unix())
		}
		t = &imageTableState{hash: sum, version: st.seed}
		st.tables[agency] = t
	} else if t.hash != sum {
		t.hash = sum
		t.version++
	}
	return t.version
}

// imagesTick tells image-capable phones when their agency's table changed
// (IMAGES_CHANGED), at most once every chImgNoticeGap. Called with the
// catalog tick.
func (s *Server) imagesTick() {
	st := &s.images
	st.vmu.Lock()
	due := time.Since(st.last) >= chImgNoticeGap
	if due {
		st.last = time.Now()
	}
	st.vmu.Unlock()
	if !due {
		return
	}
	byAgency := map[string][]*net.UDPAddr{}
	lists := map[string][]imageTableEntry{}
	s.mu.RLock()
	for _, c := range s.clients {
		if c.ImagesAware && c.Addr != nil && !isConsoleAddr(c.Addr) && c.AgencyID != "" {
			byAgency[c.AgencyID] = append(byAgency[c.AgencyID], c.Addr)
		}
	}
	for a := range byAgency {
		lists[a] = s.imageTableLocked(a)
	}
	s.mu.RUnlock()
	for a, addrs := range byAgency {
		v := s.imageTableVersion(a, lists[a])
		st.vmu.Lock()
		t := st.tables[a]
		changed := t.notified != 0 && t.notified != v
		t.notified = v
		st.vmu.Unlock()
		if changed {
			pkt := buildImagesChanged(v)
			for _, addr := range addrs {
				s.sendPacket(pkt, addr)
			}
		}
	}
}

// forgetAgencyImagesLocked clears the images of a deleted agency's channels
// (the agency record itself, with its logo and talkgroup images, is gone):
// shared channels it owned, LMR bridges it owns, Zello mappings of bridges
// it owned. gcImages removes the files afterwards. Caller holds s.mu for
// writing.
func (s *Server) forgetAgencyImagesLocked(id string) {
	for _, d := range s.dirChannels {
		if d.FormerOwner == id || d.OwnerAgencyID == id {
			d.Image = ""
		}
	}
	for _, b := range s.lmrBridges {
		if b.ownerAgency() == id {
			b.Image = ""
		}
	}
	for _, b := range s.zelloBridges {
		if b.OwnerAgencyID == id {
			for i := range b.Mappings {
				b.Mappings[i].Image = ""
			}
		}
	}
}

// gcImagesAfter runs a handler that can drop channels (a delete, a remap),
// then removes the images nothing refers to any more: after the handler's
// save, outside s.mu.
func (s *Server) gcImagesAfter(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		next(w, r)
		s.gcImages()
	}
}
