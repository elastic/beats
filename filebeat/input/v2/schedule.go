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
	"time"

	"github.com/elastic/go-concert/timed"
)

// An input that collects on an interval hands one pass of its collection, a
// Cycle, to Context.SchedulePeriodic instead of looping itself. The Scheduler
// on the Context decides when cycles run. The default, Periodic, is the loop
// inputs used to own. An input never asks which scheduler it runs under: it
// checks its Budget at its safe points, and says in a RunResult whether it
// has work left.

// RunOutcome says whether a cycle left work to do. The zero value means no
// outcome.
type RunOutcome int

const (
	// OutcomeExhausted means the input has nothing more to collect now.
	OutcomeExhausted RunOutcome = iota + 1
	// OutcomeMore means the input stopped at a safe point with work left
	// because its budget was spent.
	OutcomeMore
)

// RunResult is what an input reports at the end of a cycle.
type RunResult struct {
	// Outcome says whether work is left.
	Outcome RunOutcome
	// Reason is a short explanation of the outcome, such as "budget spent"
	// or "queue empty".
	Reason string
	// Err ends a cycle early on an error the input recovers from by itself,
	// such as a failed receive it has already reported through its status.
	// Unlike an error returned from the Cycle, it does not stop the input:
	// Periodic carries on with the next cycle.
	Err error
}

// Budget bounds one cycle. An input checks it at its safe points: points
// where everything it published so far carries state that is valid to resume
// from. When the budget is spent, the input returns OutcomeMore at its next
// safe point. Under Periodic the budget is never spent, so the checks cost
// nothing and change nothing.
type Budget interface {
	// Spent reports whether the cycle should stop at its next safe point.
	Spent() bool
}

// Cycle is one pass of an input's collection. It collects until it has
// nothing more to collect or its budget is spent, and says which. It must not
// wait for its next interval: that is the scheduler's job.
//
// Returning an error stops the input, as returning it from the input's own
// loop did. An error the input recovers from goes in RunResult.Err instead.
type Cycle func(ctx context.Context, budget Budget) (RunResult, error)

// Scheduler runs an input's cycles. The input owns its setup and its state
// between cycles; the scheduler owns when cycles run.
type Scheduler interface {
	// Run runs cycle until the schedule ends, ctx is cancelled or cycle
	// returns an error. interval is the input's configured wait between the
	// end of one cycle and the start of the next. Run returns ctx.Err() when
	// ctx ended the schedule.
	Run(ctx context.Context, interval time.Duration, cycle Cycle) error
}

// Periodic is the default Scheduler, used when Context.Scheduler is nil. It
// is the loop inputs used to run themselves: a cycle now, then another
// interval after each one ends, on a budget that is never spent, until ctx is
// cancelled or a cycle returns an error.
var Periodic Scheduler = periodic{}

type periodic struct{}

func (periodic) Run(ctx context.Context, interval time.Duration, cycle Cycle) error {
	if _, err := cycle(ctx, Unlimited); err != nil {
		return err
	}
	for timed.Wait(ctx, interval) == nil {
		if _, err := cycle(ctx, Unlimited); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Unlimited is a Budget that is never spent.
var Unlimited Budget = unlimited{}

type unlimited struct{}

func (unlimited) Spent() bool { return false }
