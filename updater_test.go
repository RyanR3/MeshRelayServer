// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func withVersion(t *testing.T, v string) {
	t.Helper()
	prev := Version
	Version = v
	t.Cleanup(func() { Version = prev })
}

// captureUpdates replaces the background installer; the returned function
// gives the plans it was started with (after a short wait for the goroutine).
func captureUpdates(t *testing.T) func(want int) []*updatePlan {
	t.Helper()
	var mu sync.Mutex
	var got []*updatePlan
	prev := startUpdate
	startUpdate = func(s *Server, p *updatePlan) {
		mu.Lock()
		got = append(got, p)
		mu.Unlock()
		s.setUpdateStatus("done", 100, "", "")
	}
	t.Cleanup(func() { startUpdate = prev })
	return func(want int) []*updatePlan {
		deadline := time.Now().Add(2 * time.Second)
		for {
			mu.Lock()
			n := len(got)
			out := append([]*updatePlan(nil), got...)
			mu.Unlock()
			if n >= want || time.Now().After(deadline) {
				return out
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func releaseWithTag(f *fakeGitHub, tag string, names ...string) string {
	type asset struct {
		Name    string `json:"name"`
		Browser string `json:"browser_download_url"`
	}
	var assets []asset
	for _, n := range names {
		assets = append(assets, asset{n, f.srv.URL + "/download/" + tag + "/" + n})
	}
	b, _ := json.Marshal(map[string]interface{}{"tag_name": tag, "assets": assets})
	return string(b)
}

// The apply route installs what the server's own GitHub lookup found; the
// addresses a browser sends are ignored.
func TestUpdateApplyUsesServerChosenURLs(t *testing.T) {
	withVersion(t, "v4.14.0")
	gh := newFakeGitHub(t)
	gh.latest = func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(releaseWithTag(gh, "v4.15.0", archBinaryAsset(), "web.tar.gz", "SHA256SUMS")))
	}
	plans := captureUpdates(t)
	s := newWebTestServer(t)
	h := s.webHandler()
	rec := doReq(h, "POST", "/api/update/apply", "super",
		`{"binary_url":"https://github.com/RyanR3/MeshRelayServer/releases/download/v1.0.0/ptt-server-linux",`+
			`"web_url":"https://github.com/RyanR3/MeshRelayServer/raw/refs/pull/1/head/web.tar.gz",`+
			`"checksum_url":"https://github.com/RyanR3/MeshRelayServer/releases/download/v1.0.0/SHA256SUMS"}`)
	got := plans(1)
	if rec.Code != http.StatusOK || len(got) != 1 {
		t.Fatalf("apply = %d %s, %d plans", rec.Code, rec.Body.String(), len(got))
	}
	p := got[0]
	want := gh.srv.URL + "/download/v4.15.0/"
	if p.BinaryURL != want+archBinaryAsset() || p.WebURL != want+"web.tar.gz" || p.SumsURL != want+"SHA256SUMS" {
		t.Fatalf("plan %+v, want the latest release's own files", p)
	}
}

// A release that is not newer than the running server is refused unless the
// request explicitly confirms the downgrade.
func TestUpdateRefusesDowngradeUnlessConfirmed(t *testing.T) {
	withVersion(t, "v4.14.0")
	for _, tag := range []string{"v4.13.2", "v4.14.0"} {
		gh := newFakeGitHub(t)
		gh.latest = func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(releaseWithTag(gh, tag, archBinaryAsset(), "SHA256SUMS")))
		}
		plans := captureUpdates(t)
		s := newWebTestServer(t)
		h := s.webHandler()
		rec := doReq(h, "POST", "/api/update/apply", "super", `{}`)
		if rec.Code != http.StatusConflict || len(plans(0)) != 0 {
			t.Fatalf("%s over v4.14.0 without confirmation: %d, %d started", tag, rec.Code, len(plans(0)))
		}
		rec = doReq(h, "POST", "/api/update/check", "super", "")
		var chk map[string]interface{}
		json.Unmarshal(rec.Body.Bytes(), &chk)
		if chk["update_available"] != false {
			t.Fatalf("%s offered as an update over v4.14.0: %v", tag, chk)
		}
		rec = doReq(h, "POST", "/api/update/apply", "super", `{"confirm_downgrade":true}`)
		if rec.Code != http.StatusOK || len(plans(1)) != 1 {
			t.Fatalf("%s with confirm_downgrade: %d %s", tag, rec.Code, rec.Body.String())
		}
	}
}

// Only this repository's release-download address for the release's own tag
// and the asset's own name is accepted.
func TestReleaseAssetURLIsExact(t *testing.T) {
	base := "https://github.com/RyanR3/MeshRelayServer/releases/download/"
	if !releaseAssetURL(base+"v4.14.0/ptt-server-linux", "v4.14.0", "ptt-server-linux") {
		t.Fatal("the real address was refused")
	}
	for _, u := range []string{
		base + "v4.13.0/ptt-server-linux",
		base + "v4.14.0/../../../other/repo/releases/download/x/ptt-server-linux",
		base + "v4.14.0/web.tar.gz",
		"https://github.com/RyanR3/MeshRelayServer/raw/refs/pull/1/head/ptt-server-linux",
		"https://github.com/someone/MeshRelayServer/releases/download/v4.14.0/ptt-server-linux",
		"http://github.com/RyanR3/MeshRelayServer/releases/download/v4.14.0/ptt-server-linux",
		base + "v4.14.0/ptt-server-linux?x=1",
	} {
		if releaseAssetURL(u, "v4.14.0", "ptt-server-linux") {
			t.Errorf("accepted %s", u)
		}
	}
	if releaseAssetURL(base+"../ptt-server-linux", "..", "ptt-server-linux") {
		t.Error("accepted a tag of ..")
	}
}

func webTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for n, body := range files {
		tw.WriteHeader(&tar.Header{Name: "web/" + n, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func sumLine(data []byte, name string) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:]) + "  " + name + "\n"
}

// The web bundle is checked against SHA256SUMS like the binary: a changed
// web.tar.gz, or one with no line, stops the update with nothing staged.
func TestStageUpdateVerifiesWebBundle(t *testing.T) {
	bin := []byte("new server binary")
	good := webTarGz(t, map[string]string{"index.html": "<html>ok</html>"})
	evil := webTarGz(t, map[string]string{"app.js": "steal()"})
	cases := []struct {
		name    string
		served  []byte
		sums    string
		wantErr bool
	}{
		{"matching", good, sumLine(bin, archBinaryAsset()) + sumLine(good, "web.tar.gz"), false},
		{"replaced bundle", evil, sumLine(bin, archBinaryAsset()) + sumLine(good, "web.tar.gz"), true},
		{"no line for the bundle", good, sumLine(bin, archBinaryAsset()), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gh := newFakeGitHub(t)
			gh.files[archBinaryAsset()] = bin
			gh.files["web.tar.gz"] = c.served
			gh.files["SHA256SUMS"] = []byte(c.sums)
			rel := &GitHubRelease{}
			json.Unmarshal([]byte(releaseWithTag(gh, "v9.9.9", archBinaryAsset(), "web.tar.gz", "SHA256SUMS")), rel)
			plan, err := planFromRelease(rel)
			if err != nil {
				t.Fatal(err)
			}
			s := newWebTestServer(t)
			dir := t.TempDir()
			webDir := filepath.Join(dir, "web")
			tb, tw, err := s.stageUpdate(plan, dir, webDir)
			if c.wantErr {
				if err == nil {
					t.Fatal("staged a web bundle that does not match SHA256SUMS")
				}
				if _, e := os.Stat(filepath.Join(dir, "ptt-server.new")); e == nil {
					t.Fatal("binary left staged after a failure")
				}
				if _, e := os.Stat(webDir + ".new"); e == nil {
					t.Fatal("web files left staged after a failure")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(filepath.Join(tw, "index.html")); string(b) != "<html>ok</html>" {
				t.Fatalf("web file = %q", b)
			}
			if b, _ := os.ReadFile(tb); !bytes.Equal(b, bin) {
				t.Fatal("staged binary differs")
			}
		})
	}
}

// Downloads follow redirects only to GitHub's download hosts.
func TestReleaseDownloadRefusesForeignRedirect(t *testing.T) {
	gh := newFakeGitHub(t)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not from github"))
	}))
	defer other.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/file", http.StatusFound)
	}))
	defer redir.Close()
	releaseHosts[strings.TrimPrefix(redir.URL, "http://")] = true // the first hop is "GitHub"
	_ = gh
	err := downloadToFile(redir.URL+"/x", filepath.Join(t.TempDir(), "f"), 1<<20, 0)
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("redirect to another host: %v", err)
	}
	releaseHosts[strings.TrimPrefix(other.URL, "http://")] = true
	if err := downloadToFile(redir.URL+"/x", filepath.Join(t.TempDir(), "f"), 1<<20, 0); err != nil {
		t.Fatalf("redirect to an allowed host: %v", err)
	}
}

// SHA256SUMS signatures: checked when a key is built in and the release
// carries SHA256SUMS.sig; skipped (with a log line) otherwise.
func TestReleaseSumsSignature(t *testing.T) {
	gh := newFakeGitHub(t)
	sums := []byte(sumLine([]byte("x"), "ptt-server-linux"))
	gh.files["SHA256SUMS"] = sums
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	gh.files["SHA256SUMS.sig"] = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, sums)) + "\n")
	otherPub, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	_ = otherPub
	gh.files["bad.sig"] = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(otherPriv, sums)))
	u := gh.srv.URL + "/download/v9.9.9/"

	prev := releaseSigningPublicKey
	t.Cleanup(func() { releaseSigningPublicKey = prev })

	releaseSigningPublicKey = ""
	if _, err := fetchReleaseSums(u+"SHA256SUMS", u+"bad.sig"); err != nil {
		t.Fatalf("no key built in: %v", err)
	}
	releaseSigningPublicKey = base64.StdEncoding.EncodeToString(pub)
	if _, err := fetchReleaseSums(u+"SHA256SUMS", u+"SHA256SUMS.sig"); err != nil {
		t.Fatalf("good signature: %v", err)
	}
	if _, err := fetchReleaseSums(u+"SHA256SUMS", u+"bad.sig"); err == nil {
		t.Fatal("a signature by another key was accepted")
	}
	if _, err := fetchReleaseSums(u+"SHA256SUMS", ""); err != nil {
		t.Fatalf("unsigned release with a key built in: %v", err)
	}
	gh.files["SHA256SUMS"] = append(sums, []byte(sumLine([]byte("y"), "web.tar.gz"))...)
	if _, err := fetchReleaseSums(u+"SHA256SUMS", u+"SHA256SUMS.sig"); err == nil {
		t.Fatal("a changed SHA256SUMS passed its old signature")
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"v4.14.0", "v4.14.0", 0},
		{"v4.15.0", "v4.14.0", 1},
		{"v4.9.0", "v4.14.0", -1},
		{"4.14.1", "v4.14.0", 1},
		{"v4.10.0-rc1", "v4.10.0", -1},
		{"v4.10.0", "v4.10.0-rc1", 1},
		{"v5.0.0", "v4.99.99", 1},
	} {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	_ = fmt.Sprint
}
