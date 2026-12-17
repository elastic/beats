// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// once is the scheduler of a job: it runs one cycle on a budget that ends at
// the deadline, records how the cycle ended, and ends the schedule. It does
// not wait for the component's interval; the host decides when the next job
// runs.
type once struct {
	deadline time.Time // zero: no budget

	mu       sync.Mutex
	started  bool
	finished bool
	outcome  schedule.Outcome
	err      error
}

func newOnce(deadline time.Time) *once {
	return &once{deadline: deadline}
}

// Run runs cycle once. It returns nil when the cycle finished, and ctx.Err()
// when ctx ended before or during the cycle.
//
// A cycle that returns after ctx ended did not finish, whatever it returned:
// a cancelled job closes its pipeline clients, and a closed client drops
// events without telling the component, so a cycle can reach its end with
// nothing delivered. Its result is not recorded.
func (o *once) Run(ctx context.Context, _ time.Duration, cycle schedule.Cycle) error {
	o.mu.Lock()
	if o.started {
		o.mu.Unlock()
		// Running several cycles, one per source of a component for
		// example, needs a rule to merge their results.
		return errors.New("jobruntime: a job runs one cycle")
	}
	o.started = true
	o.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	outcome, err := cycle(ctx, o)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err == nil && outcome != schedule.Exhausted && outcome != schedule.More {
		err = errors.New("the cycle ended with no outcome and no error")
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	o.finished = true
	o.outcome = outcome
	o.err = err
	return nil
}

// Spent implements schedule.Budget.
func (o *once) Spent() bool {
	return !o.deadline.IsZero() && !time.Now().Before(o.deadline)
}

type cycleResult struct {
	finished bool
	outcome  schedule.Outcome
	err      error
}

func (o *once) result() cycleResult {
	o.mu.Lock()
	defer o.mu.Unlock()
	return cycleResult{finished: o.finished, outcome: o.outcome, err: o.err}
}
