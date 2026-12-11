// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

package handler

import (
	"testing"

	"github.com/harness/lite-engine/api"

	"github.com/stretchr/testify/require"
)

// The pipeline config carries the stage's fleet proxy only when the stage has
// one. The sidecar flag and the credential go with it unchanged.
func TestEgressProxyConfigMapsTheStagePolicy(t *testing.T) {
	require.Nil(t, egressProxyConfig(nil))
	require.Nil(t, egressProxyConfig(&api.EgressPolicy{NoProxy: "localhost", Username: "acct"}))

	got := egressProxyConfig(&api.EgressPolicy{
		ProxyURL:       testFleetProxy,
		NoProxy:        "localhost,10.0.0.0/8",
		Username:       "acct",
		Password:       "secret",
		SidecarEnabled: true,
	})
	require.NotNil(t, got)
	require.Equal(t, testFleetProxy, got.ProxyURL)
	require.Equal(t, "localhost,10.0.0.0/8", got.NoProxy)
	require.Equal(t, "acct", got.Username)
	require.Equal(t, "secret", got.Password)
	require.True(t, got.SidecarEnabled)
}
