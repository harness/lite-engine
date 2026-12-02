// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout to https://x?sig=SECRET" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return false }

func TestErrorCategory(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want errCategory
	}{
		{"nil", nil, errCategoryNone},
		{"deadline", context.DeadlineExceeded, errCategoryTimeout},
		{"wrapped deadline", fmt.Errorf("upload: %w", context.DeadlineExceeded), errCategoryTimeout},
		{"canceled", context.Canceled, errCategoryCanceled},
		{"net timeout", timeoutErr{}, errCategoryTimeout},
		{"dns", &net.DNSError{Err: "no such host", Name: "host"}, errCategoryDNS},
		{"refused", fmt.Errorf("dial: %w", syscall.ECONNREFUSED), errCategoryConnectionRefused},
		{"reset", fmt.Errorf("read: %w", syscall.ECONNRESET), errCategoryConnectionReset},
		{"eof", io.ErrUnexpectedEOF, errCategoryEOF},
		{"not found", fmt.Errorf("open: %w", os.ErrNotExist), errCategoryNotFound},
		{"permission", fmt.Errorf("open: %w", os.ErrPermission), errCategoryPermissionDenied},
		{"url error wrapping something unknown", &url.Error{Op: "Get", URL: "https://h?sig=S", Err: errors.New("weird")}, errCategoryNetwork},
		{"unknown error", errors.New("anything at all"), errCategoryOther},
		{"string with timeout", "request failed: context deadline exceeded", errCategoryTimeout},
		{"string with refused", "dial tcp: connection refused", errCategoryConnectionRefused},
		{"string unauthorized", "401 Unauthorized", errCategoryUnauthorized},
		{"string no such host", "lookup h: no such host", errCategoryDNS},
		{"string disk full", "write: no space left on device", errCategoryDiskFull},
		{"unknown string", "something else", errCategoryOther},
		{"non-error value", 42, errCategoryOther},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, categorizeError(tc.in))
		})
	}
}

// Whatever the input, the output is one of a fixed vocabulary: it can never
// contain any part of the input.
func TestErrorCategory_OutputIsAlwaysFromTheFixedVocabulary(t *testing.T) {
	vocab := map[errCategory]bool{}
	for _, c := range allErrCategories {
		vocab[c] = true
	}
	inputs := []any{
		errors.New("https://x?sig=SECRET timeout"), "token=SECRET connection reset", &url.Error{URL: "https://x?sig=SECRET", Err: io.EOF},
		timeoutErr{}, nil, 7, []string{"SECRET"},
	}
	for _, in := range inputs {
		got := categorizeError(in)
		assert.True(t, vocab[got], "%q is not in the vocabulary", got)
		assert.NotContains(t, string(got), "SECRET")
	}
}
