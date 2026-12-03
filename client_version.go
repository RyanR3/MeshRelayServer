// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The client name a phone sends in its encrypted sign-in (the last field of
// the 0x42 plaintext): "<kind> <version>", e.g. "android 4.4.0", "ios 1.2.0",
// "meshpttd 1.5.0", or the bare kind ("atak-plugin", "pi-bridge",
// "gateway-app", "ios" from apps that send no version). A "/" is accepted
// in place of the space. See docs/SECURE_PROTOCOL.md, "Client name".

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// parseClientName splits a client name into its kind (lowercase, the token
// before the first space or slash) and its version numbers (nil when there
// is no parseable version: dotted digits, anything after them ignored).
func parseClientName(name string) (kind string, version []int) {
	name = strings.ToLower(strings.TrimSpace(name))
	i := strings.IndexAny(name, " /")
	if i < 0 {
		return name, nil
	}
	kind, rest := name[:i], strings.TrimLeft(name[i+1:], " /")
	// The leading dotted number: "4.4.0", "4.4.0-rc1", "1.5 (77)".
	end := 0
	for end < len(rest) && (rest[end] >= '0' && rest[end] <= '9' || rest[end] == '.') {
		end++
	}
	num := strings.Trim(rest[:end], ".")
	if num == "" {
		return kind, nil
	}
	for _, p := range strings.Split(num, ".") {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 1_000_000 {
			return kind, nil
		}
		version = append(version, v)
		if len(version) == 4 {
			break
		}
	}
	return kind, version
}

// --- minimum app versions (optional) -------------------------------------------
//
// An operator who makes an app update mandatory sets min_client_versions
// ({"android": "4.4.0", "ios": "1.2.0"}); a phone of that kind below it is
// refused at sign-in, after its password was proved, with a message the
// apps show as is. It is not a failed sign-in: nothing counts toward a
// lockout and a QR code is not used up. Only the Android and iOS apps are
// checked: bridges, gateways and the ATAK plugin never are.

// versionCheckedKinds: the client kinds min_client_versions may name.
var versionCheckedKinds = map[string]bool{"android": true, "ios": true}

// parseMinVersion parses a minimum such as "4.4.0".
func parseMinVersion(v string) ([]int, bool) {
	k, ver := parseClientName("x " + strings.TrimSpace(v))
	if k != "x" || len(ver) == 0 {
		return nil, false
	}
	return ver, true
}

// versionLess: a < b, missing parts read as 0.
func versionLess(a, b []int) bool {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			return x < y
		}
	}
	return false
}

// tooOldMessage: the refusal for a client that sent clientName, or "" when
// it may sign in. Caller holds s.mu (reads the config).
func (s *Server) tooOldMessageLocked(clientName string) string {
	if s.config == nil || len(s.config.MinClientVersions) == 0 {
		return ""
	}
	kind, ver := parseClientName(clientName)
	if !versionCheckedKinds[kind] {
		return ""
	}
	minText := strings.TrimSpace(s.config.MinClientVersions[kind])
	min, ok := parseMinVersion(minText)
	if !ok {
		return ""
	}
	if ver == nil {
		if !s.config.RefuseUnversionedClients {
			return ""
		}
	} else if !versionLess(ver, min) {
		return ""
	}
	return "This server needs MeshRelay " + minText + " or later. Update MeshRelay."
}

// setMinClientVersions is the dashboard / API setter: kinds android and ios
// only, each a dotted version or "" (no minimum).
func setMinClientVersions(dst *Config, raw json.RawMessage) error {
	t := bytes.TrimSpace(raw)
	if string(t) == "null" {
		dst.MinClientVersions = nil
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(t, &m); err != nil {
		return fmt.Errorf(`must be like {"android": "4.4.0", "ios": "1.2.0"}`)
	}
	out := map[string]string{}
	for k, v := range m {
		k = strings.ToLower(strings.TrimSpace(k))
		if !versionCheckedKinds[k] {
			return fmt.Errorf("can name android and ios only (not %q)", k)
		}
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := parseMinVersion(v); !ok || len(v) > 20 || strings.Trim(v, "0123456789.") != "" {
			return fmt.Errorf("%s: %q is not a version such as 4.4.0", k, v)
		}
		out[k] = v
	}
	if len(out) == 0 {
		out = nil
	}
	dst.MinClientVersions = out // replaced, never changed in place
	return nil
}
