// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package telemetry

import (
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	// resourceOverLimitMessage is the stable body of the warning, so it can be
	// searched for in the log backend.
	resourceOverLimitMessage = "lite-engine resource usage above limit"

	fieldResource = "resource"
	fieldValue    = "value"
	fieldLimit    = "limit"
	fieldReminder = "reminder"

	resourceGoroutines = "goroutines"
	resourceOpenFDs    = "open_fds"

	// reminderInterval is how often a VM that stays over its limit repeats the
	// warning. Delivery of any single log batch is best effort, and VMs are
	// short-lived, so a reminder every couple of minutes is what lets an
	// unhealthy VM be found even when its first warning was lost.
	reminderInterval = 2 * time.Minute

	// rearmPercent is how far below its limit a reading must fall before the
	// next crossing is reported again. It keeps a process hovering around the
	// limit from producing a warning per sample.
	rearmPercent = 80

	defaultGoroutineLimit = 1000
	defaultOpenFDLimit    = 1024
)

// limits are the readings above which lite-engine reports itself as unhealthy
// (strictly above: a reading equal to the limit is still within it).
// A limit that is not positive disables that check.
type limits struct {
	goroutines int
	openFDs    int
}

// defaultLimits are deliberately aligned with histogram bucket bounds (see
// goroutineBuckets and fdBuckets), so that "share of VMs above the limit" can
// be read from the fleet histograms exactly.
var defaultLimits = limits{goroutines: defaultGoroutineLimit, openFDs: defaultOpenFDLimit}

// samplers is a Sampler that runs every member, even when one of them fails.
type samplers []Sampler

var _ Sampler = samplers(nil)

// Sample implements Sampler.
func (s samplers) Sample() {
	for _, member := range s {
		contain(member.Sample)
	}
}

// excursion tracks whether one reading is currently over its limit, so that a
// sustained excursion produces one warning and then, at most once per
// reminderInterval, a reminder. It is safe for concurrent use.
type excursion struct {
	resource string
	limit    int

	mu         sync.Mutex
	over       bool
	lastWarned time.Time
}

// verdict is what a reading means for the log.
type verdict int

const (
	quiet    verdict = iota // nothing to say
	warn                    // a new excursion began
	reminder                // the excursion goes on and the last warning is old
)

// assess folds one reading taken at now into the excursion. "Over" means
// strictly above the limit, the same cutoff the fleet histograms give (their
// bucket bounds are inclusive). An excursion ends once a reading falls clearly
// below the limit.
func (e *excursion) assess(v int, now time.Time) verdict {
	if e.limit <= 0 {
		return quiet
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if v > e.limit {
		switch {
		case !e.over:
			e.over, e.lastWarned = true, now
			return warn
		case now.Sub(e.lastWarned) >= reminderInterval:
			e.lastWarned = now
			return reminder
		default:
			return quiet
		}
	}
	if v < e.limit*rearmPercent/100 {
		e.over = false
	}
	return quiet
}

// resourceWatch is a Sampler that logs a warning when goroutines or open file
// descriptors go above a limit, and repeats it while they stay there.
//
// Metrics in fleet mode have no VM identity, so they show that some VMs are
// leaking but not which. Logs do carry vm_id, so this warning is what names
// the VM, at the cost of a log line per excursion instead of a per-VM metric
// series. Log delivery is best effort, which is what the reminders are for.
type resourceWatch struct {
	stats      ProcessStats
	logger     *logrus.Logger
	now        func() time.Time
	goroutines excursion
	openFDs    excursion
}

var _ Sampler = (*resourceWatch)(nil)

func newResourceWatch(stats ProcessStats, logger *logrus.Logger, l limits) *resourceWatch {
	return &resourceWatch{
		stats:      stats,
		logger:     logger,
		now:        time.Now,
		goroutines: excursion{resource: resourceGoroutines, limit: l.goroutines},
		openFDs:    excursion{resource: resourceOpenFDs, limit: l.openFDs},
	}
}

// Sample implements Sampler.
func (w *resourceWatch) Sample() {
	w.check(&w.goroutines, w.stats.Goroutines())
	// An unreadable count is no information: it neither warns nor ends an
	// excursion.
	if n, ok := w.stats.OpenFDs(); ok {
		w.check(&w.openFDs, n)
	}
}

func (w *resourceWatch) check(e *excursion, value int) {
	v := e.assess(value, w.now())
	if v == quiet {
		return
	}
	fields := logrus.Fields{
		fieldResource: e.resource,
		fieldValue:    value,
		fieldLimit:    e.limit,
	}
	if v == reminder {
		fields[fieldReminder] = true
	}
	w.logger.WithFields(fields).Warn(resourceOverLimitMessage)
}
