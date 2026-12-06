// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The status page's next_run is when the loop's next pass really is (one
// interval after the last pass), not a fixed 15 s after it.
func TestDirSyncNextRunIsTheRealNextPass(t *testing.T) {
	prev := dirSyncFirstPassDelay
	dirSyncFirstPassDelay = 20 * time.Millisecond
	defer func() { dirSyncFirstPassDelay = prev }()
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(3101, "3101fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	s.dsync.mu.Lock()
	s.dsync.state.Last = nil
	s.dsync.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.directorySyncLoop()
		close(done)
	}()
	defer func() {
		close(s.shutdown)
		<-done
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		s.dsync.mu.Lock()
		last := s.dsync.state.Last
		s.dsync.mu.Unlock()
		if last != nil && last.Trigger == "schedule" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the loop ran no pass")
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitDirIdle(t, s)
	time.Sleep(100 * time.Millisecond) // the loop is back waiting
	rec := doReq(h, "GET", "/api/directory-sync", "super", "")
	mustCode(t, rec, 200, "status")
	var st struct {
		NextRun string `json:"next_run"`
	}
	json.Unmarshal(rec.Body.Bytes(), &st)
	next, err := time.Parse(time.RFC3339, st.NextRun)
	if err != nil {
		t.Fatalf("next_run %q: %v", st.NextRun, err)
	}
	interval := s.config.DirectorySync.interval()
	if until := time.Until(next); until < interval-5*time.Second || until > interval+time.Second {
		t.Fatalf("next_run is %v away, want about %v (the interval)", until, interval)
	}
}

// The display name of a synced account is the directory's: an admin's edit
// is refused, and a new name in the directory is still set by the pass.
func TestDirSyncDisplayNameFollowsTheDirectoryOnly(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(3201, "3201fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "PUT", "/api/users/3201fire?agency=county-fire", "super", `{"name":"Local Label"}`), 409, "display name edit")
	fake.set(func(f *fakeAuthentik) { f.user(3201)["name"] = "Engine 3201" })
	mustPass(t, s, "ok")
	if u := syncedUser(s, 3201); u == nil || u.Name != "Engine 3201" {
		t.Fatalf("the pass did not set the directory's name: %+v", u)
	}
}

// The sync's own file lost while nothing changed in the directory: the
// first pass has nothing to hold, so the restart ends by itself (no "Apply
// this once" for zero changes); with a change it is still held.
func TestDirSyncRestartedWithNothingToHoldClears(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(3301, "3301fire", pFire, true), akUserRec(3302, "3302fire", pFire, true))
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pFire+"/link", "super", `{"agency":"a1"}`), 200, "link")
	mustPass(t, s, "ok")

	dirSyncForgetState(t, s)
	if !strings.Contains(recheckNotices(h), "directory_sync_restarted") {
		t.Fatal("no notice before the first pass")
	}
	res := mustPass(t, s, "ok")
	if res.Counts["held"] != 0 || !strings.Contains(res.Note, "nothing to confirm") {
		t.Fatalf("first pass: %+v", res)
	}
	if n := recheckNotices(h); strings.Contains(n, "directory_sync_restarted") || strings.Contains(n, "directory_sync_paused") {
		t.Fatalf("notices after a first pass with nothing to hold: %s", n)
	}
	if on := dirStateOnDisk(t, s); on.Restarted != "" || on.Paused != nil {
		t.Fatalf("state: %+v", on)
	}
	acts, _ := json.Marshal(s.activityLog.GetRecent(5))
	if !strings.Contains(string(acts), "decided again") {
		t.Fatalf("activity: %s", acts)
	}

	// Lost again, and this time the directory deactivated someone: held.
	dirSyncForgetState(t, s)
	fake.set(func(f *fakeAuthentik) { f.user(3302)["is_active"] = false })
	res = mustPass(t, s, "paused")
	if res.Counts["held"] != 1 || syncedUser(s, 3302).Disabled != nil {
		t.Fatalf("held pass: %+v", res)
	}
	if !strings.Contains(recheckNotices(h), "directory_sync_restarted") {
		t.Fatal("no restart notice while a change is held")
	}
}

// Log wording: an enable (which has no reason) is logged without empty
// parentheses; a sync switched on says so at start with the host only.
func TestDirSyncLogWording(t *testing.T) {
	s, _, h, fake, _ := dirSyncSetup(t, akUserRec(3401, "3401fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) { f.user(3401)["is_active"] = false })
	mustPass(t, s, "ok")
	logs := captureLog(t)
	fake.set(func(f *fakeAuthentik) { f.user(3401)["is_active"] = true })
	mustPass(t, s, "ok")
	out := logs.String()
	if !strings.Contains(out, `Directory sync: enabled "3401fire" [county-fire]`) || strings.Contains(out, "()") {
		t.Fatalf("enable line:\n%s", out)
	}

	s.config.DirectorySync.AuthentikURL += "/some/path"
	s.config.DirectorySync.IntervalS = 120
	s.dirSyncLogStart()
	u, _ := url.Parse(s.config.DirectorySync.AuthentikURL)
	out = logs.String()
	if !strings.Contains(out, "Directory sync: on, reading \""+u.Host+"\" every 120 s") ||
		strings.Contains(out, "/some/path") || strings.Contains(out, testDirToken) {
		t.Fatalf("start line:\n%s", out)
	}
}

// A synced account whose external ID was cleared is a local account: the
// directory user with its login name is not created again, and a notice
// counts such users (pointing at the list) until none remain.
func TestDirSyncLocalNameNotice(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(3501, "3501fire", pFire, true), akUserRec(3502, "3502fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	if n := recheckNotices(h); strings.Contains(n, "directory_sync_local_names") {
		t.Fatalf("notice with nothing skipped: %s", n)
	}
	for _, name := range []string{"3501fire", "3502fire"} {
		mustCode(t, doReq(h, "PUT", "/api/users/"+name+"/external-id?agency=county-fire", "super", `{"external_source":"","external_id":""}`), 200, "clear "+name)
	}
	res := mustPass(t, s, "ok")
	if res.Counts["local_name"] != 2 {
		t.Fatalf("counts: %v", res.Counts)
	}
	n := recheckNotices(h)
	if !strings.Contains(n, "directory_sync_local_names") || !strings.Contains(n, "2 directory users are not managed because a local account has their login name") ||
		!strings.Contains(n, "show_dsync_skipped") {
		t.Fatalf("notices: %s", n)
	}
	mustCode(t, doReq(h, "DELETE", "/api/users/3501fire?agency=county-fire", "super", ""), 200, "delete the local account")
	mustPass(t, s, "ok")
	if n := recheckNotices(h); !strings.Contains(n, "1 directory user is not managed") {
		t.Fatalf("notices after one was resolved: %s", n)
	}
	mustCode(t, doReq(h, "DELETE", "/api/users/3502fire?agency=county-fire", "super", ""), 200, "delete the local account")
	mustPass(t, s, "ok")
	if n := recheckNotices(h); strings.Contains(n, "directory_sync_local_names") {
		t.Fatalf("the notice stays with none left: %s", n)
	}
	if syncedUser(s, 3501) == nil || syncedUser(s, 3502) == nil {
		t.Fatal("the directory users were not created once the names were free")
	}
}

// The directory's radio callsign: a change is in the activity log, and the
// Users page gets it as its own field. The account's phone callsign rules
// are not touched by it.
func TestDirSyncDirectoryCallsignChangeLogged(t *testing.T) {
	rec := akUserRec(3601, "3601fire", pFire, true)
	rec["attributes"].(map[string]interface{})["radio_callsign"] = "ENGINE 36"
	s, _, h, fake, _ := dirSyncSetup(t, rec)
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	acts, _ := json.Marshal(s.activityLog.GetRecent(50))
	if strings.Contains(string(acts), "Radio callsign in the directory changed") {
		t.Fatalf("a new account's callsign logged as a change: %s", acts)
	}
	fake.set(func(f *fakeAuthentik) {
		f.user(3601)["attributes"].(map[string]interface{})["radio_callsign"] = "ENGINE 37"
	})
	mustPass(t, s, "ok")
	mustPass(t, s, "ok") // no change: no second entry
	acts, _ = json.Marshal(s.activityLog.GetRecent(50))
	if strings.Count(string(acts), `Radio callsign in the directory changed from \"ENGINE 36\" to \"ENGINE 37\" by directory sync`) != 1 {
		t.Fatalf("activity: %s", acts)
	}
	var users []map[string]interface{}
	json.Unmarshal(doReq(h, "GET", "/api/users?agency=county-fire", "super", "").Body.Bytes(), &users)
	found := false
	for _, u := range users {
		if u["username"] == "3601fire" {
			found = u["directory_callsign"] == "ENGINE 37" && u["directory"] == true
		}
	}
	if !found {
		t.Fatalf("users page: %v", users)
	}
}
