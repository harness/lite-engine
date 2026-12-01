// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

package sidecar

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"strings"
)

// maxCredentialBytes bounds what is read from the descriptor. A credential is a
// few dozen bytes; a launcher that hands over something large has a bug, and the
// sidecar should not buffer it.
const maxCredentialBytes = 4096

// ErrCredentialIncomplete means the credential is missing, has no colon, or has
// an empty username or password. The message never includes the credential.
var ErrCredentialIncomplete = errors.New("proxy credential missing or incomplete")

var errCredentialTooLarge = errors.New("proxy credential is too large")

// validateCredential checks a "user:password" credential. The first colon
// separates the username from the password.
func validateCredential(raw string) error {
	user, password, ok := strings.Cut(raw, ":")
	if !ok || user == "" || password == "" {
		return ErrCredentialIncomplete
	}
	return nil
}

// readCredentialFD reads the credential once from an inherited descriptor,
// ignoring surrounding whitespace, and closes the descriptor. The launcher
// writes the credential into a pipe and closes its end before it starts this
// process, so the read returns at once. If the other end were still open, the
// read would wait for it, so only a pipe the launcher has finished with belongs
// here. An error never includes the credential.
func readCredentialFD(fd int) (string, error) {
	f := os.NewFile(uintptr(fd), "proxy-auth")
	if f == nil {
		return "", errProxyAuthFDInvalid
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxCredentialBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxCredentialBytes {
		return "", errCredentialTooLarge
	}
	raw := string(bytes.TrimSpace(b))
	if err := validateCredential(raw); err != nil {
		return "", err
	}
	return raw, nil
}

// basicAuth returns the Proxy-Authorization value for a validated credential.
func basicAuth(credential string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(credential))
}
