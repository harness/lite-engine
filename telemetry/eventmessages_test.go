// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package telemetry

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const knownEvent = "api: successfully completed the stage setup"

func TestExportableBody_AKnownEventShipsAsItself(t *testing.T) {
	assert.Equal(t, knownEvent, exportableBody(knownEvent))
	assert.Equal(t, resourceOverLimitMessage, exportableBody(resourceOverLimitMessage), "HAUL's watchdog text is unchanged")
}

// A formatted message ships as its static beginning only: whatever was
// formatted into it (a path, a URL, an error) is dropped.
func TestExportableBody_FormattedValuesAreDropped(t *testing.T) {
	messages := []string{
		"failed to install git: exit 1: fetching https://dl.example.com/git?sig=SECRET failed",
		"failed to install git:/home/runner/work/_plugins/SECRET-PLUGIN-PATH",
		"program terminated with error: http: Server closed SECRET",
	}
	for _, m := range messages {
		got := exportableBody(m)
		assert.NotContains(t, got, "SECRET", m)
		assert.True(t, strings.HasPrefix(m, got), "the body is the beginning of the message")
	}
	assert.Equal(t, "failed to install git:", exportableBody(messages[0]))
}

func TestExportableBody_AnUnknownMessageIsNotShipped(t *testing.T) {
	for _, m := range []string{
		"downloading plugin from /home/runner/SECRET/plugin.tar.gz",
		"Get \"https://logs.example.com/blob?sig=SECRET\": EOF",
		"",
	} {
		assert.Equal(t, unclassifiedBody, exportableBody(m), "%q", m)
	}
}

// A message that merely contains a known event somewhere inside is not one.
func TestExportableBody_OnlyTheBeginningCounts(t *testing.T) {
	assert.Equal(t, unclassifiedBody, exportableBody("SECRET prefix then "+knownEvent))
}

func TestExportableBody_TheMostSpecificEntryWins(t *testing.T) {
	require.Contains(t, shippedMessages, "api: private connectivity logout failed")
	require.Contains(t, shippedMessages, "api: private connectivity logout before suspend failed")

	assert.Equal(t, "api: private connectivity logout before suspend failed",
		exportableBody("api: private connectivity logout before suspend failed: boom"))
}

func TestShippedMessages_AreLiteralsNotTemplates(t *testing.T) {
	seen := map[string]bool{}
	for _, m := range shippedMessages {
		assert.NotEmpty(t, m)
		assert.Equal(t, strings.TrimSpace(m), m, "%q must be trimmed", m)
		assert.NotContains(t, m, "%", "%q: entries are static text, never format strings", m)
		assert.False(t, seen[m], "%q is listed twice", m)
		seen[m] = true
	}
}
