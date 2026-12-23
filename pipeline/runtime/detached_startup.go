// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine/docker"
	"github.com/moby/moby/api/types/network"
)

// detachedDockerPortOutputPrefix reserves a data-only output declaration for a
// Docker-published port. Ordinary OutputV2.Value values name source environment
// variables; this prefix distinguishes startup metadata without changing the
// request schema.
const detachedDockerPortOutputPrefix = "docker-port:"

type detachedStartupOutput struct {
	declaration   *api.OutputV2
	containerPort network.Port
}

type detachedStartupOutputState struct {
	declarations []detachedStartupOutput
	resolved     []*api.OutputV2
}

// prepareDetachedStartupOutputs partitions startup declarations from ordinary
// outputs and installs the synchronous Docker inspection callback. The returned
// request is a copy, so resolving a port never mutates the caller's request.
func prepareDetachedStartupOutputs(ctx context.Context, r *api.StartStepRequest) (
	context.Context, *api.StartStepRequest, func() []*api.OutputV2, error,
) {
	if !r.Detach || r.Image == "" || r.LogDrone || len(r.Outputs) == 0 {
		return ctx, r, nil, nil
	}

	dynamicPorts := make(map[network.Port]struct{})
	for hostPort, containerPort := range r.PortBindings {
		if hostPort != "" && hostPort != "0" {
			continue
		}
		port, err := network.ParsePort(containerPort)
		if err == nil {
			dynamicPorts[port] = struct{}{}
		}
	}

	state := &detachedStartupOutputState{}
	ordinary := make([]*api.OutputV2, 0, len(r.Outputs))
	for _, output := range r.Outputs {
		if output == nil || !strings.HasPrefix(output.Value, detachedDockerPortOutputPrefix) {
			ordinary = append(ordinary, output)
			continue
		}
		port, err := network.ParsePort(strings.TrimPrefix(output.Value, detachedDockerPortOutputPrefix))
		if err != nil {
			return ctx, r, nil, fmt.Errorf("invalid reserved Docker port output %q: %w", output.Value, err)
		}
		if _, ok := dynamicPorts[port]; !ok {
			return ctx, r, nil, fmt.Errorf(
				"reserved Docker port output %q does not match a dynamically published container port", output.Value)
		}
		state.declarations = append(state.declarations, detachedStartupOutput{
			declaration:   output,
			containerPort: port,
		})
	}
	if len(state.declarations) == 0 {
		return ctx, r, nil, nil
	}

	requestCopy := *r
	requestCopy.Outputs = ordinary
	ctx = docker.WithDetachedStartupInspect(ctx, state.inspect)
	return ctx, &requestCopy, state.outputs, nil
}

func (s *detachedStartupOutputState) inspect(ports network.PortMap) error {
	resolved := make([]*api.OutputV2, 0, len(s.declarations))
	for _, declaration := range s.declarations {
		hostPort, err := resolvePublishedHostPort(declaration.containerPort, ports[declaration.containerPort])
		if err != nil {
			return err
		}
		resolved = append(resolved, &api.OutputV2{
			Key:   declaration.declaration.Key,
			Value: hostPort,
			Type:  declaration.declaration.Type,
		})
	}
	s.resolved = resolved
	return nil
}

func (s *detachedStartupOutputState) outputs() []*api.OutputV2 {
	return append([]*api.OutputV2(nil), s.resolved...)
}

func resolvePublishedHostPort(containerPort network.Port, bindings []network.PortBinding) (string, error) {
	if len(bindings) == 0 {
		return "", fmt.Errorf("no published host port found for container port %s", containerPort)
	}
	unique := make(map[string]struct{}, len(bindings))
	for _, binding := range bindings {
		port, err := strconv.Atoi(binding.HostPort)
		if err != nil || port < 1 || port > 65535 {
			return "", fmt.Errorf("invalid published host port %q for container port %s", binding.HostPort, containerPort)
		}
		unique[binding.HostPort] = struct{}{}
	}
	if len(unique) != 1 {
		return "", fmt.Errorf("ambiguous published host ports for container port %s", containerPort)
	}
	for hostPort := range unique {
		return hostPort, nil
	}
	panic("unreachable")
}
