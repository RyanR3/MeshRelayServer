// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// POST /api/config: the settings a super admin may change from the dashboard
// or the API, and the server's capacity (max_clients).
//
// Only the keys in configEditable can be changed through the API. Paths,
// ports, bind addresses, TLS files, proxy trust, the SIP gateway, debug
// switches and the like stay in config.json (or the environment): a
// dashboard session that could change web_dir could make the server serve
// any file on the machine after its next restart. A request may still carry
// any other key with its CURRENT value (so a client that sends back what
// GET /api/config returned keeps working); a different value for one of them
// is refused, and nothing is changed.
//
// Changes are applied under the server lock, take effect at once, and are
// saved to the file given with -config.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type configSetter func(dst *Config, raw json.RawMessage) error

func setNonNegInt(field func(*Config) *int, max int) configSetter {
	return func(dst *Config, raw json.RawMessage) error {
		v, err := decodeOptionalInt(raw)
		if err != nil || v < 0 || v > max {
			return fmt.Errorf("must be a whole number from 0 to %d", max)
		}
		*field(dst) = v
		return nil
	}
}

// decodeOptionalInt: a number, or null / "" for 0.
func decodeOptionalInt(raw json.RawMessage) (int, error) {
	t := bytes.TrimSpace(raw)
	if string(t) == "null" || string(t) == `""` {
		return 0, nil
	}
	var v int
	if err := json.Unmarshal(t, &v); err != nil {
		return 0, err
	}
	return v, nil
}

func setBool(field func(*Config) *bool) configSetter {
	return func(dst *Config, raw json.RawMessage) error {
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("must be true or false")
		}
		*field(dst) = v
		return nil
	}
}

// configEditable: key -> how a new value is checked and applied.
var configEditable = map[string]configSetter{
	"max_clients":                setNonNegInt(func(c *Config) *int { return &c.MaxClients }, 1000000),
	"max_channels":               setNonNegInt(func(c *Config) *int { return &c.MaxChannels }, 100000),
	"recording_retention_days":   setNonNegInt(func(c *Config) *int { return &c.RecordingRetentionDays }, 3650),
	"dir_channels_per_agency":    setNonNegInt(func(c *Config) *int { return &c.DirChannelsPerAgency }, 100000),
	"dir_map_markers_max":        setNonNegInt(func(c *Config) *int { return &c.DirMapMarkersMax }, 100000),
	"guest_events_per_agency":    setNonNegInt(func(c *Config) *int { return &c.GuestEventsPerAgency }, 100000),
	"lmr_bridges_per_agency":     setNonNegInt(func(c *Config) *int { return &c.LMRBridgesPerAgency }, 1000),
	"adhoc_group_audio_tag":      setBool(func(c *Config) *bool { return &c.AdhocGroupAudioTag }),
	"min_client_versions":        setMinClientVersions, // client_version.go
	"refuse_unversioned_clients": setBool(func(c *Config) *bool { return &c.RefuseUnversionedClients }),
	"extended_channels":          setBool(func(c *Config) *bool { return &c.ExtendedChannels }),
	"log_level": func(dst *Config, raw json.RawMessage) error {
		var v string
		if json.Unmarshal(raw, &v) != nil {
			return fmt.Errorf("must be text")
		}
		switch v = strings.ToUpper(strings.TrimSpace(v)); v {
		case "DEBUG", "INFO", "WARN", "ERROR":
			dst.LogLevel = v
			return nil
		}
		return fmt.Errorf("must be DEBUG, INFO, WARN or ERROR")
	},
	"mcptt_domain": func(dst *Config, raw json.RawMessage) error {
		var v string
		if json.Unmarshal(raw, &v) != nil || len(v) > 253 || strings.ContainsAny(v, " /\\:@<>\"'`") {
			return fmt.Errorf("must be a domain name")
		}
		dst.McpttDomain = strings.TrimSpace(v)
		return nil
	},
	"cross_agency_emergency": func(dst *Config, raw json.RawMessage) error {
		if string(bytes.TrimSpace(raw)) == "null" {
			dst.CrossAgencyEmergency = nil
			return nil
		}
		var v bool
		if json.Unmarshal(raw, &v) != nil {
			return fmt.Errorf("must be true, false or null")
		}
		dst.CrossAgencyEmergency = &v
		return nil
	},
}

// configEditableKeys, sorted (for messages and the API reply).
func configEditableKeys() []string {
	keys := make([]string, 0, len(configEditable))
	for k := range configEditable {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !isSuperAdmin(s.getSession(r)) {
		writeJSONError(w, http.StatusForbidden, "super admin access required")
		return
	}
	var req map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid config")
		return
	}

	s.mu.Lock()
	cur, _ := json.Marshal(s.config)
	var current map[string]json.RawMessage
	json.Unmarshal(cur, &current)
	next := *s.config
	var refused, bad []string
	var changed []string
	for k, raw := range req {
		set, ok := configEditable[k]
		if !ok {
			if !sameJSON(raw, current[k]) {
				refused = append(refused, k)
			}
			continue
		}
		if err := set(&next, raw); err != nil {
			bad = append(bad, k+" "+err.Error())
			continue
		}
		changed = append(changed, k)
	}
	if len(refused) > 0 || len(bad) > 0 {
		s.mu.Unlock()
		sort.Strings(refused)
		sort.Strings(bad)
		msg := ""
		if len(refused) > 0 {
			msg = "these settings cannot be changed through the API (edit config.json on the server): " + strings.Join(refused, ", ")
		}
		if len(bad) > 0 {
			if msg != "" {
				msg += "; "
			}
			msg += strings.Join(bad, "; ")
		}
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"error": msg, "refused": refused, "editable": configEditableKeys()})
		return
	}
	// Copy back only what may change: the Config value is shared by every
	// reader, so it is updated in place, never replaced.
	for _, k := range changed {
		configEditable[k](s.config, req[k])
	}
	s.selfEnrollConfigChangedLocked() // self_enroll.go: switched off ends the page's codes
	s.mu.Unlock()

	if err := s.saveConfig(); err != nil {
		log.Printf("Saving the config: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "the settings were applied but could not be saved")
		return
	}
	if len(changed) > 0 {
		sort.Strings(changed)
		sess := s.getSession(r)
		log.Printf("Config changed by %q: %s", sess.Username, strings.Join(changed, ", "))
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// sameJSON: a and b encode the same value (b may be missing: then a must be
// an empty value).
func sameJSON(a, b json.RawMessage) bool {
	var va, vb interface{}
	if json.Unmarshal(a, &va) != nil {
		return false
	}
	if len(b) == 0 {
		switch x := va.(type) {
		case nil:
			return true
		case string:
			return x == ""
		case bool:
			return !x
		case float64:
			return x == 0
		case []interface{}:
			return len(x) == 0
		case map[string]interface{}:
			return len(x) == 0
		}
		return false
	}
	if json.Unmarshal(b, &vb) != nil {
		return false
	}
	ja, _ := json.Marshal(va)
	jb, _ := json.Marshal(vb)
	return bytes.Equal(ja, jb)
}

// --- capacity (max_clients) --------------------------------------------------
//
// max_clients caps the client records in s.clients: every callsign a phone
// joins under (normally one, at most maxCallsignsPerSession), every radio
// gateway login, and every open dispatch console. A JOIN that would make a
// new record past the cap is refused; consoles are never refused. 0 = no
// limit.

const (
	capacityWarnPercent = 80
	capacityLogWindow   = 10 * time.Minute
)

type capacityNotes struct {
	mu          sync.Mutex
	warned      bool      // the 80% line has been logged (re-armed below 70%)
	refusedAt   time.Time // start of the window whose first refusal was logged
	refusedSeen int       // refusals in that window
}

// noteClientCount logs, once, that usage crossed 80% of max_clients.
// Caller holds s.mu.
func (s *Server) noteClientCountLocked() {
	max := s.config.MaxClients
	if max <= 0 {
		return
	}
	n := len(s.clients)
	c := &s.capNotes
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case !c.warned && n*100 >= max*capacityWarnPercent:
		c.warned = true
		log.Printf("Capacity: %d of max_clients %d units online (%d%%); new units are refused at %d. Raise it on the dashboard (Settings > Server capacity) if this is expected.",
			n, max, n*100/max, max)
	case c.warned && n*100 < max*70:
		c.warned = false
	}
}

// noteClientRefused logs the first JOIN refused for max_clients in each
// 10-minute window, with the count of the previous window's refusals.
func (s *Server) noteClientRefused(username, agency, addr string) {
	c := &s.capNotes
	c.mu.Lock()
	now := time.Now()
	logIt := c.refusedAt.IsZero() || now.Sub(c.refusedAt) >= capacityLogWindow
	prev := 0
	if logIt {
		prev, c.refusedAt, c.refusedSeen = c.refusedSeen, now, 0
	}
	c.refusedSeen++
	c.mu.Unlock()
	if !logIt {
		return
	}
	more := ""
	if prev > 1 {
		more = fmt.Sprintf(" (%d refused in the previous window)", prev)
	}
	log.Printf("JOIN refused: %q [%s] from %s: the server holds max_clients (%d) units%s; further refusals in the next %v are not logged",
		username, agency, addr, s.config.MaxClients, more, capacityLogWindow)
}

// serverFullMessage is what a refused phone is told.
const serverFullMessage = "The server has reached its limit of connected units. Contact the server administrator."
