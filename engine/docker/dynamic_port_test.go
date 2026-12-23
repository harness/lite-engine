// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package docker

import (
	"net/netip"
	"testing"

	"github.com/harness/lite-engine/engine/spec"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDockerDynamicHostPortConversion(t *testing.T) {
	for _, hostPort := range []string{"", "0"} {
		t.Run("host port "+hostPort, func(t *testing.T) {
			step := &spec.Step{PortBindings: map[string]string{hostPort: "8082/tcp"}}

			config := toConfig(&spec.PipelineConfig{}, step, "example/cache")
			hostConfig := toHostConfig(&spec.PipelineConfig{}, step)

			port := network.MustParsePort("8082/tcp")
			assert.Contains(t, config.ExposedPorts, port)
			require.Len(t, hostConfig.PortBindings[port], 1)
			assert.Equal(t, hostPort, hostConfig.PortBindings[port][0].HostPort)
			assert.False(t, hostConfig.PortBindings[port][0].HostIP.IsValid(),
				"unrelated dynamic publications keep the legacy HostIP behavior")
		})
	}
}

func TestCacheProxyDynamicHostPortWindowsNATDoesNotSetHostIP(t *testing.T) {
	for _, hostPort := range []string{"", "0"} {
		t.Run("host port "+hostPort, func(t *testing.T) {
			step := &spec.Step{
				Name:         "harness-build-cache",
				PortBindings: map[string]string{hostPort: "8082/tcp"},
			}
			pipelineConfig := &spec.PipelineConfig{Platform: spec.Platform{OS: windowsOS}}

			hostConfig := toHostConfig(pipelineConfig, step)

			bindings := hostConfig.PortBindings[network.MustParsePort("8082/tcp")]
			require.Len(t, bindings, 1)
			assert.Equal(t, hostPort, bindings[0].HostPort)
			assert.False(t, bindings[0].HostIP.IsValid(),
				"Windows NAT rejects host IP addresses in port bindings")
		})
	}
}

func TestCacheProxyDynamicHostPortBindsToLoopback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		step     *spec.Step
		hostPort string
		loopback bool
	}{
		{name: "cache proxy implicit dynamic port", hostPort: "", loopback: true,
			step: &spec.Step{ID: "stage_harness-build-cache"}},
		{name: "cache proxy explicit dynamic port", hostPort: "0", loopback: true,
			step: &spec.Step{Name: "harness-build-cache"}},
		{name: "cache proxy static port remains unchanged", hostPort: "18082",
			step: &spec.Step{Name: "harness-build-cache"}},
		{name: "user dynamic port remains unchanged", hostPort: "0",
			step: &spec.Step{Name: "user-service"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.step.PortBindings = map[string]string{tc.hostPort: "8082/tcp"}

			hostConfig := toHostConfig(&spec.PipelineConfig{}, tc.step)

			bindings := hostConfig.PortBindings[network.MustParsePort("8082/tcp")]
			require.Len(t, bindings, 1)
			assert.Equal(t, tc.hostPort, bindings[0].HostPort)
			if tc.loopback {
				assert.Equal(t, netip.MustParseAddr("127.0.0.1"), bindings[0].HostIP)
			} else {
				assert.False(t, bindings[0].HostIP.IsValid())
			}
		})
	}
}
