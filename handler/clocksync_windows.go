// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

//go:build windows

package handler

import "syscall"

// newClockSyncProcAttr and killClockSyncGroup are darwin/sudo-specific hardening (see
// clocksync_unix.go); the clock-sync code they support never runs on Windows (syncSystemClock
// only dispatches to "linux" and "darwin" branches), so these exist purely so setup.go compiles.
func newClockSyncProcAttr() *syscall.SysProcAttr {
	return nil
}

func killClockSyncGroup(_ int) error {
	return nil
}
