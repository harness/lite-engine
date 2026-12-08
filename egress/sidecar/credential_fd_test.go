// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

//go:build !windows

//nolint:goconst,gosec,noctx // test fixtures repeat literals and use raw sockets on purpose
package sidecar

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// pipeFD returns the read end of a pipe that already holds content and whose
// write end is closed, as a launcher hands it over. It is a duplicate, so the
// descriptor stays valid after the os.File that made it is collected, and the
// reader under test is the only thing left to close it.
func pipeFD(t *testing.T, content string) int {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(r.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return fd
}

// isClosed reports whether fd is no longer open.
func isClosed(fd int) bool {
	dup, err := syscall.Dup(fd)
	if err != nil {
		return errors.Is(err, syscall.EBADF)
	}
	_ = syscall.Close(dup)
	return false
}

func TestReadCredentialFDTrimsWhitespaceAndClosesTheDescriptor(t *testing.T) {
	fd := pipeFD(t, "  acct|org:value\n")
	got, err := readCredentialFD(fd)
	if err != nil || got != "acct|org:value" {
		t.Fatalf("readCredentialFD = %q, %v", got, err)
	}
	if !isClosed(fd) {
		t.Fatal("the descriptor is still open after the credential was read")
	}
}

func TestReadCredentialFDRefusesBadContent(t *testing.T) {
	cases := map[string]struct {
		content string
		want    error
	}{
		"empty":      {"", ErrCredentialIncomplete},
		"blank":      {"\n", ErrCredentialIncomplete},
		"no colon":   {"justausername", ErrCredentialIncomplete},
		"empty pass": {"user:", ErrCredentialIncomplete},
		"too large":  {strings.Repeat("a", maxCredentialBytes) + ":x", errCredentialTooLarge},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fd := pipeFD(t, tc.content)
			got, err := readCredentialFD(fd)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if got != "" {
				t.Fatalf("a refused credential was returned: %q", got)
			}
			if err != nil && strings.Contains(err.Error(), tc.content) && tc.content != "" {
				t.Fatalf("the error includes the credential: %v", err)
			}
		})
	}
}

func TestReadCredentialFDFailsOnADescriptorThatIsNotOpen(t *testing.T) {
	fd := pipeFD(t, "user:value")
	if err := syscall.Close(fd); err != nil {
		t.Fatal(err)
	}
	if _, err := readCredentialFD(fd); err == nil {
		t.Fatal("readCredentialFD succeeded on a closed descriptor")
	}
}

func TestConfigFromEnvReadsTheCredentialFromADescriptor(t *testing.T) {
	setEnv(t, map[string]string{
		envProxyAuthFD: strconv.Itoa(pipeFD(t, "acct|org:value\n")),
		envProxyHost:   "172.16.0.11",
		envListenPort:  "15001",
		envIdleTimeout: "90s",
	})
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Credential != "acct|org:value" || cfg.ProxyHost != "172.16.0.11" || cfg.ProxyPort != DefaultProxyPort {
		t.Fatalf("config = %+v", cfg)
	}
	if cfg.ListenAddr != ":15001" || cfg.IdleTimeout != 90*time.Second {
		t.Fatalf("listen=%q idle=%s", cfg.ListenAddr, cfg.IdleTimeout)
	}
}

func TestConfigFromEnvPrefersProxyAuthOverTheDescriptor(t *testing.T) {
	fd := pipeFD(t, "other:value")
	t.Cleanup(func() { _ = syscall.Close(fd) })
	setEnv(t, map[string]string{
		envProxyAuth:   "user:value",
		envProxyAuthFD: strconv.Itoa(fd),
		envProxyHost:   "172.16.0.11",
	})
	cfg, err := ConfigFromEnv()
	if err != nil || cfg.Credential != "user:value" {
		t.Fatalf("credential = %q, %v", cfg.Credential, err)
	}
}
