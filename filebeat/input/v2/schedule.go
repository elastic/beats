// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package v2

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/elastic/go-concert/timed"
)

// An input that collects on an interval hands one pass of its collection, a
// Cycle, to Context.Schedule instead of looping itself. The Scheduler on the
// Context decides when cycles run:
//
//   - Periodic, the default, is the loop inputs used to own: a cycle now, then
//     one at the input's pace until the input is cancelled. Standalone
//     Filebeat and the Beats receivers use it.
//   - Once runs a single cycle on a budget and records its result. A runtime
//     that schedules inputs itself uses it, and decides from the result when
//     to run the input again.
//
// An input never asks which scheduler it runs under. It checks its Budget at
// its safe points, and says in a RunResult whether it has work left and when
// its next cycle is worth running.

// RunOutcome says whether a cycle left work to do.
type RunOutcome int

const (
	// OutcomeUnset means no cycle finished: the input was cancelled or
	// failed.
	OutcomeUnset RunOutcome = iota
	// OutcomeExhausted means the input has nothing more to collect now.
	OutcomeExhausted
	// OutcomeMore means the input stopped at a safe point with work left:
	// its budget was spent, or it reached a limit of its own, such as CEL's
	// max_executions. It does not say when to run again; see
	// RunResult.NextRunAfter.
	OutcomeMore
)

func (o RunOutcome) String() string {
	switch o {
	case OutcomeExhausted:
		return "exhausted"
	case OutcomeMore:
		return "more"
	default:
		return "unset"
	}
}

// RunResult is what an input reports at the end of a cycle.
type RunResult struct {
	// Outcome says only whether work is left.
	Outcome RunOutcome
	// Reason is a short explanation of the outcome, such as "budget spent",
	// "queue empty" or "max_executions reached".
	Reason string
	// NextRunAfter is the earliest the next cycle is worth running, measured
	// from the end of this one: the interval after an input limit such as
	// max_executions, or the reset time after a rate limit. Zero means the
	// input has no opinion; the scheduler decides from the outcome and the
	// input's pace. Periodic never runs a cycle sooner than the input's pace,
	// so under Periodic NextRunAfter can only delay the next cycle.
	NextRunAfter time.Duration
	// Err ends a cycle early on an error the input recovers from by itself,
	// such as a failed receive it has already reported through its status.
	// Unlike an error returned from the Cycle, it does not stop the input:
	// Periodic carries on with the next cycle, and a runtime that schedules
	// inputs itself can report the run as failed and retry it.
	Err error
}

// Budget bounds one cycle. An input checks it at its safe points: points
// where everything it published so far carries state that is valid to resume
// from. When the budget is spent, the input returns OutcomeMore at its next
// safe point. Under Periodic the budget is never spent, so the checks cost
// nothing and change nothing.
//
// A Budget is cooperative. A runtime that needs a cycle to end by a deadline
// cancels its context as well.
type Budget interface {
	// Spent reports whether the cycle should stop at its next safe point.
	Spent() bool
	// Remaining is the budget left: math.MaxInt64 when there is no budget,
	// and zero or negative once it is spent. An input can compare it with,
	// for example, a rate limit reset.
	Remaining() time.Duration
}

// Cycle is one pass of an input's collection. It collects until it has
// nothing more to collect or its budget is spent, and says which. It must not
// wait for its next interval: that is the scheduler's job.
//
// Returning an error stops the input, as returning it from the input's own
// loop did. An error the input recovers from goes in RunResult.Err instead.
type Cycle func(ctx context.Context, budget Budget) (RunResult, error)

// Pace is how often an input wants its cycles to run.
type Pace struct {
	// Interval between cycles.
	Interval time.Duration
	// AfterEnd measures Interval from the end of the previous cycle, as
	// timed.Wait in a loop does, instead of from its start, as
	// timed.Periodic does.
	AfterEnd bool
}

// Scheduler runs an input's cycles. The input owns its setup and its state
// between cycles; the scheduler owns when cycles run.
type Scheduler interface {
	// Run runs cycle until the schedule ends, ctx is cancelled or cycle
	// returns an error. pace is the input's configured pace. Run returns
	// ctx.Err() when ctx ended the schedule.
	Run(ctx context.Context, pace Pace, cycle Cycle) error
}

// Periodic is the default Scheduler, used when Context.Scheduler is nil. It
// is the loop inputs used to run themselves: a cycle now, then one at the
// input's pace, on a budget that is never spent, until ctx is cancelled or a
// cycle returns an error. A cycle's NextRunAfter, when longer than the pace,
// delays the next cycle; nothing makes cycles run more often than the pace.
var Periodic Scheduler = periodic{}

type periodic struct{}

func (periodic) Run(ctx context.Context, pace Pace, cycle Cycle) error {
	res, err := cycle(ctx, Unlimited)
	if err != nil {
		return err
	}
	if pace.AfterEnd {
		for timed.Wait(ctx, max(pace.Interval, res.NextRunAfter)) == nil {
			if res, err = cycle(ctx, Unlimited); err != nil {
				return err
			}
		}
		return ctx.Err()
	}

	// As timed.Periodic: cycles start on a ticker, and a cycle that takes
	// longer than the interval is followed at once by the next.
	ticker := time.NewTicker(pace.Interval)
	defer ticker.Stop()
	for {
		if res.NextRunAfter > 0 {
			// Ticks that pass meanwhile are dropped, but for the one the
			// ticker buffers: the next cycle starts at the later of the
			// delay and the next tick.
			if err := timed.Wait(ctx, res.NextRunAfter); err != nil {
				return err
			}
		}
		// Check for cancellation first, so that a tick that is already
		// waiting does not start another cycle.
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		if res, err = cycle(ctx, Unlimited); err != nil {
			return err
		}
	}
}

// Unlimited is a Budget that is never spent.
var Unlimited Budget = unlimited{}

type unlimited struct{}

func (unlimited) Spent() bool              { return false }
func (unlimited) Remaining() time.Duration { return math.MaxInt64 }

// Once is the Scheduler of a runtime that schedules inputs itself. Run runs
// one cycle on a budget that is spent at the deadline, records its result and
// returns. It does not wait for the input's pace: the runtime reads the
// result and decides when the input runs next.
//
// An input with several sources, such as an input-cursor input, calls Run
// once per source. Once records every source's cycle and merges their
// results (see Result).
type Once struct {
	deadline time.Time
	now      func() time.Time

	mu     sync.Mutex
	result RunResult
	ran    bool
}

// NewOnce returns a Once whose budget is spent at deadline. A zero deadline
// means no budget: a cycle ends when the input has nothing more to collect.
func NewOnce(deadline time.Time) *Once {
	return &Once{deadline: deadline, now: time.Now}
}

// Run runs one cycle and records its result. A cycle that returns after ctx
// ended is not recorded, whatever it returned, and Run returns ctx.Err(): an
// input that is being stopped may not have delivered what it collected, so
// "nothing more to collect" may only mean "stopped".
func (o *Once) Run(ctx context.Context, _ Pace, cycle Cycle) error {
	res, err := cycle(ctx, o)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	o.record(res)
	return nil
}

// Spent reports whether the deadline has passed.
func (o *Once) Spent() bool {
	return !o.deadline.IsZero() && !o.now().Before(o.deadline)
}

// Remaining is the time left until the deadline.
func (o *Once) Remaining() time.Duration {
	if o.deadline.IsZero() {
		return math.MaxInt64
	}
	return o.deadline.Sub(o.now())
}

func (o *Once) record(r RunResult) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.ran {
		o.result = r
		o.ran = true
		return
	}
	o.result = mergeResults(o.result, r)
}

// Result returns the result of the cycles that finished, merged, and whether
// any did. When several sources ran, work is left if any source has work
// left, the next run is worth starting when the soonest source wants it (zero
// if any source has no opinion), and the first error is kept.
func (o *Once) Result() (RunResult, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.result, o.ran
}

func mergeResults(a, b RunResult) RunResult {
	if b.Outcome > a.Outcome {
		a.Outcome = b.Outcome
		a.Reason = b.Reason
	}
	// A source with no opinion (zero) must not be held back by one that
	// asks to wait, so zero is the soonest.
	a.NextRunAfter = min(a.NextRunAfter, b.NextRunAfter)
	if a.Err == nil {
		a.Err = b.Err
	}
	return a
}
