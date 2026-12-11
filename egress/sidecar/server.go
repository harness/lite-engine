// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

package sidecar

import (
	"context"
	"errors"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const acceptRetryDelay = 200 * time.Millisecond

// Server is the egress sidecar. It listens for redirected connections and
// speaks credentialed HTTP to the fleet proxy.
type Server struct {
	listenAddr    string
	proxyHost     string
	proxyPort     int
	credential    string
	idle          time.Duration
	dialTimeout   time.Duration
	firstRead     time.Duration
	headerTimeout time.Duration
	log           *log.Logger

	// originalDst reads the pre-redirect destination of a connection. Tests
	// replace it, because they have no iptables redirect.
	originalDst func(net.Conn) (ip string, port int, err error)
	// bridgeNets lists the networks of the local Docker bridges. Tests
	// replace it.
	bridgeNets func() ([]*net.IPNet, error)
	connID     atomic.Uint64

	mu sync.Mutex
	ln net.Listener
}

// New refuses a missing proxy host, an incomplete credential, or an invalid
// port or timeout. The error does not contain the credential.
func New(cfg *Config) (*Server, error) {
	c := *cfg
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &Server{
		listenAddr:    c.ListenAddr,
		proxyHost:     c.ProxyHost,
		proxyPort:     c.ProxyPort,
		credential:    c.Credential,
		idle:          c.IdleTimeout,
		dialTimeout:   c.DialTimeout,
		firstRead:     c.FirstRead,
		headerTimeout: c.HeaderTimeout,
		log:           c.Log,
		originalDst:   originalDst,
		bridgeNets:    localBridgeNets,
	}, nil
}

// ListenAndServe accepts redirected connections until Close.
func (s *Server) ListenAndServe() error {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", s.listenAddr)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve accepts on ln. An accept error is logged and retried. Closing the
// listener makes Serve return.
func (s *Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	s.logf("sidecar listening on %s -> %s:%d", ln.Addr(), s.proxyHost, s.proxyPort)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			s.logf("accept failed: %v", err)
			time.Sleep(acceptRetryDelay)
			continue
		}
		go s.serveConn(conn)
	}
}

func (s *Server) serveConn(conn net.Conn) {
	defer conn.Close()
	defer s.recoverPanic()
	ip, port, err := s.originalDst(conn)
	if err != nil {
		s.logf("original destination: %v", err)
		return
	}
	// A connection made straight to the listener, not through the redirect,
	// reports the listener as its original destination. Relaying it would
	// hand the customer's credential to anyone who can reach this port.
	if isLocalAddr(conn.LocalAddr(), ip, port) {
		s.logf("refused connection from %s that was not redirected", conn.RemoteAddr())
		return
	}
	s.handle(conn, ip, port)
}

func isLocalAddr(local net.Addr, ip string, port int) bool {
	la, ok := local.(*net.TCPAddr)
	return ok && la.Port == port && la.IP.Equal(net.ParseIP(ip))
}

// recoverPanic keeps a bug in the handling of one connection from taking the
// sidecar down for the whole VM. It must be deferred directly.
func (s *Server) recoverPanic() {
	if r := recover(); r != nil {
		s.logf("connection handler panic: %v", r)
	}
}

// Close stops the listener. In-flight connections are not canceled.
func (s *Server) Close() error {
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	if ln == nil {
		return nil
	}
	return ln.Close()
}

func (s *Server) logf(format string, args ...any) {
	s.log.Printf(format, args...)
}
