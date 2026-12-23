// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

// Copyright 2019 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package docker

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/harness/lite-engine/egress/redirect"
	dockerimage "github.com/harness/lite-engine/engine/docker/image"
	"github.com/harness/lite-engine/engine/logutil"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/internal/docker/errors"
	"github.com/harness/lite-engine/internal/docker/jsonmessage"
	"github.com/harness/lite-engine/internal/docker/stdcopy"
	"github.com/sirupsen/logrus"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/drone/runner-go/logger"
	"github.com/drone/runner-go/pipeline/runtime"
	"github.com/drone/runner-go/registry/auths"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

const (
	imageMaxRetries                  = 3
	imageRetrySleepDuration          = 50
	startContainerRetries            = 10
	startContainerRetrySleepDuration = 5
	detachedStartupInspectAttempts   = 3
	detachedStartupInspectRetryDelay = 100 * time.Millisecond
	detachedStartupCleanupTimeout    = 5 * time.Second
	networkMaxRetries                = 3
	networkRetrySleepDuration        = 50
	harnessHTTPSProxy                = "HARNESS_HTTPS_PROXY"
	harnessNoProxy                   = "HARNESS_NO_PROXY"
	dockerServiceDir                 = "/etc/systemd/system/docker.service.d"
	httpProxyConfFilePath            = dockerServiceDir + "/http-proxy.conf"
	directoryPermission              = 0700
	filePermission                   = 0600
	windowsOS                        = "windows"
	removing                         = "removing"
	running                          = "running"
	DisableAPINegotiation            = "DOCKER_DISABLE_API_NEGOTIATION"
)

// Opts configures the Docker engine.
type Opts struct {
	HidePull bool
	// Callers can pass a non-nil client.APIClient here, and it
	// will be used instead of creating a new docker client
	DockerClient client.APIClient
}

// Docker implements a Docker pipeline engine.
type Docker struct {
	client   client.APIClient
	hidePull bool
	mu       sync.Mutex
	// We should refactor this out to upper layers and make this stateless.
	// The Docker engine should just be a simple wrapper around docker which does
	// not keep track of the containers it creates.
	containers []Container

	// egress replaces the egress actions in tests. Nil means the real ones.
	egress *egressSteps
}

type Container struct {
	ID       string
	SoftStop bool
}

// New returns a new engine.
func New(client client.APIClient, opts Opts) *Docker {
	return &Docker{
		client:     client,
		hidePull:   opts.HidePull,
		mu:         sync.Mutex{},
		containers: make([]Container, 0),
	}
}

// NewEnv returns a new Engine from the environment.
func NewEnv(opts Opts) (*Docker, error) {
	var cli client.APIClient

	disableAPINegotiation := os.Getenv(DisableAPINegotiation)
	if disableAPINegotiation == "" {
		disableAPINegotiation = "false"
	}

	if opts.DockerClient != nil {
		cli = opts.DockerClient
	} else {
		var err error
		if disableAPINegotiation != "false" {
			cli, err = client.New(client.FromEnv, client.WithAPIVersionFromEnv())
		} else {
			cli, err = client.New(client.FromEnv)
		}
		if err != nil {
			return nil, err
		}
	}
	return New(cli, opts), nil
}

// Ping pings the Docker daemon.
func (e *Docker) Ping(ctx context.Context) error {
	_, err := e.client.Ping(ctx, client.PingOptions{})
	return err
}

// clearProxyForPrivateConnectivity removes Docker service proxy state left by an earlier stage.
func clearProxyForPrivateConnectivity(ctx context.Context, goos string) error {
	if goos == windowsOS {
		script := `$changed = $false; foreach ($name in @("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY")) { ` +
			`if ([Environment]::GetEnvironmentVariable($name, "Machine")) { ` +
			`[Environment]::SetEnvironmentVariable($name, $null, "Machine"); $changed = $true } }; ` +
			`if ($changed) { Restart-Service docker -Force -ErrorAction Stop }`
		if out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).
			CombinedOutput(); err != nil {
			return fmt.Errorf("failed to clear Docker service proxy: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if goos != "linux" {
		return nil
	}
	if err := os.Remove(httpProxyConfFilePath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to remove Docker service proxy configuration: %w", err)
	}
	if err := exec.CommandContext(ctx, "systemctl", "daemon-reload").Run(); err != nil {
		return fmt.Errorf("failed to reload systemd after clearing Docker service proxy: %w", err)
	}
	if err := exec.CommandContext(ctx, "systemctl", "restart", "docker").Run(); err != nil {
		return fmt.Errorf("failed to restart Docker after clearing service proxy: %w", err)
	}
	return nil
}

// egressSteps are the actions configureEgress chooses between. Setup uses the
// real ones. A test swaps them to check which branch a pipeline shape takes,
// because the real ones need iptables, systemd and a Docker daemon.
type egressSteps struct {
	applies     func(proxyURL string, privateConnectivity bool) bool
	clearProxy  func(ctx context.Context, goos string) error
	install     func(ctx context.Context, proxy redirect.Proxy) error
	remove      func(ctx context.Context, goos string) error
	applyProxy  func(ctx context.Context, policy *spec.EgressProxyConfig, goos string) error
	daemonProxy func(ctx context.Context, pipelineConfig *spec.PipelineConfig)
}

func (e *Docker) steps() egressSteps {
	if e.egress != nil {
		return *e.egress
	}
	return egressSteps{
		applies:     redirect.Applies,
		clearProxy:  clearProxyForPrivateConnectivity,
		install:     redirect.Install,
		remove:      removeLinuxRedirect,
		applyProxy:  setupEgressProxy,
		daemonProxy: e.setProxyInDockerDaemon,
	}
}

// configureEgress installs the sidecar redirect, or the explicit proxy, for
// this stage. A stage that does not use the redirect removes one left behind
// on a reused VM.
func (e *Docker) configureEgress(ctx context.Context, pipelineConfig *spec.PipelineConfig) error {
	steps := e.steps()
	goos := pipelineConfig.Platform.OS
	if pipelineConfig.PrivateConnectivity {
		if err := steps.clearProxy(ctx, goos); err != nil {
			return fmt.Errorf("failed to clear inherited proxy before private connectivity setup: %w", err)
		}
		return steps.remove(ctx, goos)
	}
	policy := pipelineConfig.EgressProxy
	isLinux := goos == "linux"
	if policy != nil && isLinux && policy.SidecarEnabled && steps.applies(policy.ProxyURL, false) {
		logrus.Infoln("setup: installing egress sidecar redirect")
		err := steps.install(ctx, redirect.Proxy{
			URL:      policy.ProxyURL,
			Username: policy.Username,
			Password: policy.Password,
			NoProxy:  policy.NoProxy,
		})
		if err != nil {
			return fmt.Errorf("failed to install egress sidecar: %w", err)
		}
		return nil
	}
	if policy != nil && policy.ProxyURL != "" {
		// An earlier stage on this VM may have left a redirect that holds its
		// credential, so it must go before this stage uses the proxy.
		if err := steps.remove(ctx, goos); err != nil {
			return err
		}
		if policy.SidecarEnabled && isLinux {
			// Only a VM without CI_EGRESS_SIDECAR reaches this branch with the flag
			// set, so say so instead of leaving the stage on the proxy silently.
			logrus.Warnln("setup: the stage asked for the egress sidecar but this VM cannot run it; using the explicit proxy")
		}
		logrus.WithField("proxy_url", policy.ProxyURL).Infoln("setup: applying egress proxy config")
		if err := steps.applyProxy(ctx, policy, goos); err != nil {
			return fmt.Errorf("failed to configure docker proxy for egress: %w", err)
		}
		return nil
	}
	if _, ok := pipelineConfig.Envs[harnessHTTPSProxy]; ok {
		steps.daemonProxy(ctx, pipelineConfig)
	}
	return steps.remove(ctx, goos)
}

// removeLinuxRedirect deletes a redirect left by an earlier stage on this VM.
// With CI_EGRESS_SIDECAR unset it does nothing.
func removeLinuxRedirect(ctx context.Context, goos string) error {
	if goos != "linux" {
		return nil
	}
	if err := redirect.Remove(ctx); err != nil {
		return fmt.Errorf("failed to remove egress redirect: %w", err)
	}
	return nil
}

// Setup the pipeline environment.
func (e *Docker) Setup(ctx context.Context, pipelineConfig *spec.PipelineConfig) error {
	// creates the default temporary (local) volumes
	// that are mounted into each container step.
	if err := e.configureEgress(ctx, pipelineConfig); err != nil {
		return err
	}

	for _, vol := range pipelineConfig.Volumes {
		if vol.EmptyDir == nil {
			continue
		}
		_, err := e.client.VolumeCreate(ctx, client.VolumeCreateOptions{
			Name:   vol.EmptyDir.ID,
			Driver: "local",
			Labels: vol.EmptyDir.Labels,
		})
		if err != nil {
			return errors.TrimExtraInfo(err)
		}
	}

	err := e.createNetworkWithRetries(ctx, pipelineConfig)
	return errors.TrimExtraInfo(err)
}

// DestroyContainersByLabel destroys a pipeline config and cleans up all containers with
// a if specified. This should be used in favor of the old Destroy() which is stateful.
func (e *Docker) DestroyContainersByLabel(
	ctx context.Context,
	pipelineConfig *spec.PipelineConfig,
	labelKey string,
	labelValue string,
) error {
	f := client.Filters{}
	if labelKey != "" {
		f = f.Add("label", fmt.Sprintf("%s=%s", labelKey, labelValue))
	}
	result, err := e.client.ContainerList(ctx, client.ContainerListOptions{
		Filters: f,
		All:     true,
	})
	if err != nil {
		return err
	}
	var containers []Container
	for i := range result.Items {
		containers = append(containers, Container{
			ID: result.Items[i].ID,
		})
	}
	return e.destroyContainers(ctx, pipelineConfig, containers)
}

// destroyContainers is a method which takes in a list of containers and a pipeline environment
// to destroy.
func (e *Docker) destroyContainers(
	ctx context.Context,
	pipelineConfig *spec.PipelineConfig,
	containers []Container,
) error {
	removeOpts := client.ContainerRemoveOptions{
		Force:         true,
		RemoveLinks:   false,
		RemoveVolumes: true,
	}

	// stop all containers
	for _, ctr := range containers {
		if ctr.SoftStop {
			e.softStop(ctx, ctr.ID)
		} else {
			if _, err := e.client.ContainerKill(ctx, ctr.ID, client.ContainerKillOptions{Signal: "9"}); err != nil {
				logrus.WithContext(ctx).WithField("container", ctr.ID).WithField("error", err).Warnln("failed to kill container")
			}
		}
	}

	// cleanup all containers
	for _, ctr := range containers {
		if _, err := e.client.ContainerRemove(ctx, ctr.ID, removeOpts); err != nil {
			logrus.WithContext(ctx).WithField("container", ctr.ID).WithField("error", err).Warnln("failed to remove container")
		}
	}

	// cleanup all volumes
	for _, vol := range pipelineConfig.Volumes {
		if vol.EmptyDir == nil {
			continue
		}
		// tempfs volumes do not have a volume entry,
		// and therefore do not require removal.
		if vol.EmptyDir.Medium == "memory" {
			continue
		}
		if _, err := e.client.VolumeRemove(ctx, vol.EmptyDir.ID, client.VolumeRemoveOptions{Force: true}); err != nil {
			logrus.WithContext(ctx).WithField("volume", vol.EmptyDir.ID).WithField("error", err).Warnln("failed to remove volume")
		}
	}

	// cleanup the network
	if _, err := e.client.NetworkRemove(ctx, pipelineConfig.Network.ID, client.NetworkRemoveOptions{}); err != nil {
		logrus.WithContext(ctx).WithField("network", pipelineConfig.Network.ID).WithField("error", err).Warnln("failed to remove network")
	}

	// notice that we never collect or return any errors.
	// this is because we silently ignore cleanup failures
	// and instead ask the system admin to periodically run
	// `docker prune` commands.
	return nil
}

// Destroy the pipeline environment.
func (e *Docker) Destroy(ctx context.Context, pipelineConfig *spec.PipelineConfig) error {
	e.mu.Lock()
	containers := e.containers
	e.mu.Unlock()

	return e.destroyContainers(ctx, pipelineConfig, containers)
}

// inspectDetachedStartup retries the complete inspection and port-resolution
// operation. Docker can briefly succeed at inspection before published ports are
// visible, so retrying only the API call would not cover the transient failure.
func (e *Docker) inspectDetachedStartup(ctx context.Context, stepID string,
	onInspect func(network.PortMap) error) error {
	var lastErr error
	for attempt := 0; attempt < detachedStartupInspectAttempts; attempt++ {
		inspectResult, err := e.client.ContainerInspect(ctx, stepID, client.ContainerInspectOptions{})
		if err == nil {
			if inspectResult.Container.NetworkSettings == nil {
				err = fmt.Errorf("detached container %s has no network settings", stepID)
			} else {
				err = onInspect(inspectResult.Container.NetworkSettings.Ports)
			}
		}
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt+1 == detachedStartupInspectAttempts || ctx.Err() != nil {
			break
		}
		logrus.WithContext(ctx).WithError(err).WithField("container", stepID).
			Warnln("detached container startup inspection failed; retrying")
		timer := time.NewTimer(detachedStartupInspectRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return lastErr
		case <-timer.C:
		}
	}
	return lastErr
}

// Run runs the pipeline step.
func (e *Docker) Run(ctx context.Context, pipelineConfig *spec.PipelineConfig, step *spec.Step,
	output io.Writer, isDrone bool, isHosted bool) (*runtime.State, error) {
	// create the container
	err := e.create(ctx, pipelineConfig, step, output, isHosted)
	if err != nil {
		return nil, errors.TrimExtraInfo(err)
	}
	// start the execution in go routine if it's a detach step and not drone
	if !isDrone && step.Detach {
		if onInspect := DetachedStartupInspect(ctx); onInspect != nil {
			if err := e.startWithRetry(ctx, step.ID); err != nil {
				return nil, errors.TrimExtraInfo(err)
			}
			if err := e.inspectDetachedStartup(ctx, step.ID, onInspect); err != nil {
				// The startup context may already be canceled or timed out. Cleanup
				// needs an independent, bounded context to reach the Docker daemon.
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedStartupCleanupTimeout)
				_, killErr := e.client.ContainerKill(cleanupCtx, step.ID, client.ContainerKillOptions{Signal: "9"})
				cancel()
				if killErr != nil {
					logrus.WithContext(cleanupCtx).WithError(killErr).WithField("container", step.ID).
						Warnln("failed to stop detached container after startup inspection failed")
				}
				return nil, errors.TrimExtraInfo(err)
			}
			runDetached(ctx, output, DetachedExit(ctx), func(ctx context.Context) {
				e.followDetachedContainer(ctx, step.ID, pipelineConfig.TTY, output)
			})
			return &runtime.State{Exited: false}, nil
		}
		runDetached(ctx, output, DetachedExit(ctx), func(ctx context.Context) {
			e.runDetachedContainer(ctx, step.ID, pipelineConfig.TTY, output)
		})
		return &runtime.State{Exited: false}, nil
	}

	// Custom Error Categorization: Create log files when CI_CUSTOM_ERROR_CATEGORIZATION is enabled
	logHandles := logutil.CreateLogFiles(step.ID, step.Envs)
	defer logHandles.Close()

	state, err := e.startContainer(ctx, step.ID, pipelineConfig.TTY, output, logHandles)

	// Cleanup log files on success
	if logHandles != nil && err == nil && state != nil && state.ExitCode == 0 {
		logHandles.Cleanup()
	}

	return state, err
}

func (e *Docker) Suspend(ctx context.Context, labels map[string]string) error {
	return e.destroyStoppedContainers(ctx, labels)
}

func (e *Docker) startContainer(ctx context.Context, stepID string, tty bool, output io.Writer, logHandles *logutil.LogFileHandles) (*runtime.State, error) {
	startTime := time.Now()
	if err := e.startWithRetry(ctx, stepID); err != nil {
		return nil, errors.TrimExtraInfo(err)
	}
	// grab the logs from the container execution
	if err := e.logs(ctx, stepID, tty, output, logHandles); err != nil {
		return nil, errors.TrimExtraInfo(err)
	}
	// wait for the response
	state, err := e.waitRetry(ctx, stepID)
	logrus.WithContext(ctx).Infoln(fmt.Sprintf("Completed command on container for step %s, took %.2f seconds", stepID, time.Since(startTime).Seconds()))
	return state, err
}

// runDetachedContainer runs a detached container to completion and returns
// only once Docker confirms it stopped (or ctx ends). Unlike startContainer,
// a failure to stream logs does not end it: the container is already running
// and whoever is waiting on this call needs to know when it really stops.
func (e *Docker) runDetachedContainer(ctx context.Context, stepID string, tty bool, output io.Writer) {
	if err := e.startWithRetry(ctx, stepID); err != nil {
		return // never started, so there is nothing to wait for
	}
	e.followDetachedContainer(ctx, stepID, tty, output)
}

// followDetachedContainer streams logs and waits for an already-started
// container. Startup inspection callers use this to avoid starting it twice.
func (e *Docker) followDetachedContainer(ctx context.Context, stepID string, tty bool, output io.Writer) {
	if err := e.logs(ctx, stepID, tty, output, nil); err != nil {
		logrus.WithContext(ctx).WithError(err).WithField("container", stepID).
			Warnln("detached container is running without its logs being streamed")
	}
	e.waitUntilStopped(ctx, stepID)
}

// waitUntilStopped returns once the container has stopped, no longer exists, or
// ctx ends. An error from Docker (a dropped connection, say) says nothing about
// the container, which may well still be running, so it is retried with
// backoff rather than taken as the end.
func (e *Docker) waitUntilStopped(ctx context.Context, id string) {
	backoff := detachedWaitMinBackoff
	for {
		_, err := e.waitRetry(ctx, id)
		if err == nil || ctx.Err() != nil || cerrdefs.IsNotFound(err) {
			return
		}
		logrus.WithContext(ctx).WithError(err).WithField("container", id).
			Warnln("cannot tell whether the detached container stopped; retrying")
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = nextWaitBackoff(backoff, detachedWaitMaxBackoff)
	}
}

// startWithRetry starts the container, retrying transient failures.
func (e *Docker) startWithRetry(ctx context.Context, stepID string) error {
	logrus.WithContext(ctx).Infoln(fmt.Sprintf("Starting command on container for step %s", stepID))
	var err error
	for i := 0; i < startContainerRetries; i++ {
		err = e.start(ctx, stepID)
		if err == nil {
			return nil
		}
		logrus.WithContext(ctx).WithError(err).Errorln(fmt.Sprintf("Error while starting container for the step %s, retry number %d", stepID, i+1))
		time.Sleep(time.Second * startContainerRetrySleepDuration)
	}
	return err
}

func (e *Docker) destroyStoppedContainers(ctx context.Context, labels map[string]string) error {
	// Create filter to match containers with the given label
	f := client.Filters{}
	for key, value := range labels {
		f = f.Add("label", fmt.Sprintf("%s=%s", key, value))
	}
	// Filter only stopped containers
	f = f.Add("status", "exited")

	result, err := e.client.ContainerList(ctx, client.ContainerListOptions{
		Filters: f,
		All:     true, // Required to include stopped containers
	})
	if err != nil {
		return fmt.Errorf("failed to list stopped plugin containers: %w", err)
	}

	for i := range result.Items {
		pluginContainer := result.Items[i]
		if _, err := e.client.ContainerRemove(ctx, pluginContainer.ID, client.ContainerRemoveOptions{}); err != nil {
			logrus.WithContext(ctx).
				WithField("container", pluginContainer.ID).
				WithField("error", err).Warnln("failed to remove container")
		}
		// remove container from e.containers matching container.ID
		e.removeContainerByID(pluginContainer.ID)
	}
	return nil
}

//
// emulate docker commands
//

func (e *Docker) create(ctx context.Context, pipelineConfig *spec.PipelineConfig, step *spec.Step, output io.Writer, isHosted bool) error { //nolint:gocyclo
	// create pull options with encoded authorization credentials.
	pullopts := client.ImagePullOptions{}
	if step.Auth != nil {
		pullopts.RegistryAuth = auths.Header(
			step.Auth.Username,
			step.Auth.Password,
		)
	}

	originalImage := step.Image
	overriddenImage := originalImage

	// override image registry for internal images
	// this is short term solution
	// override to gar if no auth is present
	if isHosted && (step.Auth == nil || step.Auth.Username == "" || step.Auth.Password == "") {
		overriddenImage = dockerimage.OverrideRegistry(step.Image, os.Getenv(spec.CloudDriver))
	}

	selectedImage := overriddenImage

	// automatically pull the latest version of the image if requested
	// by the process configuration, or if the image is :latest
	if step.Pull == spec.PullAlways ||
		(step.Pull == spec.PullDefault && dockerimage.IsLatest(overriddenImage)) {
		pullerr := e.pullImageWithRetries(ctx, overriddenImage, pullopts, output)
		if pullerr != nil {
			// if for some reason overridden image does not work then fallback
			if overriddenImage != originalImage {
				selectedImage = originalImage
				pullerr = e.pullImageWithRetries(ctx, originalImage, pullopts, output)
			}
			if pullerr != nil {
				return pullerr
			}
		}
	}

	containerCreateBody, err := e.client.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           toConfig(pipelineConfig, step, selectedImage),
		HostConfig:       toHostConfig(pipelineConfig, step),
		NetworkingConfig: toNetConfig(pipelineConfig, step),
		Name:             step.ID,
	})
	if err == nil {
		logrus.WithContext(ctx).WithField("step", step.Name).WithField("body", containerCreateBody).Infoln("Created container for the step")
	}

	// automatically pull and try to re-create the image if the
	// failure is caused because the image does not exist.
	if cerrdefs.IsNotFound(err) && step.Pull != spec.PullNever {
		pullerr := e.pullImageWithRetries(ctx, overriddenImage, pullopts, output)
		if pullerr != nil {
			// if for some reason overridden image does not work then fallback
			if overriddenImage != originalImage {
				selectedImage = originalImage
				pullerr = e.pullImageWithRetries(ctx, originalImage, pullopts, output)
			}
			if pullerr != nil {
				return pullerr
			}
		}

		// once the image is successfully pulled we attempt to
		// re-create the container.
		containerCreateBody, err = e.client.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config:           toConfig(pipelineConfig, step, selectedImage),
			HostConfig:       toHostConfig(pipelineConfig, step),
			NetworkingConfig: toNetConfig(pipelineConfig, step),
			Name:             step.ID,
		})
		if err == nil {
			logrus.WithContext(ctx).WithField("step", step.Name).WithField("body", containerCreateBody).Infoln("Created container for the step")
		}
	}
	if err != nil {
		return err
	}

	// attach the container to user-defined networks.
	// primarily used to attach global user-defined networks.
	if step.Network == "" {
		for _, net := range step.Networks {
			_, err = e.client.NetworkConnect(ctx, net, client.NetworkConnectOptions{
				Container: step.ID,
				EndpointConfig: &network.EndpointSettings{
					Aliases: []string{net},
				},
			})
			if err != nil {
				return nil
			}
		}
	}

	e.mu.Lock()
	e.containers = append(e.containers, Container{
		ID:       step.ID,
		SoftStop: step.SoftStop,
	})
	e.mu.Unlock()

	return nil
}

// helper function emulates the `docker start` command.
func (e *Docker) start(ctx context.Context, id string) error {
	_, err := e.client.ContainerStart(ctx, id, client.ContainerStartOptions{})
	return err
}

// helper function emulates the `docker wait` command, blocking
// until the container stops and returning the exit code.
func (e *Docker) waitRetry(ctx context.Context, id string) (*runtime.State, error) {
	backoff := waitRetryMinBackoff
	for {
		// if the context is canceled, meaning the
		// pipeline timed out or was killed by the
		// end-user, we should exit with an error.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		state, err := e.wait(ctx, id)
		if err != nil {
			return nil, err
		}
		if state.Exited {
			return state, err
		}
		logger.FromContext(ctx).
			WithField("container", id).
			Trace("docker wait exited unexpectedly")
		// The container is still running, so the wait itself failed or ended
		// early. Retrying at once would spin against the daemon; back off.
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff = nextWaitBackoff(backoff, waitRetryMaxBackoff)
	}
}

// helper function emulates the `docker wait` command, blocking
// until the container stops and returning the exit code.
func (e *Docker) wait(ctx context.Context, id string) (*runtime.State, error) {
	waitResult := e.client.ContainerWait(ctx, id, client.ContainerWaitOptions{
		Condition: container.WaitConditionNotRunning,
	})
	select {
	case <-waitResult.Result:
	case <-waitResult.Error:
	}

	inspectResult, err := e.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}

	return &runtime.State{
		Exited:    !inspectResult.Container.State.Running,
		ExitCode:  inspectResult.Container.State.ExitCode,
		OOMKilled: inspectResult.Container.State.OOMKilled,
	}, nil
}

// helper function which emulates the docker logs command and writes the log output to
// the writer
func (e *Docker) logs(ctx context.Context, id string, tty bool, output io.Writer, logHandles *logutil.LogFileHandles) error {
	opts := client.ContainerLogsOptions{
		Follow:     true,
		ShowStdout: true,
		ShowStderr: true,
		Details:    false,
		Timestamps: false,
	}

	logs, err := e.client.ContainerLogs(ctx, id, opts)
	if err != nil {
		logger.FromContext(ctx).WithError(err).
			WithField("container", id).
			Errorln("failed to stream logs")
		return err
	}
	defer logs.Close()

	// Get stdout and stderr writers (with MultiWriter if custom error categorization is enabled)
	var stdoutWriter, stderrWriter io.Writer
	if logHandles != nil && logHandles.HasLogFiles() {
		stdoutWriter = logHandles.GetStdoutWriter(output)
		stderrWriter = logHandles.GetStderrWriter(output)
	} else {
		stdoutWriter = output
		stderrWriter = output
	}

	if tty {
		_, err = io.Copy(stdoutWriter, logs)
		if err != nil && err != io.EOF {
			logger.FromContext(ctx).WithError(err).
				WithField("container", id).
				Errorln("failed to copy logs from log stream")
		}
	} else {
		// multiplexed copy of stdout and stderr
		_, err = stdcopy.StdCopy(stdoutWriter, stderrWriter, logs)
		if err != nil {
			logger.FromContext(ctx).WithError(err).
				WithField("container", id).
				Errorln("failed to copy logs from log stream")
		}
	}

	return nil
}

func (e *Docker) pullImage(ctx context.Context, img string, pullOpts client.ImagePullOptions, output io.Writer) error {
	rc, pullerr := e.client.ImagePull(ctx, img, pullOpts)
	if pullerr != nil {
		return pullerr
	}

	if e.hidePull {
		if _, cerr := io.Copy(io.Discard, rc); cerr != nil {
			logrus.WithContext(ctx).WithField("error", cerr).Warnln("failed to discard image pull logs")
			return cerr
		}
	} else {
		if cerr := jsonmessage.Copy(rc, output); cerr != nil {
			logrus.WithContext(ctx).WithField("error", cerr).Warnln("failed to copy image pull logs to output")
			return cerr
		}
	}
	rc.Close()
	return nil
}

func (e *Docker) pullImageWithRetries(ctx context.Context, img string,
	pullOpts client.ImagePullOptions, output io.Writer) error {
	var err error
	for i := 1; i <= imageMaxRetries; i++ {
		err = e.pullImage(ctx, img, pullOpts, output)
		if err == nil {
			return nil
		}
		logrus.WithContext(ctx).WithError(err).
			WithField("image", img).
			Warnln("failed to pull image")

		switch {
		case cerrdefs.IsNotFound(err),
			cerrdefs.IsUnauthorized(err),
			cerrdefs.IsInvalidArgument(err),
			cerrdefs.IsPermissionDenied(err),
			cerrdefs.IsCanceled(err),
			cerrdefs.IsDeadlineExceeded(err):
			return err
		default:
			if i < imageMaxRetries {
				logrus.WithContext(ctx).WithField("image", img).Infoln("retrying image pull")
			}
		}
		time.Sleep(time.Millisecond * imageRetrySleepDuration)
	}
	return err
}

func (e *Docker) createNetworkWithRetries(ctx context.Context,
	pipelineConfig *spec.PipelineConfig) error {
	// creates the default pod network. All containers
	// defined in the pipeline are attached to this network.
	driver := "bridge"
	if pipelineConfig.Platform.OS == "windows" {
		driver = "nat"
	}

	// Check if the network already exists
	_, err := e.client.NetworkInspect(ctx, pipelineConfig.Network.ID, client.NetworkInspectOptions{})
	if err == nil {
		return nil
	}

	for i := 1; i <= networkMaxRetries; i++ {
		_, err = e.client.NetworkCreate(ctx, pipelineConfig.Network.ID, client.NetworkCreateOptions{
			Driver:  driver,
			Options: pipelineConfig.Network.Options,
			Labels:  pipelineConfig.Network.Labels,
		})
		if err == nil {
			return nil
		}

		time.Sleep(time.Millisecond * networkMaxRetries)
	}
	return err
}

// setupEgressProxy builds the credentialed proxy URL and delegates to applyProxyToDockerDaemon.
func setupEgressProxy(ctx context.Context, policy *spec.EgressProxyConfig, goos string) error {
	credURL, err := buildCredentialedProxyURL(policy.Username, policy.Password, policy.ProxyURL)
	if err != nil {
		return fmt.Errorf("failed to build proxy URL: %w", err)
	}
	return applyProxyToDockerDaemon(ctx, credURL, policy.NoProxy, goos)
}

// buildCredentialedProxyURL embeds username:password into the proxy URL using net/url so that
// special characters (@ : % $ etc.) in credentials are percent-encoded correctly.
// Bare URLs without a scheme are treated as http://.
func buildCredentialedProxyURL(username, password, proxyURL string) (string, error) {
	if username == "" || password == "" {
		return proxyURL, nil
	}
	raw := proxyURL
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid proxy URL %q: %w", proxyURL, err)
	}
	u.User = url.UserPassword(username, password)
	return u.String(), nil
}

// applyProxyToDockerDaemon writes the proxy configuration and restarts docker so the daemon
// picks up the new settings. Used by both the secure-tunnel (HARNESS_HTTPS_PROXY) and the
// egress-proxy paths so both follow identical restart behavior.
func applyProxyToDockerDaemon(ctx context.Context, proxyURL, noProxy, goos string) error {
	if goos == windowsOS {
		// Set in lite-engine process memory for our own outbound calls and Docker CLI.
		os.Setenv("HTTP_PROXY", proxyURL)
		os.Setenv("HTTPS_PROXY", proxyURL)
		os.Setenv("NO_PROXY", noProxy)

		// Set at Machine scope in the Windows registry so the Docker daemon service
		// inherits the proxy env vars when it starts. os.Setenv alone only affects the
		// current process; the Docker service runs independently and reads Machine-level
		// environment variables from the registry on startup.
		script := fmt.Sprintf(
			`[Environment]::SetEnvironmentVariable("HTTP_PROXY", "%s", "Machine"); `+
				`[Environment]::SetEnvironmentVariable("HTTPS_PROXY", "%s", "Machine"); `+
				`[Environment]::SetEnvironmentVariable("NO_PROXY", "%s", "Machine")`,
			proxyURL, proxyURL, noProxy)
		if err := exec.Command("powershell", "-Command", script).Run(); err != nil {
			logger.FromContext(ctx).WithError(err).Warnln("failed to set Machine-scope proxy env vars")
		}

		if err := exec.Command("powershell", "-Command", "Restart-Service docker -Force").Run(); err != nil {
			logger.FromContext(ctx).WithError(err).Infoln("Error restarting Docker service")
		}
		return nil
	}

	if _, err := os.Stat(dockerServiceDir); os.IsNotExist(err) {
		if err := os.MkdirAll(dockerServiceDir, directoryPermission); err != nil {
			return fmt.Errorf("unable to create directory for setting proxy in docker daemon: %w", err)
		}
	}

	if err := os.WriteFile(httpProxyConfFilePath, []byte(buildSystemdProxyConf(proxyURL, noProxy)), filePermission); err != nil {
		return fmt.Errorf("error writing proxy configuration: %w", err)
	}

	if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
		return fmt.Errorf("error reloading systemd daemon: %w", err)
	}

	if err := exec.Command("systemctl", "restart", "docker").Run(); err != nil {
		return fmt.Errorf("error restarting Docker service: %w", err)
	}
	return nil
}

// buildSystemdProxyConf renders the systemd drop-in that injects proxy env vars
// into the Docker daemon.
//
// systemd unit files interpret '%' as a specifier prefix (e.g. %H, %i).
// Proxy URLs often contain URL-encoded characters like %7C ('|'), which
// systemd fails to resolve ("Invalid slot") and then silently drops the
// entire Environment= line. Escape '%' as '%%' so systemd passes the
// literal value through to the Docker daemon.
func buildSystemdProxyConf(proxyURL, noProxy string) string {
	escapedProxyURL := strings.ReplaceAll(proxyURL, "%", "%%")
	escapedNoProxy := strings.ReplaceAll(noProxy, "%", "%%")

	return fmt.Sprintf(`[Service]
Environment="HTTP_PROXY=%s"
Environment="HTTPS_PROXY=%s"
Environment="NO_PROXY=%s"
`, escapedProxyURL, escapedProxyURL, escapedNoProxy)
}

func (e *Docker) setProxyInDockerDaemon(ctx context.Context, pipelineConfig *spec.PipelineConfig) {
	httpsProxy := pipelineConfig.Envs[harnessHTTPSProxy]
	noProxy := pipelineConfig.Envs[harnessNoProxy]
	if err := applyProxyToDockerDaemon(ctx, httpsProxy, noProxy, pipelineConfig.Platform.OS); err != nil {
		logger.FromContext(ctx).WithError(err).Infoln("failed to set proxy in docker daemon")
	}
}

// softStop stops the container giving them a 30 seconds grace period. The signal sent by ContainerStop is SIGTERM.
// After the grace period, the container is killed with SIGKILL.
// After all the containers are stopped, they are removed only when the status is not "running" or "removing".
func (e *Docker) softStop(ctx context.Context, name string) {
	timeoutSeconds := 30
	if _, err := e.client.ContainerStop(ctx, name, client.ContainerStopOptions{Timeout: &timeoutSeconds}); err != nil {
		logrus.WithContext(ctx).WithField("container", name).WithField("error", err).Warnln("failed to stop the container")
	}

	// Before removing the container we want to be sure that it's in a healthy state to be removed.
	now := time.Now()
	timeout := 30 * time.Second //nolint:mnd
	for {
		if time.Since(now) > timeout {
			break
		}
		time.Sleep(1 * time.Second)
		inspectResult, err := e.client.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
		if err != nil {
			logrus.WithContext(ctx).WithField("container", name).WithField("error", err).Warnln("failed to retrieve container stats")
			continue
		}
		if inspectResult.Container.State.Status == removing || inspectResult.Container.State.Status == running {
			continue
		}
		// everything has stopped
		break
	}
}

func (e *Docker) removeContainerByID(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	newContainers := make([]Container, 0, len(e.containers))
	for _, c := range e.containers {
		if c.ID != id {
			newContainers = append(newContainers, c)
		}
	}
	e.containers = newContainers
}
