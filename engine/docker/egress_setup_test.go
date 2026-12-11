// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

//nolint:goconst,gosec,noctx // test fixtures repeat literals and use raw sockets on purpose
package docker

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/harness/lite-engine/egress/redirect"
	"github.com/harness/lite-engine/engine/spec"
)

// egressRecorder stands in for the real egress actions and records which of
// them configureEgress ran, in order.
type egressRecorder struct {
	calls     []string
	vmCapable bool
	failAt    string
	failErr   error
	proxy     redirect.Proxy
}

func (r *egressRecorder) step(name string) error {
	r.calls = append(r.calls, name)
	if r.failAt == name {
		return r.failErr
	}
	return nil
}

func (r *egressRecorder) steps() *egressSteps {
	return &egressSteps{
		applies: func(proxyURL string, privateConnectivity bool) bool {
			return r.vmCapable && !privateConnectivity && strings.TrimSpace(proxyURL) != ""
		},
		clearProxy: func(context.Context, string) error { return r.step("clear-private-proxy") },
		install: func(_ context.Context, p redirect.Proxy) error {
			r.proxy = p
			return r.step("install-redirect")
		},
		remove:     func(context.Context, string) error { return r.step("remove-redirect") },
		applyProxy: func(context.Context, *spec.EgressProxyConfig, string) error { return r.step("apply-docker-proxy") },
		daemonProxy: func(context.Context, *spec.PipelineConfig) {
			_ = r.step("set-daemon-proxy")
		},
	}
}

func egressConfig(goos string, private bool, policy *spec.EgressProxyConfig, envs map[string]string) *spec.PipelineConfig {
	return &spec.PipelineConfig{
		Platform:            spec.Platform{OS: goos},
		PrivateConnectivity: private,
		EgressProxy:         policy,
		Envs:                envs,
	}
}

func TestConfigureEgressPicksTheRightAction(t *testing.T) {
	policy := &spec.EgressProxyConfig{ProxyURL: "http://proxy.example:3128", Username: "acct|org", Password: "token", NoProxy: "localhost", SidecarEnabled: true}
	emptyPolicy := &spec.EgressProxyConfig{}
	legacyEnv := map[string]string{harnessHTTPSProxy: "http://legacy.example:3128"}

	tests := []struct {
		name      string
		vmCapable bool
		cfg       *spec.PipelineConfig
		want      []string
	}{
		{
			name: "private connectivity clears the proxy and removes a redirect left by an earlier stage",
			cfg:  egressConfig("linux", true, nil, nil), vmCapable: true,
			want: []string{"clear-private-proxy", "remove-redirect"},
		},
		{
			name: "private connectivity never installs the redirect, even with a proxy policy",
			cfg:  egressConfig("linux", true, policy, nil), vmCapable: true,
			want: []string{"clear-private-proxy", "remove-redirect"},
		},
		{
			name: "VM capable, stage asks, Linux, proxy policy: install the redirect",
			cfg:  egressConfig("linux", false, policy, nil), vmCapable: true,
			want: []string{"install-redirect"},
		},
		{
			name: "VM not capable: clean up, then the explicit Docker proxy",
			cfg:  egressConfig("linux", false, policy, nil),
			want: []string{"remove-redirect", "apply-docker-proxy"},
		},
		{
			name: "VM capable but not Linux: clean up, then the explicit Docker proxy",
			cfg:  egressConfig("windows", false, policy, nil), vmCapable: true,
			want: []string{"remove-redirect", "apply-docker-proxy"},
		},
		{
			name: "policy without a proxy URL falls through to cleanup",
			cfg:  egressConfig("linux", false, emptyPolicy, nil), vmCapable: true,
			want: []string{"remove-redirect"},
		},
		{
			name: "no policy, legacy proxy variable: set the daemon proxy, then clean up",
			cfg:  egressConfig("linux", false, nil, legacyEnv),
			want: []string{"set-daemon-proxy", "remove-redirect"},
		},
		{
			name: "no policy, no proxy: only clean up a redirect left behind",
			cfg:  egressConfig("linux", false, nil, nil), vmCapable: true,
			want: []string{"remove-redirect"},
		},
		{
			name: "macOS with no proxy still goes through cleanup, which does nothing there",
			cfg:  egressConfig("darwin", false, nil, nil),
			want: []string{"remove-redirect"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &egressRecorder{vmCapable: tt.vmCapable}
			d := &Docker{egress: rec.steps()}
			if err := d.configureEgress(context.Background(), tt.cfg); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(rec.calls, tt.want) {
				t.Fatalf("ran %v, want %v", rec.calls, tt.want)
			}
		})
	}
}

func TestConfigureEgressHandsThePolicyToTheRedirect(t *testing.T) {
	rec := &egressRecorder{vmCapable: true}
	d := &Docker{egress: rec.steps()}
	policy := &spec.EgressProxyConfig{ProxyURL: "http://proxy.example:3128", Username: "acct|org", Password: "token", NoProxy: "localhost,10.0.0.0/8", SidecarEnabled: true}
	if err := d.configureEgress(context.Background(), egressConfig("linux", false, policy, nil)); err != nil {
		t.Fatal(err)
	}
	want := redirect.Proxy{URL: policy.ProxyURL, Username: policy.Username, Password: policy.Password, NoProxy: policy.NoProxy}
	if rec.proxy != want {
		t.Fatalf("redirect got %+v, want %+v", rec.proxy, want)
	}
}

// A stage that does not ask for the sidecar gets the explicit proxy even when
// the VM can run the redirect. A redirect an earlier stage left on the VM holds
// that stage's credential, so it is removed first.
func TestConfigureEgressUsesTheProxyWhenTheStageDoesNotAskForTheSidecar(t *testing.T) {
	rec := &egressRecorder{vmCapable: true}
	d := &Docker{egress: rec.steps()}
	policy := &spec.EgressProxyConfig{ProxyURL: "http://proxy.example:3128", Username: "acct|org", Password: "token"}
	if err := d.configureEgress(context.Background(), egressConfig("linux", false, policy, nil)); err != nil {
		t.Fatal(err)
	}
	want := []string{"remove-redirect", "apply-docker-proxy"}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Fatalf("ran %v, want %v", rec.calls, want)
	}
}

// A stage that asks for the sidecar on a VM that cannot run it falls back to the
// proxy. That must be visible in the log, or the account flag looks on and does
// nothing. A stage that did not ask must not warn.
func TestConfigureEgressWarnsWhenTheSidecarWasAskedForButTheVMCannotRunIt(t *testing.T) {
	hook := logtest.NewGlobal()
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })

	tests := []struct {
		name     string
		asked    bool
		goos     string
		wantWarn bool
	}{
		{"asked, Linux, VM cannot run it", true, "linux", true},
		{"not asked, Linux", false, "linux", false},
		{"asked, Windows: the redirect is Linux only", true, "windows", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hook.Reset()
			rec := &egressRecorder{}
			d := &Docker{egress: rec.steps()}
			policy := &spec.EgressProxyConfig{ProxyURL: "http://proxy.example:3128", SidecarEnabled: tt.asked}
			if err := d.configureEgress(context.Background(), egressConfig(tt.goos, false, policy, nil)); err != nil {
				t.Fatal(err)
			}
			warned := false
			for _, e := range hook.AllEntries() {
				if e.Level == logrus.WarnLevel && strings.Contains(e.Message, "egress sidecar") {
					warned = true
				}
			}
			if warned != tt.wantWarn {
				t.Fatalf("warned = %v, want %v", warned, tt.wantWarn)
			}
		})
	}
}

func TestConfigureEgressWrapsAndStopsOnAFailedAction(t *testing.T) {
	policy := &spec.EgressProxyConfig{ProxyURL: "http://proxy.example:3128", SidecarEnabled: true}
	boom := errors.New("boom")
	tests := []struct {
		name      string
		vmCapable bool
		cfg       *spec.PipelineConfig
		failAt    string
		wantText  string
		wantCalls []string
	}{
		{
			name: "install", vmCapable: true, cfg: egressConfig("linux", false, policy, nil),
			failAt: "install-redirect", wantText: "failed to install egress sidecar",
			wantCalls: []string{"install-redirect"},
		},
		{
			name: "docker proxy", cfg: egressConfig("linux", false, policy, nil),
			failAt: "apply-docker-proxy", wantText: "failed to configure docker proxy for egress",
			wantCalls: []string{"remove-redirect", "apply-docker-proxy"},
		},
		{
			name: "removing a left-behind redirect before the docker proxy", cfg: egressConfig("linux", false, policy, nil),
			failAt: "remove-redirect", wantText: boom.Error(),
			wantCalls: []string{"remove-redirect"},
		},
		{
			name: "clearing the private proxy", cfg: egressConfig("linux", true, nil, nil),
			failAt: "clear-private-proxy", wantText: "failed to clear inherited proxy before private connectivity setup",
			wantCalls: []string{"clear-private-proxy"},
		},
		{
			name: "removing a left-behind redirect", cfg: egressConfig("linux", false, nil, nil),
			failAt: "remove-redirect", wantText: boom.Error(),
			wantCalls: []string{"remove-redirect"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &egressRecorder{vmCapable: tt.vmCapable, failAt: tt.failAt, failErr: boom}
			d := &Docker{egress: rec.steps()}
			err := d.configureEgress(context.Background(), tt.cfg)
			if !errors.Is(err, boom) || !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("err = %v, want it to wrap %q and %q", err, boom, tt.wantText)
			}
			if !reflect.DeepEqual(rec.calls, tt.wantCalls) {
				t.Fatalf("ran %v, want %v", rec.calls, tt.wantCalls)
			}
		})
	}
}

// Without the test seam, Setup uses the real actions. On a host that is not
// Linux, or with CI_EGRESS_SIDECAR unset, that must change nothing and not fail.
func TestConfigureEgressWithTheRealActionsDoesNothingWithoutAProxy(t *testing.T) {
	t.Setenv("CI_EGRESS_SIDECAR", "")
	d := &Docker{}
	if err := d.configureEgress(context.Background(), egressConfig("darwin", false, nil, nil)); err != nil {
		t.Fatal(err)
	}
}
