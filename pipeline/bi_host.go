// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package pipeline

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
)

const (
	// HARNESS_BI_HOST_MODE is set by ci-manager when BUILD_CACHE runs containerless on the host.
	HARNESS_BI_HOST_MODE     = "HARNESS_BI_HOST_MODE"
	envCacheProxyEndpoint    = "HARNESS_CACHE_PROXY_ENDPOINT"
	envCacheServiceEndpoint  = "HARNESS_CACHE_SERVICE_ENDPOINT"
	envCacheServiceHTTPSBind = "CACHE_SERVICE_HTTPS_BIND"
	envBuildCachePort        = "HARNESS_BUILD_CACHE_PORT"
)

// BIHostState tracks host-only Build Intelligence proxy port and processes for a stage.
type BIHostState struct {
	mu    sync.Mutex
	port  int
	procs []*os.Process
}

// AllocatePort binds an ephemeral localhost TCP port and remembers it for the stage.
func (b *BIHostState) AllocatePort() (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.port != 0 {
		return b.port, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocate BI host port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	b.port = port
	return port, nil
}

// Port returns the allocated port, or 0 if none.
func (b *BIHostState) Port() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.port
}

// TrackProcess registers a host BI process to kill on stage destroy.
func (b *BIHostState) TrackProcess(p *os.Process) {
	if p == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.procs = append(b.procs, p)
}

// Cleanup kills tracked host BI processes and clears the stage port.
func (b *BIHostState) Cleanup() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.procs {
		_ = p.Kill()
	}
	b.procs = nil
	b.port = 0
}

// ApplyBIHostEnvs merges allocated port endpoints into env. Creates the map if nil.
func ApplyBIHostEnvs(env map[string]string, port int) map[string]string {
	if env == nil {
		env = make(map[string]string)
	}
	if port <= 0 {
		return env
	}
	portStr := strconv.Itoa(port)
	endpoint := "http://localhost:" + portStr
	env[envCacheProxyEndpoint] = endpoint
	env[envCacheServiceEndpoint] = endpoint
	env[envCacheServiceHTTPSBind] = ":" + portStr
	env[envBuildCachePort] = portStr
	return env
}

// IsBIHostMode reports whether the step env requests host-only Build Intelligence.
func IsBIHostMode(env map[string]string) bool {
	if env == nil {
		return false
	}
	v := env[HARNESS_BI_HOST_MODE]
	return v == "true" || v == "TRUE"
}

// ApplyStageBIHostEnvs allocates a stage BI port when host mode is enabled and
// merges proxy endpoint envs. Used by the LE HTTP start-step handler.
func ApplyStageBIHostEnvs(env map[string]string, bi *BIHostState) (map[string]string, error) {
	if bi == nil {
		bi = &BIHostState{}
	}
	if IsBIHostMode(env) {
		if _, err := bi.AllocatePort(); err != nil {
			return env, err
		}
	}
	if port := bi.Port(); port != 0 {
		return ApplyBIHostEnvs(env, port), nil
	}
	return env, nil
}

// ApplyStatelessBIHostEnvs allocates a stage port for host-mode steps that do not
// already carry CACHE_SERVICE_HTTPS_BIND (Unified runner publishes that itself).
func ApplyStatelessBIHostEnvs(env map[string]string, bi *BIHostState) (map[string]string, error) {
	if !IsBIHostMode(env) {
		return env, nil
	}
	if env != nil && env[envCacheServiceHTTPSBind] != "" {
		return env, nil
	}
	if bi == nil {
		bi = &BIHostState{}
	}
	port, err := bi.AllocatePort()
	if err != nil {
		return env, err
	}
	return ApplyBIHostEnvs(env, port), nil
}

// ShouldDetachReturnEarlyForBI is true for long-lived host-only BI daemons so
// Stateless executors do not block waiting on the cache-proxy process.
func ShouldDetachReturnEarlyForBI(detach bool, env map[string]string) bool {
	return detach && IsBIHostMode(env)
}
