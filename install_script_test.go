// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The binary's version has one source: the git tag, passed in with
// -X main.Version (install.sh, build.sh, the Dockerfile). A VERSION file
// next to it went stale for years (it said v3.3.0 at v4.10.1), so there is
// none, and nothing may read one.
func TestNoVersionFile(t *testing.T) {
	if _, err := os.Stat("VERSION"); err == nil {
		t.Fatal("a VERSION file is back; the version comes from the git tag only")
	}
	for _, f := range []string{"install.sh", "build.sh", "Dockerfile"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if regexp.MustCompile(`["/]VERSION["\s]|cat [^|]*VERSION`).Match(b) {
			t.Errorf("%s reads a VERSION file", f)
		}
	}
}

// install.sh reads the Go version from go.mod and states none of its own,
// builds without VCS stamping (git's ownership check must not stop an
// update), and does not open parent folders to everyone.
func TestInstallScriptRules(t *testing.T) {
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if m := regexp.MustCompile(`go1\.\d+|golang-go`).FindString(src); m != "" {
		t.Errorf("install.sh names a Go version or package (%q); it must come from go.mod", m)
	}
	for _, want := range []string{`"toolchain"`, "go.mod", "-buildvcs=false", "sha256sum -c", "-X main.Version="} {
		if !strings.Contains(src, want) {
			t.Errorf("install.sh lacks %q", want)
		}
	}
	for _, bad := range []string{"chmod o+x", "chown -R \"$SERVICE_USER", "chown -R $SERVICE_USER"} {
		if strings.Contains(src, bad) {
			t.Errorf("install.sh contains %q", bad)
		}
	}
	gomod, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^toolchain go\d+\.\d+\.\d+$`).Match(gomod) {
		t.Error("go.mod has no `toolchain goX.Y.Z` line for install.sh to read")
	}
}

// R-D5: install.sh builds from a clean copy of the sources (the tracked Go
// files with git; owner-checked Go files without), never in the install
// folder the service can write to; root never follows a link the service
// could plant, and its Python does not import from that folder.
func TestRD5InstallBuildsFromCleanCopy(t *testing.T) {
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	step4 := src[strings.Index(src, "# Step 4:"):strings.Index(src, "# Step 5:")]
	for _, want := range []string{
		`ls-files -z -- go.mod go.sum '*.go'`, // with git: tracked files only
		`! -L "$INSTALL_DIR/$f"`,              // no links
		`stat -c %U "$INSTALL_DIR/$f"`,        // owner check
		`tar -C "$BUILD_SRC" -xf -`,
		`env -C "$BUILD_SRC" "${GO_ENV[@]}" "$GO_BIN" mod download`,
		`env -C "$BUILD_SRC" "${GO_ENV[@]}" "$GO_BIN" build`,
	} {
		if !strings.Contains(step4, want) {
			t.Errorf("install.sh step 4 lacks %q", want)
		}
	}
	for _, line := range strings.Split(step4, "\n") {
		if strings.Contains(line, `"$GO_BIN" build`) && !strings.Contains(line, `-C "$BUILD_SRC"`) {
			t.Errorf("a build outside the clean copy: %s", strings.TrimSpace(line))
		}
	}
	if regexp.MustCompile(`python3 +-[^I]`).MatchString(src) {
		t.Error("install.sh runs python3 without -I in the install folder")
	}
	if strings.Contains(src, "chmod 640") || regexp.MustCompile(`(?m)^\s*cp [^\n]*privkey\.pem`).MatchString(src) {
		t.Error("install.sh copies the TLS key through a possible link or leaves it group-readable")
	}
	if !strings.Contains(src, `[ ! -L "$INSTALL_DIR/$f" ]`) || !strings.Contains(src, "chown -h") {
		t.Error("the data-file owner fix-up may follow a link")
	}
	if !strings.Contains(src, "LimitCORE=0") {
		t.Error("the service unit allows core dumps")
	}
}

// S-D4: every root operation install.sh makes on paths the service can
// write never follows a link the service could swap in: ownership with
// chown -h through find -execdir, modes as the file's owner, new files
// renamed into place from a root-owned temporary file, a link where
// config.json or a checkout folder belongs refused. (Exercised for real in
// an offline container; this keeps the rules from being edited away.)
func TestSD4InstallerRootNeverFollowsServiceLinks(t *testing.T) {
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, line := range strings.Split(src, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "#") {
			continue
		}
		if strings.Contains(l, "find ") && strings.Contains(l, "-exec ") && (strings.Contains(l, "chown") || strings.Contains(l, "chmod") || strings.Contains(l, "chgrp")) {
			t.Errorf("find -exec changes owner or mode (a swapped folder is followed): %s", l)
		}
		if strings.Contains(l, "-execdir chown") && !strings.Contains(l, "chown -h") {
			t.Errorf("chown without -h: %s", l)
		}
		if strings.Contains(l, "-execdir chmod") {
			t.Errorf("chmod as root through find: %s", l)
		}
		if regexp.MustCompile(`^chown "?\$`).MatchString(l) && !strings.Contains(l, `"$INSTALL_DIR"`) && !strings.Contains(l, "BUILD") && !strings.Contains(l, "TMP") {
			t.Errorf("chown that follows links on a service-writable path: %s", l)
		}
		if regexp.MustCompile(`cat > "?\$INSTALL_DIR`).MatchString(l) {
			t.Errorf("root writes through a path the service can replace: %s", l)
		}
	}
	for _, want := range []string{
		`if [ -L "$INSTALL_DIR/config.json" ]; then`,
		`mktemp "$INSTALL_DIR/.config.json.XXXXXX"`,
		`mv -fT "$CONF_TMP" "$INSTALL_DIR/config.json"`,
		`as_user "$SERVICE_USER" chmod 600 "$INSTALL_DIR/$f"`,
		`stat -c %h "$INSTALL_DIR/$f"`,
		`[ -L "$INSTALL_DIR/$sub" ]`,
		`grep -qm1 -E '^package [A-Za-z_][A-Za-z0-9_]*'`,
		`os.O_NOFOLLOW`,
		`if [ "$UNIT_EXISTED" = 0 ] || [ -f "$SUDOERS_FILE" ]; then`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("install.sh lacks %q", want)
		}
	}
	if regexp.MustCompile(`(?m)^\s*rm -f "\$INSTALL_DIR/fullchain.pem"`).MatchString(src) {
		t.Error("certificate copies written to a name the service can re-create")
	}
}

// T-D5: install.sh run as root could be stopped, hung or misled by the
// service account: a folder at its fixed work-file name stopped it, a named
// pipe at config.json hung it, a link swapped into web/ during the run had
// its target's mode changed, and a hard link in web/ got the service group.
// The pieces that can run without root are run here; the rest are kept from
// being edited away.
func TestTD5InstallerNotStoppedOrMisledByServiceAccount(t *testing.T) {
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Contains(src, `"$INSTALL_DIR/.ptt-server.install"`) {
		t.Error("install.sh still uses a fixed work-file name the service can take")
	}
	for _, want := range []string{
		`PTT_TMP="$(mktemp "$INSTALL_DIR/.ptt-server.install.XXXXXX")"`,
		`mv -fT "$PTT_TMP" "$INSTALL_DIR/ptt-server"`,
		`if [ -e "$INSTALL_DIR/config.json" ] && [ ! -f "$INSTALL_DIR/config.json" ]; then`,
		`-mindepth 1 ! -type d -links 1 -execdir chgrp -h`,
		`os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("install.sh lacks %q", want)
		}
	}
	// Every read of config.json after it may exist goes through config_text.
	for i, line := range strings.Split(src, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "#") || strings.Contains(l, "config_text") {
			continue
		}
		if regexp.MustCompile(`(grep|sed|cat|head)\b[^|]*"\$INSTALL_DIR/config.json"`).MatchString(l) {
			t.Errorf("install.sh:%d reads config.json without config_text: %s", i+1, l)
		}
	}

	// NOFOLLOW_CHMOD, run for real (as this user, on files it owns).
	m := regexp.MustCompile(`(?s)\nNOFOLLOW_CHMOD='(.*?)'\n`).FindStringSubmatch(src)
	if m == nil {
		t.Fatal("install.sh has no NOFOLLOW_CHMOD")
	}
	if _, err := exec.LookPath("python3"); err == nil {
		dir := t.TempDir()
		private := filepath.Join(t.TempDir(), "private.key")
		os.WriteFile(private, []byte("k"), 0o600)
		plain := filepath.Join(dir, "page.html")
		os.WriteFile(plain, []byte("p"), 0o600)
		link := filepath.Join(dir, "swapped")
		os.Symlink(private, link)
		hard := filepath.Join(dir, "hard")
		os.Link(private, hard)
		sub := filepath.Join(dir, "sub")
		os.Mkdir(sub, 0o700)
		out, err := exec.Command("python3", "-I", "-c", m[1], "g+r", plain, link, hard).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "swapped") || !strings.Contains(string(out), "hard") {
			t.Fatalf("link or hard link not reported: %v %s", err, out)
		}
		mode := func(p string) os.FileMode { fi, _ := os.Stat(p); return fi.Mode().Perm() }
		if mode(private) != 0o600 {
			t.Fatalf("the file behind a link or hard link was changed: %v", mode(private))
		}
		if mode(plain) != 0o640 {
			t.Fatalf("a plain file was not changed: %v", mode(plain))
		}
		if out, err := exec.Command("python3", "-I", "-c", m[1], "g+rwx", sub).CombinedOutput(); err != nil || mode(sub) != 0o770 {
			t.Fatalf("folder: %v %s %v", err, out, mode(sub))
		}
	}

	// config_text, run for real: a named pipe does not hang it (needs
	// timeout(1), as on the Linux systems install.sh runs on).
	fn := regexp.MustCompile(`(?ms)^config_text\(\) \{.*?^\}\n`).FindString(src)
	if fn == "" {
		t.Fatal("install.sh has no config_text")
	}
	if _, err := exec.LookPath("timeout"); err == nil {
		dir := t.TempDir()
		if err := exec.Command("mkfifo", filepath.Join(dir, "config.json")).Run(); err != nil {
			t.Skip("mkfifo:", err)
		}
		c := exec.Command("bash", "-c", fn+`INSTALL_DIR="$1"; config_text | grep -q x; echo done`, "x", dir)
		done := make(chan []byte, 1)
		go func() { out, _ := c.CombinedOutput(); done <- out }()
		select {
		case out := <-done:
			if !strings.Contains(string(out), "done") {
				t.Fatalf("config_text: %s", out)
			}
		case <-time.After(20 * time.Second):
			c.Process.Kill()
			t.Fatal("config_text hung on a named pipe")
		}
	}
}
