// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().String()
}

func waitListening(t *testing.T, addr string) {
	t.Helper()
	require.Eventually(t, func() bool {
		c, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", addr)
		if err != nil {
			return false
		}
		c.Close()
		return true
	}, 5*time.Second, 5*time.Millisecond)
}

// A server that was asked to stop and did so is a success: http.ErrServerClosed
// is how net/http reports "stopped on request", not a failure.
func TestStart_StoppingOnRequestIsNotAnError(t *testing.T) {
	addr := freeAddr(t)
	s := &Server{Addr: addr, Insecure: true, Handler: http.NotFoundHandler()}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- s.Start(ctx) }()
	waitListening(t, addr)

	cancel()

	select {
	case err := <-result:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("server did not stop")
	}
}

// A bind failure must be reported at once, not after the caller gives up
// waiting: nothing will ever cancel the context of a server that never started.
func TestStart_ABindFailureIsReturnedPromptly(t *testing.T) {
	taken, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer taken.Close()
	s := &Server{Addr: taken.Addr().String(), Insecure: true, Handler: http.NotFoundHandler()}
	result := make(chan error, 1)

	go func() { result <- s.Start(context.Background()) }() // never canceled

	select {
	case err := <-result:
		assert.Error(t, err, "binding an address in use must not look like a clean stop")
	case <-time.After(5 * time.Second):
		t.Fatal("Start kept blocking after the listener failed")
	}
}

// Stopping must let a request that is already being served finish and deliver
// its response, instead of cutting the client off.
func TestStart_ShutdownLetsInFlightRequestsFinish(t *testing.T) {
	addr := freeAddr(t)
	inHandler, release := make(chan struct{}), make(chan struct{})
	s := &Server{Addr: addr, Insecure: true, ShutdownTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(inHandler)
			<-release
			_, _ = w.Write([]byte("setup done"))
		})}
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	go func() { started <- s.Start(ctx) }()
	waitListening(t, addr)

	type reply struct {
		body string
		err  error
	}
	got := make(chan reply, 1)
	go func() {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr, http.NoBody)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- reply{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		got <- reply{body: string(b), err: err}
	}()
	<-inHandler

	cancel() // the shutdown signal arrives while the request is being served
	select {
	case <-started:
		t.Fatal("Start returned while a request was still being served")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)

	r := <-got
	require.NoError(t, r.err, "the client must get its response")
	assert.Equal(t, "setup done", r.body)
	select {
	case err := <-started:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after the request finished")
	}
}

// Draining is bounded: a request that never finishes cannot hold shutdown up.
func TestStart_ShutdownDrainIsBounded(t *testing.T) {
	addr := freeAddr(t)
	inHandler, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	s := &Server{Addr: addr, Insecure: true, ShutdownTimeout: 200 * time.Millisecond,
		Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(inHandler)
			<-release
		})}
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	go func() { started <- s.Start(ctx) }()
	waitListening(t, addr)
	go func() {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr, http.NoBody)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-inHandler

	cancel()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("a stuck request held shutdown up beyond the drain timeout")
	}
}
