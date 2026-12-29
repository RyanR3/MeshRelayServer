// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
)

// Version is set at build time via -ldflags "-X main.Version=..."
var Version = "dev"

func main() {
	// Command line flags
	pttPort := flag.Int("ptt-port", 5000, "UDP port for PTT communication")
	webPort := flag.Int("web-port", 8080, "HTTP port for web GUI")
	configFile := flag.String("config", "config.json", "Configuration file path")
	flag.Parse()

	// Load configuration
	config, err := LoadConfig(*configFile)
	if err != nil {
		log.Printf("Warning: Could not load config file: %v. Using defaults.", err)
		config = DefaultConfig()
	} else if err := dropRetiredConfigKeys(*configFile); err != nil {
		// Not fatal: the retired keys are ignored either way, and the next
		// config save leaves them out.
		log.Printf("Warning: could not remove retired settings from %s: %v", *configFile, err)
	}

	applyEnvOverrides(config)
	noProxyWhenSelfServing(config)

	// Override with command line flags
	if *pttPort != 5000 {
		config.PTTPort = *pttPort
	}
	if *webPort != 8080 {
		config.WebPort = *webPort
	}

	// Version already carries its "v" (build.sh uses `git describe --tags`),
	// so don't prefix another one — that printed "vv3.3.0".
	log.Printf("=== MeshRelay Server %s Starting ===", Version)
	log.Printf("PTT Port: %d", config.PTTPort)
	log.Printf("Web GUI: http://%s", webShownAddr(config.WebBind, config.WebPort))
	log.Printf("Max Clients: %d", config.MaxClients)
	log.Printf("Max Channels: %d", config.MaxChannels)

	// Create server instance
	server := NewServer(config, *configFile)
	if oc := oidcConfigFromEnv(); oc != nil {
		server.oidc = newOIDCProvider(oc)
		log.Printf("SSO: dashboard sign-in through %s (groups %s-*)", oc.Issuer, oc.GroupPrefix)
		if len(oc.SuperAdminGroups) > 0 {
			log.Printf("SSO: members of these groups are also super admins: %q", oc.SuperAdminGroups)
		}
		// Says what is wrong (an untrusted certificate, say) before anyone
		// tries to sign in; the dashboard shows it to super admins.
		go server.oidcProbe()
		// A single sign-on super admin and the one phone account of the
		// same name are one person (sso_switch.go).
		server.linkSSOSuperAdmins()
		server.endLostPortalRoles("checked at start") // tak_portal_admins.go
		server.endLostSSODispatch("checked at start") // sso_dispatch.go
	}

	// Start PTT UDP server
	go func() {
		if err := server.StartPTT(); err != nil {
			log.Fatalf("Failed to start PTT server: %v", err)
		}
	}()

	// Start web GUI server
	go func() {
		if err := server.StartWeb(); err != nil {
			log.Fatalf("Failed to start web server: %v", err)
		}
	}()

	// Wait for shutdown signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down server...")
	server.Shutdown()
	log.Println("Server stopped")
}
