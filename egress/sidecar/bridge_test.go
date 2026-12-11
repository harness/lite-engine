// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

//nolint:goconst // test fixtures repeat addresses
package sidecar

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

func loopbackNets() ([]*net.IPNet, error) {
	_, n, err := net.ParseCIDR("127.0.0.0/8")
	return []*net.IPNet{n}, err
}

// startEcho listens on loopback and echoes what each connection sends.
func startEcho(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return portOf(t, ln.Addr().String())
}

func TestIsDockerBridge(t *testing.T) {
	for name, want := range map[string]bool{
		"docker0":         true,
		"br-24682eccec6c": true,
		"eth0":            false,
		"ens4":            false,
		"lo":              false,
		"veth1a2b3c":      false,
		"docker1":         false,
	} {
		if got := isDockerBridge(name); got != want {
			t.Errorf("isDockerBridge(%q) = %v, want %v", name, got, want)
		}
	}
}

// A container on a local bridge is reached directly: the fleet proxy cannot
// reach it, and the bytes pass through unchanged in both directions.
func TestHandleConnectsToALocalBridgeDirectly(t *testing.T) {
	proxy := startProxyRaw(t, func(_ net.Conn, reqs chan<- []byte) { reqs <- nil })
	srv := newTestServer(t, proxy, &lockedBuf{})
	srv.bridgeNets = loopbackNets
	port := startEcho(t)
	runHandle(t, srv, "127.0.0.1", port, func(c net.Conn) {
		const msg = "GET / HTTP/1.1\r\nHost: svc\r\n\r\n"
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatal(err)
		}
		if string(got) != msg {
			t.Fatalf("echo = %q, want %q", got, msg)
		}
	})
	if len(proxy.reqs) != 0 {
		t.Fatal("a connection to a local bridge reached the fleet proxy")
	}
}

func TestHandleLogsADirectDialFailure(t *testing.T) {
	proxy := startProxyRaw(t, func(_ net.Conn, reqs chan<- []byte) { reqs <- nil })
	logs := &lockedBuf{}
	srv := newTestServer(t, proxy, logs)
	srv.bridgeNets = loopbackNets
	// The echo listener is bound to 127.0.0.1 only, so 127.0.0.2 refuses.
	port := startEcho(t)
	runHandle(t, srv, "127.0.0.2", port, func(net.Conn) {})
	if !strings.Contains(logs.String(), "direct dial") {
		t.Fatalf("logs = %q, want the direct dial failure", logs.String())
	}
	if len(proxy.reqs) != 0 {
		t.Fatal("a failed direct dial fell back to the fleet proxy")
	}
}

// When the bridges cannot be listed, the connection goes to the proxy as it
// did before bridges were recognized.
func TestHandleUsesTheProxyWhenBridgesCannotBeListed(t *testing.T) {
	proxy := startProxy(t, func(c net.Conn, _ []byte) { _, _ = c.Write([]byte(okResponse("hello"))) })
	logs := &lockedBuf{}
	srv := newTestServer(t, proxy, logs)
	srv.bridgeNets = func() ([]*net.IPNet, error) { return nil, errors.New("netlink unavailable") }
	runHandle(t, srv, "1.2.3.4", 80, func(c net.Conn) {
		_, _ = c.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
		if got := readAll(c); !strings.HasSuffix(got, "hello") {
			t.Fatalf("response = %q", got)
		}
	})
	if !strings.Contains(logs.String(), "list docker bridges: netlink unavailable") {
		t.Fatalf("logs = %q, want the listing failure", logs.String())
	}
}

func TestOnLocalBridgeMatchesOnlyBridgeAddresses(t *testing.T) {
	proxy := startProxyRaw(t, func(net.Conn, chan<- []byte) {})
	srv := newTestServer(t, proxy, &lockedBuf{})
	srv.bridgeNets = loopbackNets
	for ip, want := range map[string]bool{
		"127.0.0.1":    true,
		"172.16.0.11":  false,
		"1.2.3.4":      false,
		"not-an-ip":    false,
		"":             false,
		"::1":          false,
		"127.255.0.10": true,
	} {
		if got := srv.onLocalBridge(ip); got != want {
			t.Errorf("onLocalBridge(%q) = %v, want %v", ip, got, want)
		}
	}
}

func TestLocalBridgeNetsAreIPv4(t *testing.T) {
	nets, err := localBridgeNets()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nets {
		if n.IP.To4() == nil {
			t.Fatalf("bridge network %v is not IPv4", n)
		}
	}
}
