// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

// Copyright 2019 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package docker

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/harness/lite-engine/engine/spec"
	"github.com/sirupsen/logrus"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
)

const (
	buildCacheStepName   = "harness-build-cache"
	annotationsFFEnv     = "CI_ENABLE_HARNESS_ANNOTATIONS"
	hcliPath             = "/usr/bin/hcli"                  // Standard Linux location and container target path
	hcliMacOSFallback    = "/tmp/harness/bin/hcli-linux"    // macOS fallback path for hcli binary
	harnessPath          = "/usr/bin/harness"               // Standard Linux location and container target path
	harnessMacOSFallback = "/tmp/harness/bin/harness-linux" // macOS fallback path for harness binary
)

func getCLISourcePath(name, path, macOSFallback string) string {
	return getCLISourcePathForOS(runtime.GOOS, name, path, macOSFallback)
}

func getCLISourcePathForOS(goos, name, path, macOSFallback string) string {
	if goos == "darwin" {
		// macOS: Check $HOME/harness/bin, falling back to /tmp/harness/bin.
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, "harness", "bin", name+"-linux")
		}
		return macOSFallback
	}
	return path // Linux uses the same source and target path.
}

var getHcliSourcePath = func() string {
	return getCLISourcePath("hcli", hcliPath, hcliMacOSFallback)
}

var getHarnessSourcePath = func() string {
	return getCLISourcePath("harness", harnessPath, harnessMacOSFallback)
}

// returns a container configuration.
func toConfig(pipelineConfig *spec.PipelineConfig, step *spec.Step, image string) *container.Config {
	config := &container.Config{
		Image:        image,
		Labels:       step.Labels,
		WorkingDir:   step.WorkingDir,
		User:         step.User,
		AttachStdin:  false,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          pipelineConfig.TTY,
		OpenStdin:    false,
		StdinOnce:    false,
		ArgsEscaped:  false,
	}

	if len(step.Envs) != 0 {
		config.Env = spec.ToEnv(step.Envs)
	}
	for _, sec := range step.Secrets {
		if sec.Env != "" {
			config.Env = append(config.Env, sec.Env+"="+string(sec.Data))
		}
	}

	if len(step.Entrypoint) != 0 {
		config.Entrypoint = step.Entrypoint
	}
	if len(step.Command) != 0 {
		config.Cmd = step.Command
	}
	if len(step.Volumes) != 0 {
		config.Volumes = toVolumeSet(pipelineConfig, step)
	}
	if len(step.PortBindings) != 0 {
		exposedPorts := make(network.PortSet)
		for _, ctrPort := range step.PortBindings {
			exposedPorts[network.MustParsePort(ctrPort)] = struct{}{}
		}
		config.ExposedPorts = exposedPorts
	}
	return config
}

// returns a container host configuration.
func toHostConfig(pipelineConfig *spec.PipelineConfig, step *spec.Step) *container.HostConfig {
	config := &container.HostConfig{
		LogConfig: container.LogConfig{
			Type: "json-file",
		},
		Privileged: step.Privileged,
		ShmSize:    step.ShmSize,
	}
	// windows does not support privileged so we hard-code
	// this value to false.
	if pipelineConfig.Platform.OS == "windows" {
		config.Privileged = false
	}
	if len(step.Network) > 0 { //nolint:gocritic // emptyStringTest: intentional length check
		config.NetworkMode = container.NetworkMode(step.Network)
	}
	if len(step.DNS) > 0 {
		addrs := make([]netip.Addr, 0, len(step.DNS))
		for _, dns := range step.DNS {
			if addr, err := netip.ParseAddr(dns); err == nil {
				addrs = append(addrs, addr)
			}
		}
		config.DNS = addrs
	}
	if len(step.DNSSearch) > 0 {
		config.DNSSearch = step.DNSSearch
	}
	if len(step.ExtraHosts) > 0 {
		config.ExtraHosts = step.ExtraHosts
	}
	if !isUnlimited(step) {
		config.Resources = container.Resources{
			CPUPeriod:  step.CPUPeriod,
			CPUQuota:   step.CPUQuota,
			CpusetCpus: strings.Join(step.CPUSet, ","),
			CPUShares:  step.CPUShares,
			Memory:     step.MemLimit,
			MemorySwap: step.MemSwapLimit,
		}
	}

	if len(step.Volumes) != 0 {
		config.Devices = toDeviceSlice(pipelineConfig, step)
		config.Binds = toVolumeSlice(pipelineConfig, step)
		config.Mounts = toVolumeMounts(pipelineConfig, step)
	}

	appendCLIMounts(config)

	appendWorkloadIdentityMount(config, step)

	if len(step.PortBindings) != 0 {
		portBinding := make(network.PortMap)
		for hostPort, ctrPort := range step.PortBindings {
			p := network.MustParsePort(ctrPort)
			binding := network.PortBinding{HostPort: hostPort}
			// Only the internal cache proxy's dynamically allocated host port is
			// restricted. Static and user-defined publications keep their legacy
			// Docker behavior. Windows NAT rejects HostIP in port bindings, so
			// Windows retains Docker's default NAT publication instead of claiming
			// loopback-only enforcement that the platform cannot provide here.
			if isBuildCacheStep(step) && (hostPort == "" || hostPort == "0") &&
				!strings.EqualFold(pipelineConfig.Platform.OS, windowsOS) {
				binding.HostIP = netip.MustParseAddr("127.0.0.1")
			}
			portBinding[p] = append(portBinding[p], binding)
		}
		config.PortBindings = portBinding
	}
	return config
}

func appendCLIMounts(config *container.HostConfig) {
	appendCLIMountsForOS(config, runtime.GOOS)
}

func appendCLIMountsForOS(config *container.HostConfig, goos string) {
	if goos == windowsOS {
		// Windows: Mount directory containing hcli and harness.
		config.Mounts = append(config.Mounts, mount.Mount{
			Type:     mount.TypeBind,
			Source:   `C:\Program Files\lite-engine`,
			Target:   `C:\harness\lite-engine`,
			ReadOnly: true,
		})
		return
	}

	// Linux/macOS: Mount hcli and harness binaries.
	binaries := []struct {
		name       string
		sourcePath string
		targetPath string
	}{
		{name: "hcli", sourcePath: getHcliSourcePath(), targetPath: hcliPath},
		{name: "harness", sourcePath: getHarnessSourcePath(), targetPath: harnessPath},
	}
	for _, binary := range binaries {
		if _, err := os.Stat(binary.sourcePath); err == nil {
			config.Mounts = append(config.Mounts, mount.Mount{
				Type:     mount.TypeBind,
				Source:   binary.sourcePath,
				Target:   binary.targetPath,
				ReadOnly: true,
			})
		} else {
			logrus.WithField("path", binary.sourcePath).Warnf("%s binary not found for mounting - CLI commands may not work in containers", binary.name)
		}
	}
}

// appendWorkloadIdentityMount bind-mounts the WI mint socket dir into the step container at the SAME host
// path so the in-step hcli reaches lite-engine's mint endpoint over a Unix socket (no network port /
// firewall / mTLS / DNS) - source == target so the injected HARNESS_WI_MINT_URL is identical whether the
// step runs in a container (this mount) or on the host (containerless, no mount). Linux/Mac only, and only
// for steps that actually registered a workload identity (marked by the injected handle env). Extracted
// from toHostConfig to keep its cyclomatic complexity down.
func appendWorkloadIdentityMount(config *container.HostConfig, step *spec.Step) {
	if runtime.GOOS == windowsOS || step.Envs[spec.WIHandleEnv] == "" {
		return
	}
	if _, err := os.Stat(spec.WISocketDir); err != nil {
		return
	}
	config.Mounts = append(config.Mounts, mount.Mount{
		Type:   mount.TypeBind,
		Source: spec.WISocketDir,
		Target: spec.WISocketDir,
	})
}

// isBuildCacheStep matches the BI cache-proxy step exactly (Name/ID or the
// common "<prefix>_harness-build-cache" form). Do not use Contains or treat
// arbitrary PortBindings as an exception — that would dual-attach unrelated
// steps (including network modes like host/none that cannot take endpoints).
func isBuildCacheStep(proc *spec.Step) bool {
	if proc == nil {
		return false
	}
	return proc.Name == buildCacheStepName || proc.ID == buildCacheStepName ||
		strings.HasSuffix(proc.ID, "_"+buildCacheStepName)
}

// helper function returns the container network configuration.
func toNetConfig(pipelineConfig *spec.PipelineConfig, proc *spec.Step) *network.NetworkingConfig {
	// if the user overrides the default network we do not
	// attach to the user-defined network.
	// Exception: Build Intelligence cache-proxy may set Network=nat on Windows
	// so HostPort publish works, while still needing the stage network +
	// harnesscache alias for container Run steps.
	if proc.Network != "" && !isBuildCacheStep(proc) {
		return &network.NetworkingConfig{}
	}
	endpoints := map[string]*network.EndpointSettings{}
	fmt.Printf("proc.Name: %s, \nproc.NetworkAliases: %v\n", proc.Name, proc.NetworkAliases)
	endpoints[pipelineConfig.Network.ID] = &network.EndpointSettings{
		NetworkID: pipelineConfig.Network.ID,
		Aliases:   append([]string{proc.Name}, proc.NetworkAliases...),
	}
	return &network.NetworkingConfig{
		EndpointsConfig: endpoints,
	}
}

// helper function that converts a slice of device paths to a slice of
// container.DeviceMapping.
func toDeviceSlice(pipelineConfig *spec.PipelineConfig, step *spec.Step) []container.DeviceMapping {
	var to []container.DeviceMapping
	for _, mount := range step.Devices {
		device, ok := lookupVolume(pipelineConfig, mount.Name)
		if !ok {
			continue
		}
		if !isDevice(device) {
			continue
		}
		to = append(to, container.DeviceMapping{
			PathOnHost:        device.HostPath.Path,
			PathInContainer:   mount.DevicePath,
			CgroupPermissions: "rwm",
		})
	}
	if len(to) == 0 {
		return nil
	}
	return to
}

// helper function that converts a slice of volume paths to a set
// of unique volume names.
func toVolumeSet(pipelineConfig *spec.PipelineConfig, step *spec.Step) map[string]struct{} {
	set := map[string]struct{}{}
	for _, mount := range step.Volumes {
		volume, ok := lookupVolume(pipelineConfig, mount.Name)
		if !ok {
			continue
		}
		if isDevice(volume) {
			continue
		}
		if isNamedPipe(volume) {
			continue
		}
		if !isBindMount(volume) {
			continue
		}
		set[mount.Path] = struct{}{}
	}
	return set
}

// helper function returns a slice of volume mounts.
func toVolumeSlice(pipelineConfig *spec.PipelineConfig, step *spec.Step) []string {
	// this entire function should be deprecated in
	// favor of toVolumeMounts, however, I am unable
	// to get it working with data volumes.
	var to []string
	for _, mount := range step.Volumes {
		volume, ok := lookupVolume(pipelineConfig, mount.Name)
		if !ok {
			continue
		}
		if isDevice(volume) {
			continue
		}
		if isDataVolume(volume) {
			path := volume.EmptyDir.ID + ":" + mount.Path
			to = append(to, path)
		}
		if isBindMount(volume) {
			// Here, we attempt to convert any possible symlinks to the actual folder it is pointing to,
			// in order to avoid any issues with vm's filesystem not in sync with symlinks in the host.
			// Known case: Rancher Desktop, in MacOS, uses lima-vm, and the `/tmp` folder in the vm is
			// not the same as the `/tmp` folder of the host (which is a symlink pointing to "/private/tmp").
			// By resolving the symlink here, `/tmp` will be converted to its resolved folder, `/private/tmp`,
			// and the bind mount will work as expected.
			hostPath, err := filepath.EvalSymlinks(volume.HostPath.Path)
			if err != nil {
				// If failed to resolve symlinks, use the original hostPath.
				hostPath = volume.HostPath.Path
			}
			path := hostPath + ":" + mount.Path
			to = append(to, path)
		}
	}
	return to
}

// helper function returns a slice of docker mount
// configurations.
func toVolumeMounts(pipelineConfig *spec.PipelineConfig, step *spec.Step) []mount.Mount {
	var mounts []mount.Mount
	for _, target := range step.Volumes {
		source, ok := lookupVolume(pipelineConfig, target.Name)
		if !ok {
			continue
		}

		if isBindMount(source) && !isDevice(source) {
			continue
		}

		// HACK: this condition can be removed once
		// toVolumeSlice has been fully replaced. at this
		// time, I cannot figure out how to get mounts
		// working with data volumes :(
		if isDataVolume(source) {
			continue
		}
		mounts = append(mounts, toMount(source, target))
	}
	if len(mounts) == 0 {
		return nil
	}
	return mounts
}

// helper function converts the volume declaration to a
// docker mount structure.
func toMount(source *spec.Volume, target *spec.VolumeMount) mount.Mount {
	to := mount.Mount{
		Target: target.Path,
		Type:   toVolumeType(source),
	}
	if isBindMount(source) || isNamedPipe(source) {
		to.Source = source.HostPath.Path
		to.ReadOnly = source.HostPath.ReadOnly
	}
	if isTempfs(source) {
		to.TmpfsOptions = &mount.TmpfsOptions{
			SizeBytes: source.EmptyDir.SizeLimit,
			Mode:      0700, //nolint:mnd
		}
	}
	return to
}

// helper function returns the docker volume enumeration
// for the given volume.
func toVolumeType(from *spec.Volume) mount.Type {
	switch {
	case isDataVolume(from):
		return mount.TypeVolume
	case isTempfs(from):
		return mount.TypeTmpfs
	case isNamedPipe(from):
		return mount.TypeNamedPipe
	default:
		return mount.TypeBind
	}
}

// returns true if the container has no resource limits.
func isUnlimited(res *spec.Step) bool {
	return len(res.CPUSet) == 0 &&
		res.CPUPeriod == 0 &&
		res.CPUQuota == 0 &&
		res.CPUShares == 0 &&
		res.MemLimit == 0 &&
		res.MemSwapLimit == 0
}

// returns true if the volume is a bind mount.
func isBindMount(volume *spec.Volume) bool {
	return volume.HostPath != nil
}

// returns true if the volume is in-memory.
func isTempfs(volume *spec.Volume) bool {
	return volume.EmptyDir != nil && volume.EmptyDir.Medium == "memory" //nolint:goconst
}

// returns true if the volume is a data-volume.
func isDataVolume(volume *spec.Volume) bool {
	return volume.EmptyDir != nil && volume.EmptyDir.Medium != "memory"
}

// returns true if the volume is a device
func isDevice(volume *spec.Volume) bool {
	return volume.HostPath != nil && strings.HasPrefix(volume.HostPath.Path, "/dev/")
}

// returns true if the volume is a named pipe.
func isNamedPipe(volume *spec.Volume) bool {
	return volume.HostPath != nil &&
		strings.HasPrefix(volume.HostPath.Path, `\\.\pipe\`)
}

// helper function returns the named volume.
func lookupVolume(pipelineConfig *spec.PipelineConfig, name string) (*spec.Volume, bool) {
	for _, v := range pipelineConfig.Volumes {
		if v.HostPath != nil && v.HostPath.Name == name {
			return v, true
		}
		if v.EmptyDir != nil && v.EmptyDir.Name == name {
			return v, true
		}
	}
	return nil, false
}
