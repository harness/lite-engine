// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package server

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"syscall"
	"time"

	"github.com/harness/lite-engine/config"
	"github.com/harness/lite-engine/egress/redirect"
	"github.com/harness/lite-engine/engine"
	"github.com/harness/lite-engine/engine/docker"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/handler"
	"github.com/harness/lite-engine/internal/safego"
	"github.com/harness/lite-engine/logger"
	"github.com/harness/lite-engine/logstream/remote"
	"github.com/harness/lite-engine/pipeline/runtime"
	"github.com/harness/lite-engine/server"
	"github.com/harness/lite-engine/setup"
	"github.com/harness/lite-engine/ti/attachments"

	"github.com/alecthomas/kingpin/v2"
	"github.com/harness/godotenv/v3"
	"github.com/sirupsen/logrus"
)

// shutdownSignals are the signals that stop the server gracefully, which
// includes flushing telemetry on the way out. SIGTERM is what service managers
// and `kill` send; without it the process dies immediately and skips shutdown.
var shutdownSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

type serverCommand struct {
	envfile string
}

func (c *serverCommand) run(*kingpin.ParseContext) error {
	if c.envfile != "" {
		loadEnvErr := godotenv.Overload(c.envfile)
		if loadEnvErr != nil {
			logrus.
				WithError(loadEnvErr).
				Errorln("cannot load env file")
		}
	}
	// The environment file is loaded, so the redirect can exempt clients created
	// at init. With CI_EGRESS_SIDECAR unset this changes nothing.
	redirect.Arm()
	remote.MarkClient()
	attachments.MarkClient()

	// load the system configuration from the environment.
	loadedConfig, err := config.Load()
	if err != nil {
		logrus.WithError(err).
			Errorln("cannot load the service configuration")
		return err
	}

	// init the system logging.
	initLogging(&loadedConfig)

	engine, err := engine.NewEnv(docker.Opts{})
	if err != nil {
		logrus.WithError(err).
			Errorln("failed to initialize engine")
		return err
	}

	stepExecutor := runtime.NewStepExecutor(engine)

	// Workload Identity: serve the mint endpoint so the in-step hcli can obtain OIDC tokens. The main
	// server below enforces mTLS (client cert), which the in-step hcli cannot present, and the VM
	// firewall only opens 9079 - so the mint endpoint is served on a Unix socket that lite-engine
	// bind-mounts into each step container (no port, no mTLS, no DNS). Authorized by the opaque per-step
	// handle; only short-lived OIDC tokens cross it.
	startWorkloadIdentityMintServer()

	// create the http serverInstance.
	serverInstance := server.Server{
		Addr:     loadedConfig.Server.Bind,
		Handler:  handler.Handler(&loadedConfig, engine, stepExecutor),
		CAFile:   loadedConfig.Server.CACertFile, // CA certificate file
		CertFile: loadedConfig.Server.CertFile,   // Server certificate PEM file
		KeyFile:  loadedConfig.Server.KeyFile,    // Server key file
		Insecure: loadedConfig.Server.Insecure,   // Skip server certificate verification
	}

	// trap the os signal to gracefully shutdown the http server.
	ctx := context.Background()
	ctx, cancel := context.WithCancel(ctx)
	stopGoroutineDumpSignals := startGoroutineDumpSignalHandler(ctx, "")
	s := make(chan os.Signal, 1)
	signal.Notify(s, shutdownSignals...)
	defer func() {
		stopGoroutineDumpSignals()
		signal.Stop(s)
		cancel()
		shutdownTelemetry()
	}()
	safego.SafeGo("signal_handler", func() {
		select {
		case val := <-s:
			logrus.Infof("received OS Signal to exit server: %s", val)
			cancel()
		case <-ctx.Done():
			logrus.Infoln("received a done signal to exit server")
		}
	})

	logrus.Infof("server listening at port %s", loadedConfig.Server.Bind)
	// run the setup checks / installation
	if loadedConfig.Server.SkipPrepareServer {
		logrus.Infoln("skipping prepare server eg install docker / git")
	} else {
		setup.PrepareSystem()
	}
	// starts the http server.
	err = serverInstance.Start(ctx)
	if err == nil || errors.Is(err, context.Canceled) {
		logrus.Infoln("program gracefully terminated")
		return nil
	}

	if err != nil {
		logrus.Errorf("program terminated with error: %s", err)
	}

	return err
}

const (
	// wiMintSocketDirPerm is the permission for the WI mint socket directory.
	wiMintSocketDirPerm os.FileMode = 0o755
	// wiMintSocketFilePerm makes the socket world-accessible so any-uid step containers can connect via the
	// bind mount; the opaque per-step handle is the capability that authorizes minting.
	wiMintSocketFilePerm os.FileMode = 0o666
	// wiMintReadHeaderTimeout bounds request-header reads on the mint server (avoids the timeout-less
	// http.ListenAndServe/Serve gosec G114 finding).
	wiMintReadHeaderTimeout = 10 * time.Second
)

// startWorkloadIdentityMintServer serves the WI mint endpoint. On Linux/Mac it listens on a Unix socket
// in a host dir that lite-engine bind-mounts into each step container (see engine/docker/convert.go), so
// the in-step hcli reaches it without a network port. On Windows it falls back to a plain-HTTP TCP
// listener (named-pipe support is a follow-up; the VM firewall would also need the port opened).
func startWorkloadIdentityMintServer() {
	if goruntime.GOOS == "windows" {
		// Same source as the injected mint URL (runtime.mintURL) so the listener port and the URL port
		// can never drift.
		bind := runtime.MintBindAddress()
		safego.SafeGo("wi_mint_server", func() {
			logrus.Infof("workload-identity mint server (tcp) listening at %s", bind)
			srv := &http.Server{Addr: bind, Handler: handler.MintHandler(), ReadHeaderTimeout: wiMintReadHeaderTimeout}
			if err := srv.ListenAndServe(); err != nil {
				logrus.WithError(err).Errorln("workload-identity mint server stopped")
			}
		})
		return
	}

	socketPath := filepath.Join(spec.WISocketDir, spec.WISocketName)
	if err := os.MkdirAll(spec.WISocketDir, wiMintSocketDirPerm); err != nil {
		logrus.WithError(err).Errorln("workload-identity: failed to create mint socket dir")
		return
	}
	// Remove any stale socket from a previous lite-engine run before binding.
	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		logrus.WithError(err).Warnln("workload-identity: failed to remove stale mint socket")
	}
	lc := net.ListenConfig{}
	listener, err := lc.Listen(context.Background(), "unix", socketPath)
	if err != nil {
		logrus.WithError(err).Errorln("workload-identity: failed to listen on mint socket")
		return
	}
	// World-accessible so a step container (any uid) can connect via the bind mount; the opaque per-step
	// handle is the capability that authorizes minting.
	if err := os.Chmod(socketPath, wiMintSocketFilePerm); err != nil { //nolint:gosec
		logrus.WithError(err).Warnln("workload-identity: failed to chmod mint socket")
	}
	safego.SafeGo("wi_mint_server", func() {
		logrus.Infof("workload-identity mint server (unix) listening at %s", socketPath)
		srv := &http.Server{Handler: handler.MintHandler(), ReadHeaderTimeout: wiMintReadHeaderTimeout}
		if err := srv.Serve(listener); err != nil {
			logrus.WithError(err).Errorln("workload-identity mint server stopped")
		}
	})
}

// Register the server commands.
func Register(app *kingpin.Application) {
	c := new(serverCommand)

	cmd := app.Command("server", "start the server").
		Action(c.run)

	cmd.Flag("env-file", "environment file").
		Default(".env").
		StringVar(&c.envfile)
}

// Get stackdriver to display logs correctly https://github.com/sirupsen/logrus/issues/403
type OutputSplitter struct{}

func (splitter *OutputSplitter) Write(p []byte) (n int, err error) {
	if bytes.Contains(p, []byte("level=error")) {
		return os.Stderr.Write(p)
	}
	return os.Stdout.Write(p)
}

// helper function configures the global logger from the loaded configuration.
func initLogging(c *config.Config) {
	logrus.SetOutput(&OutputSplitter{})
	l := logrus.StandardLogger()
	logger.L = logrus.NewEntry(l)
	if c.Debug {
		l.SetLevel(logrus.DebugLevel)
	}
	if c.Trace {
		l.SetLevel(logrus.TraceLevel)
	}
}
