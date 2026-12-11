// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

//go:build !windows

package handler

import "syscall"

// newClockSyncProcAttr puts a clock-sync command in its own process group, so
// killClockSyncGroup below can reach a sudo-forked grandchild, not just sudo itself.
func newClockSyncProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// killClockSyncGroup kills every process in pid's process group (hence the negated pid), so a
// canceled clock-sync command can't leave an orphaned grandchild running past the deadline.
func killClockSyncGroup(pid int) error {
	return syscall.Kill(-pid, syscall.SIGKILL)
}
