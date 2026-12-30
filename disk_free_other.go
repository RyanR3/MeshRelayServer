// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

//go:build !linux && !darwin

package main

func diskFree(dir string) (int64, bool) { return 0, false }
