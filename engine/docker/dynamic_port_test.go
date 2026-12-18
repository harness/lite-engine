// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package docker

import (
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
		})
	}
}
