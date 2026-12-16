// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package schedule separates what periodic work does from when it runs.
//
// A component that works on an interval implements one pass of its work, a
// Cycle, and hands it to a Scheduler instead of looping itself. The component
// is given its Scheduler by whoever builds it. Periodic is the plain loop: a
// cycle now, then another an interval after each one ends.
//
// A component never asks which scheduler it runs under. It checks its Budget
// at its safe points, and says in a RunOutcome whether it has work left.
package schedule

import (
	"context"
	"time"
)

// RunOutcome says whether a cycle left work to do.
type RunOutcome int

const (
	// OutcomeExhausted means there is no more work to do now.
	OutcomeExhausted RunOutcome = iota + 1
	// OutcomeMore means the cycle stopped at a safe point with work left
	// because its budget was spent.
	OutcomeMore
)

// Budget bounds one cycle. A cycle checks it at its safe points: points where
// the work done so far could be resumed from if the cycle stopped there. When
// the budget is spent, the cycle returns OutcomeMore at its next safe point.
// Under Periodic the budget is never spent, so the checks cost nothing and
// change nothing.
type Budget interface {
	// Spent reports whether the cycle should stop at its next safe point.
	Spent() bool
}

// Cycle is one pass of a component's work. It works until there is nothing
// more to do or its budget is spent, and says which. It must not wait for its
// next interval: that is the scheduler's job.
//
// An error means the cycle failed, and its outcome is meaningless. The
// component reports its own errors; a scheduler only decides whether and
// when to run the next cycle.
type Cycle func(ctx context.Context, budget Budget) (RunOutcome, error)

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
// one ends, on a budget that is never spent, until ctx is cancelled. A failed
// cycle does not end the schedule: the next one runs after the interval.
var Periodic Scheduler = periodic{}

type periodic struct{}

func (periodic) Run(ctx context.Context, interval time.Duration, cycle Cycle) error {
	_, _ = cycle(ctx, Unlimited)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		_, _ = cycle(ctx, Unlimited)
		timer.Reset(interval)
	}
}

// Unlimited is a Budget that is never spent.
var Unlimited Budget = unlimited{}

type unlimited struct{}

func (unlimited) Spent() bool { return false }
