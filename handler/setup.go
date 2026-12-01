// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/duallog"
	"github.com/harness/lite-engine/egress/redirect"
	"github.com/harness/lite-engine/engine"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/livelog"
	"github.com/harness/lite-engine/logger"
	"github.com/harness/lite-engine/logstream"
	"github.com/harness/lite-engine/osstats"
	"github.com/harness/lite-engine/pc"
	"github.com/harness/lite-engine/pipeline"
	"github.com/harness/lite-engine/telemetry"
	tiCfg "github.com/harness/lite-engine/ti/config"
	"github.com/sirupsen/logrus"
)

var (
	statsInterval          = 30 * time.Second
	harnessEnableDebugLogs = "HARNESS_ENABLE_DEBUG_LOGS"
)

type privateConnectivitySetupIdentity struct {
	clientID string
	hostname string
	tag      string
}

// Serializes PC setup and remembers only non-secret identity after the full setup succeeds.
type privateConnectivitySetupGuard struct {
	sync.Mutex
	completed *privateConnectivitySetupIdentity
}

func (g *privateConnectivitySetupGuard) isCompletedReplay(cfg pc.Config, active bool) (bool, error) {
	if !active {
		g.completed = nil
		return false, nil
	}
	if g.completed == nil {
		return false, fmt.Errorf("private connectivity is active without a completed setup")
	}
	incoming := privateConnectivitySetupIdentity{clientID: cfg.ClientID, hostname: cfg.Hostname, tag: cfg.Tag}
	if *g.completed != incoming {
		return false, fmt.Errorf("private connectivity is already active for a different setup")
	}
	return true, nil
}

func (g *privateConnectivitySetupGuard) markCompleted(cfg pc.Config) {
	identity := privateConnectivitySetupIdentity{clientID: cfg.ClientID, hostname: cfg.Hostname, tag: cfg.Tag}
	g.completed = &identity
}

const (
	OSWindows         = "windows"
	dualLoggingEnvVar = "HARNESS_LOG_STREAMING_STDOUT_ENABLED"
	netrcFileMode     = 0o600 // netrc holds credentials (rw-------)
)

func GetNetrc(os string) string {
	switch os {
	case OSWindows:
		return "_netrc"
	default:
		return ".netrc"
	}
}

func GetNetrcFile(env map[string]string) (*spec.File, error) {
	netrcName := GetNetrc(runtime.GOOS)
	homeDir, err := os.UserHomeDir()
	if err != nil {
		fmt.Printf("Error getting home directory: %v\n", err)
		return nil, err
	}

	path := filepath.Join(homeDir, netrcName)

	data := fmt.Sprintf("machine %s\nlogin %s\npassword %s\n", env["DRONE_NETRC_MACHINE"], env["DRONE_NETRC_USERNAME"], env["DRONE_NETRC_PASSWORD"])

	return &spec.File{
		Path:  path,
		Mode:  netrcFileMode,
		IsDir: false,
		Data:  data,
	}, nil
}

// HandleExecuteStep returns an http.HandlerFunc that executes a step
func HandleSetup(engine *engine.Engine) http.HandlerFunc { //nolint:gocyclo,funlen
	pcSetupGuard := &privateConnectivitySetupGuard{}
	return func(w http.ResponseWriter, r *http.Request) {
		st := time.Now()

		var s api.SetupRequest
		err := json.NewDecoder(r.Body).Decode(&s)
		if err != nil {
			WriteBadRequest(w, err)
			return
		}

		// Extract and strip all HARNESS_PC_* from s.Envs immediately,
		// before setProxyEnvs, setHarnessEnvs, state.Set, PipelineConfig, or any log of envs.
		// The OIDC token is secret and must never be set in os.Setenv or step envs.
		pcCfg, err := pc.ExtractAndValidate(s.Envs)
		if pcCfg.OIDCToken != "" {
			s.Secrets = append(s.Secrets, pcCfg.OIDCToken)
		}
		if err != nil {
			WriteBadRequest(w, err)
			return
		}
		if pcCfg.Enabled {
			pcSetupGuard.Lock()
			defer pcSetupGuard.Unlock()
			replayed, replayErr := pcSetupGuard.isCompletedReplay(pcCfg, engine.PrivateConnectivityEnabled())
			if replayErr != nil {
				logger.FromRequest(r).WithError(replayErr).
					Errorln("api: private connectivity setup replay rejected")
				WriteError(w, replayErr)
				return
			}
			if replayed {
				WriteJSON(w, api.SetupResponse{}, http.StatusOK)
				logger.FromRequest(r).Infoln("api: private connectivity setup replay completed")
				return
			}
			pc.ClearProxyEnvironment()
			// Repair clock drift before Tailscale performs TLS/WIF requests.
			if runtime.GOARCH == "arm64" && (runtime.GOOS == "linux" || runtime.GOOS == "darwin") {
				syncSystemClock(s.Envs)
			}
			if joinErr := pc.JoinAndConfigure(r.Context(), &pcCfg); joinErr != nil {
				logger.FromRequest(r).
					WithField("time", time.Now().Format(time.RFC3339)).
					WithError(joinErr).
					Errorln("api: private connectivity setup failed; failing closed")
				WriteError(w, fmt.Errorf("private connectivity setup failed: %w", joinErr))
				return
			}
		}

		logProcess := false
		if val, ok := s.Envs[harnessEnableDebugLogs]; ok && val == "true" {
			logProcess = true
		}
		collector := osstats.New(context.Background(), statsInterval, logProcess)

		applyProxyEnvs(&s, pcCfg.Enabled)
		setHarnessEnvs(s.Envs)

		if val, ok := s.Envs[dualLoggingEnvVar]; ok && val == "true" {
			s.LogConfig.DualLoggingEnabled = true
		}
		setLogScopeFromTI(&s.LogConfig, &s.TIConfig)

		// Repair the (ARM64) clock, then start telemetry, ahead of the log
		// streaming setup below so warnings from that setup are exported too.
		startTelemetryAfterClockRepair(needsClockRepair(pcCfg.Enabled, runtime.GOOS, runtime.GOARCH), func() { syncSystemClock(s.Envs) },
			func() { startTelemetry(telemetry.Default(), s.Telemetry, logger.FromRequest(r)) })

		state := pipeline.GetState()
		state.Set(s.Secrets, s.LogConfig, getTiCfg(&s.TIConfig, &s.MtlsConfig, s.Envs), s.MtlsConfig, collector)

		// Initialize lite-engine log streaming if LELogKey is provided
		if err := initializeLELogStreaming(&s, state); err != nil {
			logger.FromRequest(r).
				WithField("time", time.Now().Format(time.RFC3339)).
				WithError(err).
				Warnln("api: failed to initialize lite-engine log streaming")
		}

		if s.LogConfig.DualLoggingEnabled {
			initializeDualLogHook(&s)
		}

		// Initialize OS stats NDJSON streaming (file + upload) if MemoryMetricsLogKey is provided
		if err := initializeOSStatsStreaming(&s, state); err != nil {
			logger.FromRequest(r).
				WithField("time", time.Now().Format(time.RFC3339)).
				WithError(err).
				Warnln("api: failed to initialize os stats streaming")
		}

		if s.MountDockerSocket == nil || *s.MountDockerSocket { // required to support m1 where docker isn't installed.
			s.Volumes = append(s.Volumes, getDockerSockVolume())
		}
		s.Volumes = append(s.Volumes, getSharedVolume())

		if val, ok := s.Envs["DRONE_PERSIST_CREDS"]; ok && val == "true" {
			netrcFile, err := GetNetrcFile(s.Envs)
			if err != nil {
				fmt.Printf("Skipping netrc file creation: %v\n", err)
			} else {
				s.Files = append(s.Files, netrcFile)
			}
		}

		cfg := &spec.PipelineConfig{
			Envs:                s.Envs,
			Network:             s.Network,
			PrivateConnectivity: pcCfg.Enabled,
			Platform: spec.Platform{
				OS:   runtime.GOOS,
				Arch: runtime.GOARCH,
			},
			Volumes:           s.Volumes,
			Files:             s.Files,
			EnableDockerSetup: s.MountDockerSocket,
			TTY:               s.TTY,
			MtlsConfig:        s.MtlsConfig,
			SanitizeConfig:    s.LogConfig.SanitizeConfig,
		}
		if s.EgressPolicy != nil && s.EgressPolicy.ProxyURL != "" {
			cfg.EgressProxy = &spec.EgressProxyConfig{
				ProxyURL:       s.EgressPolicy.ProxyURL,
				NoProxy:        s.EgressPolicy.NoProxy,
				Username:       s.EgressPolicy.Username,
				Password:       s.EgressPolicy.Password,
				SidecarEnabled: s.EgressPolicy.SidecarEnabled,
			}
		}
		collector.Start()

		if err := engine.Setup(r.Context(), cfg); err != nil {
			entry := logger.FromRequest(r).
				WithField("latency", time.Since(st)).
				WithField("time", time.Now().Format(time.RFC3339)).
				WithField("error", err)
			if pcCfg.Enabled {
				entry.Infoln("api: failed stage setup")
				logoutErr := pc.Logout(r.Context())
				if logoutErr != nil {
					logger.FromRequest(r).WithError(logoutErr).
						Errorln("api: private connectivity logout after stage setup failure failed")
				} else {
					engine.ClearPrivateConnectivity()
				}
				err = errors.Join(err, logoutErr)
			} else {
				entry.WithField("cfg", loggableConfig(cfg)).Infoln("api: failed stage setup")
			}
			WriteError(w, err)
			return
		}
		if pcCfg.Enabled {
			pcSetupGuard.markCompleted(pcCfg)
		}

		WriteJSON(w, api.SetupResponse{}, http.StatusOK)
		logger.FromRequest(r).
			WithField("latency", time.Since(st)).
			WithField("time", time.Now().Format(time.RFC3339)).
			Infoln("api: successfully completed the stage setup")
	}
}

func getSharedVolume() *spec.Volume {
	return &spec.Volume{
		HostPath: &spec.VolumeHostPath{
			Name: pipeline.SharedVolName,
			Path: pipeline.GetSharedVolPath(),
			ID:   "engine",
		},
	}
}

func getDockerSockVolume() *spec.Volume {
	path := engine.DockerSockUnixPath
	if runtime.GOOS == "windows" {
		path = engine.DockerSockWinPath
	}
	return &spec.Volume{
		HostPath: &spec.VolumeHostPath{
			Name: engine.DockerSockVolName,
			Path: path,
			ID:   "docker",
		},
	}
}

// applyProxyEnvs prepares the stage's proxy variables. A stage that uses the
// egress redirect has the credential taken out of the fleet proxy URL its steps
// get, and lite-engine does not export that URL to its own process: its own
// calls dial directly once the redirect is in place, and before that they must
// not be sent to the proxy without a credential.
func applyProxyEnvs(s *api.SetupRequest, privateConnectivity bool) {
	processEnvs := s.Envs
	if s.EgressPolicy != nil {
		redirect.ScrubFor(s.Envs, s.EgressPolicy.ProxyURL, privateConnectivity, s.EgressPolicy.SidecarEnabled)
		processEnvs = redirect.ProcessEnvFor(s.Envs, s.EgressPolicy.ProxyURL, privateConnectivity, s.EgressPolicy.SidecarEnabled)
	}
	setProxyEnvs(processEnvs)
}

// proxyURLEnvs are the proxy variables whose value is a URL that can carry a
// credential.
var proxyURLEnvs = []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"}

// loggableConfig returns a copy of cfg that is safe to write to a log: without
// the egress proxy credential, and with the user info removed from any proxy URL
// in the envs. cfg is not modified.
func loggableConfig(cfg *spec.PipelineConfig) *spec.PipelineConfig {
	out := *cfg
	if cfg.EgressProxy != nil {
		egress := *cfg.EgressProxy
		egress.Username = ""
		egress.Password = ""
		egress.ProxyURL = redactedURL(egress.ProxyURL)
		out.EgressProxy = &egress
	}
	if cfg.Envs != nil {
		out.Envs = make(map[string]string, len(cfg.Envs))
		for name, value := range cfg.Envs {
			out.Envs[name] = value
		}
		for _, name := range proxyURLEnvs {
			if value, ok := out.Envs[name]; ok {
				out.Envs[name] = redactedURL(value)
			}
		}
	}
	return &out
}

// redactedURL returns raw with its user info, everything before the last "@",
// replaced. It does not parse the URL: a password with a character such as "/"
// would make a parser fail, and the value would then be logged as it is. A value
// without an "@" has no user info and is returned as it is.
func redactedURL(raw string) string {
	at := strings.LastIndex(raw, "@")
	if at < 0 {
		return raw
	}
	scheme := ""
	if i := strings.Index(raw, "://"); i >= 0 && i < at {
		scheme = raw[:i+len("://")]
	}
	return scheme + "REDACTED@" + raw[at+1:]
}

func setProxyEnvs(environment map[string]string) {
	proxyEnvs := []string{"http_proxy", "https_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"}
	for _, v := range proxyEnvs {
		if val, ok := environment[v]; ok {
			os.Setenv(v, val)
		}
	}
}

func setLogScopeFromTI(logConfig *api.LogConfig, tiConfig *api.TIConfig) {
	if logConfig.OrgID == "" {
		logConfig.OrgID = tiConfig.OrgID
	}
	if logConfig.ProjectID == "" {
		logConfig.ProjectID = tiConfig.ProjectID
	}
}

func getTiCfg(t *api.TIConfig, mtlsConfig *spec.MtlsConfig, envs map[string]string) tiCfg.Cfg {
	// Extract parent unique ID from environment variables
	parentUniqueID := ""
	if envs != nil {
		parentUniqueID = envs["HARNESS_PARENT_UNIQUE_ID"]
	}
	cfg := tiCfg.New(t.URL, t.Token, t.AccountID, t.OrgID, t.ProjectID, t.PipelineID, t.BuildID, t.StageID, t.Repo,
		t.Sha, t.CommitLink, t.SourceBranch, t.TargetBranch, t.CommitBranch, pipeline.GetSharedVolPath(), parentUniqueID, false, mtlsConfig.ClientCert, mtlsConfig.ClientCertKey)
	return cfg
}

// initializeLELogStreaming sets up log streaming for lite-engine logs using the provided LELogKey.
// This captures all stdout logs from the lite-engine application and streams them to the log service.
func initializeLELogStreaming(setupReq *api.SetupRequest, state *pipeline.State) error {
	// Only initialize if LELogKey is provided
	if setupReq.LELogKey == "" {
		return nil
	}

	// Get or create the log stream client
	logClient := state.GetLogStreamClient()

	// Create a live log writer for streaming lite-engine logs
	ctx := context.Background()
	logWriter := livelog.New(
		ctx,
		logClient,
		setupReq.LELogKey,
		"lite-engine",
		[]logstream.Nudge{},
		false, // don't print to stdout (would cause infinite loop)
		setupReq.LogConfig.TrimNewLineSuffix,
		false,
		false,
	)

	// Open the log stream
	if err := logWriter.Open(); err != nil {
		return fmt.Errorf("failed to open lite-engine log stream: %w", err)
	}

	// Store the writer in state for later cleanup
	state.SetLELogWriter(logWriter, setupReq.LELogKey)

	// Add a logrus hook to redirect logs to the stream writer
	// logrus.AddHook(logger.NewStreamHook(logWriter))

	logger.L.
		WithField("le_log_key", setupReq.LELogKey).
		Infoln("api: successfully initialized lite-engine log streaming")

	return nil
}

// initializeOSStatsStreaming sets up live log streaming for OS stats using the provided MemoryMetricsLogKey.
// This collects OS stats once per second and streams them to the log service (similar to engine:main).
func initializeOSStatsStreaming(setupReq *api.SetupRequest, state *pipeline.State) error {
	// MemoryMetricsLogKey is the log key to stream this under.
	if setupReq.MemoryMetricsLogKey == "" {
		return nil
	}

	// Get or create the log stream client
	logClient := state.GetLogStreamClient()

	// Create a live log writer for streaming OS stats
	ctx := context.Background()
	logWriter := livelog.New(
		ctx,
		logClient,
		setupReq.MemoryMetricsLogKey,
		"os-stats",
		[]logstream.Nudge{},
		false, // don't print to stdout
		setupReq.LogConfig.TrimNewLineSuffix,
		false, // don't skip opening stream
		false, // don't skip closing stream
	)

	// Open the log stream
	if err := logWriter.Open(); err != nil {
		return fmt.Errorf("failed to open os stats log stream: %w", err)
	}

	// Start the OS stats collection goroutine that writes to the livelog writer
	cancel, getSummaryData := osstats.StartOSStatsStreaming(ctx, logWriter, logger.L)

	// Store the writer, cancel, and getSummaryData in state for later cleanup (keyed by metrics key)
	state.SetOSStatsEntry(setupReq.MemoryMetricsLogKey, &pipeline.OSStatsEntry{
		Writer:         logWriter,
		Cancel:         cancel,
		GetSummaryData: getSummaryData,
	})

	logger.L.WithField("memory_metrics_log_key", setupReq.MemoryMetricsLogKey).
		Infoln("api: initialized os stats live streaming")

	return nil
}

func setHarnessEnvs(environment map[string]string) {
	// HARNESS_TMP_PATH / STAGE_ID / BUILD_ID are required so Go build-cache
	// savings can resolve go-cache-report.json written by GOCACHEPROG under
	// /tmp/harness/<execution>/ on Cloud VM. Without these, the LE process
	// never sees the step's tmp path and silently skips Go savings upload.
	harnessEnvs := []string{
		"HARNESS_EXECUTION_ID",
		"HARNESS_DELEGATE_TASK_ID",
		"HARNESS_TMP_PATH",
		"HARNESS_STAGE_ID",
		"HARNESS_BUILD_ID",
	}
	for _, v := range harnessEnvs {
		if val, ok := environment[v]; ok && val != "" {
			os.Setenv(v, val)
		}
	}
}

// initializeDualLogHook adds a logrus hook that emits each lite-engine internal log entry
// as flat JSON to stdout for OTel collection, when dual logging is enabled.
func initializeDualLogHook(setupReq *api.SetupRequest) {
	ti := &setupReq.TIConfig
	taskID := ""
	if setupReq.Envs != nil {
		taskID = setupReq.Envs["HARNESS_DELEGATE_TASK_ID"]
	}

	planExecID := os.Getenv("HARNESS_EXECUTION_ID")

	meta := duallog.NewMetaConfig(
		ti.AccountID, ti.OrgID, ti.ProjectID, ti.PipelineID,
		ti.BuildID, planExecID, ti.StageID, "lite-engine", taskID,
	)
	logrus.AddHook(logger.NewDualLogHook(meta, "EXECUTION_LOGS"))

	logger.L.WithFields(logrus.Fields{
		"accountId": ti.AccountID, "pipelineId": ti.PipelineID,
		"stageId": ti.StageID, "taskId": taskID,
	}).Infoln("api: initialized dual log hook for lite-engine internal logs")
}

// clockSyncCommandTimeout bounds every individual clock-sync command. This code also runs
// unmodified on self-hosted customer infrastructure, where the machine is often long-lived
// and shared rather than a disposable Cloud VM, and where outbound NTP (UDP/123) or the
// local time daemon may be firewalled, paused, or simply slow. Without a bound, a stuck
// command here would hang every stage setup on that host indefinitely; best-effort clock
// repair must never become a reliability hazard.
const clockSyncCommandTimeout = 10 * time.Second

// clockSyncWaitDelay bounds how long CombinedOutput waits for a clock-sync command's output
// pipes to close after the process exits or its context is canceled. sudo forks the real
// command rather than exec'ing in place, so canceling sudo itself can orphan a grandchild that
// keeps the pipe open and hangs Wait() well past clockSyncCommandTimeout; WaitDelay bounds that
// wait regardless (see https://pkg.go.dev/os/exec#Cmd.WaitDelay).
const clockSyncWaitDelay = 2 * time.Second

const (
	// clockSyncDisableEnvVar lets self-hosted operators with a healthy clock or an internal
	// time source opt out of the per-stage network time-sync call entirely.
	clockSyncDisableEnvVar = "HARNESS_DISABLE_CLOCK_SYNC"
	// defaultClockSyncNTPHost is Apple's public time service, used for darwin clock sync.
	defaultClockSyncNTPHost = "time.apple.com"
)

// syncSystemClock forces an immediate step of the system clock if there is significant
// drift. This fixes clock skew on ARM64 Linux VMs after GCP hibernate resume, where the
// arch_sys_counter clock source doesn't auto-adjust (unlike x86's kvm-clock), and on
// ARM64 macOS (Apple Silicon) runners, where drift has been observed to break short-lived
// JWTs (e.g. GCS/OIDC auth) when background network time sync lags behind.
func syncSystemClock(envs map[string]string) {
	if disabled, err := strconv.ParseBool(envs[clockSyncDisableEnvVar]); err == nil && disabled {
		logrus.Infoln("setup: clock sync disabled via " + clockSyncDisableEnvVar)
		return
	}
	switch runtime.GOOS {
	case "linux":
		syncSystemClockLinux()
	case "darwin":
		syncSystemClockDarwin(os.Geteuid())
	}
}

// syncSystemClockLinux forces chrony to step the clock. Without this, chrony may mark the
// NTP source as "too variable" and refuse to step after a hibernate resume, leaving the
// clock minutes behind.
func syncSystemClockLinux() {
	if _, err := exec.LookPath("chronyc"); err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), clockSyncCommandTimeout)
	defer cancel()

	// Restart chrony to reset source state (clears the "too variable" flag from post-resume measurements)
	if out, err := exec.CommandContext(ctx, "systemctl", "restart", "chrony").CombinedOutput(); err != nil {
		logrus.WithError(err).WithField("output", string(out)).Warnln("setup: failed to restart chrony")
		return
	}

	// Force an immediate clock step
	if out, err := exec.CommandContext(ctx, "chronyc", "-a", "makestep").CombinedOutput(); err != nil {
		logrus.WithError(err).WithField("output", string(out)).Warnln("setup: failed to force chrony clock step")
		return
	}

	logrus.Infoln("setup: forced chrony clock sync on ARM64")
}

// sntpBinary is the literal path lite-engine execs for darwin clock sync. It is a package-level
// var, rather than inlined, purely so tests can point it at a fake binary; production always
// execs this literal path. Never resolve it via exec.LookPath/PATH: darwinClockSyncCommand runs
// it as root (directly, or via sudo), and a PATH-resolved path would let whatever sits earlier
// on PATH run with root privileges instead.
var sntpBinary = "/usr/bin/sntp"

// syncSystemClockDarwin forces sntp to step the clock against defaultClockSyncNTPHost. sntp is
// built into macOS, but setting the system clock needs root; euid is passed in so tests can
// exercise the sudo-wrapping decision without being root themselves. The sntp-level "-t" wait
// bound and the exec-level context timeout are defense in depth: either DNS resolution or the
// NTP round trip itself can be what hangs on a locked-down self-hosted network.
func syncSystemClockDarwin(euid int) {
	if _, err := os.Stat(sntpBinary); err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), clockSyncCommandTimeout)
	defer cancel()

	cmd := darwinClockSyncCommand(ctx, euid, sntpBinary, "-t", "5", "-sS", defaultClockSyncNTPHost)
	if out, err := cmd.CombinedOutput(); err != nil {
		logrus.WithError(err).WithField("output", string(out)).Warnln("setup: failed to force sntp clock step")
		return
	}

	logrus.Infoln("setup: forced sntp clock sync on darwin ARM64")
}

// darwinEnvPath runs path as an argument to env rather than as the exec'd binary itself, so the
// executable position passed to exec.CommandContext is always this literal, matching the
// existing darwinPrivilegedCommand pattern in pc/daemon_darwin.go.
const darwinEnvPath = "/usr/bin/env"

// darwinClockSyncCommand runs path directly when already root, otherwise wraps it in a
// non-interactive sudo ("-n") so setup never blocks on a password prompt it cannot answer -
// self-hosted hosts cannot be assumed to have passwordless sudo configured for this command,
// so failing fast and falling through to the caller's warn-and-continue is the safe outcome.
func darwinClockSyncCommand(ctx context.Context, euid int, path string, args ...string) *exec.Cmd {
	cmdArgs := append([]string{path}, args...)
	var cmd *exec.Cmd
	if euid == 0 {
		cmd = exec.CommandContext(ctx, darwinEnvPath, cmdArgs...)
	} else {
		sudoArgs := append([]string{"-n", darwinEnvPath}, cmdArgs...)
		cmd = exec.CommandContext(ctx, "/usr/bin/sudo", sudoArgs...)
	}

	// Run in its own process group and bound the output-pipe wait, so a sudo-forked grandchild
	// can't outlive this command's cancellation and hang CombinedOutput indefinitely.
	cmd.WaitDelay = clockSyncWaitDelay
	cmd.SysProcAttr = newClockSyncProcAttr()
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return killClockSyncGroup(cmd.Process.Pid)
	}

	return cmd
}
