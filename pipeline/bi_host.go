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
	HARNESS_BI_HOST_MODE = "HARNESS_BI_HOST_MODE"
	// HARNESS_BI_STAGE_KEY is set by Unified local runner so detached host BI
	// processes can be cleaned up per stage without touching sibling stages.
	HARNESS_BI_STAGE_KEY     = "HARNESS_BI_STAGE_KEY"
	envCacheProxyEndpoint    = "HARNESS_CACHE_PROXY_ENDPOINT"
	envCacheServiceEndpoint  = "HARNESS_CACHE_SERVICE_ENDPOINT"
	envCacheServiceHTTPSBind = "CACHE_SERVICE_HTTPS_BIND"
	envBuildCachePort        = "HARNESS_BUILD_CACHE_PORT"
)

// BIHostState tracks host-only Build Intelligence proxy port and processes for a stage.
// Unkeyed procs are used by the LE HTTP server (one stage per process). Keyed
// procs support Unified local / Stateless where one process hosts many stages.
type BIHostState struct {
	mu         sync.Mutex
	port       int
	procs      []*os.Process
	procsByKey map[string][]*os.Process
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

// TrackProcess registers a host BI process to kill on stage destroy (unkeyed).
// Prefer TrackProcessForKey when a stage key is available (Unified local).
func (b *BIHostState) TrackProcess(p *os.Process) {
	b.TrackProcessForKey("", p)
}

// TrackProcessForKey registers a host BI process under key. Empty key uses the
// unkeyed list (hosted VM / HandleDestroy path).
func (b *BIHostState) TrackProcessForKey(key string, p *os.Process) {
	if p == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if key == "" {
		b.procs = append(b.procs, p)
		return
	}
	if b.procsByKey == nil {
		b.procsByKey = make(map[string][]*os.Process)
	}
	b.procsByKey[key] = append(b.procsByKey[key], p)
}

// CleanupKey kills host BI processes tracked for key only. Does not clear port
// (port ownership stays with the runner BIHostStore for Unified local).
func (b *BIHostState) CleanupKey(key string) {
	if key == "" {
		return
	}
	b.mu.Lock()
	procs := b.procsByKey[key]
	if b.procsByKey != nil {
		delete(b.procsByKey, key)
	}
	b.mu.Unlock()
	for _, p := range procs {
		_ = p.Kill()
	}
}

// UntrackProcessForKey drops p from the keyed (or unkeyed, when key=="") list
// without killing it. Used after Wait reaps a detached BI daemon so Cleanup /
// CleanupKey cannot Kill a reused PID.
func (b *BIHostState) UntrackProcessForKey(key string, p *os.Process) {
	if p == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if key == "" {
		out := b.procs[:0]
		for _, cur := range b.procs {
			if cur != p {
				out = append(out, cur)
			}
		}
		b.procs = out
		return
	}
	group := b.procsByKey[key]
	if len(group) == 0 {
		return
	}
	out := group[:0]
	for _, cur := range group {
		if cur != p {
			out = append(out, cur)
		}
	}
	if len(out) == 0 {
		delete(b.procsByKey, key)
		return
	}
	b.procsByKey[key] = out
}

// Cleanup kills all tracked host BI processes (keyed and unkeyed) and clears
// the stage port. Used by HandleDestroy on the LE HTTP server.
func (b *BIHostState) Cleanup() {
	b.mu.Lock()
	procs := b.procs
	b.procs = nil
	byKey := b.procsByKey
	b.procsByKey = nil
	b.port = 0
	b.mu.Unlock()
	for _, p := range procs {
		_ = p.Kill()
	}
	for _, group := range byKey {
		for _, p := range group {
			_ = p.Kill()
		}
	}
}

// BIStageKey returns the Unified-local stage key from step envs, or "".
func BIStageKey(env map[string]string) string {
	if env == nil {
		return ""
	}
	return env[HARNESS_BI_STAGE_KEY]
}

// copyEnvs returns a shallow copy so callers' maps are not mutated in place.
func copyEnvs(env map[string]string) map[string]string {
	if env == nil {
		return make(map[string]string)
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

// ApplyBIHostEnvs merges allocated port endpoints into a copy of env.
func ApplyBIHostEnvs(env map[string]string, port int) map[string]string {
	env = copyEnvs(env)
	if port <= 0 {
		return env
	}
	portStr := strconv.Itoa(port)
	// Use 127.0.0.1 (not localhost): AllocatePort binds tcp 127.0.0.1:0, and on
	// Windows "localhost" often resolves to ::1 first, so GOCACHEPROG GETs fail
	// against an IPv4-only listener.
	endpoint := "http://127.0.0.1:" + portStr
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

// ApplyStatelessBIHostEnvs allocates a per-call port for host-mode steps that do
// not already carry CACHE_SERVICE_HTTPS_BIND (Unified runner publishes that
// itself). Always uses a local BIHostState — never the process-global stage
// singleton — because Stateless executions have no destroy/Cleanup lifecycle.
func ApplyStatelessBIHostEnvs(env map[string]string, _ *BIHostState) (map[string]string, error) {
	if !IsBIHostMode(env) {
		return env, nil
	}
	if env != nil && env[envCacheServiceHTTPSBind] != "" {
		return env, nil
	}
	var local BIHostState
	port, err := local.AllocatePort()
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
