// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

//go:build !unix

package main

import "net"

func udpBufferSizes(conn *net.UDPConn) (rcv, snd int, ok bool) { return 0, 0, false }
