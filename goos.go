// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import "runtime"

// goosDarwin: running on macOS (smaller UDP datagram limit, roster2.go).
const goosDarwin = runtime.GOOS == "darwin"
