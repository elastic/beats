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
// at its safe points, and says in a RunResult whether it has work left.
package schedule

import (
	"context"
	"time"
)

// RunOutcome says whether a cycle left work to do. The zero value means no
// outcome.
type RunOutcome int

const (
	// OutcomeExhausted means there is no more work to do now.
	OutcomeExhausted RunOutcome = iota + 1
	// OutcomeMore means the cycle stopped at a safe point with work left
	// because its budget was spent.
	OutcomeMore
)

// RunResult is what a cycle reports when it ends.
type RunResult struct {
	// Outcome says whether work is left.
	Outcome RunOutcome
	// Reason is a short explanation of the outcome, such as "budget spent"
	// or "nothing new".
	Reason string
	// Err ends a cycle early on an error the component recovers from by
	// itself, such as a failed request it has already reported. Unlike an
	// error returned from the Cycle, it does not stop the schedule: Periodic
	// carries on with the next cycle.
	Err error
}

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
// Returning an error ends the schedule, as returning it from the component's
// own loop would. An error the component recovers from goes in RunResult.Err
// instead.
type Cycle func(ctx context.Context, budget Budget) (RunResult, error)

// Scheduler runs a component's cycles. The component owns its setup and its
// state between cycles; the scheduler owns when cycles run.
type Scheduler interface {
	// Run runs cycle until the schedule ends, ctx is cancelled or cycle
	// returns an error. interval is the component's configured wait between
	// the end of one cycle and the start of the next. Run returns ctx.Err()
	// when ctx ended the schedule.
	Run(ctx context.Context, interval time.Duration, cycle Cycle) error
}

// Periodic is the plain loop: a cycle now, then another interval after each
// one ends, on a budget that is never spent, until ctx is cancelled or a
// cycle returns an error.
var Periodic Scheduler = periodic{}

type periodic struct{}

func (periodic) Run(ctx context.Context, interval time.Duration, cycle Cycle) error {
	if _, err := cycle(ctx, Unlimited); err != nil {
		return err
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if _, err := cycle(ctx, Unlimited); err != nil {
			return err
		}
		timer.Reset(interval)
	}
}

// Unlimited is a Budget that is never spent.
var Unlimited Budget = unlimited{}

type unlimited struct{}

func (unlimited) Spent() bool { return false }
