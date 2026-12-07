// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

package docker

import (
	"context"
	"testing"
)

// A redirect left by an earlier stage is removed only on Linux. With the
// redirect off, removing it is a no-op on every OS, so a stage that never
// asked for it is not affected.
func TestRemoveLinuxRedirectIsANoOpWithTheRedirectOff(t *testing.T) {
	t.Setenv("CI_EGRESS_SIDECAR", "")
	for _, goos := range []string{"linux", "darwin", "windows"} {
		if err := removeLinuxRedirect(context.Background(), goos); err != nil {
			t.Fatalf("removeLinuxRedirect(%s) = %v", goos, err)
		}
	}
}
