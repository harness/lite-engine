// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

// Package redirect installs the hosted Linux egress redirect and starts the sidecar.
//
// It runs only for a stage whose egress policy sets sidecar_enabled, on a VM
// where CI_EGRESS_SIDECAR is true. While it is on, build traffic to
// ports 80 and 443 is redirected to the sidecar. A proxy environment variable
// that points at the fleet proxy loses its credential but keeps the proxy
// address, so ports the redirect does not cover are still proxied, and the
// sidecar adds the credential. The credential reaches the sidecar on a pipe, so
// it is in no file. Neither this package nor the sidecar places it in an
// environment variable or writes it to a log. The sidecar is this binary's
// egress-sidecar command. It is started, and confirmed to hold its port, before
// the rules go in.
// IPv6 is disabled while the redirect is installed, because the rules are IPv4
// only, and Remove puts the previous setting back.
// Private-connectivity stages call Remove and get no redirect.
//
// # Known limits
//
// The redirect is a best-effort net under the proxy, not a replacement for it.
//
//   - Only IPv4 TCP is redirected: ports 80 and 443, and the proxy port on the
//     proxy address. It runs only on Linux.
//   - NO_PROXY entries are matched by address. An IPv4 address or CIDR is
//     exempted as it is written, and a plain host name is resolved once, at
//     install, to its IPv4 addresses. A suffix or wildcard entry such as
//     ".example.com", "*.example.com" or "*", and a host name that does not
//     resolve, cannot be matched on an address, so it is redirected and the
//     install logs it. An entry with a port exempts the whole address, not that
//     port. IPv6 entries are not honored, because IPv6 is off while the redirect
//     is installed, and the install logs them.
//   - An exempted address that is shared or rotates, such as a CDN, can exempt
//     more hosts than the entry names, or stop matching later. On hosted VMs the
//     network denies a direct connection to an address that is not allowed, so
//     the connection times out instead of bypassing the proxy.
//   - The proxy address is resolved once, at install. If its hostname later
//     resolves to another address, a tool that connects to the bare proxy URL
//     reaches it directly, without the credential, and gets a 407.
//   - For HTTPS the sidecar asks the proxy for the host in the TLS server name
//     the client sends, or for the original address when there is none. The name
//     is chosen by the client and is not checked against the address it dialed.
//
// # Threat model
//
// The redirect keeps the credential out of the environment of build steps, and
// makes a tool that ignores its proxy settings go through the proxy anyway. That
// holds for host processes and for containers on the default bridge network,
// whose traffic the rules also cover, as long as they do not have root on the
// VM itself. A step that does can read the sidecar's memory, flush the rules, or
// set the socket mark that exempts lite-engine's own connections from them. That
// means host networking, the Docker socket mounted, or a privileged container.
// Such a step can already reach everything the VM can, and the network policy on
// the VM is what limits it.
package redirect
