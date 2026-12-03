// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The UDP socket's kernel buffers. The default receive buffer (208 KB on a
// Raspberry Pi's Linux) overflowed thousands of times during every sign-in
// storm of a few thousand phones, and when the server briefly stalled every
// packet behind it was lost. The server asks for udpReadBuffer and
// udpWriteBuffer and logs what the kernel gave.
//
// Linux caps what a program may ask for at net.core.rmem_max / wmem_max
// (often 208 KB). To let the server have its buffers:
//
//	sysctl -w net.core.rmem_max=8388608 net.core.wmem_max=4194304
//
// (and the same two lines in /etc/sysctl.d/90-meshrelay.conf to keep them).
// macOS allows up to kern.ipc.maxsockbuf (8 MB by default).

import (
	"log"
	"net"
)

const (
	udpReadBuffer  = 8 << 20
	udpWriteBuffer = 4 << 20
)

// setUDPBuffers sizes conn's buffers and logs the result.
func setUDPBuffers(conn *net.UDPConn) {
	if err := conn.SetReadBuffer(udpReadBuffer); err != nil {
		log.Printf("UDP receive buffer: could not ask for %d KB: %v", udpReadBuffer>>10, err)
	}
	if err := conn.SetWriteBuffer(udpWriteBuffer); err != nil {
		log.Printf("UDP send buffer: could not ask for %d KB: %v", udpWriteBuffer>>10, err)
	}
	rcv, snd, ok := udpBufferSizes(conn)
	if !ok {
		return
	}
	log.Printf("UDP buffers: receive %d KB, send %d KB (asked for %d KB / %d KB)", rcv>>10, snd>>10, udpReadBuffer>>10, udpWriteBuffer>>10)
	if rcv < udpReadBuffer/2 {
		log.Printf("UDP receive buffer is small: bursts of sign-ins can be dropped by the kernel. On Linux: sysctl -w net.core.rmem_max=%d net.core.wmem_max=%d (see README, Sizing)", udpReadBuffer, udpWriteBuffer)
	}
}
