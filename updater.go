// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Where the self-updater (and the speech-to-text helper installer) may
// download from, and how a download is checked.
//
//   - The download addresses come from the server's own call to the GitHub
//     releases API, never from the browser. Each must be this repository's
//     release-download address for that release's tag and that asset's name.
//   - Redirects are followed only to GitHub's own download hosts (github.com
//     sends release downloads on to release-assets.githubusercontent.com;
//     objects.githubusercontent.com is the older name).
//   - The binary, web.tar.gz and helper programs must each match their line
//     in the release's SHA256SUMS; a missing line or a mismatch stops the
//     install.
//   - SHA256SUMS itself can be signed (Ed25519, docs/RELEASE_SIGNING.md).
//     When releaseSigningPublicKey is set, the release must carry
//     SHA256SUMS.sig and it must verify: a missing or bad signature stops
//     the install (and the helper download). What is signed is the
//     release's tag and SHA256SUMS (releaseSignedText), so the files of an
//     older genuine release served under a newer tag do not verify: an old
//     release cannot be replayed past the downgrade confirmation. With no key built in, the
//     check is skipped, the log says so and the dashboard's update dialog
//     says the release is checked by checksum only: SHA256SUMS from the same
//     release then guards against damaged downloads only, not against a
//     compromised release.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"debug/elf"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// releaseSigningPublicKey is the base64 Ed25519 public key whose signature
// SHA256SUMS.sig must carry (or two, comma-separated, while the key is
// being changed). Empty: signatures are not checked yet. (A
// variable, so a build can also set it with
// -ldflags "-X main.releaseSigningPublicKey=<base64>".)
var releaseSigningPublicKey = ""

// releaseSigningConfigured: a signing key is built in, so every release must
// be signed.
func releaseSigningConfigured() bool { return releaseSigningPublicKey != "" }

// releaseDownloadPrefix is where this repository's release assets are
// downloaded from; an asset's address must be prefix + tag + "/" + name.
// (Variables so tests can stand in for GitHub.)
var (
	releaseDownloadPrefix = "https://github.com/RyanR3/MeshRelayServer/releases/download/"
	releaseScheme         = "https"
	releaseHosts          = map[string]bool{
		"github.com":                           true,
		"api.github.com":                       true,
		"release-assets.githubusercontent.com": true,
		"objects.githubusercontent.com":        true,
	}
)

var errReleaseRedirect = errors.New("redirect away from GitHub's download hosts refused")

// releaseHTTPClient follows redirects only to GitHub's download hosts.
func releaseHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != releaseScheme || !releaseHosts[req.URL.Host] {
				return fmt.Errorf("%w (%s)", errReleaseRedirect, req.URL.Host)
			}
			return nil
		},
	}
}

// releaseAssetURL checks that u is this repository's download address for
// asset name of release tag.
func releaseAssetURL(u, tag, name string) bool {
	if tag == "" || name == "" || strings.ContainsAny(tag+name, "/\\?#%") || strings.Contains(tag+name, "..") {
		return false
	}
	if u != releaseDownloadPrefix+tag+"/"+name {
		return false
	}
	p, err := url.Parse(u)
	return err == nil && p.Scheme == releaseScheme && p.RawQuery == "" && p.Fragment == ""
}

// updatePlan: what one update downloads, all from one release.
type updatePlan struct {
	Tag        string
	BinaryName string
	BinaryURL  string
	WebURL     string // "" when the release has no web.tar.gz
	SumsURL    string
	SigURL     string // "" when the release is not signed
}

// planFromRelease picks this machine's binary, the web bundle and the
// checksum files from a release, refusing any address that is not this
// repository's download address for that release.
func planFromRelease(rel *GitHubRelease) (*updatePlan, error) {
	if !releaseBuildsFor(updateMachine.goos, updateMachine.goarch) {
		return nil, fmt.Errorf("releases carry server programs for Linux on x86-64 and ARM64 only, and this machine is %s/%s: "+
			"update it by building from source", updateMachine.goos, updateMachine.goarch)
	}
	p := &updatePlan{Tag: rel.TagName}
	for _, a := range rel.Assets {
		ok := releaseAssetURL(a.BrowserDownloadURL, rel.TagName, a.Name)
		switch {
		case a.Name == archBinaryAsset(),
			genericBinaryOK() && p.BinaryName != archBinaryAsset() && (a.Name == "ptt-server-linux" || a.Name == "ptt-server"):
			// Pick the asset matching THIS machine's architecture. Raspberry
			// Pi deployments are aarch64 and releases ship both. A generic
			// name is the last resort on x86-64 only (older releases); on
			// any other processor it would be the x86-64 program, so a
			// release without this machine's file is refused below.
			if !ok {
				return nil, fmt.Errorf("release asset %q has an unexpected download address", a.Name)
			}
			p.BinaryURL, p.BinaryName = a.BrowserDownloadURL, a.Name
		case a.Name == "web.tar.gz", a.Name == "SHA256SUMS", a.Name == "SHA256SUMS.sig":
			if !ok {
				return nil, fmt.Errorf("release asset %q has an unexpected download address", a.Name)
			}
			switch a.Name {
			case "web.tar.gz":
				p.WebURL = a.BrowserDownloadURL
			case "SHA256SUMS":
				p.SumsURL = a.BrowserDownloadURL
			default:
				p.SigURL = a.BrowserDownloadURL
			}
		}
	}
	if p.BinaryURL == "" {
		return nil, fmt.Errorf("release %s has no server program for this machine (%s/%s, file %s): not installed", rel.TagName,
			updateMachine.goos, updateMachine.goarch, archBinaryAsset())
	}
	if p.SumsURL == "" {
		return nil, fmt.Errorf("release %s has no SHA256SUMS; it cannot be verified", rel.TagName)
	}
	if releaseSigningConfigured() && p.SigURL == "" {
		return nil, fmt.Errorf("release %s is not signed (no SHA256SUMS.sig), and this server installs signed releases only", rel.TagName)
	}
	return p, nil
}

// releaseSums is a parsed SHA256SUMS: asset name -> hex SHA-256.
type releaseSums map[string]string

// releaseSignedText is what SHA256SUMS.sig signs: one line naming the
// release's tag, then SHA256SUMS as it is (which names every file). build.sh
// makes the same text.
func releaseSignedText(tag string, sums []byte) []byte {
	out := []byte("MeshRelay Server release " + tag + "\n")
	return append(out, sums...)
}

// fetchReleaseSums downloads SHA256SUMS (and its signature when there is one
// and a key is built in) and parses it. tag is the release being installed;
// the signature must be for that tag.
func fetchReleaseSums(sumsURL, sigURL, tag string) (releaseSums, error) {
	if sumsURL == "" {
		return nil, fmt.Errorf("no checksum file")
	}
	body, err := fetchSmall(sumsURL, 64<<10)
	if err != nil {
		return nil, fmt.Errorf("checksum file: %w", err)
	}
	if err := checkSumsSignature(body, sigURL, tag); err != nil {
		return nil, err
	}
	sums := releaseSums{}
	for _, line := range strings.Split(string(body), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && len(f[0]) == 64 {
			sums[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	if len(sums) == 0 {
		return nil, fmt.Errorf("checksum file has no entries")
	}
	return sums, nil
}

// checkSumsSignature verifies SHA256SUMS.sig over the release's tag and
// SHA256SUMS with the built-in key (see the top of this file for when it is
// skipped).
func checkSumsSignature(sums []byte, sigURL, tag string) error {
	if releaseSigningPublicKey == "" {
		log.Printf("Update: SHA256SUMS signature not checked (no release signing key is built into this server)")
		return nil
	}
	// One key, or during a key change the new and the old one, separated by
	// commas (docs/RELEASE_SIGNING.md): a signature by any of them counts.
	var pubs []ed25519.PublicKey
	for _, k := range strings.Split(releaseSigningPublicKey, ",") {
		pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(k))
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return fmt.Errorf("the built-in release signing key is not a valid Ed25519 public key")
		}
		pubs = append(pubs, ed25519.PublicKey(pub))
	}
	if sigURL == "" {
		// A key is built in: every release must be signed.
		return fmt.Errorf("the release has no SHA256SUMS.sig, and this server installs signed releases only")
	}
	raw, err := fetchSmall(sigURL, 4<<10)
	if err != nil {
		return fmt.Errorf("signature file: %w", err)
	}
	sig := raw
	if len(raw) != ed25519.SignatureSize {
		if sig, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw))); err != nil {
			return fmt.Errorf("SHA256SUMS.sig is not a signature")
		}
	}
	if tag == "" {
		return fmt.Errorf("the release has no version tag, so its signature cannot be checked")
	}
	if len(sig) == ed25519.SignatureSize {
		signed := releaseSignedText(tag, sums)
		for _, pub := range pubs {
			if ed25519.Verify(pub, signed, sig) {
				log.Printf("Update: SHA256SUMS signature verified for release %s", tag)
				return nil
			}
		}
	}
	return fmt.Errorf("SHA256SUMS.sig is not a signature of release %s by the release signing key: the files may be from another "+
		"release (an older one offered under this version number) or tampered with", tag)
}

func fetchSmall(u string, max int64) ([]byte, error) {
	resp, err := releaseHTTPClient(30 * time.Second).Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("file too large")
	}
	return b, nil
}

// verify checks a downloaded file against its SHA256SUMS line; names are
// tried in order (the first that has a line is used).
func (sums releaseSums) verify(path string, names ...string) error {
	want := ""
	for _, n := range names {
		if n != "" && sums[n] != "" {
			want = sums[n]
			break
		}
	}
	if want == "" {
		return fmt.Errorf("no SHA256SUMS line for %s", strings.Join(names, " / "))
	}
	got, err := fileSHA256(path)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("checksum of %s does NOT match SHA256SUMS: possible tampering", filepath.Base(path))
	}
	return nil
}

// binaryNames: the SHA256SUMS names a server binary may be listed under.
// The generic amd64 name only on amd64: falling back to it on arm64 would
// verify the wrong program.
func binaryNames(binaryName string) []string {
	names := []string{binaryName}
	if !genericBinaryOK() {
		return names
	}
	if binaryName != "ptt-server-linux" {
		names = append(names, "ptt-server-linux")
	}
	if binaryName != "ptt-server" {
		names = append(names, "ptt-server")
	}
	return names
}

// updateMachine is the machine the updater installs for: this one (tests
// run on other machines than the servers they stand for).
var updateMachine = struct{ goos, goarch string }{runtime.GOOS, runtime.GOARCH}

// releaseBuildsFor: releases carry a server program for goos/goarch
// (build.sh: ptt-server-linux, ptt-server-linux-arm64).
func releaseBuildsFor(goos, goarch string) bool {
	return goos == "linux" && (goarch == "amd64" || goarch == "arm64")
}

// genericBinaryOK: the generic program names of older releases may be used
// (they were Linux x86-64 programs).
func genericBinaryOK() bool {
	return updateMachine.goos == "linux" && updateMachine.goarch == "amd64"
}

// checkProgramForThisMachine refuses a downloaded program that is not a
// Linux program for this machine's processor: installed, it could not run,
// and the service would not come back after the restart.
func checkProgramForThisMachine(path string) error {
	return checkProgramFor(path, updateMachine.goos, updateMachine.goarch)
}

func checkProgramFor(path, goos, goarch string) error {
	want := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[goarch]
	if goos != "linux" || want == elf.EM_NONE {
		return fmt.Errorf("this machine (%s/%s) has no release program", goos, goarch)
	}
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("the downloaded program is not a Linux program (%v); this machine is %s/%s", err, goos, goarch)
	}
	defer f.Close()
	if f.Machine != want || f.Class != elf.ELFCLASS64 {
		return fmt.Errorf("the downloaded program is for another processor (%s), and this machine is %s/%s: it could not run here", f.Machine, goos, goarch)
	}
	return nil
}

// compareVersions compares release versions ("v4.14.0", "4.10.0-rc1"):
// -1, 0 or 1. A pre-release sorts before the release of the same number.
func compareVersions(a, b string) int {
	pa, sa := splitVersion(a)
	pb, sb := splitVersion(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case sa == sb:
		return 0
	case sa == "":
		return 1
	case sb == "":
		return -1
	case sa < sb:
		return -1
	}
	return 1
}

func splitVersion(v string) ([3]int, string) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	suffix := ""
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v, suffix = v[:i], v[i:]
	}
	var out [3]int
	for i, part := range strings.SplitN(v, ".", 3) {
		n, _ := strconv.Atoi(part)
		out[i] = n
	}
	return out, suffix
}

// downloadToFile fetches u into dest (at most max bytes) through the
// GitHub-only client.
func downloadToFile(u, dest string, max int64, timeout time.Duration) error {
	resp, err := releaseHTTPClient(timeout).Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, max+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > max {
		err = fmt.Errorf("file too large")
	}
	if err != nil {
		os.Remove(dest)
	}
	return err
}

// extractWebTarGz unpacks a verified web.tar.gz into destDir. Entries may not
// leave destDir; links are skipped; sizes are capped.
func extractWebTarGz(path, destDir string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return extractTarGz(bytes.NewReader(data), destDir)
}

func extractTarGz(r io.Reader, destDir string) error {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	gzReader, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("gzip error: %w", err)
	}
	defer gzReader.Close()
	absDestDir, err := filepath.Abs(destDir)
	if err != nil {
		return fmt.Errorf("failed to resolve destination: %w", err)
	}
	tarReader := tar.NewReader(gzReader)
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(header.Name, "web/")
		if name == "" || name == "." {
			continue
		}
		// Path traversal protection: the target stays inside destDir.
		cleanTarget := filepath.Clean(filepath.Join(absDestDir, name))
		if !strings.HasPrefix(cleanTarget, absDestDir+string(filepath.Separator)) && cleanTarget != absDestDir {
			return fmt.Errorf("tar entry %q attempts path traversal outside destination", header.Name)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			os.MkdirAll(cleanTarget, 0o755)
		case tar.TypeReg:
			if header.Size > 50<<20 {
				return fmt.Errorf("tar entry %q exceeds 50 MB limit (%d bytes)", header.Name, header.Size)
			}
			os.MkdirAll(filepath.Dir(cleanTarget), 0o755)
			f, err := os.Create(cleanTarget)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, io.LimitReader(tarReader, header.Size+1)); err != nil {
				f.Close()
				return err
			}
			f.Close()
		}
	}
}

// pruneUpdateBackups keeps the newest keep update backups (folders named
// by time, 20060102-150405) in dir and deletes the older ones: each holds a
// whole binary and web/ copy, and they used to pile up for ever. Anything
// else in the folder (other names, links) is left alone.
func pruneUpdateBackups(dir string, keep int) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var stamps []string
	for _, e := range entries {
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if _, err := time.Parse("20060102-150405", e.Name()); err == nil {
			stamps = append(stamps, e.Name())
		}
	}
	sort.Strings(stamps)
	var gone []string
	for len(stamps) > keep {
		p := filepath.Join(dir, stamps[0])
		stamps = stamps[1:]
		if err := os.RemoveAll(p); err != nil {
			log.Printf("Update: could not delete the old backup %s: %v", p, err)
			continue
		}
		gone = append(gone, p)
	}
	if len(gone) > 0 {
		log.Printf("Update: deleted %d old backup(s), keeping the newest %d in %s", len(gone), keep, dir)
	}
	return gone
}
