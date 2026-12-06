// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The GUI updater used to always download "ptt-server-linux" (amd64), which on
// an aarch64 Raspberry Pi installed a binary that could not execute — and the
// checksum fallback verified it happily, so the failure surfaced only as a
// dead service after restart.
func TestArchBinaryAssetMatchesThisMachine(t *testing.T) {
	got := archBinaryAsset()
	want := "ptt-server-linux"
	if runtime.GOARCH == "arm64" {
		want = "ptt-server-linux-arm64"
	}
	if got != want {
		t.Fatalf("archBinaryAsset() = %q on GOARCH=%s, want %q", got, runtime.GOARCH, want)
	}
}

// Both release asset names must be reachable, so a release that ships only one
// of them is still resolvable rather than silently yielding an empty name.
func TestArchBinaryAssetIsAKnownReleaseAsset(t *testing.T) {
	known := map[string]bool{
		"ptt-server-linux":       true,
		"ptt-server-linux-arm64": true,
	}
	if !known[archBinaryAsset()] {
		t.Fatalf("archBinaryAsset() = %q, which is not a published release asset", archBinaryAsset())
	}
}

// pretendLinuxServer: the updater installs as for a Linux server with this
// machine's processor, for the length of the test.
func pretendLinuxServer(t *testing.T) {
	prev := updateMachine
	updateMachine.goos, updateMachine.goarch = "linux", runtime.GOARCH
	t.Cleanup(func() { updateMachine = prev })
}

// fakeProgram is a 64-bit ELF header for goos/goarch ("linux" only)
// followed by payload: enough for the updater's machine check.
func fakeProgram(goos, goarch string, payload string) []byte {
	h := make([]byte, 64)
	copy(h, "\x7fELF")
	h[4], h[5], h[6] = 2, 1, 1 // 64-bit, little-endian, version 1
	machine := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64, "arm": elf.EM_ARM}[goarch]
	binary.LittleEndian.PutUint16(h[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(h[18:], uint16(machine))
	binary.LittleEndian.PutUint32(h[20:], 1)
	binary.LittleEndian.PutUint16(h[52:], 64) // header size
	if goos != "linux" {
		copy(h, "\xcf\xfa\xed\xfe") // a Mach-O magic, not ELF
	}
	return append(h, payload...)
}

// T-D3: an ARM64 server offered a release without its own program fell
// back to the generic name, which is the x86-64 program, and installed it
// (checksum and signature genuine); the service then could not start. Now
// the plan refuses a release without this machine's file (the generic names
// are a fallback on x86-64 only), and a downloaded program for another
// processor or system is refused before anything is installed.
func TestTD3UpdaterRefusesProgramForAnotherMachine(t *testing.T) {
	prev := updateMachine
	t.Cleanup(func() { updateMachine = prev })
	release := func(names ...string) *GitHubRelease {
		var assets []map[string]string
		for _, n := range names {
			assets = append(assets, map[string]string{"name": n, "browser_download_url": releaseDownloadPrefix + "v9.9.9/" + n})
		}
		raw, _ := json.Marshal(map[string]interface{}{"tag_name": "v9.9.9", "assets": assets})
		rel := &GitHubRelease{}
		json.Unmarshal(raw, rel)
		return rel
	}

	// ARM64 server, release without the ARM64 program: refused.
	updateMachine.goos, updateMachine.goarch = "linux", "arm64"
	for _, names := range [][]string{{"ptt-server-linux", "SHA256SUMS"}, {"ptt-server", "SHA256SUMS"}, {"ptt-server-linux", "ptt-server", "SHA256SUMS"}} {
		if p, err := planFromRelease(release(names...)); err == nil || !strings.Contains(err.Error(), "no server program for this machine") {
			t.Fatalf("arm64, release %v: plan %+v, err %v", names, p, err)
		}
	}
	if p, err := planFromRelease(release("ptt-server-linux", "ptt-server-linux-arm64", "SHA256SUMS")); err != nil || p.BinaryName != "ptt-server-linux-arm64" {
		t.Fatalf("arm64 with its own program: %+v %v", p, err)
	}
	if n := binaryNames("ptt-server-linux-arm64"); len(n) != 1 {
		t.Fatalf("arm64 accepts the checksum line of %v", n)
	}
	// x86-64: the older generic names still work.
	updateMachine.goos, updateMachine.goarch = "linux", "amd64"
	if p, err := planFromRelease(release("ptt-server", "SHA256SUMS")); err != nil || p.BinaryName != "ptt-server" {
		t.Fatalf("amd64 with the generic name: %+v %v", p, err)
	}
	// A machine releases have no program for: refused with the reason.
	for _, m := range [][2]string{{"darwin", "arm64"}, {"linux", "arm"}} {
		updateMachine.goos, updateMachine.goarch = m[0], m[1]
		if _, err := planFromRelease(release("ptt-server-linux", "ptt-server-linux-arm64", "ptt-server", "SHA256SUMS")); err == nil ||
			!strings.Contains(err.Error(), "this machine is "+m[0]+"/"+m[1]) {
			t.Fatalf("%v: %v", m, err)
		}
	}

	// The downloaded program itself is checked.
	dir := t.TempDir()
	write := func(b []byte) string {
		p := filepath.Join(dir, "prog")
		os.WriteFile(p, b, 0o755)
		return p
	}
	if err := checkProgramFor(write(fakeProgram("linux", "amd64", "x")), "linux", "arm64"); err == nil || !strings.Contains(err.Error(), "another processor") {
		t.Fatalf("x86-64 program on arm64: %v", err)
	}
	if err := checkProgramFor(write(fakeProgram("darwin", "arm64", "x")), "linux", "arm64"); err == nil || !strings.Contains(err.Error(), "not a Linux program") {
		t.Fatalf("macOS program on Linux: %v", err)
	}
	if err := checkProgramFor(write([]byte("#!/bin/sh\n")), "linux", "amd64"); err == nil {
		t.Fatal("a script was accepted as the server program")
	}
	for _, arch := range []string{"amd64", "arm64"} {
		if err := checkProgramFor(write(fakeProgram("linux", arch, "x")), "linux", arch); err != nil {
			t.Fatalf("%s program on %s: %v", arch, arch, err)
		}
	}
}
