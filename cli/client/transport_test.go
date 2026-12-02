// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package client

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewTransport_ConfiguresHTTP2KeepalivePings(t *testing.T) {
	tr := newTransport(&tls.Config{MinVersion: tls.VersionTLS13})

	require.NotNil(t, tr.HTTP2, "HTTP/2 must be configured on the transport")
	assert.Equal(t, http2ReadIdleTimeout, tr.HTTP2.SendPingTimeout, "idle connections are probed after this long")
	assert.Equal(t, http2PingTimeout, tr.HTTP2.PingTimeout, "an unanswered ping closes the connection after this long")
	assert.True(t, tr.ForceAttemptHTTP2)
}

// The keepalive configuration must not cost us HTTP/2 itself.
func TestNewTransport_StillSpeaksHTTP2(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr := newTransport(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13})
	defer tr.CloseIdleConnections()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := (&http.Client{Transport: tr}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, 2, resp.ProtoMajor)
}
