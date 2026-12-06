// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// S-D3 / S-C7: the files of an older genuine signed release (binary,
// SHA256SUMS and its signature) served under a newer tag are refused: the
// signature covers the tag. The same release under its own tag installs.
// The speech helper is fetched only from the server's own release.
// The signing key is generated here, for the test only.
func TestSD3SignedReleaseCannotBeReplayedUnderAnotherTag(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	prev := releaseSigningPublicKey
	t.Cleanup(func() { releaseSigningPublicKey = prev })
	releaseSigningPublicKey = base64.StdEncoding.EncodeToString(pub)

	bin := fakeProgram("linux", runtime.GOARCH, "old server binary with known holes")
	sums := []byte(sumLine(bin, archBinaryAsset()))
	oldSig := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, releaseSignedText("v4.10.0", sums))))

	stage := func(tag string) error {
		gh := newFakeGitHub(t)
		gh.files[archBinaryAsset()] = bin
		gh.files["SHA256SUMS"] = sums
		gh.files["SHA256SUMS.sig"] = oldSig
		rel := &GitHubRelease{}
		json.Unmarshal([]byte(releaseWithTag(gh, tag, archBinaryAsset(), "SHA256SUMS", "SHA256SUMS.sig")), rel)
		plan, err := planFromRelease(rel)
		if err != nil {
			return err
		}
		s := newWebTestServer(t)
		dir := t.TempDir()
		_, _, err = s.stageUpdate(plan, dir, filepath.Join(dir, "web"))
		if err != nil {
			if _, e := os.Stat(filepath.Join(dir, "ptt-server.new")); e == nil {
				t.Fatal("binary left staged")
			}
		}
		return err
	}
	if err := stage("v9.9.9"); err == nil || !strings.Contains(err.Error(), "another") {
		t.Fatalf("old release under a newer tag: %v", err)
	}
	if err := stage("v4.10.0"); err != nil {
		t.Fatalf("the release under its own tag: %v", err)
	}
	// A signature over SHA256SUMS alone (the old scheme) is not accepted.
	if err := checkSumsSignatureBytes(t, pub, priv, sums); err == nil {
		t.Fatal("a signature without the tag verified")
	}

	// The helper: the release service answering this server's version with
	// another release is refused before anything is downloaded.
	gh := newFakeGitHub(t)
	gh.files["SHA256SUMS"] = sums
	gh.latest = func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(releaseWithTag(gh, "v4.10.0", "SHA256SUMS", "SHA256SUMS.sig")))
	}
	prevV := Version
	Version = "v9.9.9"
	t.Cleanup(func() { Version = prevV })
	tr := &Transcriber{s: newWebTestServer(t), dir: t.TempDir()}
	if helperAssets() == nil {
		return
	}
	if _, err := tr.fetchHelpers(); err == nil || !strings.Contains(err.Error(), "answered") {
		t.Fatalf("helper from another release: %v", err)
	}
}

func checkSumsSignatureBytes(t *testing.T, pub ed25519.PublicKey, priv ed25519.PrivateKey, sums []byte) error {
	gh := newFakeGitHub(t)
	gh.files["SHA256SUMS"] = sums
	gh.files["SHA256SUMS.sig"] = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, sums)))
	u := gh.srv.URL + "/download/v4.10.0/"
	_, err := fetchReleaseSums(u+"SHA256SUMS", u+"SHA256SUMS.sig", "v4.10.0")
	return err
}

// Update backups: the newest five are kept, older ones deleted; other
// entries in the folder are left alone.
func TestUpdateBackupsPrunedToNewestFive(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 8; i++ {
		os.MkdirAll(filepath.Join(dir, "2026110"+string(rune('0'+i))+"-120000", "web"), 0o755)
	}
	os.Mkdir(filepath.Join(dir, "keep-me"), 0o755)
	gone := pruneUpdateBackups(dir, 5)
	if len(gone) != 3 {
		t.Fatalf("deleted %v", gone)
	}
	for _, n := range []string{"20261101-120000", "20261102-120000", "20261103-120000"} {
		if _, err := os.Stat(filepath.Join(dir, n)); !os.IsNotExist(err) {
			t.Fatalf("%s kept", n)
		}
	}
	for _, n := range []string{"20261104-120000", "20261108-120000", "keep-me"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Fatalf("%s deleted", n)
		}
	}
}
