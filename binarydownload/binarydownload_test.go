// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package binarydownload

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// proxyRecorder is the test proxy: it answers plain GETs with binary content
// and records CONNECT targets before closing the tunnel, so tests can assert a
// request was routed through the proxy without needing a real upstream.
type proxyRecorder struct {
	mu          sync.Mutex
	gets        int
	connectHost string
}

func (p *proxyRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Method == http.MethodConnect {
		p.connectHost = r.Host
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
		return
	}
	p.gets++
	_, _ = w.Write([]byte("binary-content"))
}

func (p *proxyRecorder) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gets = 0
	p.connectHost = ""
}

func (p *proxyRecorder) state() (gets int, connectHost string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gets, p.connectHost
}

var testProxy = &proxyRecorder{}

// TestMain points HTTP(S)_PROXY at the test proxy before any test runs.
// http.ProxyFromEnvironment caches the environment on its first call in the
// process, so setting it later (e.g. via t.Setenv) would have no effect.
// Tests that hit loopback httptest servers are unaffected: Go's proxy
// resolution bypasses the proxy for loopback and localhost targets.
func TestMain(m *testing.M) {
	srv := httptest.NewServer(testProxy)
	// Clear ambient proxy settings so the result does not depend on the host
	// environment: a NO_PROXY match would bypass the test proxy and hang until
	// the dial timeout, and a lowercase http_proxy would override the proxy.
	for _, name := range []string{"NO_PROXY", "no_proxy", "http_proxy", "https_proxy"} {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintf(os.Stderr, "unset %s: %v\n", name, err)
			os.Exit(1)
		}
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
		if err := os.Setenv(name, srv.URL); err != nil {
			fmt.Fprintf(os.Stderr, "set %s: %v\n", name, err)
			os.Exit(1)
		}
	}
	code := m.Run()
	srv.Close()
	os.Exit(code)
}

// TestDownloadUncompressed downloads a plain binary from a local test server
// and asserts it is present, has correct content, and is executable.
func TestDownloadUncompressed(t *testing.T) {
	want := []byte("binary-content")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(want)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "ServiceNow")

	got, err := download(context.Background(), []string{srv.URL + "/ServiceNow"}, dest, false)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if got != dest {
		t.Fatalf("expected path %s, got %s", dest, got)
	}
	data, err := os.ReadFile(got)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(data, want) {
		t.Fatalf("content mismatch: got %q want %q", data, want)
	}
	assertExecutable(t, got)
}

// TestDownloadCompressed downloads a zstd-compressed binary from a local test server,
// asserts it is decompressed, executable, and the intermediate .zst file is removed.
func TestDownloadCompressed(t *testing.T) {
	want := []byte("binary-content")
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatalf("zstd writer: %v", err)
	}
	if _, err := enc.Write(want); err != nil {
		t.Fatalf("zstd write: %v", err)
	}
	enc.Close()
	compressedBytes := buf.Bytes()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(compressedBytes)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "ServiceNow")

	got, err := download(context.Background(), []string{srv.URL + "/ServiceNow.zst"}, dest, true)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if got != dest {
		t.Fatalf("expected path %s, got %s", dest, got)
	}
	if strings.HasSuffix(got, ".zst") {
		t.Fatalf("expected decompressed path, got %s", got)
	}
	if _, err := os.Stat(dest + ".zst"); !os.IsNotExist(err) {
		t.Fatalf("expected .zst file to be removed, stat err: %v", err)
	}
	data, err := os.ReadFile(got)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(data, want) {
		t.Fatalf("decompressed content mismatch: got %q want %q", data, want)
	}
	assertExecutable(t, got)
}

// TestDownloadCacheHit returns the existing path without re-downloading.
func TestDownloadCacheHit(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "cached")
	if err := os.WriteFile(dest, []byte("existing"), dirPerm); err != nil {
		t.Fatalf("seed cache failed: %v", err)
	}

	// Bogus URL: a cache hit must not attempt a download.
	got, err := download(context.Background(), []string{"http://invalid.invalid/nope"}, dest, false)
	if err != nil {
		t.Fatalf("cache hit should not error: %v", err)
	}
	if got != dest {
		t.Fatalf("expected %s, got %s", dest, got)
	}
}

// TestDownloadCacheMissThenHit asserts the first call downloads (miss) and the
// second returns the cached path without a second request (hit).
func TestDownloadCacheMissThenHit(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte("binary-content"))
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "ServiceNow")
	ctx := context.Background()

	// First call: cache miss -> one download.
	if _, err := download(ctx, []string{srv.URL}, dest, false); err != nil {
		t.Fatalf("first download failed: %v", err)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("cache miss should trigger 1 request, got %d", got)
	}

	// Second call: cache hit -> no additional download.
	if _, err := download(ctx, []string{srv.URL}, dest, false); err != nil {
		t.Fatalf("second download failed: %v", err)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("cache hit should trigger no new request, total requests=%d", got)
	}
}

// TestDownloadInfersZstFromURL asserts a ".zst" URL is decompressed even when the
// compressed flag is false, and the intermediate ".zst" file is removed.
func TestDownloadInfersZstFromURL(t *testing.T) {
	want := []byte("decompressed-binary-content")
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatalf("zstd writer: %v", err)
	}
	if _, err := enc.Write(want); err != nil {
		t.Fatalf("zstd write: %v", err)
	}
	enc.Close()
	compressed := buf.Bytes()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(compressed)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "plugin")
	// compressed=false, but the URL ends in ".zst" so it must still decompress.
	got, err := download(context.Background(), []string{srv.URL + "/plugin-linux-amd64.zst"}, dest, false)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if got != dest {
		t.Fatalf("expected %s, got %s", dest, got)
	}
	if _, err := os.Stat(dest + ".zst"); !os.IsNotExist(err) {
		t.Fatalf("expected .zst file removed, stat err: %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(data, want) {
		t.Fatalf("decompressed content mismatch: got %q want %q", data, want)
	}
	assertExecutable(t, got)
}

// TestBuildURL asserts os/arch tokens are always substituted and the release token
// only when a version is supplied.
func TestBuildURL(t *testing.T) {
	osArch := runtime.GOOS + "-" + runtime.GOARCH
	cases := []struct {
		name     string
		template string
		release  string
		want     string
	}{
		{
			name:     "os/arch substituted without version",
			template: "https://host/plugin-{{ os }}-{{ arch }}.zst",
			release:  "",
			want:     "https://host/plugin-" + osArch + ".zst",
		},
		{
			name:     "release and os/arch substituted with version",
			template: "https://host/download/{{ release }}/plugin-{{ os }}-{{ arch }}.zst",
			release:  "v1.2.3",
			want:     "https://host/download/v1.2.3/plugin-" + osArch + ".zst",
		},
		{
			name:     "release token left untouched without version",
			template: "https://host/download/{{ release }}/plugin.zst",
			release:  "",
			want:     "https://host/download/{{ release }}/plugin.zst",
		},
		{
			name:     "literal url unchanged",
			template: "https://host/plugin.zst",
			release:  "",
			want:     "https://host/plugin.zst",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildURL(tc.template, tc.release); got != tc.want {
				t.Fatalf("buildURL(%q, %q) = %q, want %q", tc.template, tc.release, got, tc.want)
			}
		})
	}
}

// TestDownloadHonorsHTTPProxyEnv routes a download through the proxy named by
// HTTP_PROXY. The target is TEST-NET-1 (192.0.2.0/24), which is unreachable
// directly, so success proves the request went via the proxy.
func TestDownloadHonorsHTTPProxyEnv(t *testing.T) {
	testProxy.reset()

	dest := filepath.Join(t.TempDir(), "plugin")
	got, err := download(context.Background(), []string{"http://192.0.2.1/plugin"}, dest, false)
	if err != nil {
		t.Fatalf("download via proxy failed: %v", err)
	}
	if got != dest {
		t.Fatalf("expected path %s, got %s", dest, got)
	}
	if gets, _ := testProxy.state(); gets != 1 {
		t.Fatalf("expected 1 request at the proxy, got %d", gets)
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(data, []byte("binary-content")) {
		t.Fatalf("content mismatch: got %q", data)
	}
	assertExecutable(t, dest)
}

// TestDownloadHonorsHTTPSProxyEnv asserts an HTTPS download issues CONNECT to
// the proxy named by HTTPS_PROXY instead of dialing the unreachable target
// directly. The proxy closes the tunnel, so the download fails; the assertion
// is on the CONNECT request the proxy received.
func TestDownloadHonorsHTTPSProxyEnv(t *testing.T) {
	testProxy.reset()

	dest := filepath.Join(t.TempDir(), "plugin")
	_, err := download(context.Background(), []string{"https://192.0.2.1/plugin"}, dest, false)
	if err == nil {
		t.Fatal("expected download to fail when the proxy closes the CONNECT tunnel")
	}
	if _, host := testProxy.state(); host != "192.0.2.1:443" {
		t.Fatalf("expected CONNECT 192.0.2.1:443 at the proxy, got %q", host)
	}
}

func assertExecutable(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if info.Size() == 0 {
		t.Fatalf("downloaded file %s is empty", path)
	}
	if info.Mode().Perm()&0111 == 0 {
		t.Fatalf("file %s is not executable, mode=%v", path, info.Mode())
	}
}
