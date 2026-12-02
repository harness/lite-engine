// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package telemetry

import (
	"sort"
	"strings"
)

// unclassifiedBody is the body of a log record whose message is not a known
// event. The record's severity, vm_id and allowlisted fields still ship.
const unclassifiedBody = "unclassified log message"

// shippedMessages is the catalog of events whose message may leave the VM.
//
// lite-engine formats values into messages freely (paths, URLs, error text,
// names taken from the customer's pipeline), so a message cannot be shipped
// as-is. Instead an entry here is the static text an event starts with: a
// message that begins with an entry is exported as that entry and nothing
// after it, so what leaves the VM is always one of these strings. A message
// that begins with none of them is exported as unclassifiedBody.
//
// Add an entry only for text that is a literal in the code. Anything that
// follows the entry in the real message is dropped, so entries never need to
// (and must not) contain format verbs.
var shippedMessages = []string{
	// the watchdog's own event
	resourceOverLimitMessage,

	// stage lifecycle
	"api: destroy request received",
	"api: failed stage setup",
	"api: failed suspend",
	"api: failed to close lite-engine log stream",
	"api: failed to close os stats stream",
	"api: failed to flush telemetry",
	"api: failed to initialize lite-engine log streaming",
	"api: failed to initialize os stats streaming",
	"api: failed to start telemetry; continuing without it",
	"api: private connectivity logout after stage setup failure failed",
	"api: private connectivity logout before suspend failed",
	"api: private connectivity logout failed",
	"api: private connectivity setup failed; failing closed",
	"api: private connectivity setup replay rejected",
	"api: successfully completed the stage setup",
	"api: successfully completed the suspend",
	"api: successfully destroyed the stage resources",
	"api: successfully started the step",
	"api: telemetry start panicked; continuing without telemetry",
	"setup: failed to force chrony clock step",
	"setup: failed to restart chrony",
	"setup: forced chrony clock sync on ARM64",

	// steps
	"step execution canceled",
	"step execution failed",
	"step received oom kill",
	"step terminated",
	"received oom kill.",
	"failed to send step status",
	"successfully sent step status",
	"failed to upload/close log stream, ignoring since step execution passed",

	// containers
	"Error restarting Docker service",
	"Error while starting container for the step",
	"detached container is running without its logs being streamed",
	"cannot tell whether the detached container stopped; retrying",
	"failed to copy logs from log stream",
	"failed to kill container",
	"failed to pull image",
	"failed to remove container",
	"failed to remove network",
	"failed to remove volume",
	"failed to retrieve container stats",
	"failed to stop the container",
	"failed to stream logs",
	"retrying image pull",

	// log streaming
	"could not open the stream",
	"errored while trying to flush lines",
	"errored while trying to get upload link",
	"failed to close log stream",
	"failed to flush the stream",
	"failed to upload logs",
	"failed to upload logs through log service",
	"failed to upload using link",
	"http: max retry limit reached",
	"http: retrying request",
	"timed out waiting for log stream open before close; proceeding",

	// process and platform
	"Goroutine panic recovered",
	"cannot load the service configuration",
	"failed to initialize engine",
	"failed to shut down telemetry cleanly",
	"failed to install docker:",
	"failed to install git:",
	"pc: joined customer network",
	"program gracefully terminated",
	"program terminated with error:",
	"received OS Signal to exit server:",
	"server: requests still in flight at shutdown timeout; closing them",
	"workload-identity: failed to listen on mint socket",
	"workload-identity mint server stopped",
}

// messagesByLength is shippedMessages, longest first, so the most specific
// entry wins when one is the beginning of another.
var messagesByLength = func() []string {
	sorted := append([]string(nil), shippedMessages...)
	sort.SliceStable(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	return sorted
}()

// exportableBody reduces a log message to what may leave the VM.
func exportableBody(message string) string {
	for _, known := range messagesByLength {
		if strings.HasPrefix(message, known) {
			return known
		}
	}
	return unclassifiedBody
}
