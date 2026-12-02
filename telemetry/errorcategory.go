// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package telemetry

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"runtime"
	"strings"
	"syscall"
)

// errCategory is what leaves the VM in place of an error.
//
// Error text is not safe to ship: transport errors embed the request URL, and
// the log-upload path's URLs are signed. Reducing an error to one of a fixed
// set of categories makes a leak impossible by construction (no part of the
// input can appear in the output) while keeping the signal that matters for
// fleet health: what kind of failure is happening, and how often.
type errCategory string

const (
	errCategoryNone              errCategory = ""
	errCategoryTimeout           errCategory = "timeout"
	errCategoryCanceled          errCategory = "canceled"
	errCategoryDNS               errCategory = "dns"
	errCategoryConnectionRefused errCategory = "connection_refused"
	errCategoryConnectionReset   errCategory = "connection_reset"
	errCategoryEOF               errCategory = "eof"
	errCategoryNotFound          errCategory = "not_found"
	errCategoryPermissionDenied  errCategory = "permission_denied"
	errCategoryUnauthorized      errCategory = "unauthorized"
	errCategoryDiskFull          errCategory = "disk_full"
	errCategoryNetwork           errCategory = "network"
	errCategoryRuntimePanic      errCategory = "runtime_error"
	errCategoryOther             errCategory = "other"
)

// allErrCategories is the complete vocabulary, for tests.
var allErrCategories = []errCategory{
	errCategoryNone, errCategoryTimeout, errCategoryCanceled, errCategoryDNS, errCategoryConnectionRefused,
	errCategoryConnectionReset, errCategoryEOF, errCategoryNotFound, errCategoryPermissionDenied,
	errCategoryUnauthorized, errCategoryDiskFull, errCategoryNetwork, errCategoryRuntimePanic, errCategoryOther,
}

// typedErrorCategories are checked in order against the error chain.
var typedErrorCategories = []struct {
	category errCategory
	matches  func(error) bool
}{
	// a panic raised by the Go runtime itself (nil dereference, index out of range)
	{errCategoryRuntimePanic, func(err error) bool { var re runtime.Error; return errors.As(err, &re) }},
	{errCategoryTimeout, func(err error) bool {
		var ne net.Error
		return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
	}},
	{errCategoryCanceled, func(err error) bool { return errors.Is(err, context.Canceled) }},
	{errCategoryDNS, func(err error) bool { var dns *net.DNSError; return errors.As(err, &dns) }},
	{errCategoryConnectionRefused, func(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }},
	{errCategoryConnectionReset, func(err error) bool { return errors.Is(err, syscall.ECONNRESET) }},
	{errCategoryEOF, func(err error) bool { return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) }},
	{errCategoryNotFound, func(err error) bool { return errors.Is(err, os.ErrNotExist) }},
	{errCategoryPermissionDenied, func(err error) bool { return errors.Is(err, os.ErrPermission) }},
	{errCategoryNetwork, func(err error) bool {
		var ue *url.Error
		var oe *net.OpError
		return errors.As(err, &ue) || errors.As(err, &oe)
	}},
}

// textErrorCategories are used for errors that arrive as text (lite-engine
// often logs err.Error()). The text is only ever matched, never copied.
var textErrorCategories = []struct {
	category errCategory
	needles  []string
}{
	{errCategoryTimeout, []string{"timeout", "timed out", "deadline exceeded"}},
	{errCategoryDNS, []string{"no such host"}},
	{errCategoryConnectionRefused, []string{"connection refused"}},
	{errCategoryConnectionReset, []string{"connection reset"}},
	{errCategoryUnauthorized, []string{"unauthorized"}},
	{errCategoryPermissionDenied, []string{"forbidden", "permission denied"}},
	{errCategoryNotFound, []string{"not found", "no such file"}},
	{errCategoryDiskFull, []string{"no space left"}},
	{errCategoryCanceled, []string{"context canceled"}},
	{errCategoryEOF, []string{"unexpected eof"}},
}

// categorizeError reduces v, a logged error value of any type, to a category.
// A nil v has no category.
func categorizeError(v any) errCategory {
	if v == nil {
		return errCategoryNone
	}
	if err, ok := v.(error); ok {
		for _, tc := range typedErrorCategories {
			if tc.matches(err) {
				return tc.category
			}
		}
		return categorizeText(err.Error())
	}
	if s, ok := v.(string); ok {
		return categorizeText(s)
	}
	return errCategoryOther
}

func categorizeText(text string) errCategory {
	text = strings.ToLower(text)
	for _, tc := range textErrorCategories {
		for _, needle := range tc.needles {
			if strings.Contains(text, needle) {
				return tc.category
			}
		}
	}
	return errCategoryOther
}
