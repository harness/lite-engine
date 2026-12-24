// Copyright 2025 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package cache

import (
	"testing"

	"github.com/harness/ti-client/types"
)

func TestApplyGoCacheSavingsPrefersActualCommandDuration(t *testing.T) {
	for _, state := range []types.IntelligenceExecutionState{types.OPTIMIZED, types.FULL_RUN} {
		_, buildTime := applyGoCacheSavings(types.DISABLED, 0, state, 23462, nil, 3505000)
		if buildTime != 3505000 {
			t.Fatalf("state %s: buildTime = %d, want actual command time 3505000", state, buildTime)
		}
	}

	_, fallback := applyGoCacheSavings(types.DISABLED, 0, types.OPTIMIZED, 23462, nil, 0)
	if fallback != 23462 {
		t.Fatalf("zero command time fallback = %d, want report duration 23462", fallback)
	}
	_, existing := applyGoCacheSavings(types.OPTIMIZED, 7000, types.OPTIMIZED, 23462, nil, 3505000)
	if existing != 7000 {
		t.Fatalf("existing non-Go build time = %d, want preserved 7000", existing)
	}
}
