// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// LMR (land-mobile-radio) bridges — VHF/UHF/P25 interop.
//
// A MeshRelay Gateway box sits next to an LMR radio and logs in with the
// bridge's OWN gateway account. Everything the gateway carries lands on one
// dedicated channel, which the server announces to every agency in the bridge
// as a named channel ("LMR Bridge"), exactly the way a mutual-aid patch is
// announced. Any agency dragged into the bridge hears the radio and can key it.
//
// Two things distinguish this from the Zello bridge:
//
//   - Channel numbers come from their own block (100-149, then 15000-19999
//     with extended_channels on). Every category has its own range —
//     talkgroups 0-49, mutual aid and ad-hoc groups 50-98, LMR 100-149, Zello
//     150-199, and the extension blocks in channel_ranges.go — so allocators
//     cannot collide.
//   - The bridge owns its gateway login. One row is the whole configuration:
//     credentials, channel, and the agency list.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"time"
)

// LMR bridges get their own channel block, clear of the shared block (50-98)
// used by ad-hoc groups and mutual aid, and of Zello's (150-199). The
// extension block is LMRExtChannelMin-Max (channel_ranges.go); test a number
// with isLMRChannel, never against these two alone.
const (
	LMRChannelMin = 100
	LMRChannelMax = 149
)

// DefaultLMRChannelName is what clients show for a bridge that has no name set.
const DefaultLMRChannelName = "LMR Bridge"

// LMRBridge is one radio gateway: a login, a channel, and the agencies that
// share it.
type LMRBridge struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Image: its own channel image (stored hash, channel_images.go).
	Image string `json:"image,omitempty"`

	// Gateway login. The MeshRelay Gateway app authenticates with these. The
	// account is a real UserAccount (created alongside the bridge) so the
	// normal (encrypted) sign-in works unchanged; Username is kept
	// here as the link between bridge and account.
	Username string `json:"username"`

	// OwnerAgencyID is the agency that CREATED and controls this bridge: it
	// alone may edit, share and delete it, and the gateway's UserAccount is
	// scoped to it.
	//
	// It is explicit rather than Agencies[0], which made ownership depend on
	// slice order — reordering the list silently moved the bridge to another
	// agency and orphaned the gateway account, since that account is keyed
	// userKey(owner, username).
	//
	// Empty means a bridge created before this field existed; those adopt
	// Agencies[0] on load.
	OwnerAgencyID string `json:"owner_agency_id,omitempty"`

	// Agencies that can see and use this bridge, including the owner. Others
	// are here because the owner granted them access.
	Agencies []string `json:"agencies"`

	// Channel is allocated from the LMR block and is stable for the bridge's
	// life. ChannelName is what clients display.
	Channel     int    `json:"channel"`
	ChannelName string `json:"channel_name"`

	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at"`
	CreatedBy string `json:"created_by"`

	// AllowGuests lets guest accounts (invited from the app, or guest-event
	// logins) TRANSMIT on this bridge's channel. Off by default: a guest can
	// listen, but cannot key the radio (bridge_tx.go).
	AllowGuests bool `json:"allow_guests,omitempty"`

	// ATAK map marker (lmr_atak.go). With ShowInATAK on and a location set,
	// the server publishes a marker for this channel on the TAK connection of
	// every agency in the bridge. Off by default; all three are omitted from
	// the file when unset, so older files load unchanged. Lat/Lon are
	// pointers so a location at 0,0 is not mistaken for "no location".
	ShowInATAK bool     `json:"show_in_atak,omitempty"`
	Lat        *float64 `json:"lat,omitempty"`
	Lon        *float64 `json:"lon,omitempty"`

	// Who may KEY the radio (lmr_tx_policy.go). Listening is never affected.
	// TxPolicy "" is everyone the bridge reaches (how every bridge worked
	// before this field existed); "owner", "selected" or "none" narrow it.
	// TxAgencies and TxUsers (login account keys, userKey form) are consulted
	// only for "selected". All omitted when unset, so older files load
	// unchanged.
	TxPolicy   string   `json:"tx_policy,omitempty"`
	TxAgencies []string `json:"tx_agencies,omitempty"`
	TxUsers    []string `json:"tx_users,omitempty"`

	// ShareAll makes the bridge reach every agency on the server, present and
	// future, without listing them, except guest-event agencies, which still
	// need an explicit share. Additive: Agencies stays the explicit list.
	// Only the server admin may turn it on, and never with TxPolicy "".
	ShareAll bool `json:"share_all,omitempty"`

	// When each agency gained reach, for recordings (lmr_history.go): an
	// agency sees the bridge channel's recordings of other agencies only
	// from then on, never earlier traffic. Grants: agency on the list (not
	// the owner) -> RFC 3339 time it was added (a removal and re-add starts
	// again); ShareAllSince: when share-all was turned on (an agency created
	// later starts at its own creation). Kept in step by syncLMRGrantsLocked
	// wherever the list or share-all changes, and on every save.
	Grants        map[string]string `json:"grants,omitempty"`
	ShareAllSince string            `json:"share_all_since,omitempty"`
}

// ownerAgency is the agency the gateway's own client record belongs to.
func (b *LMRBridge) ownerAgency() string {
	if b.OwnerAgencyID != "" {
		return b.OwnerAgencyID
	}
	// Pre-ownership bridges: fall back to the first agency, which is what the
	// gateway account was keyed under when they were created.
	if len(b.Agencies) == 0 {
		return ""
	}
	return b.Agencies[0]
}

// ownedBy reports whether an agency controls this bridge (edit/share/delete).
func (b *LMRBridge) ownedBy(agencyID string) bool {
	return agencyID != "" && b.ownerAgency() == agencyID
}

// sharedWith reports whether an agency has been granted USE of this bridge.
// The owner is covered by ownedBy, not this.
func (b *LMRBridge) sharedWith(agencyID string) bool {
	if agencyID == "" || b.ownedBy(agencyID) {
		return false
	}
	return b.servesAgency(agencyID)
}

// visibleTo reports whether an agency should see this bridge at all.
func (b *LMRBridge) visibleTo(agencyID string) bool {
	return b.ownedBy(agencyID) || b.sharedWith(agencyID)
}

// servesAgency reports whether this bridge reaches the given agency: listed
// explicitly, or covered by ShareAll. Callers pass agencies that exist (a
// client's, a session's); the set form, which only lists agencies that exist,
// is Server.lmrBridgeAgenciesLocked.
func (b *LMRBridge) servesAgency(agencyID string) bool {
	if b.listsAgency(agencyID) {
		return true
	}
	return b.ShareAll && shareAllReaches(agencyID)
}

// listsAgency reports whether the agency is on the explicit list (the owner
// and agencies it shared with), ignoring ShareAll.
func (b *LMRBridge) listsAgency(agencyID string) bool {
	for _, a := range b.Agencies {
		if a == agencyID {
			return true
		}
	}
	return false
}

// displayName is the channel label pushed to clients.
func (b *LMRBridge) displayName() string {
	if b.ChannelName != "" {
		return b.ChannelName
	}
	if b.Name != "" {
		return b.Name
	}
	return DefaultLMRChannelName
}

// --- persistence -----------------------------------------------------------

func (s *Server) lmrBridgesFile() string {
	if s.config != nil && s.config.LMRBridgeFile != "" {
		return s.config.LMRBridgeFile
	}
	return "lmr_bridges.json"
}

// loadLMRBridges reads bridges from disk. A missing file is not an error.
func (s *Server) loadLMRBridges() {
	path := s.lmrBridgesFile()
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("LMR: failed to read %s: %v", path, err)
			s.noteLoadFailure("LMR bridges")
		}
		return
	}
	var list []*LMRBridge
	if err := json.Unmarshal(data, &list); err != nil {
		log.Printf("LMR: failed to parse %s: %v", path, err)
		s.noteLoadFailure("LMR bridges")
		return
	}
	// Upgrade: a bridge saved before grant times existed gets the load time
	// for every agency it shares with (and for share-all), so nothing
	// recorded before the upgrade is newly shown to a sharing agency (the
	// owner always sees its own). Saved at once, so the time holds.
	migrated := false
	loadedAt := nowRFC3339()
	for _, b := range list {
		if b.ID == "" {
			continue
		}
		// Either LMR block, whatever extended_channels says: a stored bridge
		// is never orphaned by turning the switch off.
		if !isLMRChannel(b.Channel) {
			log.Printf("LMR: bridge %s has out-of-range channel %d, skipping", b.ID, b.Channel)
			continue
		}
		// Adopt pre-ownership bridges to their first agency, matching the
		// account key they were created with.
		if b.OwnerAgencyID == "" && len(b.Agencies) > 0 {
			b.OwnerAgencyID = b.Agencies[0]
		}
		normalizeLMRTxOnLoad(b)
		if syncLMRGrantsLocked(b, loadedAt) {
			migrated = true
		}
		s.lmrBridges[b.ID] = b
		// The bridge's channel must exist in every agency it serves, or audio
		// has nowhere to land.
		for _, a := range s.lmrBridgeAgenciesLocked(b) {
			s.ensureLMRChannel(a, b.Channel, b.displayName())
		}
	}
	log.Printf("LMR: loaded %d bridge(s)", len(s.lmrBridges))
	if migrated {
		if err := s.saveLMRBridgesLocked(); err != nil {
			log.Printf("LMR: failed to save grant times: %v", err)
		}
	}
	s.refreshPausedGateways()
}

// saveLMRBridges writes bridges to disk. Caller must NOT hold s.mu.
func (s *Server) saveLMRBridges() error {
	s.mu.Lock() // the save keeps grant times in step (syncLMRGrantsLocked): it writes
	defer s.mu.Unlock()
	return s.saveLMRBridgesLocked()
}

// saveLMRBridgesLocked is saveLMRBridges for callers already holding s.mu
// for writing.
func (s *Server) saveLMRBridgesLocked() error {
	s.catalogChanged() // catalogs are built from this (catalog.go)
	now := nowRFC3339()
	list := make([]*LMRBridge, 0, len(s.lmrBridges))
	for _, b := range s.lmrBridges {
		syncLMRGrantsLocked(b, now)
		list = append(list, b)
	}
	return writeJSONFileAtomic(s.lmrBridgesFile(), list)
}

// --- channel allocation ----------------------------------------------------

// usedLMRChannels returns the LMR-block channels already taken.
// Caller must hold s.mu.
func (s *Server) usedLMRChannels() map[int]bool {
	used := make(map[int]bool, len(s.lmrBridges))
	for _, b := range s.lmrBridges {
		used[b.Channel] = true
	}
	return used
}

// pickLMRChannel returns a free channel from the LMR block (100-149 first,
// then 15000-19999 with extended_channels on), or 0 if none is free (callers
// must treat 0 as "no capacity"; it never reuses a taken slot).
// Caller must hold s.mu.
func (s *Server) pickLMRChannel() int {
	used := s.usedLMRChannels()
	ch, _ := s.pickChannel(lmrBlock, false, func(ch int) bool { return !used[ch] })
	return ch
}

// lmrNoChannelError is the message when pickLMRChannel finds nothing free.
func (s *Server) lmrNoChannelError() string {
	return "no free LMR channel (" + s.blockFullText(lmrBlock) + ")"
}

// ensureLMRChannel creates the agency-scoped channel record for a bridge.
// ensureAgencyChannels only builds 0-99, so the LMR blocks need this.
// Caller must hold s.mu.
func (s *Server) ensureLMRChannel(agencyID string, channel int, name string) {
	key := channelKey(agencyID, channel)
	if _, exists := s.channels[key]; exists {
		return
	}
	s.channels[key] = &Channel{
		ID:      channel,
		Name:    name,
		Clients: make(map[string]*Client),
	}
}

// --- lookup ----------------------------------------------------------------

// lmrBridgeForChannel returns the enabled bridge owning a channel, or nil.
// Caller must hold s.mu (read is enough).
func (s *Server) lmrBridgeForChannel(channel int) *LMRBridge {
	if !isLMRChannel(channel) {
		return nil
	}
	for _, b := range s.lmrBridges {
		if b.Enabled && b.Channel == channel {
			return b
		}
	}
	return nil
}

// lmrBridgeByUsername returns the bridge in agencyID whose gateway account
// matches, enabled or not.
//
// Gateway accounts are keyed userKey(agency, username), so the same name in two
// different agencies is two different accounts and must not collide. Searching
// every bridge server-wide meant one agency's bridge named "test" blocked the
// name for everyone, which is the opposite of the segregation the rest of the
// feature provides. Pass the OWNING agency — the one the account will be
// created under — not a sharing recipient.
//
// Caller must hold s.mu (read is enough).
func (s *Server) lmrBridgeByUsername(agencyID, username string) *LMRBridge {
	if username == "" || agencyID == "" {
		return nil
	}
	for _, b := range s.lmrBridges {
		// Deliberately NOT filtered on Enabled: a disabled bridge still owns
		// its gateway account, so its username is still taken within its own
		// agency. Filtering here let creation past this check only to fail
		// later inside AddUser with "user already exists in agency", which
		// does not explain the cause.
		if b.Username == username && b.ownerAgency() == agencyID {
			return b
		}
	}
	return nil
}

// getLMRPartners returns the OTHER agencies sharing a bridge channel, mirroring
// getMutualAidPartners so audio fan-out can reuse the same shape.
// Caller must hold s.mu (read is enough).
func (s *Server) getLMRPartners(agencyID string, channel int) []string {
	b := s.lmrBridgeForChannel(channel)
	if b == nil || !b.servesAgency(agencyID) {
		return nil
	}
	// Read per audio frame: the listed agencies, then (share-all) every
	// other agency, without the sorting lmrBridgeAgenciesLocked does for the
	// dashboard. Same set.
	var partners []string
	for _, a := range b.Agencies {
		if a != agencyID && a != "" && !containsString(partners, a) {
			partners = append(partners, a)
		}
	}
	if b.ShareAll {
		for a := range s.agencies {
			if a != agencyID && shareAllReaches(a) && !b.listsAgency(a) {
				partners = append(partners, a)
			}
		}
	}
	return partners
}

// --- client announcements --------------------------------------------------

// notifyLMRChannel announces (or withdraws) a bridge's channel to every client
// in its agencies. Same shape as notifyMutualAidChannel: collect under the read
// lock, send outside it.
func (s *Server) notifyLMRChannel(agencies []string, channel int, name string, active bool) {
	pkt := SerializeChannelSwitch(&ChannelSwitchPacket{
		Channel:     channel,
		ChannelName: name,
		Active:      active,
	})

	set := make(map[string]bool, len(agencies))
	for _, a := range agencies {
		set[a] = true
	}

	var addrs []*net.UDPAddr
	s.mu.RLock()
	for _, c := range s.clients {
		if !set[c.AgencyID] {
			continue
		}
		// A gateway login hears only its OWN bridge's channel.
		if own := s.ownLMRBridge(c); own != nil && own.Channel != channel {
			continue
		}
		addrs = append(addrs, c.Addr)
	}
	s.mu.RUnlock()

	for _, a := range addrs {
		s.sendPacket(pkt, a)
	}
	verb := "announced"
	if !active {
		verb = "withdrew"
	}
	log.Printf("LMR: %s channel %d (%q) to %d client(s) across %v", verb, channel, name, len(addrs), agencies)
}

// newLMRBridgeID mints a random bridge id.
func newLMRBridgeID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// nowRFC3339 is a small helper so handlers read cleanly.
func nowRFC3339() string { return time.Now().Format(time.RFC3339) }

// describeLMRBridge is used in logs and API responses.
func describeLMRBridge(b *LMRBridge) string {
	if b.ShareAll {
		return fmt.Sprintf("%q (ch %d, every agency)", b.displayName(), b.Channel)
	}
	return fmt.Sprintf("%q (ch %d, %d agencies)", b.displayName(), b.Channel, len(b.Agencies))
}
