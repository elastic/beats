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
// A cycle runs on a Budget and says how it ended: Exhausted when there is
// nothing more to do now, More when it stopped at a safe point because its
// budget was spent. Under Periodic the budget is never spent, so a
// component's budget checks change nothing there. Once runs a single cycle
// on a budget that is spent at a deadline, and records how it ended, for a
// host that decides itself when the component works.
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
// The component handles and reports its own errors, as it would in its own
// loop. It returns an error only to say that the cycle ended because of it,
// for a scheduler that reports on its cycles; Periodic carries on with the
// next cycle.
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

// Budget bounds a cycle. A component checks it at its safe points: points
// where all the work it handed on so far can be resumed from if it stops
// there. When the budget is spent the cycle returns More.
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
// how a cycle ended: the component has reported its own errors.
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

// Once runs a single cycle, on a budget that is spent at a deadline, and
// records how it ended. It is the scheduler of a host that decides itself
// when a component works, one bounded cycle at a time: it does not wait for
// the component's interval, and the schedule ends after the cycle. The host
// reads the cycle's result with Result.
//
// A cycle that returns after ctx ended did not finish, whatever it returned,
// and Once does not record it: a component that is stopping may reach the end
// of its cycle with its work cut short.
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

// NewOnce returns a Once that runs its cycle on a budget spent at the given
// time. The zero time means no budget: the cycle ends when there is nothing
// more to do.
func NewOnce(at time.Time) *Once {
	return &Once{budget: deadline(at)}
}

// Run runs cycle a single time, on the budget given to NewOnce, and records
// how it ended for Result. It ignores interval: the host decides when the
// next cycle runs.
//
// Run returns nil once the cycle has finished, whether it succeeded or not,
// and ctx.Err() if ctx ends before or while the cycle runs. A second call
// returns an error and runs nothing.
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
