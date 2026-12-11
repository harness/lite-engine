// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

package sidecar

import (
	"context"
	"net"
	"strconv"
	"strings"
)

// isDockerBridge reports whether name is a bridge Docker created: docker0 for
// the default network, br-<id> for a user-defined one. A bridge given another
// name through network options is not recognized.
func isDockerBridge(name string) bool {
	return name == "docker0" || strings.HasPrefix(name, "br-")
}

// localBridgeNets returns the IPv4 networks of this machine's Docker bridges.
// Docker turns on br_netfilter, so traffic between containers on one bridge
// passes the nat PREROUTING redirect too, and the redirect cannot tell it from
// traffic leaving the machine.
func localBridgeNets() ([]*net.IPNet, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var nets []*net.IPNet
	for i := range ifaces {
		if !isDockerBridge(ifaces[i].Name) {
			continue
		}
		addrs, err := ifaces[i].Addrs()
		if err != nil {
			return nil, err
		}
		for _, addr := range addrs {
			if n, ok := addr.(*net.IPNet); ok && n.IP.To4() != nil {
				nets = append(nets, n)
			}
		}
	}
	return nets, nil
}

// onLocalBridge reports whether ip is on one of this machine's Docker bridges.
// When the bridges cannot be listed the connection goes to the proxy as before.
func (s *Server) onLocalBridge(ip string) bool {
	addr := net.ParseIP(ip)
	if addr == nil {
		return false
	}
	nets, err := s.bridgeNets()
	if err != nil {
		s.logf("list docker bridges: %v", err)
		return false
	}
	for _, n := range nets {
		if n.Contains(addr) {
			return true
		}
	}
	return false
}

// relayDirect connects a client to a container on a local Docker bridge. The
// fleet proxy cannot reach that address, and the traffic never leaves the
// machine. The sidecar's own sockets are exempt from the redirect.
func (s *session) relayDirect(client net.Conn, dstIP string, dstPort int) {
	d := net.Dialer{Timeout: s.dialTimeout}
	upstream, err := d.DialContext(context.Background(), "tcp", net.JoinHostPort(dstIP, strconv.Itoa(dstPort)))
	if err != nil {
		s.logf("direct dial: %v", err)
		return
	}
	defer upstream.Close()
	s.splice(client, upstream, s.newXfer(client, upstream))
}
