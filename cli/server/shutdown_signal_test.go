//go:build !windows

package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
	helperBindEnv     = "LE_SHUTDOWN_SIGNAL_BIND"
	helperReadyLine   = "ready"
)

func TestShutdownSignals_CoverTheSignalsServiceManagersSend(t *testing.T) {
	assert.Contains(t, shutdownSignals, os.Interrupt)
	assert.Contains(t, shutdownSignals, os.Signal(syscall.SIGTERM), "SIGTERM is what systemd and kill send to stop a process")
}

// TestShutdownSignalHelperProcess is not a test: it is the real `server`
// command, run as a subprocess so the tests below can observe what a service
// manager observes: the telemetry it delivers and the exit status it returns.
// It exits the way the CLI does (non-zero when the command returns an error).
func TestShutdownSignalHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("helper process only")
	}
	bind := os.Getenv(helperBindEnv)
	for k, v := range map[string]string{"SKIP_PREPARE_SERVER": "true", "SERVER_INSECURE": "true", "HTTPS_BIND": bind} {
		os.Setenv(k, v) //nolint:errcheck,usetesting // this is a throwaway subprocess
	}
	if err := telemetry.Default().Start(telemetry.Config{Enabled: true, Endpoint: os.Getenv(helperEndpointEnv)}); err != nil {
		fmt.Println("start failed:", err)
		os.Exit(2)
	}
	logrus.Warn("pending record that only a flush can deliver")
	go announceWhenListening(bind)

	if err := (&serverCommand{}).run(nil); err != nil {
		fmt.Fprintln(os.Stderr, "lite-engine: error:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// announceWhenListening prints the ready line once the server accepts
// connections. By then the shutdown signals are registered, so a signal sent
// after the line is read can never hit the default handler.
func announceWhenListening(addr string) {
	for {
		if conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", addr); err == nil { //nolint:gosec // loopback address chosen by this test
			conn.Close()
			fmt.Println(helperReadyLine)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().String()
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
			cmd.Env = append(os.Environ(), helperEnv+"=1", helperEndpointEnv+"="+srv.URL, helperBindEnv+"="+freeLoopbackAddr(t))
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
				require.NoError(t, err, "a process stopped by %s must exit with status 0, as service managers expect", sig)
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("helper process did not exit after the signal")
			}

			assert.Equal(t, int64(1), logBatches.Load(), "%s must flush the pending log batch", sig)
		})
	}
}
