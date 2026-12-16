// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package schedule separates what periodic work does from when it runs.
//
// A component that works on an interval implements one pass of its work, a
// Cycle, and hands it to a Scheduler instead of looping itself. The component
// is given its Scheduler by whoever builds it, and never asks which scheduler
// it runs under. Periodic is the plain loop: a cycle now, then another an
// interval after each one ends.
package schedule

import (
	"context"
	"time"
)

// Cycle is one pass of a component's work. It works until there is nothing
// more to do now, then returns. It must not wait for its next interval: that
// is the scheduler's job.
//
// An error means the cycle failed. The component reports its own errors; a
// scheduler only decides whether and when to run the next cycle.
type Cycle func(ctx context.Context) error

// Scheduler runs a component's cycles. The component owns its setup and its
// state between cycles; the scheduler owns when cycles run.
type Scheduler interface {
	// Run runs cycle until the schedule ends or ctx is cancelled. interval
	// is the component's configured wait between the end of one cycle and
	// the start of the next. Run returns ctx.Err() when ctx ended the
	// schedule.
	Run(ctx context.Context, interval time.Duration, cycle Cycle) error
}

// Periodic is the plain loop: a cycle now, then another interval after each
// one ends, until ctx is cancelled. A failed cycle does not end the schedule:
// the next one runs after the interval.
var Periodic Scheduler = periodic{}

type periodic struct{}

func (periodic) Run(ctx context.Context, interval time.Duration, cycle Cycle) error {
	_ = cycle(ctx)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		_ = cycle(ctx)
		timer.Reset(interval)
	}
}
