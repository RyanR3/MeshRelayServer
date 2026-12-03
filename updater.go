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
//     When releaseSigningPublicKey is set and the release carries
//     SHA256SUMS.sig, a bad signature stops the install. With no key built in,
//     or no signature in the release, the check is skipped and the log says
//     so: SHA256SUMS from the same release then guards against damaged
//     downloads only, not against a compromised release.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// releaseSigningPublicKey is the base64 Ed25519 public key whose signature
// SHA256SUMS.sig must carry. Empty: signatures are not checked yet.
var releaseSigningPublicKey = ""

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
	p := &updatePlan{Tag: rel.TagName}
	for _, a := range rel.Assets {
		ok := releaseAssetURL(a.BrowserDownloadURL, rel.TagName, a.Name)
		switch {
		case a.Name == archBinaryAsset(),
			p.BinaryName != archBinaryAsset() && (a.Name == "ptt-server-linux" || a.Name == "ptt-server"):
			// Pick the asset matching THIS machine's architecture. Raspberry
			// Pi deployments are aarch64 and releases ship both; a generic
			// name is the last resort, and an exact match always wins.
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
		return nil, fmt.Errorf("release %s has no server program for this machine", rel.TagName)
	}
	if p.SumsURL == "" {
		return nil, fmt.Errorf("release %s has no SHA256SUMS; it cannot be verified", rel.TagName)
	}
	return p, nil
}

// releaseSums is a parsed SHA256SUMS: asset name -> hex SHA-256.
type releaseSums map[string]string

// fetchReleaseSums downloads SHA256SUMS (and its signature when there is one
// and a key is built in) and parses it.
func fetchReleaseSums(sumsURL, sigURL string) (releaseSums, error) {
	if sumsURL == "" {
		return nil, fmt.Errorf("no checksum file")
	}
	body, err := fetchSmall(sumsURL, 64<<10)
	if err != nil {
		return nil, fmt.Errorf("checksum file: %w", err)
	}
	if err := checkSumsSignature(body, sigURL); err != nil {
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

// checkSumsSignature verifies SHA256SUMS against SHA256SUMS.sig with the
// built-in key (see the top of this file for when it is skipped).
func checkSumsSignature(sums []byte, sigURL string) error {
	if releaseSigningPublicKey == "" {
		log.Printf("Update: SHA256SUMS signature not checked (no release signing key is built into this server)")
		return nil
	}
	pub, err := base64.StdEncoding.DecodeString(releaseSigningPublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("the built-in release signing key is not a valid Ed25519 public key")
	}
	if sigURL == "" {
		log.Printf("Update: the release has no SHA256SUMS.sig; signature not checked")
		return nil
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
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(pub), sums, sig) {
		return fmt.Errorf("SHA256SUMS signature does NOT match the release signing key: possible tampering")
	}
	log.Printf("Update: SHA256SUMS signature verified")
	return nil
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
	if binaryName != "ptt-server-linux" && archBinaryAsset() == "ptt-server-linux" {
		names = append(names, "ptt-server-linux")
	}
	if binaryName != "ptt-server" {
		names = append(names, "ptt-server")
	}
	return names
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
