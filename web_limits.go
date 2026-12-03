// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Limits on the web port, for connections nobody has signed in on yet.
//
//   - Request headers: at most webMaxHeaderBytes, and they must arrive within
//     webReadHeaderTimeout. A client that sent a megabyte of headers and
//     never finished held that memory for the whole read time-out; a few
//     thousand of them could run a small host out of memory, PTT included.
//   - Connections per address: at most webConnsPerAddr open at once (an IPv6
//     address counts by its /64). The reverse proxy named in trusted_proxies
//     and loopback are exempt: every browser arrives through them.
//   - Request bodies: every state-changing /api request is capped at
//     webDefaultBodyMax unless its handler sets its own (smaller) cap; the
//     upload routes (channel images, user migration) keep their own limits
//     and get a longer read time.
//
// The dashboard and /command console WebSockets clear the connection's
// deadlines when they upgrade, so the read time-out does not cut them.

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	webMaxHeaderBytes    = 64 << 10
	webReadHeaderTimeout = 10 * time.Second
	webReadTimeout       = 30 * time.Second
	webWriteTimeout      = 60 * time.Second
	webIdleTimeout       = 120 * time.Second
	webConnsPerAddr      = 256
	webDefaultBodyMax    = 1 << 20
	webUploadReadTimeout = 5 * time.Minute
)

// uploadPath: routes that take a file upload with their own size limit.
func uploadPath(p string) bool {
	return p == "/api/channel-images" || strings.HasPrefix(p, "/api/user-migration/")
}

// limitBodies caps request bodies (see above).
func limitBodies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			if strings.HasPrefix(r.URL.Path, "/api/") {
				if uploadPath(r.URL.Path) {
					// A large file over a slow link needs longer than the
					// ordinary read time-out; the handler caps the size.
					_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(webUploadReadTimeout))
				} else if r.Body != nil {
					r.Body = http.MaxBytesReader(w, r.Body, webDefaultBodyMax)
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// connLimitListener refuses a connection from an address that already has
// max open (see above).
type connLimitListener struct {
	net.Listener
	max    int
	exempt func(net.IP) bool

	mu    sync.Mutex
	count map[string]int
}

func newConnLimitListener(l net.Listener, max int, exempt func(net.IP) bool) *connLimitListener {
	return &connLimitListener{Listener: l, max: max, exempt: exempt, count: map[string]int{}}
}

func (l *connLimitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip := remoteIP(c.RemoteAddr().String())
		if ip == nil || ip.IsLoopback() || (l.exempt != nil && l.exempt(ip)) {
			return c, nil
		}
		key := guardAddr(ip.String())
		l.mu.Lock()
		if l.count[key] >= l.max {
			l.mu.Unlock()
			c.Close()
			continue
		}
		l.count[key]++
		l.mu.Unlock()
		return &limitedConn{Conn: c, release: func() {
			l.mu.Lock()
			if l.count[key]--; l.count[key] <= 0 {
				delete(l.count, key)
			}
			l.mu.Unlock()
		}}, nil
	}
}

func (l *connLimitListener) open(ip string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.count[guardAddr(ip)]
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// newWebServer is the dashboard's http.Server with every limit above.
func (s *Server) newWebServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: webReadHeaderTimeout,
		ReadTimeout:       webReadTimeout,
		WriteTimeout:      webWriteTimeout,
		IdleTimeout:       webIdleTimeout,
		MaxHeaderBytes:    webMaxHeaderBytes,
	}
}

// trustedProxyIP: the address is one of trusted_proxies (proxy mode on).
func (s *Server) trustedProxyIP(ip net.IP) bool {
	if s.config == nil || !s.config.TrustProxy || ip == nil {
		return false
	}
	s.proxyNetsOnce.Do(func() { s.proxyNets = s.config.trustedProxyNets() })
	for _, n := range s.proxyNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
