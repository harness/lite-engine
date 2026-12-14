package docker

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/harness/lite-engine/engine/spec"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

func TestToHostConfigMountsCLIBinaries(t *testing.T) {
	if runtime.GOOS == windowsOS {
		config := toHostConfig(&spec.PipelineConfig{}, &spec.Step{})
		assertCLIMount(t, config.Mounts, `C:\Program Files\lite-engine`, `C:\harness\lite-engine`)
		return
	}

	hcliSourcePath := createTestCLIBinary(t, "hcli")
	harnessSourcePath := createTestCLIBinary(t, "harness")
	originalHcliSourcePath := getHcliSourcePath
	originalHarnessSourcePath := getHarnessSourcePath
	t.Cleanup(func() {
		getHcliSourcePath = originalHcliSourcePath
		getHarnessSourcePath = originalHarnessSourcePath
	})
	getHcliSourcePath = func() string { return hcliSourcePath }
	getHarnessSourcePath = func() string { return harnessSourcePath }

	config := toHostConfig(&spec.PipelineConfig{}, &spec.Step{})
	assertCLIMount(t, config.Mounts, hcliSourcePath, hcliPath)
	assertCLIMount(t, config.Mounts, harnessSourcePath, harnessPath)
}

func TestToHostConfigSkipsMissingHarnessCLI(t *testing.T) {
	if runtime.GOOS == windowsOS {
		t.Skip("Windows mounts the shared CLI directory")
	}

	originalHarnessSourcePath := getHarnessSourcePath
	t.Cleanup(func() { getHarnessSourcePath = originalHarnessSourcePath })
	getHarnessSourcePath = func() string { return filepath.Join(t.TempDir(), "missing-harness") }

	config := toHostConfig(&spec.PipelineConfig{}, &spec.Step{})
	for _, m := range config.Mounts {
		if m.Target == harnessPath {
			t.Fatalf("unexpected harness mount: %#v", m)
		}
	}
}

func TestGetCLISourcePath(t *testing.T) {
	homeDir := t.TempDir()
	tests := []struct {
		name string
		goos string
		home string
		want string
	}{
		{name: "linux", goos: "linux", want: hcliPath},
		{name: "darwin home", goos: "darwin", home: homeDir, want: filepath.Join(homeDir, "harness", "bin", "hcli-linux")},
		{name: "darwin fallback", goos: "darwin", want: hcliMacOSFallback},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", tt.home)
			t.Setenv("USERPROFILE", tt.home)
			if got := getCLISourcePathForOS(tt.goos, "hcli", hcliPath, hcliMacOSFallback); got != tt.want {
				t.Fatalf("getCLISourcePathForOS() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetHarnessSourcePath(t *testing.T) {
	want := getCLISourcePath("harness", harnessPath, harnessMacOSFallback)
	if got := getHarnessSourcePath(); got != want {
		t.Fatalf("getHarnessSourcePath() = %q, want %q", got, want)
	}
}

func TestAppendCLIMountsForWindows(t *testing.T) {
	config := &container.HostConfig{}
	appendCLIMountsForOS(config, windowsOS)
	assertCLIMount(t, config.Mounts, `C:\Program Files\lite-engine`, `C:\harness\lite-engine`)
}

func createTestCLIBinary(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("binary"), 0600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	return path
}

func assertCLIMount(t *testing.T, mounts []mount.Mount, source, target string) {
	t.Helper()
	for _, m := range mounts {
		if m.Target == target {
			if m.Type != mount.TypeBind || m.Source != source || !m.ReadOnly {
				t.Fatalf("mount = %#v, want read-only bind from %q to %q", m, source, target)
			}
			return
		}
	}
	t.Fatalf("mount from %q to %q not found in %#v", source, target, mounts)
}

func TestIsBuildCacheStep(t *testing.T) {
	if isBuildCacheStep(nil) {
		t.Fatal("nil step must not match")
	}
	if !isBuildCacheStep(&spec.Step{Name: buildCacheStepName}) {
		t.Fatal("Name match failed")
	}
	if !isBuildCacheStep(&spec.Step{ID: buildCacheStepName}) {
		t.Fatal("ID match failed")
	}
	if !isBuildCacheStep(&spec.Step{ID: "stage_" + buildCacheStepName}) {
		t.Fatal("suffix match failed")
	}
	// Contains-only IDs must not match (AICR: overbroad dual-attach).
	if isBuildCacheStep(&spec.Step{ID: "my-" + buildCacheStepName + "-helper"}) {
		t.Fatal("Contains-only ID must not match")
	}
	if isBuildCacheStep(&spec.Step{Name: "run", ID: "run"}) {
		t.Fatal("unrelated step matched")
	}
}

func TestToNetConfig_BuildCacheDualAttach(t *testing.T) {
	pc := &spec.PipelineConfig{}
	pc.Network.ID = "stage-net"

	// User network override on a normal step → empty endpoints.
	cfg := toNetConfig(pc, &spec.Step{Name: "run", Network: "host", PortBindings: map[string]string{"8080": "80"}})
	if cfg == nil || len(cfg.EndpointsConfig) != 0 {
		t.Fatalf("PortBindings must not bypass network override for non-cache steps: %#v", cfg)
	}

	// Exact build-cache step with Network=nat still attaches to stage network.
	cfg = toNetConfig(pc, &spec.Step{Name: buildCacheStepName, Network: "nat"})
	if cfg == nil || cfg.EndpointsConfig["stage-net"] == nil {
		t.Fatalf("build-cache must dual-attach to stage network: %#v", cfg)
	}

	// Suffix form used by ci-manager generated IDs.
	cfg = toNetConfig(pc, &spec.Step{ID: "abc_" + buildCacheStepName, Network: "nat"})
	if cfg == nil || cfg.EndpointsConfig["stage-net"] == nil {
		t.Fatalf("suffix build-cache must dual-attach: %#v", cfg)
	}
}
