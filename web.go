// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	_ "net/http/pprof"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
)

// upgrader is initialized in StartWeb() with proper origin checking
var upgrader websocket.Upgrader

type WebSocketMessage struct {
	Type string      `json:"type"`
	Data interface{} `json:"data"`
}

func (s *Server) StartWeb() error {
	handler := s.webHandler()
	addr := fmt.Sprintf("%s:%d", s.config.WebBind, s.config.WebPort)
	if err := ensureSelfSignedTLS(s.config); err != nil {
		// Not fatal: the files are tried below, and if they do not load the
		// dashboard uses a temporary certificate (web_tls_fallback.go).
		log.Printf("WARNING: TLS: the self-signed dashboard certificate could not be made: %v", err)
	}

	// pprof: only start if explicitly enabled, and bind to loopback only
	if s.config.DebugPprof {
		go func() {
			log.Printf("pprof debug server on 127.0.0.1:6060 (loopback only)")
			if err := http.ListenAndServe("127.0.0.1:6060", nil); err != nil {
				log.Printf("pprof server error: %v", err)
			}
		}()
	}

	// Time-outs and size limits for connections nobody has signed in on yet
	// (web_limits.go).
	srv := s.newWebServer(addr, handler)
	// "http: TLS handshake error from ..." and the like come from anyone who
	// connects: budgeted, like the UDP port's (preauth_log.go).
	srv.ErrorLog = log.New(httpErrorLog{s}, "", 0)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	ln = newConnLimitListener(ln, webConnsPerAddr, s.trustedProxyIP)

	// TLS: if cert and key are configured, serve HTTPS. The certificate is
	// re-read from disk when the files change, so a Let's Encrypt renewal
	// takes effect without a restart (the dashboard went down on 2026-09-25
	// serving a certificate that had been renewed a month earlier).
	if s.config.TLSCertFile != "" && s.config.TLSKeyFile != "" {
		warnKeyFileMode(s.config.TLSKeyFile)
		reloader, err := newCertReloader(s.config.TLSCertFile, s.config.TLSKeyFile)
		if err != nil {
			// Never a stop for the phones, never plain HTTP: a temporary
			// certificate until the files load (web_tls_fallback.go).
			if reloader, err = fallbackCertReloader(s.config, err); err != nil {
				return err
			}
		}
		srv.TLSConfig = webTLSConfig(reloader)
		s.webCerts = reloader
		if s.config.selfSignedCert {
			go s.watchSelfSignedHosts(10 * time.Minute)
		}
		log.Printf("Web GUI server starting on https://%s (TLS enabled)", webShownAddr(s.config.WebBind, s.config.WebPort))
		return srv.ServeTLS(ln, "", "")
	}

	if s.config.TrustProxy {
		log.Printf("Web GUI server starting on http://%s (HTTPS terminated by the reverse proxy)", addr)
		return srv.Serve(ln)
	}
	// No TLS — warn if binding to non-loopback
	log.Printf("WARNING: Web dashboard running without TLS on %s — admin credentials transmitted in cleartext", addr)
	log.Printf("WARNING: Add \"tls_self_signed\": true (or tls_cert_file and tls_key_file) to config.json and restart to enable TLS; super admins see this on the dashboard too")
	if s.config.WebBind == "" {
		log.Printf("Note: the dashboard listens on every network interface; set web_bind in config.json to one address to limit it")
	}
	log.Printf("Web GUI server starting on http://%s", webShownAddr(s.config.WebBind, s.config.WebPort))
	return srv.Serve(ln)
}

// webHandler builds the dashboard's HTTP handler: routes, the role matrix,
// session checks and security headers. Split out of StartWeb so tests can
// drive the real router.
func (s *Server) webHandler() http.Handler {
	s.loadConsoleOrigins()

	return s.securityHeaders(noStoreAPI(limitBodies(s.consoleCORS(s.csrfGuard(s.authMiddleware(s.webRouter())))))) // noStoreAPI: web_static.go; consoleCORS: console_embed.go
}

// webRouter registers every dashboard / console route.
func (s *Server) webRouter() *mux.Router {
	// Initialize WebSocket upgrader with proper origin checking
	upgrader = websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			if origin == "" {
				return true // Non-browser clients (no Origin header)
			}
			u, err := url.Parse(origin)
			if err != nil {
				return false
			}
			return u.Host == r.Host
		},
	}

	r := mux.NewRouter()

	// Unauthenticated routes
	r.HandleFunc("/health", s.handleHealth).Methods("GET", "HEAD")
	r.HandleFunc("/api/oidc/config", s.handleOIDCConfig).Methods("GET")
	r.HandleFunc("/api/oidc/login", s.handleOIDCLogin).Methods("GET")
	r.HandleFunc("/api/oidc/callback", s.handleOIDCCallback).Methods("GET")
	// Platform provisioning: managed mode only, own bearer token (managed_tak.go).
	r.HandleFunc("/api/managed/tak", s.handleManagedTak).Methods("GET", "POST")
	r.HandleFunc("/api/login", s.handleLogin).Methods("POST")
	r.HandleFunc("/api/session", s.handleSession).Methods("GET")
	r.HandleFunc(consoleWhoamiPath, s.handleConsoleWhoami).Methods("GET") // console_embed.go

	// Authenticated API routes. Every /api route goes through the role
	// matrix in web_security.go (deny-by-default: unlisted = super_admin).
	api := r.PathPrefix("/api").Subrouter()
	api.Use(s.rolePolicyMiddleware)
	s.registerSecurityNoticeRoutes(api) // security_notices.go
	s.registerDirectorySyncRoutes(api)  // directory_sync_api.go
	s.registerSelfEnrollRoutes(r, api)  // self_enroll.go: /enroll pages, own session
	s.registerSetupRoutes(r)            // setup_invites.go: the static /setup page
	api.HandleFunc("/logout", s.handleLogout).Methods("POST")
	api.HandleFunc("/session/agency", s.handleSwitchAgency).Methods("POST") // agency_switch.go
	api.HandleFunc("/stats", s.handleStats).Methods("GET")
	api.HandleFunc("/clients", s.handleClients).Methods("GET")
	api.HandleFunc("/channels", s.handleChannels).Methods("GET")
	api.HandleFunc("/groups", s.requireSuperAdmin(s.handleGroups)).Methods("GET")
	api.HandleFunc("/adhoc-groups", s.requireAdmin(s.handleAdhocGroups)).Methods("GET")
	api.HandleFunc("/adhoc-groups/{agency}/{channel}/people", s.requireAdmin(s.handleAdhocPeople)).Methods("GET") // adhoc_members.go
	api.HandleFunc("/adhoc-groups/{agency}/{channel}/members", s.requireAdmin(s.handleAdhocInvite)).Methods("POST")
	api.HandleFunc("/adhoc-groups/{agency}/{channel}/members/remove", s.requireAdmin(s.handleAdhocRemoveMember)).Methods("POST")
	api.HandleFunc("/adhoc-groups/{agency}/{channel}", s.requireAdmin(s.handleDissolveAdhocGroup)).Methods("DELETE")
	// MCX Step 4: get/set a channel's MCX group type.
	api.HandleFunc("/channel-group-types", s.handleGetChannelGroupTypes).Methods("GET")
	api.HandleFunc("/channel-group-types", s.handleSetChannelGroupType).Methods("POST")
	api.HandleFunc("/config", s.requireSuperAdmin(s.handleGetConfig)).Methods("GET")
	api.HandleFunc("/config", s.requireSuperAdmin(s.handleUpdateConfig)).Methods("POST")
	api.HandleFunc("/users", s.handleGetUsers).Methods("GET")
	api.HandleFunc("/users", s.handleCreateUser).Methods("POST")
	api.HandleFunc("/users/template", s.handleUserCsvTemplate).Methods("GET")
	api.HandleFunc("/users/bulk", s.handleBulkCreateUsers).Methods("POST")
	api.HandleFunc("/users/{username}", s.handleUpdateUser).Methods("PUT")
	api.HandleFunc("/users/{username}", s.handleDeleteUser).Methods("DELETE")
	api.HandleFunc("/users/{username}/password", s.handleUpdatePassword).Methods("PUT")
	api.HandleFunc("/users/{username}/role", s.handleUpdateRole).Methods("PUT")
	api.HandleFunc("/users/{username}/enroll", s.handleGenerateEnrollToken).Methods("POST")
	// Setup invites (setup_invites.go): the QR code's rules.
	api.HandleFunc("/users/{username}/invite", s.handleCreateSetupInvite).Methods("POST")
	api.HandleFunc("/users/{username}/invite", s.handleCancelSetupInvite).Methods("DELETE")
	api.HandleFunc("/users/{username}/sign-out-phones", s.handleSignOutPhones).Methods("POST")
	api.HandleFunc("/users/{username}/clear-signin-lock", s.requireSuperAdmin(s.handleClearSignInGuard)).Methods("POST")
	// Identity (identity_api.go): disable/enable, former logins, external IDs.
	api.HandleFunc("/users/{username}/disable", s.requireAdmin(s.handleSetUserDisabled(true))).Methods("POST")
	api.HandleFunc("/users/{username}/enable", s.requireAdmin(s.handleSetUserDisabled(false))).Methods("POST")
	api.HandleFunc("/users/{username}/former-logins/release", s.requireAdmin(s.handleReleaseFormerLogin)).Methods("POST")
	api.HandleFunc("/users/{username}/external-id", s.requireSuperAdmin(s.handleUserExternalID)).Methods("PUT")
	api.HandleFunc("/users/{username}/switch-to-sso", s.requireSuperAdmin(s.handleSwitchToSSO)).Methods("POST") // sso_switch.go
	api.HandleFunc("/users/{username}/sso-dispatch", s.requireAdmin(s.handleSSODispatch)).Methods("PUT")        // sso_dispatch.go
	api.HandleFunc("/server-identity", s.handleServerIdentity).Methods("GET")
	// Moving users to another server (migration.go). Super admin only: not
	// in apiRolePolicy, and checked again in the handlers.
	api.HandleFunc("/user-migration/export", s.requireSuperAdmin(s.handleUserExport)).Methods("POST")
	api.HandleFunc("/user-migration/preview", s.requireSuperAdmin(s.handleUserImportPreview)).Methods("POST")
	api.HandleFunc("/user-migration/import", s.requireSuperAdmin(s.handleUserImport)).Methods("POST")
	api.HandleFunc("/admin/change-password", s.handleAdminChangePassword).Methods("POST")
	api.HandleFunc("/version", s.handleVersion).Methods("GET")
	api.HandleFunc("/update/check", s.requireSuperAdmin(s.handleUpdateCheck)).Methods("POST")
	api.HandleFunc("/update/apply", s.requireSuperAdmin(s.handleUpdateApply)).Methods("POST")
	api.HandleFunc("/update/status", s.requireSuperAdmin(s.handleUpdateStatus)).Methods("GET")

	// Agency management (super_admin only)
	api.HandleFunc("/agencies", s.requireSuperAdmin(s.handleGetAgencies)).Methods("GET")
	api.HandleFunc("/agencies", s.requireSuperAdmin(s.handleCreateAgency)).Methods("POST")
	api.HandleFunc("/agencies/{id}", s.requireSuperAdmin(s.handleUpdateAgency)).Methods("PUT")
	api.HandleFunc("/agencies/{id}", s.requireSuperAdmin(s.handleDeleteAgency)).Methods("DELETE")
	api.HandleFunc("/agencies/{id}/admin", s.requireSuperAdmin(s.handleCreateAgencyAdmin)).Methods("POST")
	api.HandleFunc("/agencies/{id}/external-id", s.requireSuperAdmin(s.handleAgencyExternalID)).Methods("PUT")

	// Mutual Aid management (super_admin only)
	api.HandleFunc("/mutual-aid", s.requireSuperAdmin(s.handleGetMutualAid)).Methods("GET")
	api.HandleFunc("/mutual-aid", s.requireSuperAdmin(s.handleCreateMutualAid)).Methods("POST")
	api.HandleFunc("/mutual-aid/{id}", s.requireSuperAdmin(s.handleDeleteMutualAid)).Methods("DELETE")

	// Agency-driven mutual aid (agency_admin): discovery settings, the
	// directory, and the request/approve flow. Each handler scopes itself to
	// the caller's own agency; super_admin sees everything.
	api.HandleFunc("/my-agency/discovery", s.requireAdmin(s.handleGetMyDiscovery)).Methods("GET")
	api.HandleFunc("/my-agency/discovery", s.requireAdmin(s.handleUpdateMyDiscovery)).Methods("PUT")
	api.HandleFunc("/my-agency/maps", s.requireAdmin(s.handleGetMapLayers)).Methods("GET")
	api.HandleFunc("/my-agency/maps", s.requireAdmin(s.handleAddMapLayer)).Methods("POST")
	api.HandleFunc("/my-agency/maps/{id}", s.requireAdmin(s.handleDeleteMapLayer)).Methods("DELETE")
	api.HandleFunc("/my-agency/channels", s.requireAdmin(s.handleGetAgencyChannels)).Methods("GET")
	api.HandleFunc("/my-agency/channels", s.requireAdmin(s.handleUpdateAgencyChannels)).Methods("PUT")
	api.HandleFunc("/my-agency/emergency", s.requireAdmin(s.handleGetAgencyEmergency)).Methods("GET")
	api.HandleFunc("/my-agency/emergency", s.requireAdmin(s.handleUpdateAgencyEmergency)).Methods("PUT")
	api.HandleFunc("/my-agency/emergency/clear", s.requireAdmin(s.handleClearAgencyEmergency)).Methods("POST")
	api.HandleFunc("/my-agency/floor-control", s.requireAdmin(s.handleGetFloorControl)).Methods("GET")
	api.HandleFunc("/my-agency/floor-control", s.requireAdmin(s.handleUpdateFloorControl)).Methods("PUT")
	// Handset management (handsets.go): profile and device list.
	api.HandleFunc("/my-agency/handset-profile", s.requireAdmin(s.handleGetHandsetProfile)).Methods("GET")
	api.HandleFunc("/my-agency/handset-profile", s.requireAdmin(s.handleUpdateHandsetProfile)).Methods("PUT")
	api.HandleFunc("/my-agency/handset-profile/clear", s.requireAdmin(s.handleClearHandsetProfile)).Methods("POST")
	api.HandleFunc("/my-agency/handsets", s.requireAdmin(s.handleGetHandsets)).Methods("GET")
	api.HandleFunc("/my-agency/handsets/people", s.requireAdmin(s.handleHandsetPeople)).Methods("GET")  // handset_assign.go
	api.HandleFunc("/my-agency/handsets/assign", s.requireAdmin(s.handleAssignHandset)).Methods("POST") // handset_assign.go
	s.registerHandsetVideoRoutes(r, api)                                                                // handset_video_web.go
	api.HandleFunc("/my-agency/callsign", s.requireAdmin(s.handleSetCallsign)).Methods("POST")          // custom_callsign.go
	api.HandleFunc("/recordings", s.requireDispatchOrAdmin(s.handleListRecordings)).Methods("GET")
	api.HandleFunc("/recordings/{id}/audio", s.requireDispatchOrAdmin(s.handleRecordingAudio)).Methods("GET")
	api.HandleFunc("/my-agency/tak/groups", s.requireAdmin(s.handleGetTakGroups)).Methods("GET")
	api.HandleFunc("/my-agency/tak/groups", s.requireAdmin(s.handleUpdateTakGroups)).Methods("PUT")
	api.HandleFunc("/my-agency/tak", s.requireAdmin(s.handleGetTak)).Methods("GET")
	api.HandleFunc("/my-agency/tak", s.requireAdmin(s.handleUpdateTak)).Methods("PUT")
	// Sharing with the master TAK server: the agency's admin or a super admin.
	api.HandleFunc("/my-agency/tak/share-master", s.requireAdmin(s.handleUpdateTakShareMaster)).Methods("PUT")
	api.HandleFunc("/my-agency/tak/positions", s.requireAdmin(s.handleUpdateTakPositions)).Methods("PUT")
	// The master TAK server (tak_master.go): super admin only (not in
	// apiRolePolicy, and checked again here).
	api.HandleFunc("/tak-master", s.requireSuperAdmin(s.handleGetTakMaster)).Methods("GET")
	api.HandleFunc("/tak-master", s.requireSuperAdmin(s.handleUpdateTakMaster)).Methods("PUT")
	api.HandleFunc("/tak-master/groups", s.requireSuperAdmin(s.handleGetTakMasterGroups)).Methods("GET")
	api.HandleFunc("/tak-master/groups", s.requireSuperAdmin(s.handleUpdateTakMasterGroups)).Methods("PUT")
	api.HandleFunc("/tak-master/home", s.requireSuperAdmin(s.handleUpdateTakMasterHome)).Methods("PUT")
	api.HandleFunc("/my-agency/recording", s.requireAdmin(s.handleGetRecordingSetting)).Methods("GET")
	api.HandleFunc("/my-agency/recording", s.requireAdmin(s.handleUpdateRecordingSetting)).Methods("PUT")
	api.HandleFunc("/transcription", s.requireSuperAdmin(s.handleTranscriptionStatus)).Methods("GET")
	api.HandleFunc("/transcription/install", s.requireSuperAdmin(s.handleTranscriptionInstall)).Methods("POST")
	api.HandleFunc("/transcription/remove", s.requireSuperAdmin(s.handleTranscriptionRemove)).Methods("POST")
	api.HandleFunc("/my-agency/guest-invites", s.requireAdmin(s.handleGetGuestInvites)).Methods("GET")
	api.HandleFunc("/my-agency/guest-invites", s.requireAdmin(s.handleUpdateGuestInvites)).Methods("PUT")
	api.HandleFunc("/agencies/discoverable", s.requireAdmin(s.handleGetDiscoverableAgencies)).Methods("GET")
	api.HandleFunc("/my-agency/mutual-aid", s.requireAdmin(s.handleGetMyMutualAid)).Methods("GET")
	api.HandleFunc("/mutual-aid/requests", s.requireAdmin(s.handleGetMutualAidRequests)).Methods("GET")
	api.HandleFunc("/mutual-aid/requests", s.requireAdmin(s.handleCreateMutualAidRequest)).Methods("POST")
	api.HandleFunc("/mutual-aid/requests/{id}/approve", s.requireAdmin(s.handleApproveMutualAidRequest)).Methods("POST")
	api.HandleFunc("/mutual-aid/requests/{id}/decline", s.requireAdmin(s.handleDeclineMutualAidRequest)).Methods("POST")
	api.HandleFunc("/mutual-aid/{id}/leave", s.requireAdmin(s.handleLeaveMutualAid)).Methods("POST")

	// Agency-owned Zello bridges (agency_admin). A bridge is private to the
	// agency that created it; the owner may grant another agency USE of it.
	api.HandleFunc("/my-agency/zello-bridges", s.requireAdmin(s.handleGetMyZelloBridges)).Methods("GET")
	api.HandleFunc("/my-agency/zello-bridges", s.requireAdmin(s.handleCreateMyZelloBridge)).Methods("POST")
	api.HandleFunc("/my-agency/zello-bridges/{id}", s.requireAdmin(s.gcImagesAfter(s.handleDeleteMyZelloBridge))).Methods("DELETE")
	api.HandleFunc("/my-agency/zello-bridges/{id}/share", s.requireAdmin(s.handleShareZelloBridge)).Methods("POST")
	api.HandleFunc("/my-agency/zello-bridges/{id}/unshare", s.requireAdmin(s.handleUnshareZelloBridge)).Methods("POST")
	api.HandleFunc("/my-agency/zello-bridges/{id}/transmit", s.requireAdmin(s.handleZelloMappingTransmit)).Methods("PUT")

	// Shared ("directory") channels (dir_channels_api.go): an agency's own,
	// and read only the ones that reach it; the server admin's route below.
	api.HandleFunc("/my-agency/dir-channels", s.requireAdmin(s.handleGetDirChannels)).Methods("GET")
	api.HandleFunc("/my-agency/dir-channels", s.requireAdmin(s.handleCreateDirChannel)).Methods("POST")
	api.HandleFunc("/my-agency/dir-channels/bulk", s.requireAdmin(s.handleBulkCreateDirChannels)).Methods("POST")
	api.HandleFunc("/my-agency/dir-channels/map-bulk", s.requireAdmin(s.handleDirChannelMapBulk)).Methods("POST")
	api.HandleFunc("/my-agency/dir-channels/{id}/map", s.requireAdmin(s.handleDirChannelMap)).Methods("PUT")
	api.HandleFunc("/my-agency/dir-channels/{id}", s.requireAdmin(s.handleUpdateDirChannel)).Methods("PUT")
	api.HandleFunc("/my-agency/dir-channels/{id}", s.requireAdmin(s.gcImagesAfter(s.handleDeleteDirChannel))).Methods("DELETE")
	api.HandleFunc("/my-agency/dir-channels/{id}/transmit", s.requireAdmin(s.handleDirChannelTransmit)).Methods("PUT")
	api.HandleFunc("/my-agency/dir-channels/{id}/radio", s.requireAdmin(s.handleDirChannelRadio)).Methods("PUT")
	api.HandleFunc("/my-agency/dir-channels/{id}/share", s.requireAdmin(s.handleShareDirChannel)).Methods("POST")
	api.HandleFunc("/my-agency/dir-channels/{id}/unshare", s.requireAdmin(s.handleUnshareDirChannel)).Methods("POST")

	// Agency-owned LMR bridges (agency_admin). Private to the owning agency;
	// the owner may grant another agency USE of the bridged channel.
	api.HandleFunc("/my-agency/lmr-bridges", s.requireAdmin(s.handleGetMyLMRBridges)).Methods("GET")
	api.HandleFunc("/my-agency/lmr-bridges", s.requireAdmin(s.handleCreateMyLMRBridge)).Methods("POST")
	api.HandleFunc("/my-agency/lmr-bridges/{id}", s.requireAdmin(s.gcImagesAfter(s.handleDeleteMyLMRBridge))).Methods("DELETE")
	api.HandleFunc("/my-agency/lmr-bridges/{id}/toggle", s.requireAdmin(s.handleToggleMyLMRBridge)).Methods("POST")
	api.HandleFunc("/my-agency/lmr-bridges/{id}/guests", s.requireAdmin(s.handleGuestsMyLMRBridge)).Methods("POST")
	api.HandleFunc("/my-agency/lmr-bridges/{id}/atak", s.requireAdmin(s.handleLMRBridgeATAK)).Methods("PUT")
	api.HandleFunc("/my-agency/lmr-bridges/{id}/transmit", s.requireAdmin(s.handleLMRBridgeTransmit)).Methods("PUT")
	api.HandleFunc("/my-agency/lmr-bridges/{id}/share", s.requireAdmin(s.handleShareMyLMRBridge)).Methods("POST")
	api.HandleFunc("/my-agency/lmr-bridges/{id}/unshare", s.requireAdmin(s.handleUnshareMyLMRBridge)).Methods("POST")

	// LMR (VHF/UHF/P25) radio bridges (super_admin)
	api.HandleFunc("/lmr-bridges", s.requireSuperAdmin(s.handleGetLMRBridges)).Methods("GET")
	api.HandleFunc("/lmr-bridges", s.requireSuperAdmin(s.handleCreateLMRBridge)).Methods("POST")
	api.HandleFunc("/lmr-bridges/{id}", s.requireSuperAdmin(s.handleUpdateLMRBridge)).Methods("PUT")
	api.HandleFunc("/lmr-bridges/{id}", s.requireSuperAdmin(s.gcImagesAfter(s.handleDeleteLMRBridge))).Methods("DELETE")
	api.HandleFunc("/lmr-bridges/{id}/toggle", s.requireSuperAdmin(s.handleToggleLMRBridge)).Methods("POST")
	api.HandleFunc("/lmr-bridges/{id}/atak", s.requireSuperAdmin(s.handleLMRBridgeATAK)).Methods("PUT")
	api.HandleFunc("/lmr-bridges/{id}/transmit", s.requireSuperAdmin(s.handleLMRBridgeTransmit)).Methods("PUT")

	// Zello Work channel bridges (super_admin)
	api.HandleFunc("/zello-bridges", s.requireSuperAdmin(s.handleGetZelloBridges)).Methods("GET")
	api.HandleFunc("/zello-bridges", s.requireSuperAdmin(s.handleCreateZelloBridge)).Methods("POST")
	api.HandleFunc("/zello-bridges/{id}", s.requireSuperAdmin(s.handleUpdateZelloBridge)).Methods("PUT")
	api.HandleFunc("/zello-bridges/{id}", s.requireSuperAdmin(s.gcImagesAfter(s.handleDeleteZelloBridge))).Methods("DELETE")
	api.HandleFunc("/zello-bridges/{id}/toggle", s.requireSuperAdmin(s.handleToggleZelloBridge)).Methods("POST")
	api.HandleFunc("/zello-bridges/{id}/guests", s.requireSuperAdmin(s.handleGuestsZelloBridge)).Methods("POST")
	api.HandleFunc("/zello-bridges/{id}/map", s.requireSuperAdmin(s.gcImagesAfter(s.handleMapZelloBridge))).Methods("POST")
	api.HandleFunc("/zello-bridges/{id}/transmit", s.requireSuperAdmin(s.handleZelloMappingTransmit)).Methods("PUT")

	// Shared ("directory") channels, server admin: every channel.
	api.HandleFunc("/dir-channels", s.requireSuperAdmin(s.handleGetDirChannels)).Methods("GET")
	api.HandleFunc("/dir-channels", s.requireSuperAdmin(s.handleCreateDirChannel)).Methods("POST")
	api.HandleFunc("/dir-channels/bulk", s.requireSuperAdmin(s.handleBulkCreateDirChannels)).Methods("POST")
	// Map markers (dir_markers.go). map-settings before {id}: same method and depth.
	api.HandleFunc("/dir-channels/map-settings", s.requireSuperAdmin(s.handleDirMapSettings)).Methods("PUT")
	api.HandleFunc("/dir-channels/map-bulk", s.requireSuperAdmin(s.handleDirChannelMapBulk)).Methods("POST")
	api.HandleFunc("/dir-channels/{id}/map", s.requireSuperAdmin(s.handleDirChannelMap)).Methods("PUT")
	api.HandleFunc("/dir-areas", s.requireSuperAdmin(s.handleGetDirAreas)).Methods("GET")
	api.HandleFunc("/dir-areas", s.requireSuperAdmin(s.handleSetDirArea)).Methods("POST")
	api.HandleFunc("/dir-areas/bulk", s.requireSuperAdmin(s.handleBulkDirAreas)).Methods("POST")
	api.HandleFunc("/dir-areas/remove", s.requireSuperAdmin(s.handleRemoveDirArea)).Methods("POST")
	api.HandleFunc("/dir-channels/{id}", s.requireSuperAdmin(s.handleUpdateDirChannel)).Methods("PUT")
	api.HandleFunc("/dir-channels/{id}", s.requireSuperAdmin(s.gcImagesAfter(s.handleDeleteDirChannel))).Methods("DELETE")
	api.HandleFunc("/dir-channels/{id}/transmit", s.requireSuperAdmin(s.handleDirChannelTransmit)).Methods("PUT")
	api.HandleFunc("/dir-channels/{id}/radio", s.requireSuperAdmin(s.handleDirChannelRadio)).Methods("PUT")
	api.HandleFunc("/dir-channels/{id}/share", s.requireSuperAdmin(s.handleShareDirChannel)).Methods("POST")
	api.HandleFunc("/dir-channels/{id}/unshare", s.requireSuperAdmin(s.handleUnshareDirChannel)).Methods("POST")
	api.HandleFunc("/zello-bridges/{id}/channels", s.requireSuperAdmin(s.handleZelloBridgeChannels)).Methods("GET")
	api.HandleFunc("/zello-channels", s.requireSuperAdmin(s.handleZelloChannels)).Methods("POST")

	// Guest Event management (super_admin sees all; agency_admin scoped to own agency)
	api.HandleFunc("/guest-events", s.requireAdmin(s.handleGetGuestEvents)).Methods("GET")
	api.HandleFunc("/guest-events/agencies", s.requireAdmin(s.handleGetGuestEventAgencies)).Methods("GET")
	api.HandleFunc("/guest-events/channels", s.requireAdmin(s.handleGetGuestEventChannels)).Methods("GET")
	api.HandleFunc("/guest-events", s.requireAdmin(s.handleCreateGuestEvent)).Methods("POST")
	api.HandleFunc("/guest-events/{id}", s.requireAdmin(s.handleDeleteGuestEvent)).Methods("DELETE")

	// Dispatch console API
	api.HandleFunc("/dispatch/clients", s.requireDispatchOrAdmin(s.handleDispatchClients)).Methods("GET")
	api.HandleFunc("/dispatch/maps", s.requireDispatchOrAdmin(s.handleDispatchMapLayers)).Methods("GET")
	api.HandleFunc("/dispatch/channel", s.requireDispatchOrAdmin(s.handleDispatchSetChannel)).Methods("POST")
	api.HandleFunc("/dispatch/shared-channels", s.requireDispatchOrAdmin(s.handleDispatchSharedChannels)).Methods("GET")
	api.HandleFunc("/dispatch/bodycam", s.requireDispatchOrAdmin(s.handleDispatchBodycam)).Methods("GET")              // handset_viewer.go
	api.HandleFunc("/dispatch/bodycam/stream", s.requireDispatchOrAdmin(s.handleDispatchBodycamStream)).Methods("GET") // bodycam_relay.go
	// Channel images (channel_images.go): set/remove by whoever may edit the
	// channel; the image itself to anyone whose agency sees it.
	api.HandleFunc("/channel-images", s.requireAdmin(s.handleSetChannelImage)).Methods("POST")
	api.HandleFunc("/channel-images/remove", s.requireAdmin(s.handleRemoveChannelImage)).Methods("POST")
	api.HandleFunc("/channel-image/{id}", s.requireDispatchOrAdmin(s.handleChannelImage)).Methods("GET")

	// Activity log
	api.HandleFunc("/activity", s.handleGetActivity).Methods("GET")

	// Debug endpoint (super_admin only)
	api.HandleFunc("/debug/state", s.requireSuperAdmin(s.handleDebugState)).Methods("GET")

	// WebSocket for real-time updates
	r.HandleFunc("/ws", s.handleWebSocket)

	// WebSocket for dispatch console (bidirectional audio + client list)
	r.HandleFunc("/ws/dispatch", s.handleDispatchWebSocket)

	// Incident-event web guests: the page and its socket (web_guest.go).
	s.registerWebGuestRoutes(r)

	// Serve static files (web GUI)
	// The dispatch console lives at /command; older addresses forward there
	// so existing bookmarks keep working.
	r.HandleFunc("/command", func(w http.ResponseWriter, r *http.Request) {
		// The console plays body cams straight from the media servers of the
		// agencies it sees (handset_viewer.go): their exact origins only.
		if origins := s.consoleViewerOrigins(s.sessionFor(sessionToken(r))); len(origins) > 0 {
			w.Header().Set("Content-Security-Policy", contentSecurityPolicyWith(s.requestIsHTTPS(r), origins))
		}
		http.ServeFile(w, r, filepath.Join(s.config.webDir(), "dispatch.html"))
	})
	r.HandleFunc(consoleSignedInPath, s.handleConsoleSignedIn).Methods("GET") // console_embed.go
	// One relayed body cam in a window of its own, opened by the console
	// (web/bodycam.html). The page holds nothing; its API calls are checked.
	r.HandleFunc("/bodycam", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(s.config.webDir(), "bodycam.html"))
	})
	toCommand := func(w http.ResponseWriter, r *http.Request) {
		target := "/command"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
	}
	r.HandleFunc("/dispatch", toCommand)
	r.HandleFunc("/dispatch.html", toCommand)
	// No folder listings, dot-files or links out of the folder (web_static.go).
	r.PathPrefix("/").Handler(http.FileServer(staticFS{root: s.config.webDir()}))

	return r
}

// authMiddleware checks for valid session cookie on all requests
// except login, session check, and login page assets.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// Allow unauthenticated access to login-related paths
		if path == "/api/login" || path == "/api/session" || path == "/health" ||
			path == consoleWhoamiPath || // console_embed.go: says itself who is signed in
			path == "/api/oidc/config" || path == "/api/oidc/login" || path == "/api/oidc/callback" ||
			path == "/api/managed/tak" ||
			selfEnrollPublicPath(path) || // self_enroll.go: its own session, never this one
			setupPublicPath(path) || // setup_invites.go: a static page, no session at all
			path == handsetUploadPath || // handset_video_web.go: a one-time token, no session
			webGuestPublicPath(path) || // web_guest.go: the event token, never this session
			path == "/login.html" || path == "/dispatch.html" || path == "/dispatch" || path == "/command" ||
			path == "/dispatch.js" || path == "/dispatch.css" ||
			path == "/style.css" ||
			path == "/logo.png" || path == "/favicon.ico" {
			next.ServeHTTP(w, r)
			return
		}

		// Check session cookie (expiry, revocation and the account's current
		// role are all resolved in sessionFor).
		session := s.sessionFor(sessionToken(r))
		if session == nil {
			// API requests get 401 JSON
			if strings.HasPrefix(path, "/api/") || path == "/ws" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"error":"unauthorized"}`))
				return
			}
			// The body cam window: signing in there would open a second
			// console in it.
			if path == "/bodycam" {
				http.Error(w, "Signed out. Sign in on the Command console, then press Pop out again.", http.StatusUnauthorized)
				return
			}
			// Page requests get redirected to login
			target := "/login.html"
			if path == "/command" || path == "/dispatch" || path == "/dispatch.html" {
				target += "?next=/command"
			} else if path == consoleSignedInPath {
				target += "?next=" + consoleSignedInPath
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}

		// A page of another agency than the session's (agency_switch.go).
		if why := s.agencyPageGuard(session, r); why != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"error": why, "code": "agency_changed", "agency_id": session.AgencyID})
			return
		}

		// Enforce MustChangePassword server-side: block all privileged
		// API calls until the admin has changed their password
		// Looked up by the session's stored account key, never by the typed
		// username: a login as "ADMIN" used to miss the "admin" entry here
		// and skip the forced change.
		s.mu.RLock()
		var mustChange bool
		if admin, exists := s.webAdmins[session.adminKey]; exists {
			mustChange = admin.MustChangePassword
		}
		s.mu.RUnlock()

		if mustChange {
			allowedWhenForced := path == "/api/admin/change-password" ||
				path == "/api/logout" ||
				path == "/api/session" ||
				// Allow static assets so the dashboard page (with password change modal) can load
				path == "/" || path == "/index.html" ||
				path == consoleSignedInPath || // says so itself
				path == "/app.js" || path == "/style.css" ||
				path == "/logo.png" || path == "/favicon.ico" ||
				path == "/dispatch.html" || path == "/dispatch" || path == "/command" || path == "/dispatch.js" || path == "/dispatch.css"
			if !allowedWhenForced {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"error":"must_change_password","message":"You must change your password before accessing other features"}`))
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

// loginLogName is how a sign-in's typed name appears in the log: the stored
// name of the dashboard account it matches, or, for a name that matches no
// account (often a password typed into the name box), only its length. The
// agency is shown only when it is one the server has.
func (s *Server) loginLogName(agency, typed string, account *WebAdmin) (name, agencyID string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if account == nil {
		if k := findKeyFold(s.webAdmins, userKey(agency, typed)); k != "" {
			account = s.webAdmins[k]
		}
	}
	if account != nil {
		return account.Username, account.AgencyID
	}
	ag := "(unknown agency)"
	if _, ok := s.agencies[agency]; ok || agency == "" {
		ag = agency
	}
	return fmt.Sprintf("(no such account, %d characters)", utf8.RuneCountInString(typed)), ag
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		AgencyID string `json:"agency_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || len(req.Password) > 1024 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	req.AgencyID = strings.TrimSpace(req.AgencyID)
	// Cheap refusals before any limit or password check: no account has an
	// empty or a 257-character name, and an empty password matches none.
	if req.Username == "" || req.Password == "" || len(req.Username) > 256 || len(req.AgencyID) > 256 {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}

	// Wrong-password limits (ratelimit.go): per browser address; an account
	// is guarded only under a guess from many addresses, and then still
	// accepts the browsers known for it (web_login_known.go).
	ip := s.clientIP(r)
	// Case-folded the way the account lookup below matches (EqualFold), so
	// "ſ" for "s" and the like count against the same account.
	acct := foldKey(userKey(req.AgencyID, req.Username))

	// The account first (cheap, no password check): whether the browser is
	// known depends on which account it signs in to, and on that account
	// existing and not being disabled (retest S-C1).
	s.mu.RLock()
	adminKey := userKey(req.AgencyID, req.Username)
	admin, exists := s.webAdmins[adminKey]
	if !exists {
		// The login page's Agency ID and username are free text. Store keys
		// are case-sensitive ("dev" vs "DEV"), which read as "wrong password"
		// with no way to tell. Fall back to a case-insensitive match.
		for k, a := range s.webAdmins {
			if strings.EqualFold(k, userKey(req.AgencyID, req.Username)) {
				admin, exists, adminKey = a, true, k
				break
			}
		}
	}
	if !exists && req.AgencyID != "" {
		// A super admin's dashboard login has no agency (keyed ":name");
		// one who types the agency of its phone account is let in too.
		if u := s.users[findKeyFold(s.users, userKey(req.AgencyID, req.Username))]; u != nil {
			if k, a := s.dashboardLoginLocked(u); a != nil && a.Role == "super_admin" && a.AgencyID == "" {
				admin, exists, adminKey = a, true, k
			}
		}
	}
	// Work from a copy: the stored entry may be edited concurrently.
	var snap WebAdmin
	disabled := false
	if exists {
		snap = *admin
		disabled = s.accountDisabledLocked(adminKey)
	}
	s.mu.RUnlock()

	// A browser known for THIS account: its reserved password-check share,
	// past an account guard and a /48 lock, and with its cookie past the
	// lock of its address (web_login_known.go).
	var kb knownBrowser
	if exists && !disabled && !snap.SSO {
		kb = s.knownFor(r, ip, adminKey, &snap)
	}
	// One password check at a time per address, or per known cookie
	// (web_login_gate.go): the failure is counted before the same address or
	// cookie can try again, so a burst cannot get past the limits below.
	unreserve, ok := webPasswordGate.reserveFor(ip, kb.device, kb.known())
	if !ok {
		refuseAddrBusy(w)
		return
	}
	defer unreserve()
	locked, left, what := false, time.Duration(0), ""
	if l, t := s.loginLimit.addrLocked(ip); l && kb.device == "" {
		locked, left, what = true, t, "address"
	}
	if l, t := s.loginLimit.accountLocked(acct); !locked && l && !kb.known() {
		locked, left, what = true, t, "account"
	}
	if n := net48(ip); !locked && !kb.known() && n != "" {
		if l, t := s.known().nets.blocked(n); l {
			locked, left, what = true, t, "IPv6 /48"
		}
	}
	if locked {
		mins := int(left.Minutes()) + 1
		// Logged at most a few times a second in all: under a flood every
		// refused try wrote a line (web_login_known.go).
		if n, ok := lockedLoginLogAllowed(time.Now()); ok {
			who, whoAg := s.loginLogName(req.AgencyID, req.Username, nil)
			log.Printf("Web login refused (%s locked %s more after too many wrong passwords): %q [%q] from %s%s",
				what, left.Round(time.Second), who, whoAg, ip, n)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprintf(w, `{"error":"too many attempts, try again in %d minute(s)"}`, mins)
		return
	}

	// At most a few password checks at once: each costs a bcrypt, and the
	// login page is open to the internet. The queue is short and bounded.
	unslot, got := webPasswordGate.slot(kb.account)
	if !got {
		refuseGateBusy(w, webPasswordGate.wait)
		return
	}
	ok = false
	if exists && !snap.SSO { // SSO accounts sign in through the identity provider only
		ok = checkDashboardPassword(req.Password, snap.PasswordHash)
		if !isSlowHash(snap.PasswordHash) {
			// An old unsalted hash answers in microseconds: add the bcrypt
			// cost so the response time does not single these accounts out.
			checkDashboardPassword(req.Password, dummyPasswordHash())
		}
	} else {
		// Same bcrypt cost as a real account, so the response time does not
		// reveal which usernames exist.
		checkDashboardPassword(req.Password, dummyPasswordHash())
	}
	unslot()
	if ok && disabled {
		// The right password for a disabled account: the same answer as a
		// wrong one (nothing about the account to a caller not signed in),
		// not counted as a wrong password and not as a success (identity.go).
		log.Printf("Web login refused: account %q [%q] is disabled, from %s", snap.Username, snap.AgencyID, ip)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"invalid username or password"}`))
		return
	}
	if !ok {
		var known *WebAdmin
		if exists {
			known = &snap
		}
		who, whoAg := s.loginLogName(req.AgencyID, req.Username, known)
		if s.loginLimit.failed(ip, acct) {
			log.Printf("Web login lockout: too many wrong passwords for %q [%q] from %s", who, whoAg, ip)
		}
		if n := net48(ip); n != "" && s.known().nets.fail(n) {
			log.Printf("Web login: too many wrong passwords from the IPv6 network %s; browsers not known there are refused for a while", strings.TrimPrefix(n, "net:"))
		}
		if kb.known() {
			// A known cookie or address that guessed wrong is a stranger's
			// for a while: it never adds tries (web_login_known.go).
			s.knownFailed(kb, ip)
		}
		// Say WHICH half failed in the journal (never to the client): a
		// missing account and a wrong password are different problems.
		if !exists {
			log.Printf("Failed web login: no dashboard account for %q [%q] from %s", who, whoAg, ip)
		} else {
			log.Printf("Failed web login: wrong password for %q [%q] from %s", who, whoAg, ip)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"invalid username or password"}`))
		return
	}

	s.loginLimit.succeeded(ip, foldKey(adminKey))
	s.noteKnownSignIn() // the address, kept across restarts
	// The first admin password file goes once that password is replaced
	// (handleChangePassword): a sign-in that must still change it keeps the
	// file, the only copy of a password the account still has.
	if !snap.MustChangePassword {
		s.removeInitialPasswordFile(adminKey)
	}

	// Transparently migrate legacy SHA-256 hashes to bcrypt on successful login
	if !isBcryptHash(snap.PasswordHash) {
		if newHash, err := hashPasswordSecure(req.Password); err == nil {
			s.mu.Lock()
			admin.PasswordHash = newHash
			s.mu.Unlock()
			snap.PasswordHash = newHash
			s.saveWebAdminsUnlocked()
			log.Printf("Upgraded password hash to bcrypt for user: %q", snap.Username)
		}
	}
	// A new known-device cookie (renewed at every sign-in), for the stored
	// state just used, after any hash upgrade above.
	s.setKnownDevice(w, r, foldKey(adminKey), &snap)

	// Create the session against the STORED account (canonical case): the
	// name typed at login may differ in case from the account's.
	token := s.createWebSession(adminKey, &snap)
	req.Username = snap.Username

	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		MaxAge:   int(webSessionMaxLifetime / time.Second),
		Secure:   s.config.TLSCertFile != "" || s.requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	})

	log.Printf("Web login successful: %q (role: %s) from %s", req.Username, snap.Role, s.clientIP(r))
	s.activityLog.Add("admin_login", req.Username, fmt.Sprintf("Web dashboard login (role: %s)", snap.Role), snap.AgencyID)
	w.Header().Set("Content-Type", "application/json")
	mustChange := snap.MustChangePassword
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":               "ok",
		"username":             req.Username,
		"role":                 snap.Role,
		"agency_id":            snap.AgencyID,
		"must_change_password": mustChange,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("session")
	if err == nil {
		s.mu.Lock()
		delete(s.webSessions, cookie.Value)
		s.mu.Unlock()
	}

	// Signing out also ends this browser's known-device cookie (a shared
	// computer is not left "known" for the account, web_login_known.go).
	s.signOutKnownDevice(w, r)

	// Clear the cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
		Secure:   s.config.TLSCertFile != "" || s.requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	})

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	session := s.sessionFor(sessionToken(r))
	if session == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		out := map[string]string{"error": "not authenticated"}
		if why := endedSessionReason(sessionToken(r)); why != "" {
			out["ended"] = why // shown on the sign-in page (web_static.go)
		}
		json.NewEncoder(w).Encode(out)
		return
	}

	s.mu.RLock()
	admin, exists := s.webAdmins[session.adminKey]
	mustChange := exists && admin.MustChangePassword
	inviteMax := s.setupInviteMaxHoursLocked() // setup_invites.go
	agencies := s.sessionAgenciesLocked(admin) // agency_switch.go
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	out := map[string]interface{}{
		"status":               "ok",
		"username":             session.Username,
		"role":                 session.Role,
		"agency_id":            session.AgencyID,
		"must_change_password": mustChange,
		"ptt_port":             s.config.PTTPort,
		// The longest setup invite this server allows (the Invite window).
		"setup_invite_max_hours": inviteMax,
	}
	if len(agencies) > 1 {
		out["agencies"] = agencies // the agencies this person may switch between
	}
	json.NewEncoder(w).Encode(out)
}

// getSession returns a snapshot of the request's session with the account's
// current role and agency, or nil if there is no valid session.
func (s *Server) getSession(r *http.Request) *WebSession {
	if sess := internalSession(r); sess != nil {
		return sess // the directory sync calling a handler (directory_sync.go)
	}
	return s.sessionFor(sessionToken(r))
}

// requireSuperAdmin wraps a handler to require super_admin role.
func (s *Server) requireSuperAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session := s.getSession(r)
		if session == nil || session.Role != "super_admin" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"super admin access required"}`))
			return
		}
		next(w, r)
	}
}

// requireAdmin wraps a handler to require super_admin or agency_admin role.
func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session := s.getSession(r)
		if session == nil || (session.Role != "super_admin" && session.Role != "agency_admin") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"admin access required"}`))
			return
		}
		next(w, r)
	}
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	session := s.getSession(r)
	agencyFilter := ""
	if !isSuperAdmin(session) {
		agencyFilter = session.AgencyID
	}
	stats := s.GetStats(agencyFilter)
	json.NewEncoder(w).Encode(stats)
}

func (s *Server) handleClients(w http.ResponseWriter, r *http.Request) {
	session := s.getSession(r)
	agencyFilter := r.URL.Query().Get("agency")
	if !isSuperAdmin(session) {
		agencyFilter = session.AgencyID
	}
	clients := s.GetClients(agencyFilter)
	json.NewEncoder(w).Encode(clients)
}

func (s *Server) handleChannels(w http.ResponseWriter, r *http.Request) {
	session := s.getSession(r)
	agencyFilter := r.URL.Query().Get("agency")
	if !isSuperAdmin(session) {
		agencyFilter = session.AgencyID
	}
	channels := s.GetChannels(agencyFilter)
	json.NewEncoder(w).Encode(channels)
}

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	groups := s.GetGroups()
	json.NewEncoder(w).Encode(groups)
}

// handleAdhocGroups lists the live ad-hoc groups with their units (an agency
// admin: its own agency's): they share the 50-98 block with mutual aid and last
// until they are removed, so an admin can clear a full block here.
func (s *Server) handleAdhocGroups(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	if isSuper {
		agencyID = ""
	} else if agencyID == "" {
		writeJSONError(w, http.StatusForbidden, "no agency")
		return
	}
	json.NewEncoder(w).Encode(s.adhocGroupsFor(agencyID))
}

// handleDissolveAdhocGroup dissolves one ad-hoc group (an agency admin: one of
// its own agency's).
func (s *Server) handleDissolveAdhocGroup(w http.ResponseWriter, r *http.Request) {
	agency, key, ok := s.adhocRequest(w, r) // adhoc_members.go
	if !ok {
		return
	}
	if a := s.groupMgr.removeAdhoc(key); a != nil {
		s.dissolveAdhocChannel(a)
		by := s.sessionUser(r)
		s.activityLog.Add("group_removed", a.createdBy, fmt.Sprintf("Group %s (channel %d) removed by %s", cleanLabelPart(a.name, adhocInviteNoteNameMax), a.channel, by), agency)
		log.Printf("Ad-hoc group %q (ch %d) [%s] dissolved from the dashboard by %q", a.name, a.channel, agency, by)
	}
	w.Write([]byte(`{"ok":true}`))
}

// handleGetConfig / handleUpdateConfig: super_admin only (routed through
// requireSuperAdmin and the role matrix; checked here again because the
// config holds server-wide settings).
func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	if !isSuperAdmin(s.getSession(r)) {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusForbidden, "super admin access required")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	cfg := *s.config
	json.NewEncoder(w).Encode(&cfg)
}

// saveConfig writes the config to the file the server was started with
// (-config), not to "config.json" in the working directory. The server lock
// is held for reading while the settings are encoded.
func (s *Server) saveConfig() error {
	if s.configFile == "" {
		return nil // no config file (tests, or defaults only)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.Save(s.configFile)
}

// handleGetChannelGroupTypes returns the configured MCX group types and broadcast
// users, so the dashboard can display/edit them.
func (s *Server) handleGetChannelGroupTypes(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// Keys are "agency:channel"; an agency admin sees only its own.
	prefix := ""
	if session := s.getSession(r); !isSuperAdmin(session) {
		if session == nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		prefix = session.AgencyID + ":"
	}
	types := map[string]string{}
	bcast := map[string]string{}
	s.mu.RLock()
	for k, v := range s.config.ChannelGroupTypes {
		if strings.HasPrefix(k, prefix) {
			types[k] = v
		}
	}
	for k, v := range s.config.BroadcastUsers {
		if strings.HasPrefix(k, prefix) {
			bcast[k] = v
		}
	}
	s.mu.RUnlock()
	json.NewEncoder(w).Encode(map[string]interface{}{
		"channel_group_types": types,
		"broadcast_users":     bcast,
	})
}

// maxGroupTypesPerAgency caps one agency's entries in the server-wide config.
const maxGroupTypesPerAgency = 500

func countKeysWithPrefix(m map[string]string, prefix string) int {
	n := 0
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

// handleSetChannelGroupType sets one channel's MCX group type (and broadcast user
// for broadcast type). Body: {agency_id, channel, group_type, broadcast_user}.
func (s *Server) handleSetChannelGroupType(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AgencyID      string `json:"agency_id"`
		Channel       int    `json:"channel"`
		GroupType     string `json:"group_type"`
		BroadcastUser string `json:"broadcast_user"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}
	// A channel number the server can have, and a broadcast user that is a
	// valid callsign: these entries go into the server-wide config.json.
	if req.Channel < 0 || req.Channel > DirChannelMax {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusBadRequest, "invalid channel")
		return
	}
	if req.GroupType == GroupTypeBroadcast {
		if err := validateAccountName(req.BroadcastUser); err != nil {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusBadRequest, "broadcast user: "+err.Error())
			return
		}
	}
	// Agency admins can only edit their own agency.
	if session := s.getSession(r); !isSuperAdmin(session) {
		req.AgencyID = session.AgencyID
	}
	if req.AgencyID == "" {
		req.AgencyID = "default"
	}
	switch req.GroupType {
	case GroupTypePreconfigured, GroupTypeBroadcast, GroupTypeEmergency, "":
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid group_type"}`))
		return
	}
	key := channelKey(req.AgencyID, req.Channel)
	s.mu.Lock()
	if s.config.ChannelGroupTypes == nil {
		s.config.ChannelGroupTypes = map[string]string{}
	}
	if s.config.BroadcastUsers == nil {
		s.config.BroadcastUsers = map[string]string{}
	}
	if req.GroupType == "" || req.GroupType == GroupTypePreconfigured {
		delete(s.config.ChannelGroupTypes, key)
		delete(s.config.BroadcastUsers, key)
	} else {
		if _, had := s.config.ChannelGroupTypes[key]; !had && countKeysWithPrefix(s.config.ChannelGroupTypes, req.AgencyID+":") >= maxGroupTypesPerAgency {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("an agency can set a group type on at most %d channels", maxGroupTypesPerAgency))
			return
		}
		s.config.ChannelGroupTypes[key] = req.GroupType
		if req.GroupType == GroupTypeBroadcast {
			s.config.BroadcastUsers[key] = req.BroadcastUser
		} else {
			delete(s.config.BroadcastUsers, key)
		}
	}
	s.mu.Unlock()
	if err := s.saveConfig(); err != nil {
		log.Printf("Saving the config after a group-type change: %v", err)
	}

	// Push updated group info to everyone currently on that channel.
	s.broadcastGroupInfo(req.AgencyID, req.Channel)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleDebugState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s.mu.RLock()
	defer s.mu.RUnlock()

	clients := make([]map[string]interface{}, 0)
	for key, client := range s.clients {
		clients = append(clients, map[string]interface{}{
			"key":      key,
			"username": client.Username,
			"agency":   client.AgencyID,
			"channel":  client.Channel,
			"addr":     client.Addr.String(),
		})
	}

	links := make([]map[string]interface{}, 0)
	for id, link := range s.mutualAidLinks {
		links = append(links, map[string]interface{}{
			"id":       id,
			"agencies": link.Agencies,
			"channel":  link.Channel,
			"name":     link.ChannelName,
			"active":   link.Active,
		})
	}

	agencies := make([]string, 0)
	for id := range s.agencies {
		agencies = append(agencies, id)
	}

	// Show which clients are in each relevant channel
	channelClients := make(map[string][]string)
	for key, ch := range s.channels {
		ch.mu.RLock()
		if len(ch.Clients) > 0 {
			names := make([]string, 0)
			for _, c := range ch.Clients {
				names = append(names, c.Username+"["+c.AgencyID+"]")
			}
			channelClients[key] = names
		}
		ch.mu.RUnlock()
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"clients":         clients,
		"mutual_aid":      links,
		"agencies":        agencies,
		"channel_clients": channelClients,
	})
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	// Capture the session BEFORE upgrading: the dashboard socket carries a
	// per-agency mutual-aid signal, and after the upgrade there is no request
	// to read cookies from.
	token := sessionToken(r)
	session := s.sessionFor(token)
	if session == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	// The dashboard feed is for admins; the /command console has its own
	// socket (/ws/dispatch).
	if session.Role != "super_admin" && session.Role != "agency_admin" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	releaseSock, okSock, whySock := openSessionSocket(token, session.adminKey) // web_static.go
	if !okSock {
		http.Error(w, whySock, http.StatusTooManyRequests)
		return
	}
	defer releaseSock()
	wsAgency := session.AgencyID
	// What this socket may see: everything for a super admin, otherwise the
	// session's own agency only.
	scope := wsAgency
	if isSuperAdmin(session) {
		scope = ""
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket upgrade error: %v", err)
		return
	}
	defer conn.Close()
	// The dashboard sends nothing but control frames on this socket.
	conn.SetReadLimit(4 << 10)
	atomic.AddInt64(&s.wsConnCount, 1)
	defer atomic.AddInt64(&s.wsConnCount, -1)

	log.Printf("New WebSocket connection from %s", s.clientIP(r))

	// Set up ping/pong to detect dead connections
	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	// Read pump — needed so pong frames are processed
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				conn.Close()
				return
			}
		}
	}()

	// Send initial data
	s.sendWebSocketUpdate(conn, wsAgency, scope)

	// Send updates every 2 seconds, ping every 30 seconds
	ticker := time.NewTicker(2 * time.Second)
	pingTicker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	defer pingTicker.Stop()

	for {
		select {
		case <-s.shutdown:
			return
		case <-session.ended: // switched to another agency
			return
		case <-pingTicker.C:
			// An open dashboard counts as activity (keeps the session from
			// idling out), and a revoked/expired session closes the feed.
			if cur := s.sessionFor(token); cur == nil || cur.Role != session.Role || cur.AgencyID != session.AgencyID {
				log.Printf("WebSocket closed: session for %q ended", session.Username)
				return
			}
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				log.Printf("WebSocket ping error: %v", err)
				return
			}
		case <-ticker.C:
			if err := s.sendWebSocketUpdate(conn, wsAgency, scope); err != nil {
				log.Printf("WebSocket send error: %v", err)
				return
			}
		}
	}
}

// sendWebSocketUpdate pushes one dashboard update. scope is the agency the
// session may see ("" = all, super admin only); agencyID drives the
// mutual-aid revision signal.
func (s *Server) sendWebSocketUpdate(conn *websocket.Conn, agencyID, scope string) error {
	msg := WebSocketMessage{
		Type: "update",
		Data: s.dashboardUpdate(agencyID, scope),
	}

	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return conn.WriteJSON(msg)
}

// dashboardUpdate builds the /ws payload, filtered server-side to scope.
func (s *Server) dashboardUpdate(agencyID, scope string) map[string]interface{} {
	return map[string]interface{}{
		"stats":              s.GetStats(scope),
		"clients":            s.GetClients(scope),
		"channels":           s.GetChannels(scope),
		"network_timeseries": s.networkTimeSeries.GetPoints(),
		"health":             s.CheckHealth(),
		"activity":           s.activityLog.GetRecentForAgency(20, scope),
		// A cheap fingerprint of everything this agency's pages show:
		// mutual aid plus the Zello and LMR bridges it owns or has been
		// granted. The dashboard reloads the open page only when this
		// CHANGES, so a request arriving, a bridge being shared, or one
		// being deleted appears without the operator hitting refresh —
		// and without polling those endpoints every two seconds.
		"mutual_aid_rev": s.agencyRevision(agencyID),
	}
}

func (s *Server) handleGetActivity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	agencyFilter := ""
	if !isSuperAdmin(session) {
		agencyFilter = session.AgencyID
	}
	events := s.activityLog.GetRecentForAgency(50, agencyFilter)
	json.NewEncoder(w).Encode(events)
}

func (s *Server) handleGetUsers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	agencyFilter := r.URL.Query().Get("agency")
	callerRole := session.Role
	callerAgency := session.AgencyID
	callerUsername := session.Username
	if !isSuperAdmin(session) {
		// GetUsers' own visibility rules key off "agency_admin"; anyone who
		// is not a super admin is treated as one and pinned to their agency.
		callerRole = "agency_admin"
		agencyFilter = session.AgencyID
	}
	users := s.GetUsers(agencyFilter, callerRole, callerAgency, callerUsername, session.adminKey)
	if isSuperAdmin(session) {
		// Accounts under the dashboard sign-in guard (too many wrong
		// passwords from many addresses): the super admin may clear it for a
		// new device of the real owner (web_login_known.go).
		for _, u := range users {
			name, _ := u["username"].(string)
			ag, _ := u["agency_id"].(string)
			if s.dashboardGuarded(ag, name) {
				u["signin_guarded"] = true
			}
		}
	}
	json.NewEncoder(w).Encode(users)
}

// dashboardGuarded: is the dashboard login of agency/username (or a super
// admin's of that name, which has no agency) under the sign-in guard?
func (s *Server) dashboardGuarded(agency, username string) bool {
	for _, k := range []string{userKey(agency, username), userKey("", username)} {
		if l, _ := s.loginLimit.accountLocked(foldKey(k)); l {
			return true
		}
	}
	return false
}

// handleClearSignInGuard (super admin): ends the sign-in guard of one
// dashboard login, so its owner can sign in from a new device at once
// instead of waiting out the lock. Wrong passwords from an address still
// lock that address.
func (s *Server) handleClearSignInGuard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	username := mux.Vars(r)["username"]
	agencyID := r.URL.Query().Get("agency")
	if agencyID == "" {
		agencyID = "default"
	}
	if !s.dashboardGuarded(agencyID, username) {
		writeJSONError(w, http.StatusNotFound, "this account's dashboard sign-in is not locked")
		return
	}
	if s.loginLimit != nil {
		for _, k := range []string{userKey(agencyID, username), userKey("", username)} {
			s.loginLimit.acct.success("acct:" + foldKey(k))
		}
	}
	session := s.getSession(r)
	log.Printf("Dashboard sign-in lock of %q [%s] cleared by %q", username, agencyID, session.Username)
	s.activityLog.Add("signin_lock_cleared", username,
		fmt.Sprintf("Dashboard sign-in lock cleared by %s", session.Username), agencyID)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Name     string `json:"name"`
		Password string `json:"password"`
		AgencyID string `json:"agency_id"`
		Role     string `json:"role"`
		Priority int    `json:"priority"` // MCX Step 3 floor priority (1-4)
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}

	if req.Username == "" || req.Password == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"username and password required"}`))
		return
	}
	if err := validateNewPassword(req.Password); err != nil {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateNewAccountName(req.Username); err != nil {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateDisplayName("name", req.Name); err != nil {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	switch req.Role {
	case "", "user", "admin", "super_admin", "dispatch":
	default:
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusBadRequest, "role must be user, admin, dispatch or super_admin")
		return
	}

	// Determine agency based on session role
	session := s.getSession(r)
	if !isSuperAdmin(session) {
		req.AgencyID = session.AgencyID
		// Agency admins can create "user" or "admin" but not "super_admin"
		if req.Role == "super_admin" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"only super admins can create super admin users"}`))
			return
		}
	}
	if req.AgencyID == "" {
		req.AgencyID = "default"
	}

	// Only super admins can create super_admin users
	if req.Role == "super_admin" && (session == nil || session.Role != "super_admin") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":"only super admins can create super admin users"}`))
		return
	}

	if req.Role == "" {
		req.Role = "user"
	}

	if why := reservedLoginRefusal(session, req.Username); why != "" {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusBadRequest, why)
		return
	}

	s.mu.RLock()
	taken := s.accountNameTakenLocked(req.AgencyID, req.Username, "")
	s.mu.RUnlock()
	if taken {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusConflict, "a user with that name (in any letter case) already exists in this agency")
		return
	}
	s.mu.RLock()
	ssoWhy := s.ssoNameRefusalLocked(session, req.Username) // sso_switch.go
	s.mu.RUnlock()
	if ssoWhy != "" {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusConflict, ssoWhy)
		return
	}
	if why := s.nameHoldRefusal(session, req.AgencyID, req.Username); why != "" { // web_name_hold.go
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusConflict, why)
		return
	}

	// Dispatch users are web-only (no PTT account needed) — create a WebAdmin entry directly
	if req.Role == "dispatch" {
		if req.Username == "" || req.Password == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"username and password required"}`))
			return
		}
		if err := validateNewPassword(req.Password); err != nil {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.AddDispatchUser(req.Username, req.Name, req.Password, req.AgencyID, session.Username); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			writeErrorBody(w, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{
			"status":    "ok",
			"username":  req.Username,
			"agency_id": req.AgencyID,
			"role":      "dispatch",
		})
		return
	}

	enrollToken, err := s.AddUser(req.Username, req.Name, req.Password, req.AgencyID, req.Role, session.Username)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		writeErrorBody(w, err.Error())
		return
	}
	// MCX Step 3: apply provisioned floor priority if given.
	if req.Priority != 0 {
		s.SetUserPriority(req.AgencyID, req.Username, req.Priority)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{
		"status":           "ok",
		"username":         req.Username,
		"agency_id":        req.AgencyID,
		"role":             req.Role,
		"enrollment_token": enrollToken,
		"mcx_id":           userMCXID(req.Username, req.AgencyID, s.config.McpttDomain),
	})
}

// handleUserCsvTemplate returns a CSV the admin can fill in and upload via the
// bulk-upload endpoint. Columns match the fields handleCreateUser accepts.
func (s *Server) handleUserCsvTemplate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", `attachment; filename="meshrelay-users-template.csv"`)
	// Header row + two example rows (examples are comments the parser ignores? No —
	// keep them as real sample rows the admin can edit or delete).
	// priority: 1=EMERGENCY 2=COMMAND 3=RESPONDER 4=MONITOR (blank = RESPONDER).
	tmpl := "username,name,password,agency_id,role,priority\n" +
		"jdoe,John Doe,ChangeMe123,default,user,3\n" +
		"asmith,Amy Smith,ChangeMe123,default,admin,2\n"
	w.Write([]byte(tmpl))
}

// handleBulkCreateUsers accepts a CSV (raw body or multipart "file") with the
// columns username,name,password,agency_id,role and creates each user via the
// same AddUser path as single creation. Returns a per-row result so the admin
// sees exactly which rows succeeded, were skipped (already exist), or errored.
// maxBulkUserRows: users per CSV upload (each admin row costs a bcrypt; the
// body itself is capped at 1 MB by limitBodies).
const maxBulkUserRows = 2000

func (s *Server) handleBulkCreateUsers(w http.ResponseWriter, r *http.Request) {
	session := s.getSession(r)

	// Accept either a multipart file upload ("file") or a raw CSV body.
	var reader io.Reader
	if file, _, err := r.FormFile("file"); err == nil {
		defer file.Close()
		reader = file
	} else {
		reader = r.Body
	}

	cr := csv.NewReader(reader)
	cr.FieldsPerRecord = -1 // tolerate ragged rows; we validate per row
	cr.TrimLeadingSpace = true

	rows, err := cr.ReadAll()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		writeErrorBody(w, fmt.Sprintf("could not parse CSV: %s", err.Error()))
		return
	}
	if len(rows) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"CSV is empty"}`))
		return
	}
	if len(rows) > maxBulkUserRows+1 { // +1: the header row
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		writeErrorBody(w, fmt.Sprintf("too many rows: at most %d users per upload", maxBulkUserRows))
		return
	}

	// Map header columns → indices (order-independent, case-insensitive). If the
	// first row doesn't look like a header, assume the fixed column order.
	col := map[string]int{}
	dataStart := 0
	head := rows[0]
	looksLikeHeader := false
	for _, h := range head {
		switch strings.ToLower(strings.TrimSpace(h)) {
		case "username", "name", "password", "agency_id", "role", "priority":
			looksLikeHeader = true
		}
	}
	if looksLikeHeader {
		for i, h := range head {
			col[strings.ToLower(strings.TrimSpace(h))] = i
		}
		dataStart = 1
	} else {
		col = map[string]int{"username": 0, "name": 1, "password": 2, "agency_id": 3, "role": 4, "priority": 5}
	}

	get := func(row []string, key string) string {
		if idx, ok := col[key]; ok && idx < len(row) {
			return strings.TrimSpace(row[idx])
		}
		return ""
	}

	type rowResult struct {
		Line     int    `json:"line"`
		Username string `json:"username"`
		Status   string `json:"status"` // "created" | "skipped" | "error"
		Detail   string `json:"detail,omitempty"`
		Token    string `json:"enrollment_token,omitempty"`
	}
	results := []rowResult{}
	created, skipped, failed := 0, 0, 0

	// The phone passwords' verifiers (credentials.go), made on all CPUs
	// first: each is deliberately slow.
	var pairs [][2]string
	for i := dataStart; i < len(rows); i++ {
		if u, pw, role := get(rows[i], "username"), get(rows[i], "password"), get(rows[i], "role"); u != "" && pw != "" && role != "dispatch" &&
			validateNewAccountName(u) == nil && validateNewPassword(pw) == nil {
			pairs = append(pairs, [2]string{u, pw})
		}
	}
	verifiers := s.verifiersFor(pairs)

	for i := dataStart; i < len(rows); i++ {
		row := rows[i]
		line := i + 1 // 1-indexed for the admin
		username := get(row, "username")
		name := get(row, "name")
		password := get(row, "password")
		agencyID := get(row, "agency_id")
		role := get(row, "role")

		// Skip fully blank lines silently.
		if username == "" && name == "" && password == "" {
			continue
		}
		if username == "" || password == "" {
			failed++
			results = append(results, rowResult{line, username, "error", "username and password required", ""})
			continue
		}
		if role == "" {
			role = "user"
		}
		if err := validateNewAccountName(username); err != nil {
			failed++
			results = append(results, rowResult{line, username, "error", err.Error(), ""})
			continue
		}
		if why := reservedLoginRefusal(session, username); why != "" {
			failed++
			results = append(results, rowResult{line, username, "error", why, ""})
			continue
		}
		if err := validateNewPassword(password); err != nil {
			failed++
			results = append(results, rowResult{line, username, "error", err.Error(), ""})
			continue
		}
		if err := validateDisplayName("name", name); err != nil {
			failed++
			results = append(results, rowResult{line, username, "error", err.Error(), ""})
			continue
		}
		switch role {
		case "user", "admin", "super_admin", "dispatch":
		default:
			failed++
			results = append(results, rowResult{line, username, "error", "role must be user, admin, dispatch or super_admin", ""})
			continue
		}

		// Enforce the same agency/role scoping as single create.
		if !isSuperAdmin(session) {
			agencyID = session.AgencyID
			if role == "super_admin" {
				failed++
				results = append(results, rowResult{line, username, "error", "agency admins cannot create super_admin", ""})
				continue
			}
		}
		if role == "super_admin" && (session == nil || session.Role != "super_admin") {
			failed++
			results = append(results, rowResult{line, username, "error", "only super admins can create super_admin", ""})
			continue
		}
		if agencyID == "" {
			agencyID = "default"
		}
		s.mu.RLock()
		taken := s.accountNameTakenLocked(agencyID, username, "")
		s.mu.RUnlock()
		if taken {
			skipped++
			results = append(results, rowResult{line, username, "skipped", "already exists (name matches in a different letter case)", ""})
			continue
		}
		if why := s.nameHoldRefusal(session, agencyID, username); why != "" { // web_name_hold.go
			failed++
			results = append(results, rowResult{line, username, "error", why, ""})
			continue
		}
		s.mu.RLock()
		ssoWhy := s.ssoNameRefusalLocked(session, username) // sso_switch.go
		s.mu.RUnlock()
		if ssoWhy != "" {
			failed++
			results = append(results, rowResult{line, username, "error", ssoWhy, ""})
			continue
		}

		if role == "dispatch" {
			if err := s.AddDispatchUser(username, name, password, agencyID, session.Username); err != nil {
				if strings.Contains(err.Error(), "exists") {
					skipped++
					results = append(results, rowResult{line, username, "skipped", err.Error(), ""})
				} else {
					failed++
					results = append(results, rowResult{line, username, "error", err.Error(), ""})
				}
				continue
			}
			created++
			results = append(results, rowResult{line, username, "created", "", ""})
			continue
		}

		token, err := s.addUser(username, name, password, agencyID, role, verifiers[username+"\x00"+password], session.Username)
		if err != nil {
			if strings.Contains(err.Error(), "exists") {
				skipped++
				results = append(results, rowResult{line, username, "skipped", err.Error(), ""})
			} else {
				failed++
				results = append(results, rowResult{line, username, "error", err.Error(), ""})
			}
			continue
		}
		// MCX Step 3: apply provisioned floor priority from the CSV if present.
		if p := get(row, "priority"); p != "" {
			if pv, e := strconv.Atoi(p); e == nil {
				s.SetUserPriority(agencyID, username, pv)
			}
		}
		created++
		results = append(results, rowResult{line, username, "created", "", token})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"created": created,
		"skipped": skipped,
		"failed":  failed,
		"total":   created + skipped + failed,
		"results": results,
	})
}

// handleGenerateEnrollToken creates a new enrollment token for an existing user.
// Used when the admin clicks QR Code for an existing user.
func (s *Server) handleGenerateEnrollToken(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	username := vars["username"]
	agencyID := r.URL.Query().Get("agency")

	session := s.getSession(r)
	if !isSuperAdmin(session) {
		agencyID = session.AgencyID
	}
	if agencyID == "" {
		agencyID = "default"
	}

	// Exact agency + username only. There used to be a username-only
	// fallback across all agencies, which handed an agency admin a login
	// token for another agency's account of the same name.
	s.mu.Lock()
	user, exists := s.users[userKey(agencyID, username)]
	if exists && !isSuperAdmin(session) && (user.AgencyID != session.AgencyID || s.isSuperAdminAccountLocked(user)) { // sso_switch.go
		exists = false
	}
	if !exists {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"user not found"}`))
		return
	}
	if s.userDisabledLocked(user) {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusConflict, "this account is disabled; enable it first")
		return
	}
	name, agency := user.Username, user.AgencyID
	s.mu.Unlock()

	// A QR code signs a phone in as the account: not for another admin
	// unless a server admin asks.
	if why := s.accountControlRefusal(session, agency, name, controlEnroll); why != "" {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusForbidden, why)
		return
	}

	s.mu.Lock()
	if _, still := s.users[userKey(agency, name)]; !still {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusNotFound, "user not found")
		return
	}
	token := s.GenerateEnrollmentToken(name, agency)
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"enrollment_token": token,
		"username":         name,
		"agency_id":        agency,
	})
}

// handleUpdateUser updates a user's name, username, agency, and/or password.
func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	username := vars["username"]
	agencyID := r.URL.Query().Get("agency")

	session := s.getSession(r)
	if !isSuperAdmin(session) {
		agencyID = session.AgencyID
	}
	if agencyID == "" {
		agencyID = "default"
	}

	var req struct {
		Name        *string `json:"name"`
		NewUsername *string `json:"new_username"`
		NewAgencyID *string `json:"new_agency_id"`
		Password    *string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}
	if req.NewUsername != nil && *req.NewUsername != "" && *req.NewUsername != username {
		if err := validateNewAccountName(*req.NewUsername); err != nil {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if why := reservedLoginRefusal(session, *req.NewUsername); why != "" {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusBadRequest, why)
			return
		}
	}
	if req.Name != nil {
		if err := validateDisplayName("name", *req.Name); err != nil {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.Password != nil && *req.Password != "" {
		if err := validateNewPassword(*req.Password); err != nil {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		// The same rule as the password route: not one's own without the
		// current password, not another admin's unless a server admin.
		if why := s.accountControlRefusal(session, agencyID, username, controlPassword); why != "" {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusForbidden, why)
			return
		}
	}

	// A new password: its phone verifier, for the name the account will
	// have (credentials.go), and its dashboard hash, before the lock.
	var newPw *Verifier
	var newBh string
	if req.Password != nil && *req.Password != "" {
		finalName := username
		if req.NewUsername != nil && *req.NewUsername != "" {
			finalName = *req.NewUsername
		}
		if newPw = s.passwordVerifier(*req.Password, finalName); newPw == nil {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusInternalServerError, errNoIdentity.Error())
			return
		}
		bh, err := hashPasswordSecure(*req.Password)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusBadRequest, "this password cannot be used: "+err.Error())
			return
		}
		newBh = bh
	}

	// Phone sessions this edit ends, finished after the lock is released
	// (deferred first, so it runs after the Unlock below), with why.
	var kicks, renameKicks []expiredGuestKick
	renameWhy, moveWarning, passwordWarning := "", "", ""
	ssoRelinked, moved := false, false
	defer func() {
		if len(kicks) > 0 {
			s.finishSessionKicks(kicks, "Your account was changed — sign in again")
		}
		if len(renameKicks) > 0 {
			s.finishSessionKicks(renameKicks, renameWhy)
		}
		if moved {
			s.endOrphanEmergencies() // an emergency it raised in the old agency ends
		}
	}()

	s.mu.Lock()
	defer s.mu.Unlock()

	oldKey := userKey(agencyID, username)
	user, exists := s.users[oldKey]
	if !exists {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"user not found"}`))
		return
	}
	// The directory sync owns the login name, agency, password and display
	// name of the accounts it made (directory_sync_api.go): checked here, under the lock
	// and on the request as decoded, so no body shape gets past it.
	ownedWhat := ""
	switch {
	case req.NewUsername != nil && *req.NewUsername != "" && *req.NewUsername != username:
		ownedWhat = "renamed here"
	case req.NewAgencyID != nil && *req.NewAgencyID != "" && *req.NewAgencyID != user.AgencyID:
		ownedWhat = "moved to another agency here"
	case req.Password != nil && *req.Password != "":
		ownedWhat = "given a password"
	case req.Name != nil && *req.Name != user.Name:
		// The directory is the source of the display name: an edit here
		// would be undone by the next pass.
		ownedWhat = "given another display name here"
	}
	if why := s.directoryEditRefusalLocked(r, user, ownedWhat); why != nil {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, why.code, why.msg)
		return
	}

	// Agency admins can only edit users in their agency (not super_admin)
	if !isSuperAdmin(session) {
		if user.AgencyID != session.AgencyID || s.isSuperAdminAccountLocked(user) { // sso_switch.go
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"cannot edit this user"}`))
			return
		}
		// Agency admins cannot move users to a different agency
		if req.NewAgencyID != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"only super admins can change user agency"}`))
			return
		}
	}

	// Determine new key (username or agency may have changed)
	newUsername := username
	newAgency := agencyID
	if req.NewUsername != nil && *req.NewUsername != "" {
		newUsername = *req.NewUsername
	}
	if req.NewAgencyID != nil && *req.NewAgencyID != "" {
		newAgency = *req.NewAgencyID
		// Verify target agency exists
		if _, ok := s.agencies[newAgency]; !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"target agency not found"}`))
			return
		}
	}

	newKey := userKey(newAgency, newUsername)

	// The account's dashboard login: at oldKey, or for a super admin with no
	// agency (keyed ":name" once web_admins.json is reloaded, identity.go).
	// newAdminKey is where it goes on a rename (a super admin's keeps no
	// agency).
	adminKey, admin := s.dashboardLoginLocked(user)
	newAdminKey := adminKey
	if admin != nil && newKey != oldKey {
		newAdminKey = newKey
		if admin.Role == "super_admin" && admin.AgencyID == "" {
			newAdminKey = userKey("", newUsername) // no agency, as loaded from the file
		}
	}

	// Every check of a rename or move runs before anything is changed: a
	// refused edit (HTTP 409) must not have replaced the password or ended
	// sessions first.
	if newKey != oldKey {
		if why := ""; !strings.EqualFold(newUsername, username) {
			if why = s.nameHoldRefusal(session, newAgency, newUsername); why != "" { // web_name_hold.go
				w.Header().Set("Content-Type", "application/json")
				writeJSONError(w, http.StatusConflict, why)
				return
			}
			if why = s.ssoNameRefusalLocked(session, newUsername); why != "" { // sso_switch.go
				w.Header().Set("Content-Type", "application/json")
				writeJSONError(w, http.StatusConflict, why)
				return
			}
		}
		if why := s.renameRefusedLocked(user); why != "" {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusConflict, why)
			return
		}
		if _, conflict := s.users[newKey]; conflict || s.accountNameTakenLocked(newAgency, newUsername, oldKey) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":"a user with that username already exists in the target agency"}`))
			return
		}
		if newAgency != agencyID {
			if err := s.checkAgencyRoomLocked(s.agencies[newAgency]); err != nil {
				w.Header().Set("Content-Type", "application/json")
				writeJSONError(w, http.StatusConflict, err.Error())
				return
			}
		}
		if k := findKeyFold(s.webAdmins, newAdminKey); admin != nil && k != "" && k != adminKey {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusConflict, "a dashboard login with that username already exists")
			return
		}
		if user.Role == "super_admin" && !strings.EqualFold(newUsername, username) {
			// Under the new name somebody else's super admin login would
			// count as this account's (identity.go).
			if other := s.superPasswordLoginOfOtherLocked(newUsername, user); other != nil {
				w.Header().Set("Content-Type", "application/json")
				writeJSONError(w, http.StatusConflict, "a super admin dashboard login named "+other.Username+" already exists and is not this account's: choose another name")
				return
			}
		}
		if formerLoginCountAfterRename(user, newAgency, newUsername) > maxFormerLogins {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusConflict, fmt.Sprintf(
				"this account already keeps %d former login names for its phones; release one (Edit) or sign its phones out first", maxFormerLogins))
			return
		}
	}

	// Update name
	if req.Name != nil {
		user.Name = *req.Name
	}

	// Update password
	adminPasswordChanged := false
	if newPw != nil {
		user.Password, user.PasswordHash = newPw, ""
		// A password reset ends a pending setup invite (setup_invites.go).
		s.endSetupInviteLocked(user, "setup_invite_cancelled", "the password was reset by "+session.Username)
		// The old password's phone sessions end; QR-enrolled phones keep
		// their own keys.
		kicks = append(kicks, s.takeSessionsLocked(oldKey, func(c string) bool { return c == credPassword })...)
		// Also update web admin password if applicable
		if admin != nil {
			admin.PasswordHash = newBh
			// Set by someone else (one's own is refused above): the
			// account chooses its own at the next sign-in, as after a reset
			// on the password route.
			if !admin.SSO {
				admin.MustChangePassword = true
			}
			adminPasswordChanged = true
		}
	}

	// If key changed, re-key
	if newKey != oldKey {
		// Renamed or moved: the phones enrolled under the old name keep
		// their keys and keep signing in with it (identity.go): it becomes a
		// former login of this account, for those device keys only.
		renameKeepsPhonesLocked(user, newAgency, newUsername, session.Username, time.Now())
		if newAgency == agencyID {
			// A rename: phones signed in with a device key stay connected
			// (their sessions now belong to the new name); a phone signed in
			// with the password must sign in with the new name.
			renameKicks = s.takeSessionsLocked(oldKey, func(c string) bool { return !strings.HasPrefix(c, "dev:") })
			for a, k := range s.authAccounts {
				if k == oldKey {
					s.authAccounts[a] = newKey
				}
			}
			for _, c := range s.clients {
				if c.Account == oldKey {
					c.Account = newKey
				}
			}
			renameWhy = "Your login name was changed to " + newUsername + " — sign in with the new name"
		} else {
			// A move: every session ends (the agency is part of a session);
			// phones with a device key connect again without a new QR code.
			renameKicks = s.takeAccountSessionsLocked(oldKey)
			renameWhy = "Your account was moved to another agency — connect again"
		}
		// The phone password is stored as a verifier salted with the login
		// name (credentials.go): under a new name it no longer signs in
		// until a new one is set (unless one was set in this edit, or the
		// account gets its old name back). The dashboard password is not
		// affected.
		if newPw == nil && user.Password != nil && user.Password.Name != newUsername {
			passwordWarning = fmt.Sprintf("The phone password of %q was made for its old login name and does not sign in as %q: set a new password (phones enrolled by QR code keep working).",
				username, newUsername)
		}
		// A move with a rename: the phones still join under the old name
		// (their callsign), which another account may have in the new
		// agency. They are refused there and told the new name (handleJoin);
		// the admin is warned now.
		if newAgency != agencyID && !strings.EqualFold(newUsername, username) {
			if owner := s.callsignOwnerLocked(newAgency, username); owner != "" {
				moveWarning = fmt.Sprintf("%q is the name of another account in %s: phones of this account that join as %q there are refused and told to use %q.",
					username, newAgency, username, newUsername)
			}
		}
		// QR codes shown for the old name are void (a QR names the account),
		// and so is a setup invite (its code was made for the old name).
		for t, et := range s.enrollmentTokens {
			if !et.IsGuest && et.Username == username && et.AgencyID == agencyID {
				delete(s.enrollmentTokens, t)
			}
		}
		if newAgency != agencyID {
			s.endSetupInviteLocked(user, "setup_invite_cancelled", "the account was moved to "+newAgency+" by "+session.Username)
		} else {
			s.endSetupInviteLocked(user, "setup_invite_cancelled", "the account was renamed to "+newUsername+" by "+session.Username)
		}
		// Guests this account invited from the app stay tied to it (they
		// keep counting against it, and are cut off while it is disabled,
		// identity.go). On a move they stay in their agency and name the
		// inviter's new one.
		for _, g := range s.users {
			if guestInviterKey(g) == oldKey {
				g.InvitedBy = newUsername
				g.InvitedByAgency = newAgency
				if newAgency == g.AgencyID {
					g.InvitedByAgency = ""
				}
			}
		}
		// Single sign-on logins of this account keep the name the
		// provider gives them; they now name the account explicitly, so
		// its disabled state still covers them (identity.go).
		for _, a := range s.webAdmins {
			if a.SSO && s.linkedUserLocked(a) == user {
				a.PhoneAccount = newKey
				ssoRelinked = true
			}
		}
		if newAgency != agencyID && s.dropSSODispatchLocked(user) {
			// A dispatcher of the old agency is none in the new one.
			s.activityLog.Add("sso_dispatch_removed", username, "No longer a dispatcher through single sign-on (moved to another agency); open console sessions ended", agencyID)
		}
		user.Username = newUsername
		user.AgencyID = newAgency
		delete(s.users, oldKey)
		s.users[newKey] = user
		// A grant to key an LMR radio follows a rename within the agency; a
		// move to another agency drops it (lmr_tx_policy.go).
		s.renameLMRTxUserLocked(oldKey, newKey, newAgency == agencyID)
		// A person assigned to a handset, and a handset with one
		// (handset_assign.go).
		s.renameHandsetLinksLocked(user, agencyID, username)
		// Its emergency follows a rename; a move ends it (below).
		s.renameEmergencyAccountLocked(oldKey, newKey)
		if newAgency == agencyID {
			s.groupMgr.accountRenamed(oldKey, newKey) // adhoc_store.go: a move ends its memberships
		}

		// Re-key its dashboard login. A super admin's keeps no agency and
		// records the phone account's agency instead (its link).
		if admin != nil {
			admin.Username = newUsername
			if admin.AgencyID != "" || admin.Role != "super_admin" {
				admin.AgencyID = newAgency
			} else {
				admin.PhoneAccount = newKey
			}
			delete(s.webAdmins, adminKey)
			s.webAdmins[newAdminKey] = admin
			adminPasswordChanged = true // force the save below
		}
	}

	// A dashboard password set here was only ever changed IN MEMORY: the
	// store was saved only when the account was renamed. The reset worked
	// until the next restart, which reloaded web_admins.json with the old
	// hash — the admin "password stopped working" again (seen on the AWS
	// server: reset at 19:00, update/restart at 19:07, locked out at 19:07:29).
	if adminPasswordChanged {
		// A password reset, rename or agency move ends the account's
		// dashboard sessions (they are keyed to the old account/password).
		s.revokeWebSessionsLocked(adminKey, "")
	}
	if adminPasswordChanged || ssoRelinked {
		if err := s.saveWebAdmins(); err != nil {
			log.Printf("Edit user: failed to save web admins for %q: %v", oldKey, err)
		}
	}

	if err := s.saveUsers(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"failed to save"}`))
		return
	}

	log.Printf("User updated: %q -> %q (agency: %s -> %s)", username, newUsername, agencyID, newAgency)
	moved = newAgency != agencyID
	if newKey != oldKey {
		kept := 0
		for _, f := range user.FormerLogins {
			if f.Name == username && f.AgencyID == agencyID {
				kept = len(f.Devices)
			}
		}
		s.activityLog.Add("user_renamed", newUsername, fmt.Sprintf("Login %s [%s] renamed to %s [%s] by %s; %d enrolled phone(s) keep signing in with the old name",
			username, agencyID, newUsername, newAgency, session.Username, kept), newAgency)
		if (user.Role == "admin" || (admin != nil && admin.Role == "agency_admin")) && adminKey != session.adminKey &&
			!strings.EqualFold(newUsername, username) {
			// Under s.mu: peerAdminAction takes only the hold table's and
			// the activity log's own locks.
			s.peerAdminAction(session, agencyID, username, "renamed", " (now "+newUsername+")") // web_name_hold.go
		}
	} else {
		pwNote := ""
		if newBh != "" {
			pwNote = "; password set"
		}
		s.activityLog.Add("user_updated", newUsername, fmt.Sprintf("Updated user (was: %s in %s) by %s%s", username, agencyID, session.Username, pwNote), newAgency)
	}

	w.Header().Set("Content-Type", "application/json")
	out := map[string]string{
		"status":    "ok",
		"username":  newUsername,
		"agency_id": newAgency,
	}
	if warn := strings.TrimSpace(moveWarning + " " + passwordWarning); warn != "" {
		out["warning"] = warn
	}
	json.NewEncoder(w).Encode(out)
}

// agencyAdminMayManage reports whether an agency admin of agency may delete
// or reset the password of username in that agency: a PTT account that is not
// a super admin, or a web-only dispatch login of the same agency.
func (s *Server) agencyAdminMayManage(agency, username string) bool {
	if agency == "" {
		return false
	}
	key := userKey(agency, username)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if user, ok := s.users[key]; ok {
		// Never a super admin's, by its own role or as a single sign-on
		// super admin's account (sso_switch.go).
		return user.AgencyID == agency && !s.isSuperAdminAccountLocked(user)
	}
	if admin, ok := s.webAdmins[key]; ok {
		return admin.Role == "dispatch" && admin.AgencyID == agency
	}
	return false
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	username := vars["username"]
	agencyID := r.URL.Query().Get("agency")

	session := s.getSession(r)
	if !isSuperAdmin(session) {
		agencyID = session.AgencyID
		// Agency admins can delete "user" and "admin" role accounts and
		// their own agency's dispatch logins (not super_admin)
		if !s.agencyAdminMayManage(session.AgencyID, username) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"cannot delete this user"}`))
			return
		}
	}

	self, targetAdmin := s.passwordTargetLocked(session, agencyID, username)
	guests, err := s.removeUserChecked(agencyID, username, func(u *UserAccount) error {
		if why := s.directoryEditRefusalLocked(r, u, "deleted here"); why != nil {
			return why
		}
		return nil
	}, session.Username)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		var hr *httpRefusal
		if errors.As(err, &hr) {
			writeJSONError(w, hr.code, hr.msg)
			return
		}
		if errors.Is(err, errLastSuperAdmin) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		w.WriteHeader(http.StatusNotFound)
		writeErrorBody(w, err.Error())
		return
	}
	s.revokeWebSessions(userKey(agencyID, username), "")
	s.endOrphanEmergencies() // its emergency, and its guests', end
	if targetAdmin && !self {
		s.peerAdminAction(session, agencyID, username, "deleted", "") // web_name_hold.go
	}

	w.Header().Set("Content-Type", "application/json")
	// guests_removed: the guests it had invited from the app, deleted with
	// it (identity.go).
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "guests_removed": guests})
}

// handleServerIdentity returns the server's public identity key (secure.go):
// it goes into enrollment QR codes, and its fingerprint is shown so an admin
// can read it out to someone checking a phone.
func (s *Server) handleServerIdentity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"public_key":  hex.EncodeToString(s.identityPublic()),
		"fingerprint": s.identityFingerprint(),
	})
}

// handleSignOutPhones removes every phone key of an account (QR-enrolled
// phones, including older apps whose QR copy would otherwise keep working)
// and ends all of its phone sessions. The password keeps working.
func (s *Server) handleSignOutPhones(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	username := mux.Vars(r)["username"]
	agencyID := r.URL.Query().Get("agency")
	session := s.getSession(r)
	if !isSuperAdmin(session) {
		agencyID = session.AgencyID
		if !s.agencyAdminMayManage(session.AgencyID, username) {
			writeJSONError(w, http.StatusForbidden, "cannot edit this user")
			return
		}
	}
	if agencyID == "" {
		agencyID = "default"
	}
	n, err := s.SignOutDevices(agencyID, username)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "removed": n})
}

// passwordTargetLocked: is the account the caller's own, and is it an admin
// (an agency admin's phone account, or any agency or super admin dashboard
// login)? Takes the server lock for reading.
func (s *Server) passwordTargetLocked(session *WebSession, agencyID, username string) (self, admin bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := userKey(agencyID, username)
	loginKey := ""
	if u := s.users[findKeyFold(s.users, key)]; u != nil {
		if u.Role == "admin" || u.Role == "super_admin" {
			admin = true
		}
		if k, a := s.dashboardLoginLocked(u); a != nil {
			loginKey = k
			if a.Role == "agency_admin" || a.Role == "super_admin" {
				admin = true
			}
		}
		// The person may be an admin through single sign-on only
		// (sso_switch.go): that is an admin's account too.
		if _, a := s.ssoLoginOfUserLocked(u); a != nil && (a.Role == "agency_admin" || a.Role == "super_admin") {
			admin = true
		}
	}
	if k := findKeyFold(s.webAdmins, key); k != "" {
		if loginKey == "" {
			loginKey = k
		}
		if a := s.webAdmins[k]; a.Role == "agency_admin" || a.Role == "super_admin" {
			admin = true
		}
	}
	self = session != nil && loginKey != "" && strings.EqualFold(loginKey, session.adminKey)
	return self, admin
}

// What a dashboard request would do to another account that hands its
// holder control of it: set its password, change its role (a demotion
// followed by a promotion with a new dashboard password is a password reset),
// or obtain a phone enrolment code that signs in as it.
type accountControl int

const (
	controlPassword accountControl = iota
	controlRole
	controlEnroll
)

// accountControlRefusal is the one rule for every route that sets a
// password, a role or an enrolment code (handleUpdateUser,
// handleUpdatePassword, handleUpdateRole, handleGenerateEnrollToken):
//
//   - one's own password is changed only on Change Password, which asks for
//     the current one (a borrowed session must not be enough), whatever the
//     role;
//   - a server admin may do the rest to any account;
//   - an agency admin may not do any of it to another admin (an account of
//     equal or higher role): only a server admin can. Its own role and its
//     own phone's enrolment code stay its own business.
//
// The caller has already checked that the account is in its agency. Returns
// "" when allowed, else the reason for a 403. Takes the server lock for
// reading.
func (s *Server) accountControlRefusal(session *WebSession, agencyID, username string, what accountControl) string {
	self, targetIsAdmin := s.passwordTargetLocked(session, agencyID, username)
	if self && what == controlPassword {
		return "change your own password with Change Password (it asks for your current password)"
	}
	if isSuperAdmin(session) || self || !targetIsAdmin {
		return ""
	}
	switch what {
	case controlPassword:
		return "only a server admin can reset another admin's password"
	case controlRole:
		return "only a server admin can change another admin's role"
	default:
		return "only a server admin can make a QR code for another admin"
	}
}

// forcePasswordChange marks the account's dashboard login (if it has one) as
// having to choose a new password at its next sign-in.
func (s *Server) forcePasswordChange(agencyID, username string) {
	s.mu.Lock()
	key := userKey(agencyID, username)
	admin := s.webAdmins[key]
	if u := s.users[key]; u != nil {
		if _, a := s.dashboardLoginLocked(u); a != nil {
			admin = a
		}
	}
	changed := admin != nil && !admin.SSO && !admin.MustChangePassword
	if changed {
		admin.MustChangePassword = true
	}
	s.mu.Unlock()
	if changed {
		if err := s.saveWebAdminsUnlocked(); err != nil {
			log.Printf("Saving web admins after a password reset: %v", err)
		}
	}
}

func (s *Server) handleUpdatePassword(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	username := vars["username"]
	agencyID := r.URL.Query().Get("agency")

	session := s.getSession(r)
	if !isSuperAdmin(session) {
		agencyID = session.AgencyID
		// Agency admins can set the passwords of their agency's users and
		// dispatch logins; another admin's only a server admin can reset
		// (an agency admin could otherwise take over a peer's account).
		if !s.agencyAdminMayManage(session.AgencyID, username) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"cannot edit this user"}`))
			return
		}
	}
	if why := s.accountControlRefusal(session, agencyID, username, controlPassword); why != "" {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusForbidden, why)
		return
	}

	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}

	if err := validateNewPassword(req.Password); err != nil {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := s.updatePasswordChecked(agencyID, username, req.Password, func(u *UserAccount) error {
		if why := s.directoryEditRefusalLocked(r, u, "given a password"); why != nil {
			return why
		}
		return nil
	}); err != nil {
		w.Header().Set("Content-Type", "application/json")
		var hr *httpRefusal
		if errors.As(err, &hr) {
			writeJSONError(w, hr.code, hr.msg)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		writeErrorBody(w, err.Error())
		return
	}

	s.revokeWebSessions(userKey(agencyID, username), "")
	// The admin who set it knows it: the account's dashboard login must
	// choose its own at the next sign-in.
	s.forcePasswordChange(agencyID, username)
	log.Printf("Password updated for user: %q [%s] by %q", username, agencyID, session.Username)
	s.activityLog.Add("user_password_set", username, "Password set by "+session.Username, agencyID)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleUpdateRole(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	username := vars["username"]
	agencyID := r.URL.Query().Get("agency")

	session := s.getSession(r)

	// Agency admins can change roles of "user" and "admin" accounts in their agency (not super_admin)
	if !isSuperAdmin(session) {
		agencyID = session.AgencyID
		s.mu.RLock()
		user, exists := s.users[userKey(agencyID, username)]
		superAcct := exists && s.isSuperAdminAccountLocked(user) // sso_switch.go
		s.mu.RUnlock()
		if !exists || user.AgencyID != session.AgencyID || superAcct {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"cannot edit this user"}`))
			return
		}
	}

	var req struct {
		Role string `json:"role"`
		// Dashboard password, needed when promoting an account that has no
		// dashboard login yet (it is never copied from the app password).
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Role == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"role is required"}`))
		return
	}

	// Only super admins can set super_admin role
	if req.Role == "super_admin" && (session == nil || session.Role != "super_admin") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":"only super admins can assign super admin role"}`))
		return
	}

	if req.Role != "user" && req.Role != "admin" && req.Role != "super_admin" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"role must be user, admin, or super_admin"}`))
		return
	}
	if why := s.accountControlRefusal(session, agencyID, username, controlRole); why != "" {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusForbidden, why)
		return
	}

	s.mu.RLock()
	oldRole := ""
	var dirOwned bool
	if u, ok := s.users[userKey(agencyID, username)]; ok {
		oldRole = u.Role
		dirOwned = s.dirOwnership(u)
	}
	s.mu.RUnlock()
	// The directory sync never disables, renames or deletes an account with
	// a dashboard role: giving one of its accounts a role (and with it a
	// dashboard password) takes it out of the directory's hands, which only
	// a super admin decides.
	if req.Role != oldRole && dirOwned && !isSuperAdmin(session) {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusForbidden, "This account is managed by the directory: only a super admin can change its role.")
		return
	}
	// Promotion to a dashboard role under a held login name (or one that
	// looks like it): an account created under that name some other way
	// must not become the admin that had it (web_name_hold.go).
	if req.Role != oldRole && (req.Role == "admin" || req.Role == "super_admin") {
		if why := s.nameHoldRefusal(session, agencyID, username); why != "" {
			w.Header().Set("Content-Type", "application/json")
			writeJSONError(w, http.StatusConflict, why)
			return
		}
	}
	ssoLinked, err := s.updateUserRole(agencyID, username, req.Role, req.Password)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		var hr *httpRefusal
		switch {
		case errors.As(err, &hr):
			// The person's dashboard role comes from single sign-on
			// (sso_switch.go): the reason says where.
			writeJSONError(w, hr.code, hr.msg)
		case errors.Is(err, ErrNeedsDashboardPassword):
			writeJSONError(w, http.StatusBadRequest, "needs_dashboard_password")
		case strings.HasPrefix(err.Error(), "password must"):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case strings.Contains(err.Error(), "already exists"):
			writeJSONError(w, http.StatusConflict, err.Error())
		default:
			writeJSONError(w, http.StatusNotFound, err.Error())
		}
		return
	}
	// A real role change ends the account's dashboard sessions; re-saving
	// the same role does not.
	if oldRole != req.Role {
		s.revokeWebSessions(userKey(agencyID, username), "")
		how, logAgency := "", agencyID
		if ssoLinked {
			how = " (dashboard through single sign-on, no password login)"
		}
		if oldRole == "super_admin" || req.Role == "super_admin" {
			// A change to or from super admin is a server-level entry: an
			// agency admin never sees who the super admins are.
			logAgency = ""
		}
		s.activityLog.Add("user_role_changed", username, fmt.Sprintf("Role changed from %s to %s by %s%s", oldRole, req.Role, session.Username, how), logAgency)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	out := map[string]interface{}{"status": "ok", "role": req.Role}
	if ssoLinked {
		// No password was asked for or set: the person signs in to the
		// dashboard through single sign-on.
		out["sso"] = true
	}
	json.NewEncoder(w).Encode(out)
}

func (s *Server) handleAdminChangePassword(w http.ResponseWriter, r *http.Request) {
	// Get current user from session
	session := s.getSession(r)
	if session == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"not authenticated"}`))
		return
	}
	username := session.Username

	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil ||
		len(req.CurrentPassword) > 1024 || len(req.NewPassword) > 1024 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}

	// Only a session in the forced first-login (or admin-reset) state may set
	// a new password without the current one. Any other session must prove
	// it knows the current password, so a stolen session cookie cannot be
	// turned into the account itself. Wrong guesses count against the same
	// limits as the login page.
	s.mu.RLock()
	var mustChange bool
	var curHash, pttName string
	if admin, ok := s.webAdmins[session.adminKey]; ok {
		mustChange, curHash = admin.MustChangePassword, admin.PasswordHash
	}
	if u, ok := s.users[session.adminKey]; ok {
		// An account the directory manages never gets a phone password
		// (its phones use device keys): only the dashboard password changes.
		if !s.dirOwnership(u) {
			pttName = u.Username
		}
	}
	s.mu.RUnlock()
	if !mustChange {
		ip := s.clientIP(r)
		acct := foldKey(session.adminKey)
		unreserve, reserved := webPasswordGate.reserve(ip, true) // a session: known for its account
		if !reserved {
			refuseAddrBusy(w)
			return
		}
		defer unreserve()
		if locked, left, _ := s.loginLimit.blocked(ip, acct); locked {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprintf(w, `{"error":"too many attempts, try again in %d minute(s)"}`, int(left.Minutes())+1)
			return
		}
		unslot, got := webPasswordGate.slot(acct) // a session: this account's reserved share
		if !got {
			refuseGateBusy(w, webPasswordGate.wait)
			return
		}
		ok := req.CurrentPassword != "" && curHash != "" && checkDashboardPassword(req.CurrentPassword, curHash)
		unslot()
		if !ok {
			if s.loginLimit.failed(ip, acct) {
				log.Printf("Web login lockout: too many wrong current passwords on change-password for %q [%q] from %s",
					username, session.AgencyID, ip)
			}
			log.Printf("Password change refused: wrong current password for %q [%q] from %s", username, session.AgencyID, ip)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"current password is incorrect"}`))
			return
		}
	}

	if len(req.NewPassword) < 12 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"password must be at least 12 characters"}`))
		return
	}
	lowPw := strings.ToLower(req.NewPassword)
	if lowPw == "admin" || lowPw == "password" || lowPw == "123456789012" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"password is too common, choose a stronger one"}`))
		return
	}

	// Hashed before taking the server lock: a bcrypt held under it stalled
	// every packet for a quarter of a second.
	newHash, err := hashPasswordSecure(req.NewPassword)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"failed to hash password"}`))
		return
	}
	// The phone account's verifier (credentials.go), also before the lock.
	var pttPw *Verifier
	if pttName != "" {
		pttPw = s.passwordVerifier(req.NewPassword, pttName)
	}
	s.mu.Lock()
	admin, exists := s.webAdmins[session.adminKey]
	if !exists {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"admin not found"}`))
		return
	}
	admin.PasswordHash = newHash
	admin.MustChangePassword = false
	adminSnap := *admin

	// End every OTHER session of this account (a stolen cookie dies with the
	// old password); this one carries on under the new hash.
	token := sessionToken(r)
	s.revokeWebSessionsLocked(session.adminKey, token)
	if cur := s.webSessions[token]; cur != nil {
		cur.pwHash = newHash
	}

	// Keep the PTT account in step. An agency_admin usually has a users.json
	// entry too, and changing only the dashboard hash leaves the app unable to
	// log in with the new password — the two stores must not drift apart.
	pttSynced := false
	user, ok := s.users[session.adminKey]
	byDirectory := ok && s.dirOwnership(user)
	if ok && !byDirectory && pttPw != nil && user.Username == pttPw.Name {
		user.Password, user.PasswordHash = pttPw, ""
		pttSynced = true
	} else if ok && !byDirectory {
		log.Printf("Password change: the phone password of %q was not changed (the account changed meanwhile, or no identity key)", username)
	}
	s.mu.Unlock()

	if err := s.saveWebAdminsUnlocked(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"failed to save"}`))
		return
	}
	if pttSynced {
		if err := s.saveUsersUnlocked(); err != nil {
			log.Printf("Password change: failed to save users for %q: %v", username, err)
		}
	}

	s.removeInitialPasswordFile(session.adminKey)
	// The new password ended every known-device cookie of the account
	// (web_login_known.go); this browser gets a new one.
	s.setKnownDevice(w, r, foldKey(session.adminKey), &adminSnap)
	log.Printf("Web admin password changed for: %q [%s]", username, session.AgencyID)
	s.activityLog.Add("user_password_set", username, "Own dashboard password changed by "+username, session.AgencyID)
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

// --- Agency Management ---

func (s *Server) handleGetAgencies(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s.mu.RLock()
	defer s.mu.RUnlock()

	agencies := make([]map[string]interface{}, 0, len(s.agencies))
	for _, agency := range s.agencies {
		// Count users in this agency
		userCount := 0
		adminUsername := ""
		for _, user := range s.users {
			if user.AgencyID == agency.ID {
				userCount++
				// Find agency admin from users with admin role
				if user.Role == "admin" && adminUsername == "" {
					adminUsername = user.Username
				}
			}
		}
		// Also check webAdmins for legacy agency admins
		if adminUsername == "" {
			for _, admin := range s.webAdmins {
				if admin.AgencyID == agency.ID && admin.Role == "agency_admin" {
					adminUsername = admin.Username
					break
				}
			}
		}
		agencies = append(agencies, map[string]interface{}{
			"id":              agency.ID,
			"name":            agency.Name,
			"created_at":      agency.CreatedAt,
			"max_users":       agency.MaxUsers,
			"max_channels":    agency.MaxChannels,
			"user_count":      userCount,
			"admin":           adminUsername,
			"floor_control":   agency.FloorControl,
			"queue_when_busy": agency.QueueWhenBusy,
		})
		if agency.ExternalID != "" { // identity.go (this route is super admin only)
			agencies[len(agencies)-1]["external_id"] = agency.ExternalID
			agencies[len(agencies)-1]["external_source"] = agency.ExternalSource
		}
	}
	json.NewEncoder(w).Encode(agencies)
}

func (s *Server) handleCreateAgency(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		MaxUsers    int    `json:"max_users"`
		MaxChannels int    `json:"max_channels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}

	if req.ID == "" || req.Name == "" {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"id and name required"}`))
		return
	}
	if err := validateAgencyID(req.ID); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateDisplayName("agency name", req.Name); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.MaxUsers <= 0 {
		req.MaxUsers = 100
	}
	// Talkgroups only (0-49). 50-98 is the pool the server allocates from for
	// mutual-aid patches and ad-hoc groups, 99 is EMERGENCY, and the bridges
	// sit at 100+ (channel_ranges.go), so an agency does not own those.
	if req.MaxChannels <= 0 {
		req.MaxChannels = MaxAgencyTalkgroups
	}
	if req.MaxChannels > MaxAgencyTalkgroups {
		req.MaxChannels = MaxAgencyTalkgroups
	}

	s.mu.Lock()
	if _, exists := s.agencies[req.ID]; exists {
		s.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"error":"agency already exists"}`))
		return
	}

	s.agencies[req.ID] = &Agency{
		ID:          req.ID,
		Name:        req.Name,
		CreatedAt:   time.Now().Format(time.RFC3339),
		MaxUsers:    req.MaxUsers,
		MaxChannels: req.MaxChannels,
	}
	s.ensureAgencyChannels(req.ID)
	err := s.saveAgencies() // under the lock: it iterates s.agencies
	s.mu.Unlock()

	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeErrorBody(w, fmt.Sprintf("failed to save: %s", err.Error()))
		return
	}

	log.Printf("Created agency: %q (%s)", req.Name, req.ID)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "id": req.ID})
}

func (s *Server) handleUpdateAgency(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	id := vars["id"]

	var req struct {
		Name        string `json:"name"`
		MaxUsers    int    `json:"max_users"`
		MaxChannels int    `json:"max_channels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}
	if err := validateDisplayName("agency name", req.Name); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	agency, exists := s.agencies[id]
	if !exists {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"agency not found"}`))
		return
	}

	if req.Name != "" {
		agency.Name = req.Name
	}
	if req.MaxUsers > 0 {
		agency.MaxUsers = req.MaxUsers
	}
	if req.MaxChannels > 0 {
		agency.MaxChannels = req.MaxChannels
	}
	err := s.saveAgencies() // under the lock: it iterates s.agencies
	s.mu.Unlock()

	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeErrorBody(w, fmt.Sprintf("failed to save: %s", err.Error()))
		return
	}

	log.Printf("Updated agency: %s", id)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleDeleteAgency(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	id := vars["id"]

	if id == "default" {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"cannot delete default agency"}`))
		return
	}

	s.mu.Lock()
	if _, exists := s.agencies[id]; !exists {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"agency not found"}`))
		return
	}

	// Check if agency has users
	for _, user := range s.users {
		if user.AgencyID == id {
			s.mu.Unlock()
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":"agency still has users, remove them first"}`))
			return
		}
	}

	// Remove agency channels
	for key := range s.channels {
		if strings.HasPrefix(key, id+":") {
			delete(s.channels, key)
		}
	}

	// Remove agency admin(s)
	for username, admin := range s.webAdmins {
		if admin.AgencyID == id {
			delete(s.webAdmins, username)
			s.revokeWebSessionsLocked(username, "") // and their open consoles close now
		}
	}

	delete(s.agencies, id)
	s.dropSSOAgencyLocked(id) // agency_switch.go
	// Nothing of the deleted agency may come back to an agency created later
	// under the same ID: shares, transmit grants, ownership (dir_channels.go).
	dirChanged, bridgesChanged, zelloChanged, withdrawn := s.forgetAgencyLocked(id)
	if dirChanged {
		if err := s.saveDirChannelsLocked(); err != nil {
			log.Printf("Shared channels: failed to save after deleting agency %s: %v", id, err)
		}
	}
	s.mu.Unlock()
	s.sendDirWithdrawals(withdrawn)
	s.gcImages() // its logo, talkgroup and channel images (channel_images.go)

	// The savers iterate server maps: hold s.mu (read) while they run.
	s.mu.RLock()
	s.saveAgencies()
	s.saveWebAdmins()
	s.mu.RUnlock()
	if bridgesChanged {
		if err := s.saveLMRBridges(); err != nil {
			log.Printf("LMR: failed to save bridges after deleting agency %s: %v", id, err)
		}
	}
	if zelloChanged {
		if err := s.saveZelloBridges(); err != nil {
			log.Printf("Zello: failed to save bridges after deleting agency %s: %v", id, err)
		}
	}
	// Map markers follow: bridges, shared channels (a share-all channel
	// reached the deleted agency without any file changing).
	s.takMarkersChanged()

	log.Printf("Deleted agency: %s", id)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleCreateAgencyAdmin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	agencyID := vars["id"]

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}

	if req.Username == "" || req.Password == "" {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"username and password required"}`))
		return
	}
	if err := validateNewPassword(req.Password); err != nil {
		w.Header().Set("Content-Type", "application/json")
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateNewAccountName(req.Username); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	if _, exists := s.agencies[agencyID]; !exists {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"agency not found"}`))
		return
	}

	key := userKey(agencyID, req.Username)
	dup := false
	for k := range s.webAdmins {
		if strings.EqualFold(k, key) {
			dup = true // "Admin" next to "admin" would be ambiguous at login
		}
	}
	if dup {
		s.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"error":"admin username already exists in this agency"}`))
		return
	}

	bcryptHash, err := hashPasswordSecure(req.Password)
	if err != nil {
		s.mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"failed to hash password"}`))
		return
	}
	s.webAdmins[key] = &WebAdmin{
		Username:           req.Username,
		PasswordHash:       bcryptHash,
		Role:               "agency_admin",
		AgencyID:           agencyID,
		MustChangePassword: true,
	}
	s.mu.Unlock()

	if err := s.saveWebAdminsUnlocked(); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeErrorBody(w, fmt.Sprintf("failed to save: %s", err.Error()))
		return
	}

	log.Printf("Created agency admin: %q for agency %s", req.Username, agencyID)
	if sess := s.getSession(r); sess != nil {
		s.activityLog.Add("user_created", req.Username, fmt.Sprintf("Agency admin login created in agency %s by %s", agencyID, sess.Username), agencyID)
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "username": req.Username})
}

// --- Mutual Aid Management ---

func (s *Server) handleGetMutualAid(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s.mu.RLock()
	defer s.mu.RUnlock()

	links := make([]map[string]interface{}, 0, len(s.mutualAidLinks))
	for _, link := range s.mutualAidLinks {
		// Build agency names list
		agencyNames := make([]string, 0, len(link.Agencies))
		for _, aid := range link.Agencies {
			name := aid
			if a, ok := s.agencies[aid]; ok {
				name = a.Name
			}
			agencyNames = append(agencyNames, name)
		}
		links = append(links, map[string]interface{}{
			"id":           link.ID,
			"agencies":     link.Agencies,
			"agency_names": agencyNames,
			"channel":      link.Channel,
			"channel_name": link.ChannelName,
			"created_at":   link.CreatedAt,
			"created_by":   link.CreatedBy,
			"active":       link.Active,
		})
	}
	json.NewEncoder(w).Encode(links)
}

func (s *Server) handleCreateMutualAid(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		Agencies    []string `json:"agencies"`
		ChannelName string   `json:"channel_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}

	if len(req.Agencies) < 2 {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"at least two agencies are required"}`))
		return
	}

	// Check for duplicates
	seen := make(map[string]bool)
	for _, a := range req.Agencies {
		if seen[a] {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"duplicate agency in list"}`))
			return
		}
		seen[a] = true
	}

	if req.ChannelName == "" {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"channel name is required"}`))
		return
	}

	session := s.getSession(r)

	s.mu.Lock()
	// Verify all agencies exist
	for _, aid := range req.Agencies {
		if _, ok := s.agencies[aid]; !ok {
			s.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			writeErrorBody(w, fmt.Sprintf("agency %s not found", aid))
			return
		}
	}

	// Auto-assign channel number from the shared block (50-98, then the
	// extension with extended_channels on).
	channel := s.pickMutualAidChannel()
	if channel == 0 {
		s.mu.Unlock()
		// Names the real range(s): "block 50-98 is full", or both blocks with
		// extended_channels on (this used to say "10-19", from before the
		// shared block moved).
		writeJSONError(w, http.StatusConflict, "no free channel — the shared "+s.blockFullText(sharedBlock)+
			" (remove a patch or ad-hoc group)")
		return
	}

	// Generate link ID
	idBytes := make([]byte, 8)
	rand.Read(idBytes)
	linkID := hex.EncodeToString(idBytes)

	createdBy := ""
	if session != nil {
		createdBy = session.Username
	}

	link := &MutualAidLink{
		ID:          linkID,
		Agencies:    req.Agencies,
		Channel:     channel,
		ChannelName: req.ChannelName,
		CreatedAt:   time.Now().Format(time.RFC3339),
		CreatedBy:   createdBy,
		Active:      true,
	}
	s.mutualAidLinks[linkID] = link
	for _, a := range req.Agencies {
		s.ensureSharedExtChannelLocked(a, channel)
	}
	s.mu.Unlock()

	// Notify in background so the HTTP response returns immediately
	go s.notifyMutualAidChannel(req.Agencies, channel, req.ChannelName, true)
	// Linked agencies can now see each other, so push a fresh roster to each —
	// otherwise their merged user list stays stale until the next join/leave.
	go func(agencies []string) {
		for _, a := range agencies {
			s.broadcastRoster(a)
		}
	}(append([]string(nil), req.Agencies...))

	if err := s.saveMutualAid(); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeErrorBody(w, fmt.Sprintf("failed to save: %s", err.Error()))
		return
	}

	log.Printf("Created mutual aid link: %v on channel %d (%q) (by %q)", req.Agencies, channel, req.ChannelName, createdBy)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "id": linkID})
}

func (s *Server) handleDeleteMutualAid(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	id := vars["id"]

	s.mu.Lock()
	link, exists := s.mutualAidLinks[id]
	if !exists {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"mutual aid link not found"}`))
		return
	}

	agencies := link.Agencies
	oldChannel := link.Channel
	channelName := link.ChannelName

	delete(s.mutualAidLinks, id)
	s.mu.Unlock()

	// Notify clients in background so HTTP response returns immediately
	go s.notifyMutualAidChannel(agencies, oldChannel, channelName, false)
	// The link is gone: re-push each agency's roster so partner users drop off.
	go func(ags []string) {
		for _, a := range ags {
			s.broadcastRoster(a)
		}
	}(append([]string(nil), agencies...))

	s.saveMutualAid()

	log.Printf("Deleted mutual aid link: %v on channel %d", agencies, oldChannel)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// --- Guest Events ---

func (s *Server) handleGetGuestEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Agency admins only see events their agency created; super_admins see all.
	session := s.getSession(r)
	ownerFilter := ""
	if !isSuperAdmin(session) {
		ownerFilter = session.AgencyID
	}

	s.mu.RLock()
	events := make([]map[string]interface{}, 0, len(s.guestEvents))
	for _, ev := range s.guestEvents {
		if ownerFilter != "" && ev.OwnerAgencyID != ownerFilter {
			continue
		}
		if ev.Token == "" {
			events = append(events, s.incidentEventJSONLocked(ev)) // web access only
			continue
		}
		agencyName := ev.AgencyID
		if a, ok := s.agencies[ev.AgencyID]; ok {
			agencyName = a.Name
		}
		// Count currently connected clients for this guest user
		connectedCount := 0
		guestKey := userKey(ev.AgencyID, ev.Username)
		for k := range s.clients {
			if k == guestKey {
				connectedCount++
			}
		}
		e := map[string]interface{}{
			"id":          ev.ID,
			"name":        ev.Name,
			"agency_id":   ev.AgencyID,
			"agency_name": agencyName,
			"channel":     ev.Channel,
			"username":    ev.Username,
			"token":       ev.Token,
			"created_at":  ev.CreatedAt,
			"created_by":  ev.CreatedBy,
			"connected":   connectedCount,
		}
		if ev.ExpiresAt != nil {
			e["expires_at"] = ev.ExpiresAt.Format(time.RFC3339)
		}
		e["app"] = true
		s.addWebAccessJSONLocked(e, ev) // web_guest.go
		events = append(events, e)
	}
	s.mu.RUnlock()
	s.nameIncidentChannels(events) // web_guest.go
	json.NewEncoder(w).Encode(events)
}

func (s *Server) handleCreateGuestEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Name      string   `json:"name"`
		Channel   int      `json:"channel"`
		ExpiresIn string   `json:"expires_in"` // e.g. "2h", "24h", "72h", "" = never
		Agencies  []string `json:"agencies"`   // existing agencies to bridge into the event channel
		// The access the event gives (web_guest.go): app guests (the
		// QR for the app, as above), web browser guests, or both. Unset
		// = app only; type "incident" = web only.
		App  *bool  `json:"app"`
		Web  *bool  `json:"web"`
		Type string `json:"type"`
		// Web access: the agency's channels it offers, and (super admin
		// only) which agency.
		Channels []int  `json:"channels"`
		AgencyID string `json:"agency_id"`
		// With app guests too: do web guests get the event channel?
		// Unset = yes.
		EventChannel *bool `json:"event_channel"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}

	if req.Name == "" {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"event name is required"}`))
		return
	}
	if req.Type != "" && req.Type != GuestEventTypeIncident {
		writeJSONError(w, http.StatusBadRequest, "unknown event type")
		return
	}
	wantApp, wantWeb := req.Type == "", req.Type == GuestEventTypeIncident
	if req.App != nil || req.Web != nil {
		wantApp = req.App != nil && *req.App
		wantWeb = req.Web != nil && *req.Web
	}
	if !wantApp && !wantWeb {
		writeJSONError(w, http.StatusBadRequest, "choose app guests, web browser guests, or both")
		return
	}
	if err := validateDisplayName("event name", req.Name); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	var expiresAt *time.Time
	if req.ExpiresIn != "" {
		dur, err := time.ParseDuration(req.ExpiresIn)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid expires_in duration (use e.g. 2h, 24h, 168h)"}`))
			return
		}
		if err := checkGuestEventExpiry(dur); err != nil { // account_limits.go
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		t := time.Now().Add(dur)
		expiresAt = &t
	}

	session := s.getSession(r)
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	createdBy := session.Username
	if !wantApp {
		s.createIncidentEventHTTP(w, session, req.Name, req.AgencyID, req.Channels, expiresAt)
		return
	}
	ownerAgencyID := ""
	// Agency admins own the events they create; super_admin events are unscoped.
	if !isSuperAdmin(session) {
		ownerAgencyID = session.AgencyID
		// Bridging an agency into the event channel patches every one of its
		// members in, so it needs that agency's consent: a standing
		// agreement or an approved mutual-aid patch with the creator.
		s.mu.RLock()
		var refused []string
		for _, aid := range req.Agencies {
			if aid != "" && !s.guestIncludeAllowedLocked(ownerAgencyID, aid) {
				refused = append(refused, aid)
			}
		}
		s.mu.RUnlock()
		if len(refused) > 0 {
			writeJSONError(w, http.StatusForbidden,
				"these agencies have no mutual-aid agreement with yours and cannot be included: "+strings.Join(refused, ", "))
			return
		}
	}

	var ev *GuestEvent
	var err error
	if wantWeb {
		// Both: an agency admin's web guests are its own agency's; a
		// server admin names the agency (web_guest.go).
		webAgency := ownerAgencyID
		if isSuperAdmin(session) {
			webAgency = req.AgencyID
		}
		eventChannel := req.EventChannel == nil || *req.EventChannel
		ev, err = s.CreateCombinedEvent(req.Name, ownerAgencyID, webAgency, req.Channel, req.Channels, eventChannel, expiresAt, createdBy, req.Agencies)
	} else {
		ev, err = s.CreateGuestEvent(req.Name, ownerAgencyID, req.Channel, expiresAt, createdBy, req.Agencies)
	}
	if errors.Is(err, errAgencyLimit) {
		writeJSONError(w, http.StatusConflict, strings.TrimPrefix(err.Error(), errAgencyLimit.Error()+": "))
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeErrorBody(w, err.Error())
		return
	}

	resp := map[string]interface{}{
		"status":    "ok",
		"id":        ev.ID,
		"name":      ev.Name,
		"username":  ev.Username,
		"token":     ev.Token,
		"channel":   ev.Channel,
		"agency_id": ev.AgencyID,
	}
	if ev.hasWebAccess() {
		resp["web_token"] = ev.WebToken
		resp["channels"] = ev.Channels
		resp["web_agency_id"] = ev.WebAgencyID
	}
	if ev.ExpiresAt != nil {
		resp["expires_at"] = ev.ExpiresAt.Format(time.RFC3339)
	}
	json.NewEncoder(w).Encode(resp)
}

// guestIncludeAllowedLocked reports whether an event created by agency owner
// may bridge agency target into its channel: its own agency, an agency that
// trusts owner (standing agreement), or one with a live mutual-aid patch with
// owner that is not itself a guest-event bridge. Unknown and event-* agencies
// are refused. Caller holds s.mu.
func (s *Server) guestIncludeAllowedLocked(owner, target string) bool {
	if owner == "" || target == "" {
		return false
	}
	t := s.agencies[target]
	if t == nil || strings.HasPrefix(target, "event-") {
		return false
	}
	if target == owner || t.trustsAgency(owner) {
		return true
	}
	eventLinks := make(map[string]bool, len(s.guestEvents))
	for _, ev := range s.guestEvents {
		if ev.MutualAidLinkID != "" {
			eventLinks[ev.MutualAidLinkID] = true
		}
	}
	for id, l := range s.mutualAidLinks {
		if !l.Active || eventLinks[id] {
			continue
		}
		var hasOwner, hasTarget bool
		for _, a := range l.Agencies {
			hasOwner = hasOwner || a == owner
			hasTarget = hasTarget || a == target
		}
		if hasOwner && hasTarget {
			return true
		}
	}
	return false
}

// handleGetGuestEventAgencies lists the agencies the caller may bridge into a
// guest event: all of them for a super admin, otherwise the caller's own and
// those with an agreement (see guestIncludeAllowedLocked).
func (s *Server) handleGetGuestEventAgencies(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	s.mu.RLock()
	out := make([]map[string]string, 0)
	for id, a := range s.agencies {
		if strings.HasPrefix(id, "event-") {
			continue
		}
		if !isSuperAdmin(session) && !s.guestIncludeAllowedLocked(session.AgencyID, id) {
			continue
		}
		out = append(out, map[string]string{"id": id, "name": a.Name})
	}
	s.mu.RUnlock()
	json.NewEncoder(w).Encode(out)
}

func (s *Server) handleDeleteGuestEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	id := vars["id"]

	// Agency admins may only delete events their own agency created.
	session := s.getSession(r)
	if !isSuperAdmin(session) {
		s.mu.RLock()
		ev, ok := s.guestEvents[id]
		owner := ""
		if ok {
			owner = ev.OwnerAgencyID
		}
		s.mu.RUnlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":"guest event not found"}`))
			return
		}
		if owner != session.AgencyID {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"not authorized to delete this event"}`))
			return
		}
	}

	if err := s.DeleteGuestEvent(id); err != nil {
		w.WriteHeader(http.StatusNotFound)
		writeErrorBody(w, err.Error())
		return
	}

	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// --- Dispatch Console ---

// requireDispatchOrAdmin allows dispatch, agency_admin, and super_admin roles.
func (s *Server) requireDispatchOrAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session := s.getSession(r)
		if session == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		if session.Role != "dispatch" && session.Role != "agency_admin" && session.Role != "super_admin" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"dispatch access required"}`))
			return
		}
		next(w, r)
	}
}

// handleDispatchClients returns the list of active PTT clients for the dispatch user's agency.
func (s *Server) handleDispatchClients(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	if session == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	clients := s.GetClients(session.AgencyID)
	json.NewEncoder(w).Encode(clients)
}

// handleDispatchSetChannel updates the dispatch user's active listening/transmit channel.
func (s *Server) handleDispatchSetChannel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	if session == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	var req struct {
		Channel int `json:"channel"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid request"}`))
		return
	}

	key := userKey(session.AgencyID, session.Username)
	s.mu.Lock()
	if client, ok := s.clients[key]; ok {
		client.Channel = req.Channel
		s.emergencyMembersChanged()
		s.countsMarkAll() // consoles set a channel's console flag (channel_counts.go)
	}
	s.mu.Unlock()

	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "channel": req.Channel})
}

// handleDispatchWebSocket handles the bidirectional dispatch WebSocket connection.
// Binary frames from browser → relay as audio to PTT clients on the dispatch user's channel.
// Binary audio frames from PTT clients → pushed to dispatch browser.
// JSON frames from browser → handle channel switch.
func (s *Server) handleDispatchWebSocket(w http.ResponseWriter, r *http.Request) {
	token := sessionToken(r)
	session := s.sessionFor(token)
	if session == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !consoleRole(session.Role) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	releaseSock, okSock, whySock := openSessionSocket(token, session.adminKey) // web_static.go
	if !okSock {
		http.Error(w, whySock, http.StatusTooManyRequests)
		return
	}
	defer releaseSock()

	up := upgrader
	embedded := s.embeddedConsole(r) // console_embed.go; not our own page
	if embedded {
		up.CheckOrigin = func(*http.Request) bool { return true }
	}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("Dispatch WebSocket upgrade error: %v", err)
		return
	}
	defer conn.Close()

	key := consoleConnKey(session.AgencyID, session.Username, embedded) // console_slots.go
	where := ""
	if embedded {
		where = " (in another web app)"
	}
	dc := &DispatchConn{Send: make(chan []byte, 256), Text: make(chan []byte, 256), token: token, done: make(chan struct{}),
		scope: session.AgencyID, refresh: make(chan struct{}, 1)}
	// The largest message a console sends: a "read" list of 300 message
	// ids or a 2,000-character message (JSON-escaped), well under 64 KB;
	// an audio frame is at most 1,501 bytes.
	conn.SetReadLimit(64 << 10)

	// Register virtual PTT client for this dispatch user (channel 0 of its
	// agency by default). Its loopback address routes packets sent "to" it (floor
	// grants, emergency alerts) over this WebSocket — dispatch_audio.go.
	fakeAddr := newDispatchAddr()
	dispatchByAddr.Store(fakeAddr.String(), dc)
	defer dispatchByAddr.Delete(fakeAddr.String())
	virtualClient := &Client{
		Username:      session.Username,
		AgencyID:      session.AgencyID,
		Addr:          fakeAddr,
		Channel:       0,
		LastHeartbeat: time.Now(),
		ConnectedAt:   time.Now(),
		embedded:      embedded,
	}
	if session.AgencyID == "" {
		virtualClient.Channel = consoleNoChannel // until it picks one (console_target.go)
	}
	// One console per account and slot (the Command page, another web app)
	// at a time, the newest: an older tab or window
	// of the same account is closed and told so, instead of acting on this
	// one's state (they share the client record). A floor it holds is
	// released now, not at the dead-man timeout (its own clean-up skips
	// that once it is no longer the current connection).
	s.mu.RLock()
	old := s.dispatchConns[key]
	s.mu.RUnlock()
	if old != nil {
		s.dispatchPTT(key, &old.tx, false)
		old.end("superseded")
	}
	s.mu.Lock()
	s.putClientLocked(key, virtualClient) // agency_index.go
	s.noteClientCountLocked()             // consoles count toward max_clients, never refused
	s.dispatchConns[key] = dc
	s.emergencyMembersChanged()
	s.countsMarkAll() // consoles set a channel's console flag (channel_counts.go)
	s.mu.Unlock()
	current := func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.dispatchConns[key] == dc
	}

	log.Printf("Dispatch connected: %q [%s]%s", session.Username, session.AgencyID, where)
	s.activityLog.Add("dispatch_connect", session.Username, "Dispatch console connected"+where, session.AgencyID)

	defer func() {
		// Only tear down the registration if it still points to THIS connection.
		// On a quick refresh the new connection registers under the same key
		// before this old connection's cleanup runs; deleting blindly would
		// deregister the live connection and silently break audio fan-out.
		if current() {
			s.dispatchPTT(key, &dc.tx, false) // never leave a held floor behind
		}
		s.mu.Lock()
		if s.dispatchConns[key] == dc {
			delete(s.dispatchConns, key)
			s.dropClientLocked(key)
			s.mu.Unlock()
			log.Printf("Dispatch disconnected: %q [%s]%s", session.Username, session.AgencyID, where)
			s.activityLog.Add("dispatch_disconnect", session.Username, "Dispatch console disconnected"+where, session.AgencyID)
		} else {
			s.mu.Unlock()
			log.Printf("Dispatch stale connection closed for %q [%s] (newer connection active)", session.Username, session.AgencyID)
		}
	}()

	// Set up ping/pong
	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	// Send initial client list
	s.sendDispatchUpdate(conn, key, session.AgencyID)
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	conn.WriteJSON(map[string]interface{}{"type": "messages", "list": s.messageHistory(session.AgencyID)})
	for _, e := range activeEmergencies(session.AgencyID) {
		conn.WriteJSON(e)
	}

	// Read pump — handles inbound binary audio + JSON channel switch
	go func() {
		var lastRefusedNote time.Time // consoleRefusedNotice (dispatch_limits.go)
		for {
			msgType, data, err := conn.ReadMessage()
			if err != nil {
				log.Printf("Dispatch read pump closing for %q [%s]: %v", session.Username, session.AgencyID, err)
				conn.Close()
				return
			}
			if !current() {
				continue // superseded by a newer tab: it no longer acts (closing)
			}
			if msgType == websocket.BinaryMessage {
				// Opus from the console's microphone (dispatch_audio.go).
				// Older consoles sent raw PCM with no marker; ignore that.
				if len(data) > 1 && data[0] == dispatchFrameAudioIn {
					s.dispatchAudioIn(key, &dc.tx, data[1:])
				}
			} else if msgType == websocket.TextMessage {
				var msg struct {
					Type    string         `json:"type"`
					Channel int            `json:"channel"`
					Agency  string         `json:"agency"`
					AllCall bool           `json:"allcall"`
					Down    bool           `json:"down"`
					Keys    []string       `json:"keys"`
					User    string         `json:"user"`
					Code    uint8          `json:"code"`
					Text    string         `json:"text"`
					Unit    *messageTarget `json:"unit"`
					ToChan  string         `json:"to_channel"`
					ToAll   string         `json:"to_agency"`
					IDs     []string       `json:"ids"`
					Tak     *struct {
						Agency string `json:"agency"`
						UID    string `json:"uid"`
						Source string `json:"source"` // "master": a user on the master TAK server
						// Callsign: what the console showed; a display fallback only.
						Callsign string `json:"callsign"`
					} `json:"tak"`
				}
				if err := json.Unmarshal(data, &msg); err != nil {
					continue
				}
				// Held to a person's pace, per account (dispatch_limits.go);
				// push-to-talk (press and release) always goes through. A
				// refused command is never dropped silently: the console is
				// told what was not done (retest S-C10).
				if msg.Type != "ptt" && !consoleCommandAllowed(consoleAccountKey(key), time.Now()) {
					if note := consoleRefusedNotice(&lastRefusedNote, msg.Type, msg.Text, time.Now()); note != nil {
						select {
						case dc.Text <- note:
						default:
						}
					}
					continue
				}
				switch msg.Type {
				case "channel":
					// Changing channel mid-transmission ends the transmission,
					// and talk goes to the channel again, not a unit.
					s.dispatchPTT(key, &dc.tx, false)
					dc.tx.mu.Lock()
					dc.tx.direct = nil
					dc.tx.mu.Unlock()
					s.consoleSetChannel(key, session, msg.Agency, msg.Channel, msg.AllCall) // console_target.go
				case "shared_keep":
					// The browser's saved list of kept shared channels
					// (dispatch_shared.go): only those it may see stay.
					ids := msg.IDs
					if len(ids) > 2*consoleKeepMax {
						ids = ids[:2*consoleKeepMax]
					}
					kept := s.consoleKeepShared(key, ids)
					logConsoleKeep(session.Username, session.AgencyID, len(ids), len(kept))
					if data, err := json.Marshal(map[string]interface{}{"type": "shared_kept", "ids": kept, "max": consoleKeepMax}); err == nil {
						select {
						case dc.Text <- data:
						default:
						}
					}
				case "ptt":
					if msg.Down && !s.consoleTargetOK(key, &dc.tx, data) { // console_target.go
						continue
					}
					s.dispatchPTT(key, &dc.tx, msg.Down)
				case "direct":
					// Talk to one unit instead of the channel; user "" = back
					// to the channel (dispatch_direct.go).
					s.consoleSetDirect(key, &dc.tx, msg.Agency, msg.User)
				case "status":
					s.mu.RLock()
					c := s.clients[key]
					s.mu.RUnlock()
					if c != nil {
						s.consoleSetStatus(c, msg.Agency, msg.User, msg.Code)
					}
				case "message":
					s.mu.RLock()
					c := s.clients[key]
					s.mu.RUnlock()
					if c != nil && msg.Tak != nil {
						s.consoleSendTakMessage(c, msg.Tak.Agency, msg.Tak.UID, msg.Text, msg.Tak.Source, msg.Tak.Callsign)
					} else if c != nil {
						s.consoleSendMessage(c, msg.Text, msg.Unit, msg.ToChan, msg.ToAll)
					}
				case "read":
					s.mu.RLock()
					c := s.clients[key]
					s.mu.RUnlock()
					if c != nil && len(msg.IDs) <= 300 {
						s.consoleMarkRead(c, msg.IDs)
					}
				case "monitor":
					mon, kept := map[string]bool{}, []string{}
					for _, k := range msg.Keys {
						a := agencyFromKey(k)
						if session.AgencyID != "" && a != session.AgencyID {
							continue // a console only monitors its own agency
						}
						if len(mon) < consoleMonitorMax && !mon[k] {
							mon[k] = true
							kept = append(kept, k)
						}
					}
					s.mu.Lock()
					if c, ok := s.clients[key]; ok {
						setConsoleMonitorLocked(c, mon)
						s.emergencyMembersChanged()
						s.countsMarkAll() // the console flag (channel_counts.go)
					}
					s.mu.Unlock()
					s.consoleText(key, map[string]interface{}{"type": "monitor", "keys": kept, "max": consoleMonitorMax})
				}
			}
		}
	}()

	// Send loop — pump outbound audio frames and periodic JSON updates to browser
	ticker := time.NewTicker(2 * time.Second)
	pingTicker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	defer pingTicker.Stop()

	for {
		select {
		case <-s.shutdown:
			return
		case <-session.ended: // switched to another agency (also while connecting)
			dc.end("switched")
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			conn.WriteJSON(map[string]string{"type": "closed", "reason": "switched"})
			return
		case <-dc.done:
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			conn.WriteJSON(map[string]string{"type": "closed", "reason": dc.doneWhy})
			log.Printf("Dispatch console closed for %q [%s]: %s", session.Username, session.AgencyID, dc.doneWhy)
			return
		case frame := <-dc.Send:
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
				return
			}
		case text := <-dc.Text:
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := conn.WriteMessage(websocket.TextMessage, text); err != nil {
				return
			}
		case <-dc.refresh:
			// A unit's body cam came on or went off: the list now, not at the
			// next tick (consolesRefreshLocked).
			if err := s.sendDispatchUpdate(conn, key, session.AgencyID); err != nil {
				return
			}
		case <-ticker.C:
			// The console's placeholder client never sends UDP heartbeats, so
			// the heartbeat sweep dropped it after the timeout and the console
			// went deaf about a minute in. Keep it alive while connected.
			s.mu.Lock()
			if s.dispatchConns[key] == dc {
				if c, ok := s.clients[key]; ok {
					c.LastHeartbeat = time.Now()
				} else {
					virtualClient.LastHeartbeat = time.Now()
					s.putClientLocked(key, virtualClient)
				}
			}
			s.mu.Unlock()
			if err := s.sendDispatchUpdate(conn, key, session.AgencyID); err != nil {
				return
			}
		case <-pingTicker.C:
			// An open console keeps its session alive (a dispatcher on shift
			// is never idled out); a revoked or expired session disconnects.
			if cur := s.sessionFor(token); cur == nil || cur.Role != session.Role || cur.AgencyID != session.AgencyID {
				log.Printf("Dispatch console closed: session for %q [%s] ended", session.Username, session.AgencyID)
				return
			}
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// sendDispatchUpdate sends a JSON client-list update to a dispatch browser connection.
func (s *Server) sendDispatchUpdate(conn *websocket.Conn, key, agencyID string) error {
	agencies, channels := s.dispatchDirectory(agencyID)
	channels = append(channels, s.consoleSharedRows(key)...) // kept shared channels (dispatch_shared.go)
	msg := WebSocketMessage{
		Type: "update",
		Data: map[string]interface{}{
			"clients":   s.GetClients(agencyID),
			"agencies":  agencies,
			"channels":  channels,
			"tak_units": s.takUnitsFor(agencyID),
		},
	}
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return conn.WriteJSON(msg)
}

// --- Update Management ---

type GitHubRelease struct {
	TagName string `json:"tag_name"`
	Name    string `json:"name"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// githubReleasesAPI is the public GitHub API for this server's releases
// (a variable so tests can stand in for GitHub). Calls are unauthenticated:
// GitHub allows 60 an hour per address, so the update check caches its
// answer (updateCheckCache) and stops asking while GitHub limits it.
var githubReleasesAPI = "https://api.github.com/repos/RyanR3/MeshRelayServer/releases"

// updateCheckCacheFor is how long one answer from GitHub serves every
// update check (page opens by any super admin, the Check button).
const updateCheckCacheFor = 10 * time.Minute

// updateCheckCache holds the last latest-release answer, or the time until
// which GitHub is limiting this address. The mutex is held during the
// request, so dashboards opened at the same moment make one call.
type updateCheckCache struct {
	mu           sync.Mutex
	release      *GitHubRelease
	notFound     bool
	fetched      time.Time
	limitedUntil time.Time
}

var latestReleaseCache = &updateCheckCache{}

// githubRateLimitWait reports whether resp is GitHub limiting requests
// (429, or 403 with no requests left / a Retry-After) and how long to wait,
// from Retry-After or X-RateLimit-Reset (0 when neither is given).
func githubRateLimitWait(resp *http.Response, now time.Time) (bool, time.Duration) {
	limited := resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden &&
			(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""))
	if !limited {
		return false, 0
	}
	if v, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && v > 0 {
		return true, time.Duration(v) * time.Second
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")), 10, 64); err == nil {
		if d := time.Unix(v, 0).Sub(now); d > 0 {
			return true, d
		}
	}
	return true, 0
}

// githubRateLimitMessage is what the admin sees while GitHub limits this
// address.
func githubRateLimitMessage(wait time.Duration) string {
	if wait <= 0 {
		return "GitHub is limiting requests from this address; try again later"
	}
	mins := int((wait + time.Minute - 1) / time.Minute)
	unit := "minutes"
	if mins == 1 {
		unit = "minute"
	}
	return fmt.Sprintf("GitHub is limiting requests from this address; try again in %d %s", mins, unit)
}

// fetchLatestRelease returns the latest release (nil when there is none),
// from the cache when it is recent. A rate-limited answer returns an
// *githubRateLimitError and no call is made again until the limit resets.
func fetchLatestRelease() (*GitHubRelease, error) {
	c := latestReleaseCache
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if now.Before(c.limitedUntil) {
		return nil, &githubRateLimitError{wait: c.limitedUntil.Sub(now)}
	}
	if !c.fetched.IsZero() && now.Sub(c.fetched) < updateCheckCacheFor {
		return c.release, nil
	}

	client := releaseHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", githubReleasesAPI+"/latest", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Failed to reach GitHub: %v", err)
	}
	defer resp.Body.Close()

	if limited, wait := githubRateLimitWait(resp, now); limited {
		hold := wait
		if hold <= 0 {
			hold = 15 * time.Minute // GitHub gave no reset time
		}
		c.limitedUntil = now.Add(hold)
		return nil, &githubRateLimitError{wait: wait}
	}
	if resp.StatusCode == http.StatusNotFound {
		c.release, c.fetched = nil, now
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("GitHub API returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var release GitHubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&release); err != nil {
		return nil, fmt.Errorf("Failed to parse GitHub response")
	}
	c.release, c.fetched = &release, now
	return &release, nil
}

type githubRateLimitError struct{ wait time.Duration }

func (e *githubRateLimitError) Error() string { return githubRateLimitMessage(e.wait) }

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"version": Version})
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.config.isManaged() {
		// Installed and updated by a platform (infra-TAK): it owns updates.
		json.NewEncoder(w).Encode(map[string]interface{}{
			"current_version":  Version,
			"latest_version":   Version,
			"update_available": false,
			"managed":          s.config.Managed,
			"message":          managedUpdateMessage(s.config.Managed),
		})
		return
	}

	rel, err := fetchLatestRelease()
	if err != nil {
		var rl *githubRateLimitError
		if errors.As(err, &rl) {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":        err.Error(),
				"rate_limited": true,
			})
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if rel == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"current_version":  Version,
			"latest_version":   Version,
			"update_available": false,
			"message":          "No releases found on GitHub",
		})
		return
	}
	release := *rel

	cmp := compareVersions(release.TagName, Version)
	updateAvailable := cmp > 0 || Version == "dev"
	plan, planErr := planFromRelease(&release)
	out := map[string]interface{}{
		"current_version":  Version,
		"latest_version":   release.TagName,
		"update_available": updateAvailable && planErr == nil,
		// The newest release is older than this server (a pre-release or a
		// test build is running): installing it is a downgrade, which the
		// apply route refuses unless confirm_downgrade is sent.
		"downgrade":     cmp < 0 && Version != "dev",
		"release_notes": release.Body,
		"release_url":   release.HTMLURL,
		"assets_found":  planErr == nil,
		// How the download is checked (updater.go): "signature" when a
		// release signing key is built in, else "checksum_only".
		"verification": "checksum_only",
	}
	if releaseSigningConfigured() {
		out["verification"] = "signature"
	}
	if planErr != nil {
		out["message"] = planErr.Error()
	} else {
		// For display only: /api/update/apply takes no addresses.
		out["binary_url"] = plan.BinaryURL
		out["binary_name"] = plan.BinaryName
		out["web_url"] = plan.WebURL
		out["checksum_url"] = plan.SumsURL
		out["signed"] = plan.SigURL != ""
	}
	json.NewEncoder(w).Encode(out)
}

// startUpdate runs an update in the background (a variable so tests can see
// the plan without installing anything).
var startUpdate = (*Server).performUpdate

// handleUpdateApply installs the latest release. The download addresses are
// the server's own, from its GitHub lookup; anything in the request other
// than confirm_downgrade is ignored. A release that is not newer than the
// running server is refused unless confirm_downgrade is true.
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.config.isManaged() {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": managedUpdateMessage(s.config.Managed)})
		return
	}

	s.updateStatus.mu.RLock()
	if s.updateStatus.InProgress {
		s.updateStatus.mu.RUnlock()
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{"error": "Update already in progress"})
		return
	}
	s.updateStatus.mu.RUnlock()

	var req struct {
		ConfirmDowngrade bool `json:"confirm_downgrade"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil && err != io.EOF {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid request"})
			return
		}
	}

	rel, err := fetchLatestRelease()
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if rel == nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "No releases found on GitHub"})
		return
	}
	plan, err := planFromRelease(rel)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if Version != "dev" && compareVersions(rel.TagName, Version) <= 0 && !req.ConfirmDowngrade {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": fmt.Sprintf("%s is not newer than the running %s; send confirm_downgrade to install it anyway",
				rel.TagName, Version),
			"downgrade": true,
		})
		return
	}
	if req.ConfirmDowngrade && compareVersions(rel.TagName, Version) <= 0 {
		sess := s.getSession(r)
		who := ""
		if sess != nil {
			who = sess.Username
		}
		log.Printf("Update: %q confirmed installing %s over %s (not newer)", who, rel.TagName, Version)
	}

	s.updateStatus.mu.Lock()
	s.updateStatus.InProgress = true
	s.updateStatus.Error = ""
	s.updateStatus.mu.Unlock()
	go startUpdate(s, plan)

	json.NewEncoder(w).Encode(map[string]string{"status": "update_started", "version": rel.TagName})
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	s.updateStatus.mu.RLock()
	defer s.updateStatus.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.updateStatus)
}

func (s *Server) setUpdateStatus(stage string, progress int, message string, errMsg string) {
	s.updateStatus.mu.Lock()
	defer s.updateStatus.mu.Unlock()
	s.updateStatus.Stage = stage
	s.updateStatus.Progress = progress
	s.updateStatus.Message = message
	s.updateStatus.Error = errMsg
	if stage == "error" || stage == "done" {
		s.updateStatus.InProgress = false
	}
}

func (s *Server) performUpdate(plan *updatePlan) {
	s.updateStatus.mu.Lock()
	s.updateStatus.InProgress = true
	s.updateStatus.Error = ""
	s.updateStatus.mu.Unlock()

	log.Printf("Starting server update to %s...", plan.Tag)

	execPath, err := os.Executable()
	if err != nil {
		s.setUpdateStatus("error", 0, "", "Failed to determine executable path: "+err.Error())
		return
	}
	installDir := filepath.Dir(execPath)
	// The new binary is staged next to the running one. A server whose
	// program folder it cannot write (a package or platform install, a
	// read-only /opt) is updated the way it was installed.
	if !(osDirProbe{}).writable(installDir) {
		s.setUpdateStatus("error", 0, "", "The server cannot write its program folder ("+installDir+
			"), so it cannot update itself. Update it the way it was installed.")
		return
	}
	// The dashboard files being served (web_dir, default ./web in the
	// working directory), not necessarily web/ next to the binary.
	webDir := s.config.webDir()

	tmpBinary, tmpWebDir, err := s.stageUpdate(plan, installDir, webDir)
	if err != nil {
		return // status already set
	}
	// Stage 3: Backup
	s.setUpdateStatus("backing_up", 50, "Creating backup...", "")
	log.Printf("Creating backup...")

	backupDir := filepath.Join(installDir, "backups", time.Now().Format("20060102-150405"))
	os.MkdirAll(backupDir, 0755)

	currentBinary := filepath.Join(installDir, "ptt-server")
	copyFile(currentBinary, filepath.Join(backupDir, "ptt-server"))

	if _, err := os.Stat(webDir); err == nil {
		copyDir(webDir, filepath.Join(backupDir, "web"))
	}
	pruneUpdateBackups(filepath.Join(installDir, "backups"), 5) // updater.go

	// Stage 4: Install
	s.setUpdateStatus("installing", 70, "Installing update...", "")
	log.Printf("Installing update...")

	if err := os.Rename(tmpBinary, currentBinary); err != nil {
		if err := copyFile(tmpBinary, currentBinary); err != nil {
			s.setUpdateStatus("error", 70, "", "Failed to replace binary: "+err.Error())
			return
		}
		os.Remove(tmpBinary)
	}
	os.Chmod(currentBinary, 0755)

	// Re-apply setcap so the new binary can bind to privileged ports (e.g. 443)
	exec.Command("setcap", "cap_net_bind_service=+ep", currentBinary).Run()

	if tmpWebDir != "" {
		if err := installWebTree(tmpWebDir, webDir); err != nil {
			log.Printf("Update: web files not fully installed: %v", err)
		}
		os.RemoveAll(tmpWebDir)
	}

	// Stage 5: Restart
	s.setUpdateStatus("restarting", 90, "Restarting server...", "")
	log.Printf("Restarting server via systemd...")

	cmd := exec.Command("sudo", "systemctl", "restart", "ptt-server")
	if err := cmd.Start(); err != nil {
		log.Printf("systemctl restart failed: %v", err)
		s.setUpdateStatus("done", 100, "Update installed. Please restart the server manually.", "")
		return
	}

	s.setUpdateStatus("done", 100, "Update installed. Server is restarting...", "")
}

// archBinaryAsset is the release asset name built for the architecture this
// server is running on. Releases ship ptt-server-linux (amd64) alongside
// ptt-server-linux-arm64; the updater must not mix them up.
func archBinaryAsset() string {
	if updateMachine.goarch == "arm64" {
		return "ptt-server-linux-arm64"
	}
	return "ptt-server-linux"
}

// stageUpdate downloads and verifies everything an update installs, before
// anything is replaced: the binary (as ptt-server.new beside the running
// one) and the web files (unpacked into <web_dir>.new). Every file must match
// the release's SHA256SUMS; on any failure nothing is left staged.
func (s *Server) stageUpdate(plan *updatePlan, installDir, webDir string) (tmpBinary, tmpWebDir string, err error) {
	fail := func(progress int, msg string, e error) (string, string, error) {
		if tmpBinary != "" {
			os.Remove(tmpBinary)
		}
		if tmpWebDir != "" {
			os.RemoveAll(tmpWebDir)
		}
		if e != nil {
			log.Printf("Update aborted at %d%%: %v", progress, e)
			msg += ": " + e.Error()
		}
		s.setUpdateStatus("error", progress, "", msg)
		return "", "", errors.New(msg)
	}

	s.setUpdateStatus("verifying", 5, "Downloading checksums...", "")
	sums, err := fetchReleaseSums(plan.SumsURL, plan.SigURL, plan.Tag)
	if err != nil {
		// FAIL CLOSED: cannot verify => do not install.
		return fail(5, "Release checksums could not be verified, update aborted", err)
	}

	s.setUpdateStatus("downloading", 10, "Downloading new binary...", "")
	log.Printf("Downloading binary from: %s", plan.BinaryURL)
	tmpBinary = filepath.Join(installDir, "ptt-server.new")
	if err := downloadToFile(plan.BinaryURL, tmpBinary, 100<<20, 5*time.Minute); err != nil {
		tmpBinary = ""
		return fail(10, "Failed to download binary", err)
	}
	s.setUpdateStatus("verifying", 25, "Verifying binary checksum...", "")
	if err := sums.verify(tmpBinary, binaryNames(plan.BinaryName)...); err != nil {
		return fail(25, "Binary checksum verification FAILED, update aborted", err)
	}
	if err := checkProgramForThisMachine(tmpBinary); err != nil {
		return fail(25, "The release's server program is not for this machine, update aborted", err)
	}
	os.Chmod(tmpBinary, 0o755)
	log.Printf("Binary checksum verified successfully")

	if plan.WebURL != "" {
		s.setUpdateStatus("downloading", 30, "Downloading web files...", "")
		log.Printf("Downloading web files from: %s", plan.WebURL)
		tgz := filepath.Join(installDir, "web.tar.gz.new")
		defer os.Remove(tgz)
		if err := downloadToFile(plan.WebURL, tgz, 200<<20, 5*time.Minute); err != nil {
			return fail(30, "Failed to download web files", err)
		}
		if err := sums.verify(tgz, "web.tar.gz"); err != nil {
			return fail(35, "Web files checksum verification FAILED, update aborted", err)
		}
		tmpWebDir = filepath.Clean(webDir) + ".new"
		os.RemoveAll(tmpWebDir)
		if err := extractWebTarGz(tgz, tmpWebDir); err != nil {
			return fail(40, "Failed to unpack web files", err)
		}
		log.Printf("Web files checksum verified successfully")
	}
	return tmpBinary, tmpWebDir, nil
}

// verifyBinaryChecksum checks a downloaded release file against the
// release's SHA256SUMS (and its signature, see updater.go). Returns (true,
// nil) when it matches, (false, nil) on a mismatch, (false, err) when the
// checksums could not be fetched or have no line for it. Callers treat
// anything but (true, nil) as fatal.
//
// tag is the release the file comes from (the signature must be for it).
func (s *Server) verifyBinaryChecksum(binaryPath, binaryName, checksumURL, sigURL, tag string) (bool, error) {
	sums, err := fetchReleaseSums(checksumURL, sigURL, tag)
	if err != nil {
		return false, err
	}
	names := []string{binaryName}
	if strings.HasPrefix(binaryName, "ptt-server") {
		names = binaryNames(binaryName)
	}
	if err := sums.verify(binaryPath, names...); err != nil {
		if strings.HasPrefix(err.Error(), "no SHA256SUMS line") {
			return false, err
		}
		log.Printf("Checksum verification of %s failed: %v", binaryName, err)
		return false, nil
	}
	return true, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, in)
	return err
}

// installWebTree moves every file under src to the same place under dst,
// replacing what is there. Each file is renamed into place, so the service
// user needs write access to the folders only, not to the files themselves:
// with install.sh the web/ folders belong to the user who cloned the
// repository and are group-writable for the service user, while the files in
// them are whatever git last checked out. A rename that fails (another file
// system) falls back to a copy. The first error is returned; the rest of the
// files are still tried.
func installWebTree(src, dst string) error {
	var first error
	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.Rename(path, target); err != nil {
			if cerr := copyFile(path, target); cerr != nil && first == nil {
				first = fmt.Errorf("%s: %w", rel, cerr)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return first
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		relPath, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, relPath)

		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}

		return copyFile(path, target)
	})
}

// certReloader hands the TLS listener its certificate and re-reads the files
// whenever their modification time changes, checking at most every 10 s. A
// renewed certificate therefore goes live on the next connection; a broken
// file is logged and the previous certificate stays in service.
type certReloader struct {
	certFile, keyFile string
	trusted           atomic.Bool // publicly trusted (HSTS is sent), web_tls.go
	mu                sync.Mutex
	cert              *tls.Certificate
	certMod, keyMod   time.Time
	lastCheck         time.Time
	// fallback: serving a temporary certificate because the files did not
	// load (web_tls_fallback.go).
	fallback bool
}

func newCertReloader(certFile, keyFile string) (*certReloader, error) {
	r := &certReloader{certFile: certFile, keyFile: keyFile}
	cm, km, err := r.mtimes()
	if err != nil {
		return nil, fmt.Errorf("TLS certificate files: %w", err)
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("loading TLS certificate: %w", err)
	}
	r.cert, r.certMod, r.keyMod, r.lastCheck = &cert, cm, km, time.Now()
	r.trusted.Store(publiclyTrusted(&cert))
	if leaf, err := x509.ParseCertificate(cert.Certificate[0]); err == nil {
		log.Printf("TLS certificate loaded: %q, expires %s", leaf.Subject.CommonName, leaf.NotAfter.Format(time.RFC3339))
	}
	return r, nil
}

func (r *certReloader) mtimes() (time.Time, time.Time, error) {
	ci, err := os.Stat(r.certFile)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	ki, err := os.Stat(r.keyFile)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return ci.ModTime(), ki.ModTime(), nil
}

func (r *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.lastCheck) >= 10*time.Second {
		r.lastCheck = time.Now()
		cm, km, err := r.mtimes()
		if err != nil {
			if !r.fallback { // the fallback's notice already says so
				log.Printf("TLS certificate check failed, keeping current certificate: %v", err)
			}
		} else if !cm.Equal(r.certMod) || !km.Equal(r.keyMod) {
			cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
			if err != nil {
				log.Printf("TLS certificate changed on disk but failed to load, keeping current certificate: %v", err)
			} else {
				r.cert, r.certMod, r.keyMod = &cert, cm, km
				r.trusted.Store(publiclyTrusted(&cert))
				r.fallbackEnded()
				if leaf, err := x509.ParseCertificate(cert.Certificate[0]); err == nil {
					log.Printf("TLS certificate reloaded: %q, expires %s", leaf.Subject.CommonName, leaf.NotAfter.Format(time.RFC3339))
				} else {
					log.Printf("TLS certificate reloaded")
				}
			}
		}
	}
	return r.cert, nil
}

// webShownAddr: the dashboard's address for the start-up line: the
// configured web_bind, or localhost when it listens on every interface.
func webShownAddr(bind string, port int) string {
	host := strings.Trim(bind, "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}
