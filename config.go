// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"log"
	"os"
)

type Config struct {
	PTTPort               int    `json:"ptt_port"`
	WebPort               int    `json:"web_port"`
	MaxClients            int    `json:"max_clients"`
	MaxChannels           int    `json:"max_channels"`
	LogLevel              string `json:"log_level"`
	UsersFile             string `json:"users_file"`
	WebAdminsFile         string `json:"web_admins_file"`
	AgenciesFile          string `json:"agencies_file"`
	MutualAidFile         string `json:"mutual_aid_file"`
	LMRBridgeFile         string `json:"lmr_bridge_file"`
	MutualAidRequestsFile string `json:"mutual_aid_requests_file"`
	ZelloBridgesFile      string `json:"zello_bridges_file"`
	// Radio traffic recording (recorder.go). Days to keep; 0 = default 30.
	RecordingDir           string `json:"recording_dir,omitempty"`
	RecordingRetentionDays int    `json:"recording_retention_days,omitempty"`
	// Speech-to-text helper + model (transcriber.go); default <install dir>/transcribe.
	TranscribeDir string `json:"transcribe_dir,omitempty"`
	DebugPprof    bool   `json:"debug_pprof,omitempty"`
	// Minimum app versions (client_version.go): {"android": "4.4.0",
	// "ios": "1.2.0"}; an older app is refused at sign-in with a message
	// to update. RefuseUnversionedClients: also refuse an Android or iOS app
	// that sends no version (today's iOS app sends just "ios"). Off by default.
	MinClientVersions        map[string]string `json:"min_client_versions,omitempty"`
	RefuseUnversionedClients bool              `json:"refuse_unversioned_clients,omitempty"`
	TLSCertFile              string            `json:"tls_cert_file,omitempty"`
	TLSKeyFile               string            `json:"tls_key_file,omitempty"`
	// Running behind a reverse proxy (infra-TAK's Caddy, or any other):
	// WebBind restricts the dashboard listener to one address ("127.0.0.1");
	// TrustProxy honours X-Forwarded-For / X-Forwarded-Proto, but only on
	// requests that arrive from loopback (see infratak.go).
	WebBind    string `json:"web_bind,omitempty"`
	TrustProxy bool   `json:"trust_proxy,omitempty"`
	// TrustedProxies: addresses/CIDRs the proxy connects from (default loopback).
	TrustedProxies []string `json:"trusted_proxies,omitempty"`
	// Managed names the platform that installs and updates this server
	// ("infratak"). A managed server never replaces its own binary (the
	// platform's update does that). The transcription helper still comes
	// from the matching GitHub release unless TranscribeHelperDir names a
	// folder of bundled builds (the Docker image sets it).
	Managed string `json:"managed,omitempty"`
	// WebDir is where the dashboard files are; default ./web.
	WebDir string `json:"web_dir,omitempty"`
	// TranscribeHelperDir holds speech-to-text helper builds shipped with the
	// server (the Docker image carries them), named like the release assets;
	// used instead of downloading them.
	TranscribeHelperDir string `json:"transcribe_helper_dir,omitempty"`
	// AdminPassword (environment only, never saved): the initial super
	// admin password when no dashboard account exists yet.
	AdminPassword string `json:"-"`
	// ManageToken (environment only, never saved): lets the managing
	// platform provision things such as the TAK Server link over loopback.
	ManageToken string `json:"-"`
	// TLSSelfSigned / TLSHosts (environment only): serve the dashboard over
	// HTTPS with a self-signed certificate for these names (selfsigned.go).
	TLSSelfSigned bool     `json:"tls_self_signed,omitempty"`
	TLSHosts      []string `json:"tls_hosts,omitempty"`
	// selfSignedCert: TLSCertFile/TLSKeyFile point at the built-in
	// self-signed pair (selfsigned.go), not at the operator's own files; they
	// are not written back to config.json.
	selfSignedCert bool
	// MCX Step 2: the MCPTT domain for this deployment. Per-agency MCX identities
	// are <callsign>@<agencyID>.<mcptt_domain> (e.g. medic1@alpha.mcptt.example.com).
	// Empty disables MCX id derivation (ids fall back to the plain domain).
	McpttDomain string `json:"mcptt_domain,omitempty"`
	// MCX Step 3: agencies with server-enforced floor control (priority preemption,
	// queue, dead-man timer). Channels of agencies NOT listed here stay open PTT.
	// Off by default so existing operations are unaffected until explicitly enabled.
	FloorControlAgencies []string `json:"floor_control_agencies,omitempty"`
	// MCX Step 4: per-channel MCX group type. Keyed by "agencyID:channel". Absent
	// keys default to "preconfigured" (standard floor-controlled channel).
	//   preconfigured — standard (default)
	//   broadcast     — only BroadcastUsers[key] may hold the floor
	//   emergency     — all floor requests get Priority 1
	ChannelGroupTypes map[string]string `json:"channel_group_types,omitempty"`
	// BroadcastUsers maps "agencyID:channel" -> the callsign allowed to transmit on
	// a broadcast-type channel.
	BroadcastUsers map[string]string `json:"broadcast_users,omitempty"`
	// MCX Step 5: SIP gateway to an external MCX platform (FirstNet PTT, carrier
	// MCPTT). Disabled by default — zero impact until an interop requirement exists.
	SipGateway *SipGatewayConfig `json:"sip_gateway,omitempty"`
	// AdhocGroupAudioTag is RETIRED: accepted so existing config files and
	// API clients keep working, and without effect. Ad-hoc group audio now
	// goes only to members on the group's channel (as is) or always
	// listening to it (always tagged), like any channel (relayAudioOn).
	AdhocGroupAudioTag bool `json:"adhoc_group_audio_tag,omitempty"`
	// ExtendedChannels lets the server hand out channel numbers from the
	// extension blocks (channel_ranges.go: shared 10000-14999, LMR
	// 15000-19999, Zello 20000-24999) once a category's original block is
	// full. Off by default: released phone apps, the ATAK plugins and the
	// gateway app recognise bridge channels by the original ranges only.
	// Channels already stored on extension numbers keep working either way.
	ExtendedChannels bool `json:"extended_channels,omitempty"`
	// CrossAgencyEmergency: an emergency also reaches the phones and consoles
	// of other agencies that share an active mutual-aid or shared channel
	// with the caller (emergency_cross.go, docs/EMERGENCY.md). Unset = on;
	// false turns it off (the emergency stays within the caller's agency).
	CrossAgencyEmergency *bool `json:"cross_agency_emergency,omitempty"`
	// DirChannelFile holds the shared ("directory") channels
	// (dir_channels.go); default dir_channels.json.
	DirChannelFile string `json:"dir_channel_file,omitempty"`
	// ChannelImageDir holds the channel images (channel_images.go); default
	// channel_images, created 0700, files 0600 named by their SHA-256.
	ChannelImageDir string `json:"channel_image_dir,omitempty"`
	// DirChannelsPerAgency caps how many shared channels an agency admin's
	// agency may own (the server admin is not limited, up to the block).
	// 0 = the default, 100.
	DirChannelsPerAgency int `json:"dir_channels_per_agency,omitempty"`
	// DirMapMarkersMax caps the shared-channel map markers (dir_markers.go):
	// with more channels switched on, no channel marker is published (area
	// markers still are) and the dashboard says so. 0 = the default, 2000.
	DirMapMarkersMax int `json:"dir_map_markers_max,omitempty"`
	// OldCredentialFilesDeleteDays: days after which the pre-verifier
	// credential backups an upgrade left (users.json.before-verifiers-*,
	// web_admins.json.before-verifiers-*) are deleted, once sign-ins have
	// worked since (old_credentials.go). Unset = 14; 0 = never.
	OldCredentialFilesDeleteDays *int `json:"old_credential_files_delete_days,omitempty"`
	// TakStrictServerCert: a TAK server is accepted on its CA only with a
	// certificate that says it is a server (server-auth key usage) and
	// names the configured address; anything else must match the pinned
	// key (tak_trust.go). Off by default.
	TakStrictServerCert bool `json:"tak_strict_server_cert,omitempty"`
	// SelfEnroll turns on the self-service phone enrolment page /enroll
	// (self_enroll.go; needs single sign-on). Off by default. People are
	// matched to accounts only by the provider's subject; an old
	// "self_enroll_match_username" key in config.json is ignored.
	SelfEnroll bool `json:"self_enroll,omitempty"`
	// SetupInviteMaxHours: the longest life, in hours, an admin may give a
	// setup invite (setup_invites.go, docs/SETUP_INVITES.md). 0 = the
	// default, 72; at most 720. MESHRELAY_SETUP_INVITE_MAX_HOURS overrides it.
	SetupInviteMaxHours int `json:"setup_invite_max_hours,omitempty"`
	// GuestEventsPerAgency caps the guest events an agency admin's agency
	// may have at once (expired ones do not count; the server admin is not
	// limited). 0 = the default, 100.
	GuestEventsPerAgency int `json:"guest_events_per_agency,omitempty"`
	// LMRBridgesPerAgency caps the LMR bridges an agency admin's agency may
	// have (the server admin is not limited, up to the block of 50).
	// 0 = the default, 10.
	LMRBridgesPerAgency int `json:"lmr_bridges_per_agency,omitempty"`
	// Per login account (account_limits.go): sessions signed in and joined
	// at once (0 = default 50), callsign records online (0 = default 75),
	// and for a guest event's shared QR login both (0 = default 500). Past
	// one, only a stale session or unit (or the same device's old session)
	// makes room; otherwise the newcomer is refused.
	MaxSessionsPerAccount    int `json:"max_sessions_per_account,omitempty"`
	MaxUnitsPerAccount       int `json:"max_units_per_account,omitempty"`
	MaxSessionsPerGuestEvent int `json:"max_sessions_per_guest_event,omitempty"`
	// MaxSessionsPerGuest: sessions and units of one guest invited from
	// the app (a guest is one person; 0 = default 3, never more than the
	// account ceilings above). Counted per guest, never against its
	// inviter.
	MaxSessionsPerGuest int `json:"max_sessions_per_guest,omitempty"`
	// MaxOrphanEmergenciesPerAccount: emergencies of one login whose
	// sign-in has ended and whose unit is offline (0 = default 5); past it
	// the login's oldest such emergency is cleared (emergency_orphans.go).
	MaxOrphanEmergenciesPerAccount int `json:"max_orphan_emergencies_per_account,omitempty"`
	// What may be sent to addresses that sessions moved to without a new
	// sign-in (session_away.go), in bytes a second: per login account and
	// destination address (0 = default 262144) and per login account over
	// all destinations (0 = default 4194304). Bursts are twice these.
	AwayBytesPerDestination int `json:"away_bytes_per_destination,omitempty"`
	AwayBytesPerAccount     int `json:"away_bytes_per_account,omitempty"`
	// MaxGuestEventSessionsPerAddress: how many of a guest event's sessions
	// and units one address (IPv4, or IPv6 /64) may hold. 0 = no hard cap:
	// only once the event is 90% full is an address holding half of it
	// held back.
	MaxGuestEventSessionsPerAddress int `json:"max_guest_event_sessions_per_address,omitempty"`
	// Per-agency share of max_clients (account_session_limits.go): once the
	// server holds 90% of max_clients and has more than one agency, an
	// agency holding AgencySharePercent of max_clients (0 = default 50,
	// 100 = no share) or its own number in AgencyMaxClients gets no new
	// units.
	AgencySharePercent int            `json:"agency_share_percent,omitempty"`
	AgencyMaxClients   map[string]int `json:"agency_max_clients,omitempty"`
	// Radio duty (radio_duty.go): seconds of keying one phone (sign-in
	// session) has on one radio, refilled one second every two (0 = default
	// 180), and
	// seconds a radio may be keyed without a break whoever talks before a
	// 2-second pause is enforced (0 = default 120).
	RadioAirtimePerPhoneS int `json:"radio_airtime_per_phone_s,omitempty"`
	RadioMaxContinuousS   int `json:"radio_max_continuous_s,omitempty"`
	// Handset videos (handset_video.go, docs/HANDSET_VIDEO.md).
	// HandsetVideoDir: where uploads wait for their download; default
	// handset_video, created 0700. File and spool caps in MB (0 = the
	// defaults, 2048 and 8192). HandsetUploadURL: the dashboard's address as
	// the handsets reach it ("https://host[:port]"); unset = the address the
	// admin's browser uses.
	HandsetVideoDir        string `json:"handset_video_dir,omitempty"`
	HandsetVideoFileMaxMB  int    `json:"handset_video_file_max_mb,omitempty"`
	HandsetVideoSpoolMaxMB int    `json:"handset_video_spool_max_mb,omitempty"`
	HandsetUploadURL       string `json:"handset_upload_url,omitempty"`
	// ConsoleOrigins: exact origins of other web apps that may use the
	// dispatch console as the signed-in user (console_embed.go,
	// docs/CONSOLE_EMBED.md). This file or the environment only; the
	// environment's list is kept apart, so that it is never saved here.
	ConsoleOrigins    []string `json:"console_origins,omitempty"`
	consoleOriginsEnv []string
	// DirectorySync: read-only sync of users and agencies from Authentik as
	// TAK Portal manages them (directory_sync.go, docs/DIRECTORY_SYNC.md).
	// Off unless "enabled". The API token is never stored here.
	DirectorySync *DirectorySyncConfig `json:"directory_sync,omitempty"`
}

// SipGatewayConfig configures the MCX SIP gateway (Step 5 stub).
type SipGatewayConfig struct {
	Enabled         bool   `json:"enabled"`
	SipPort         int    `json:"sip_port"`          // default 5060
	McxPlatformHost string `json:"mcx_platform_host"` // external MCX SIP host:port
	// AllowedPeers: the only addresses (IPs or CIDR ranges) the gateway
	// takes SIP from, besides mcx_platform_host's. Anyone else gets no
	// answer, no audio and no floor. Empty = only mcx_platform_host.
	AllowedPeers []string `json:"allowed_peers,omitempty"`
	McxDomain    string   `json:"mcx_domain"`
	GatewayMcxID string   `json:"gateway_mcx_id"` // SIP URI for this gateway
	RtpPortRange string   `json:"rtp_port_range"` // e.g. "20000-20100"
	TlsEnabled   bool     `json:"tls_enabled"`
	// BridgeAgency/BridgeChannel: which MeshRelay agency:channel the gateway bridges
	// to the external MCX group. Audio/floor cross this channel.
	BridgeAgency  string `json:"bridge_agency"`
	BridgeChannel int    `json:"bridge_channel"`
}

func DefaultConfig() *Config {
	return &Config{
		PTTPort:               5000,
		WebPort:               8080,
		MaxClients:            1000,
		MaxChannels:           100,
		LogLevel:              "INFO",
		UsersFile:             "users.json",
		WebAdminsFile:         "web_admins.json",
		AgenciesFile:          "agencies.json",
		MutualAidFile:         "mutual_aid.json",
		LMRBridgeFile:         "lmr_bridges.json",
		MutualAidRequestsFile: "mutual_aid_requests.json",
		ZelloBridgesFile:      "zello_bridges.json",
		McpttDomain:           "meshrelayptt.com",
	}
}

func LoadConfig(filename string) (*Config, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	config := DefaultConfig()
	decoder := json.NewDecoder(file)
	err = decoder.Decode(config)
	if err != nil {
		return nil, err
	}

	return config, nil
}

// retiredConfigKeys are settings older versions wrote to config.json that
// this version no longer reads. LoadConfig ignores them (they are not in
// Config), Save never writes them, and dropRetiredConfigKeys removes them
// from the file at start-up.
var retiredConfigKeys = []struct{ key, note string }{
	// The repository is public: the updater and the speech-to-text helper
	// installer use the public release downloads, without a token.
	{"github_token", "github_token is no longer used and was removed from config.json"},
	// Self-service phone setup matches a person only by the provider's
	// subject (self_enroll.go); matching by login name was removed.
	{"self_enroll_match_username", "self_enroll_match_username is no longer used (self-service phone setup matches people only by their linked single sign-on identity) and was removed from config.json"},
}

// dropRetiredConfigKeys removes retiredConfigKeys from the config file on
// disk, leaving every other key as it is in the file (settings from the
// environment or the command line are not written into it). The file is
// replaced atomically and only when a retired key is present; the values
// are never logged.
func dropRetiredConfigKeys(filename string) error {
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var notes []string
	for _, k := range retiredConfigKeys {
		if _, ok := raw[k.key]; ok {
			delete(raw, k.key)
			notes = append(notes, k.note)
		}
	}
	if len(notes) == 0 {
		return nil
	}
	if err := writeJSONFileAtomic(filename, raw); err != nil {
		return err
	}
	for _, n := range notes {
		log.Print(n)
	}
	return nil
}

func (c *Config) Save(filename string) error {
	cp := *c
	if cp.selfSignedCert {
		// Chosen at start-up, not configured: saving them would make the
		// next start treat the self-signed pair as the operator's own.
		cp.TLSCertFile, cp.TLSKeyFile = "", ""
	}
	// The directory sync's environment values stay out of the file
	// (directory_sync.go, forSave).
	cp.DirectorySync = cp.DirectorySync.forSave()
	return writeJSONFileAtomic(filename, &cp)
}
