// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

// Package server provides an HTTPS server with support for TLS
// and graceful shutdown.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"time"

	"github.com/docker/go-connections/tlsconfig"
	"github.com/sirupsen/logrus"
)

// DefaultShutdownTimeout is how long a requested shutdown waits for requests
// already being served.
const DefaultShutdownTimeout = 30 * time.Second

// A Server defines parameters for running an HTTPS/TLS server.
type Server struct {
	Addr           string // TCP address to listen on
	Handler        http.Handler
	CAFile         string // CA certificate file
	CertFile       string // Server certificate PEM file
	KeyFile        string // Server key PEM file
	ClientCertFile string // Trusted client certificate PEM file for client authentication
	Insecure       bool   // run without TLS
	// ShutdownTimeout bounds how long a requested shutdown waits for requests
	// already being served; zero means DefaultShutdownTimeout.
	ShutdownTimeout time.Duration
}

// Start initializes a server to respond to HTTPS/TLS network requests.
func (s *Server) Start(ctx context.Context) error {
	var tlsConfig *tls.Config
	if s.Insecure {
		tlsConfig = nil
		logrus.Warnln("RUNNING IN INSECURE MODE")
		logrus.Warnln("RUNNING IN INSECURE MODE")
		logrus.Warnln("RUNNING IN INSECURE MODE")
	} else {
		tlsOptions := tlsconfig.Options{
			CAFile:             s.CAFile,
			CertFile:           s.CertFile,
			KeyFile:            s.KeyFile,
			ExclusiveRootPools: true,
		}
		tlsOptions.ClientAuth = tls.RequireAndVerifyClientCert
		var err error
		tlsConfig, err = tlsconfig.Server(tlsOptions)
		if err != nil {
			return err
		}
		tlsConfig.MinVersion = tls.VersionTLS13
	}

	srv := &http.Server{
		Addr:              s.Addr,
		Handler:           s.Handler,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 10 * time.Second, //nolint:mnd
	}

	listenErr := make(chan error, 1)
	go func() {
		if s.Insecure {
			listenErr <- srv.ListenAndServe()
		} else {
			listenErr <- srv.ListenAndServeTLS(s.CertFile, s.KeyFile)
		}
	}()

	select {
	case err := <-listenErr:
		// The listener stopped without being asked to (for example the address
		// is in use). Nothing else will ever end Start, so report it now.
		return err
	case <-ctx.Done():
		s.drain(srv)
		// net/http reports a requested shutdown as ErrServerClosed; stopping
		// when asked to is the success case, not a failure.
		if err := <-listenErr; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// drain stops srv gracefully. ctx is already canceled by the time shutdown is
// requested, so waiting for in-flight requests (a /setup in progress, say)
// needs a fresh, bounded context; once that runs out the rest are cut off.
func (s *Server) drain(srv *http.Server) {
	timeout := s.ShutdownTimeout
	if timeout <= 0 {
		timeout = DefaultShutdownTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logrus.WithError(err).Warnln("server: requests still in flight at shutdown timeout; closing them")
		srv.Close() //nolint:errcheck
	}
}
