// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

//nolint:goconst,gosec,noctx // test fixtures repeat literals and use raw sockets on purpose
package sidecar

import (
	"errors"
	"testing"
	"time"
)

// setEnv sets every variable the sidecar reads, so a test starts from a known
// environment whatever the host has set.
func setEnv(t *testing.T, overrides map[string]string) {
	t.Helper()
	for _, name := range []string{
		envProxyAuth, envProxyAuthFD, envProxyHost, envProxyPort, envListenAddr, envListenPort, envIdleTimeout,
	} {
		t.Setenv(name, overrides[name])
	}
}

func TestConfigFromEnvRefusals(t *testing.T) {
	good := map[string]string{envProxyAuth: "user:value", envProxyHost: "172.16.0.11"}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for key, val := range good {
			m[key] = val
		}
		m[k] = v
		return m
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		want error
	}{
		"no credential": {map[string]string{envProxyHost: "h"}, ErrCredentialIncomplete},
		"incomplete":    {with(envProxyAuth, "no-colon"), ErrCredentialIncomplete},
		"descriptor not a number": {
			map[string]string{envProxyAuthFD: "abc", envProxyHost: "h"}, errProxyAuthFDInvalid,
		},
		"descriptor is stdout": {
			map[string]string{envProxyAuthFD: "1", envProxyHost: "h"}, errProxyAuthFDInvalid,
		},
		"descriptor is negative": {
			map[string]string{envProxyAuthFD: "-1", envProxyHost: "h"}, errProxyAuthFDInvalid,
		},
		"no host":             {with(envProxyHost, ""), errProxyHostRequired},
		"bad proxy port":      {with(envProxyPort, "70000"), errProxyPortInvalid},
		"non-numeric port":    {with(envProxyPort, "abc"), errProxyPortInvalid},
		"bad listen port":     {with(envListenPort, "0x10"), errListenPortInvalid},
		"out-of-range listen": {with(envListenPort, "99999"), errListenPortInvalid},
		"bad idle":            {with(envIdleTimeout, "soon"), errIdleTimeoutInvalid},
		"zero idle":           {with(envIdleTimeout, "0s"), errIdleTimeoutInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			setEnv(t, tc.env)
			if _, err := ConfigFromEnv(); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestNewRefusesIncompleteCredentialAndMissingHost(t *testing.T) {
	if _, err := New(&Config{ProxyHost: "127.0.0.1", Credential: "user:"}); !errors.Is(err, ErrCredentialIncomplete) {
		t.Fatalf("error = %v", err)
	}
	if _, err := New(&Config{Credential: "user:value"}); !errors.Is(err, errProxyHostRequired) {
		t.Fatalf("error = %v", err)
	}
}

func TestNewRefusesInvalidPortAndNegativeTimeouts(t *testing.T) {
	base := Config{ProxyHost: "127.0.0.1", Credential: "user:value"}
	for name, mutate := range map[string]func(*Config){
		"port":       func(c *Config) { c.ProxyPort = 70000 },
		"idle":       func(c *Config) { c.IdleTimeout = -time.Second },
		"dial":       func(c *Config) { c.DialTimeout = -time.Second },
		"first read": func(c *Config) { c.FirstRead = -time.Second },
		"header":     func(c *Config) { c.HeaderTimeout = -time.Second },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base
			mutate(&cfg)
			if _, err := New(&cfg); err == nil {
				t.Fatal("New accepted an invalid config")
			}
		})
	}
}
