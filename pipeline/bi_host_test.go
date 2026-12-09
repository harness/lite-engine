// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package pipeline

import (
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllocatePortAndApplyEnvs(t *testing.T) {
	var bi BIHostState
	port, err := bi.AllocatePort()
	require.NoError(t, err)
	assert.Greater(t, port, 0)

	port2, err := bi.AllocatePort()
	require.NoError(t, err)
	assert.Equal(t, port, port2)

	env := ApplyBIHostEnvs(nil, port)
	assert.Equal(t, "http://localhost:"+strconv.Itoa(port), env["HARNESS_CACHE_PROXY_ENDPOINT"])
	assert.Equal(t, ":"+strconv.Itoa(port), env["CACHE_SERVICE_HTTPS_BIND"])
	assert.Equal(t, strconv.Itoa(port), env["HARNESS_BUILD_CACHE_PORT"])

	// Port should be free again after allocate (listener closed).
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	require.NoError(t, err)
	_ = ln.Close()
}

func TestIsBIHostMode(t *testing.T) {
	assert.False(t, IsBIHostMode(nil))
	assert.False(t, IsBIHostMode(map[string]string{}))
	assert.True(t, IsBIHostMode(map[string]string{HARNESS_BI_HOST_MODE: "true"}))
}
