// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

//nolint:goconst,gosec,noctx // test fixtures repeat literals and use raw sockets on purpose
package sidecar

import (
	"net"
	"testing"
)

// LISTEN_ADDR, when set, is the listen address as given.
func TestListenAddrFromEnvUsesTheAddressAsGiven(t *testing.T) {
	t.Setenv(envListenAddr, "127.0.0.1:19999")
	addr, err := listenAddrFromEnv()
	if err != nil || addr != "127.0.0.1:19999" {
		t.Fatalf("listenAddrFromEnv() = %q, %v", addr, err)
	}
}

// A request head that never ends cannot be rewritten; the sidecar refuses it.
func TestRewriteAbsoluteRefusesAHeadThatNeverEnds(t *testing.T) {
	if _, _, err := rewriteAbsolute([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n"), "acct:secret"); err == nil {
		t.Fatal("rewriteAbsolute accepted a head without its blank line")
	}
}

// A descriptor that is not open cannot carry the credential.
func TestReadCredentialFDRefusesANegativeDescriptor(t *testing.T) {
	if _, err := readCredentialFD(-1); err == nil {
		t.Fatal("readCredentialFD accepted a negative descriptor")
	}
}

// Run serves on the configured address. When that address is already taken it
// returns the error at once, instead of serving.
func TestRunStopsWhenTheListenAddressIsTaken(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	setEnv(t, map[string]string{
		envProxyAuth:  "user:value",
		envProxyHost:  "172.16.0.11",
		envListenAddr: held.Addr().String(),
	})
	if err := Run(); err == nil {
		t.Fatal("Run served on an address that was already taken")
	}
}
