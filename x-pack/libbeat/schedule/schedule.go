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
//
// A cycle runs on a Budget and returns Exhausted when there is nothing more to
// do now, or More when it stopped at a safe point because its budget was spent.
// Periodic's budget is never spent. Once runs a single cycle on a budget spent
// at a deadline, for a host that decides itself when the component works.
package schedule

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Cycle is one pass of a component's work. It works until there is nothing
// more to do now or its budget is spent, then returns how it ended. It must
// not wait for its next interval: that is the scheduler's job.
//
// The component handles and reports its own errors. It returns one only when
// the cycle ended because of it; Periodic ignores it.
//
// ctx is the schedule's context: when it ends, the component is stopping, and
// work the cycle started may be abandoned. A scheduler must not cancel it to
// end one cycle; it bounds a cycle through its Budget. Work a cycle hands on
// may outlive the cycle and run on ctx.
type Cycle func(ctx context.Context, budget Budget) (Outcome, error)

// Outcome says how a cycle ended.
type Outcome int

const (
	// Exhausted means there is nothing more to do now.
	Exhausted Outcome = iota + 1
	// More means the cycle stopped at a safe point with work left, because
	// its budget was spent.
	More
)

// Budget bounds a cycle. A component checks it at safe points, where it can
// stop and later resume, and returns More once it is spent.
type Budget interface {
	// Spent reports whether the cycle should stop at its next safe point.
	Spent() bool
}

// Scheduler runs a component's cycles. The component owns its setup and its
// state between cycles; the scheduler owns when cycles run and on what
// budget.
type Scheduler interface {
	// Run runs cycle until the schedule ends or ctx is cancelled. interval
	// is the component's configured wait between the end of one cycle and
	// the start of the next. Run returns ctx.Err() when ctx ended the
	// schedule.
	Run(ctx context.Context, interval time.Duration, cycle Cycle) error
}

// Periodic is the plain loop: a cycle now, then another interval after each
// one ends, until ctx is cancelled. Its budget is never spent, and it ignores
// cycle results.
var Periodic Scheduler = periodic{}

type periodic struct{}

func (periodic) Run(ctx context.Context, interval time.Duration, cycle Cycle) error {
	_, _ = cycle(ctx, unlimited{})
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		// The timer and the cancellation can be ready together, and select
		// picks either: do not start a cycle once ctx has ended.
		if err := ctx.Err(); err != nil {
			return err
		}
		_, _ = cycle(ctx, unlimited{})
		timer.Reset(interval)
	}
}

// deadline is a Budget spent at a time. The zero deadline is never spent.
type deadline time.Time

func (d deadline) Spent() bool {
	t := time.Time(d)
	return !t.IsZero() && !time.Now().Before(t)
}

// unlimited is a Budget that is never spent.
type unlimited struct{}

func (unlimited) Spent() bool { return false }

// Once runs a single cycle on a budget spent at a deadline, and records how it
// ended for Result. It is for a host that decides itself when a component
// works. A cycle that returns after ctx ended was cut short and is not
// recorded.
type Once struct {
	budget deadline

	mu       sync.Mutex
	started  bool
	finished bool
	result   Result
}

// Result is how a cycle that finished ended.
type Result struct {
	// Outcome is Exhausted or More, or zero if the cycle failed with no
	// outcome.
	Outcome Outcome
	// Err is the error that ended the cycle, if any.
	Err error
}

// NewOnce returns a Once whose budget is spent at the given time. The zero
// time means no budget.
func NewOnce(at time.Time) *Once {
	return &Once{budget: deadline(at)}
}

// Run runs cycle once and ignores interval. It returns nil when the cycle
// finished, successfully or not, ctx.Err() if ctx ends first, and an error if
// called again.
func (o *Once) Run(ctx context.Context, _ time.Duration, cycle Cycle) error {
	o.mu.Lock()
	if o.started {
		o.mu.Unlock()
		// Several cycles, one per source of a component for example, would
		// need a rule to merge their results.
		return errors.New("schedule: Once runs one cycle")
	}
	o.started = true
	o.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	outcome, err := cycle(ctx, o.budget)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err == nil && outcome != Exhausted && outcome != More {
		err = errors.New("the cycle ended with no outcome and no error")
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	o.finished = true
	o.result = Result{Outcome: outcome, Err: err}
	return nil
}

// Result returns how the cycle ended, and false if no cycle finished.
func (o *Once) Result() (Result, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.result, o.finished
}
