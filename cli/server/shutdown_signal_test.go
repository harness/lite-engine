//go:build !windows

package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/harness/lite-engine/telemetry"
)

const (
	helperEnv         = "LE_SHUTDOWN_SIGNAL_HELPER"
	helperEndpointEnv = "LE_SHUTDOWN_SIGNAL_ENDPOINT"
	helperReadyLine   = "ready"
)

func TestShutdownSignals_CoverTheSignalsServiceManagersSend(t *testing.T) {
	assert.Contains(t, shutdownSignals, os.Interrupt)
	assert.Contains(t, shutdownSignals, os.Signal(syscall.SIGTERM), "SIGTERM is what systemd and kill send to stop a process")
}

// TestShutdownSignalHelperProcess is not a test: it is the lite-engine
// stand-in the tests below run as a subprocess. It does what Run does around
// signals: register for shutdownSignals, and flush telemetry on the way out.
func TestShutdownSignalHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("helper process only")
	}
	logrus.SetOutput(io.Discard)
	s := make(chan os.Signal, 1)
	signal.Notify(s, shutdownSignals...)
	if err := telemetry.Default().Start(telemetry.Config{Enabled: true, Endpoint: os.Getenv(helperEndpointEnv)}); err != nil {
		fmt.Println("start failed:", err)
		os.Exit(2)
	}
	logrus.Warn("pending record that only a flush can deliver")
	fmt.Println(helperReadyLine)
	<-s
	shutdownTelemetry()
	os.Exit(0)
}

func TestShutdownSignals_FlushTelemetryBeforeTheProcessExits(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			var logBatches atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.URL.Path == "/v1/logs" {
					logBatches.Add(1)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestShutdownSignalHelperProcess$") //nolint:gosec // re-executes this test binary
			cmd.Env = append(os.Environ(), helperEnv+"=1", helperEndpointEnv+"="+srv.URL)
			stdout, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())

			ready := make(chan struct{})
			go func() {
				sc := bufio.NewScanner(stdout)
				for sc.Scan() {
					if sc.Text() == helperReadyLine {
						close(ready)
						return
					}
				}
			}()
			select {
			case <-ready:
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("helper process never became ready")
			}
			require.Zero(t, logBatches.Load(), "nothing is delivered before the signal: the batch interval is far away")

			require.NoError(t, cmd.Process.Signal(sig))
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			select {
			case err := <-exited:
				require.NoError(t, err, "a signaled process exits cleanly")
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("helper process did not exit after the signal")
			}

			assert.Equal(t, int64(1), logBatches.Load(), "%s must flush the pending log batch", sig)
		})
	}
}
