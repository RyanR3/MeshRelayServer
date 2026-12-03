// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

//go:build unix

package main

import (
	"net"
	"runtime"
	"syscall"
)

// udpBufferSizes: the buffer sizes the kernel reports for conn. Linux
// reports twice what it holds for data (its bookkeeping): halved here.
func udpBufferSizes(conn *net.UDPConn) (rcv, snd int, ok bool) {
	rc, err := conn.SyscallConn()
	if err != nil {
		return 0, 0, false
	}
	var e1, e2 error
	err = rc.Control(func(fd uintptr) {
		rcv, e1 = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
		snd, e2 = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF)
	})
	if err != nil || e1 != nil || e2 != nil {
		return 0, 0, false
	}
	if runtime.GOOS == "linux" {
		rcv, snd = rcv/2, snd/2
	}
	return rcv, snd, true
}
