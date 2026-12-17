// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package schedule

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests run in a synctest bubble: time is fake and advances only when
// every goroutine in the bubble is blocked, so intervals are exact.

func TestPeriodic(t *testing.T) {
	const (
		interval  = 10 * time.Second
		cycleTime = 3 * time.Second
	)

	t.Run("runs a cycle now and then an interval after each ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start := time.Now()
			var starts []time.Duration
			err := Periodic.Run(ctx, interval, func(context.Context, Budget) (Outcome, error) {
				starts = append(starts, time.Since(start))
				time.Sleep(cycleTime)
				if len(starts) == 3 {
					cancel()
				}
				return Exhausted, nil
			})
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, []time.Duration{
				0,
				cycleTime + interval,
				2 * (cycleTime + interval),
			}, starts)
			assert.Equal(t, 3*cycleTime+2*interval, time.Since(start), "returns when cancelled, without waiting another interval")
		})
	})

	t.Run("stops without another cycle when cancelled during a wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			start := time.Now()
			var cycles int
			err := Periodic.Run(ctx, interval, func(context.Context, Budget) (Outcome, error) {
				cycles++
				time.AfterFunc(interval/2, cancel)
				return Exhausted, nil
			})
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, 1, cycles)
			assert.Equal(t, interval/2, time.Since(start))
		})
	})

	t.Run("the budget is never spent and a failed cycle does not end the schedule", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start := time.Now()
			var cycles int
			err := Periodic.Run(ctx, interval, func(_ context.Context, budget Budget) (Outcome, error) {
				cycles++
				assert.False(t, budget.Spent())
				if cycles == 3 {
					cancel()
				}
				return 0, errors.New("cycle failed")
			})
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, 3, cycles)
			assert.Equal(t, 2*interval, time.Since(start), "the next cycle still waits for the interval")
		})
	})
}
