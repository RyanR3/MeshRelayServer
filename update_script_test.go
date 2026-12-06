// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// T-D6: update.sh stopped the service, then failed to copy the program and
// left the service stopped; run as root with --rollback it wrote the backup
// program through a link planted at ptt-server. It is run here for real
// with stand-ins for sudo and systemctl (GNU mv needed: Linux).
func TestTD6UpdateScriptSafe(t *testing.T) {
	if out, err := exec.Command("bash", "-c", `d=$(mktemp -d) && touch "$d/a" && mv -T "$d/a" "$d/b" && rm -rf "$d"`).CombinedOutput(); err != nil {
		t.Skipf("needs bash and GNU mv (-T): %s", out)
	}
	script, err := os.ReadFile("update.sh")
	if err != nil {
		t.Fatal(err)
	}
	setup := func() (install, log string, run func(args ...string) (string, error)) {
		root := t.TempDir()
		install = filepath.Join(root, "install")
		bin := filepath.Join(root, "bin")
		log = filepath.Join(root, "systemctl.log")
		os.MkdirAll(filepath.Join(install, "web"), 0o755)
		os.MkdirAll(bin, 0o755)
		os.WriteFile(filepath.Join(install, "update.sh"), script, 0o755)
		os.WriteFile(filepath.Join(install, "ptt-server"), []byte("old program"), 0o755)
		os.WriteFile(filepath.Join(install, "web", "index.html"), []byte("old page"), 0o644)
		os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/bash\n[ \"$1\" = -v ] && exit 0\nexec \"$@\"\n"), 0o755)
		os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/bash\necho \"$1\" >> '"+log+"'\n"), 0o755)
		run = func(args ...string) (string, error) {
			c := exec.Command("bash", append([]string{filepath.Join(install, "update.sh")}, args...)...)
			c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "HOME="+root)
			out, err := c.CombinedOutput()
			return string(out), err
		}
		return
	}
	lastServiceAction := func(log string) string {
		b, _ := os.ReadFile(log)
		lines := strings.Fields(string(b))
		state := "running"
		for _, l := range lines {
			if l == "stop" {
				state = "stopped"
			} else if l == "start" {
				state = "running"
			}
		}
		return state
	}
	newFiles := func(root string) string {
		upd := filepath.Join(root, "upd")
		os.MkdirAll(filepath.Join(upd, "web"), 0o755)
		os.WriteFile(filepath.Join(upd, "ptt-server"), []byte("new program"), 0o755)
		os.WriteFile(filepath.Join(upd, "web", "index.html"), []byte("new page"), 0o644)
		return upd
	}

	// A normal update.
	install, log, run := setup()
	out, err := run(newFiles(filepath.Dir(install)))
	if b, _ := os.ReadFile(filepath.Join(install, "ptt-server")); err != nil || string(b) != "new program" {
		t.Fatalf("update: %v %s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(install, "web", "index.html")); string(b) != "new page" || lastServiceAction(log) != "running" {
		t.Fatalf("update: web %q, service %s", b, lastServiceAction(log))
	}

	// The program cannot be written in place (read-only file): the update
	// still works by renaming, and the service runs.
	install, log, run = setup()
	os.Chmod(filepath.Join(install, "ptt-server"), 0o555)
	out, err = run(newFiles(filepath.Dir(install)))
	if s := lastServiceAction(log); s != "running" {
		t.Fatalf("read-only program: service left %s (err %v): %s", s, err, out)
	}

	// A failure once the service is stopped (the program's place is taken
	// by a folder): the service is started again, the old web files stay.
	install, log, run = setup()
	os.Remove(filepath.Join(install, "ptt-server"))
	os.MkdirAll(filepath.Join(install, "ptt-server", "x"), 0o755)
	out, err = run(newFiles(filepath.Dir(install)))
	if err == nil {
		t.Fatalf("update over a folder succeeded: %s", out)
	}
	if s := lastServiceAction(log); s != "running" {
		t.Fatalf("failed update: service left %s: %s", s, out)
	}

	// Rollback with a link planted at ptt-server: the link is replaced, the
	// file it points to is not written.
	install, log, run = setup()
	victim := filepath.Join(filepath.Dir(install), "victim")
	os.WriteFile(victim, []byte("not to be touched"), 0o644)
	os.MkdirAll(filepath.Join(install, "backups", "20260101-000000"), 0o755)
	os.WriteFile(filepath.Join(install, "backups", "20260101-000000", "ptt-server"), []byte("backup program"), 0o755)
	os.Remove(filepath.Join(install, "ptt-server"))
	os.Symlink(victim, filepath.Join(install, "ptt-server"))
	out, err = run("--rollback")
	if b, _ := os.ReadFile(victim); string(b) != "not to be touched" {
		t.Fatalf("rollback wrote through the link: %q (%v) %s", b, err, out)
	}
	if fi, e := os.Lstat(filepath.Join(install, "ptt-server")); e != nil || !fi.Mode().IsRegular() || err != nil {
		t.Fatalf("rollback: %v %v %s", e, err, out)
	}
	if lastServiceAction(log) != "running" {
		t.Fatal("rollback left the service stopped")
	}
	// A backup folder or program that is a link is refused, nothing stopped.
	install, log, run = setup()
	os.MkdirAll(filepath.Join(install, "backups"), 0o755)
	os.WriteFile(filepath.Join(filepath.Dir(install), "evil"), []byte("evil"), 0o755)
	os.MkdirAll(filepath.Join(install, "backups", "20260102-000000"), 0o755)
	os.Symlink(filepath.Join(filepath.Dir(install), "evil"), filepath.Join(install, "backups", "20260102-000000", "ptt-server"))
	if out, err = run("--rollback"); err == nil || !strings.Contains(out, "symbolic link") {
		t.Fatalf("rollback from a linked program: %v %s", err, out)
	}
	if b, _ := os.ReadFile(log); len(b) != 0 {
		t.Fatalf("service touched before the refusal: %s", b)
	}
}
