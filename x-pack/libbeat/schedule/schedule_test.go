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

func TestOnce(t *testing.T) {
	const (
		interval = time.Minute // the component's interval; Once ignores it
		budget   = 10 * time.Second
		step     = 3 * time.Second
	)

	t.Run("runs one cycle on a budget spent at the deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			once := NewOnce(start.Add(budget))
			var steps int
			err := once.Run(t.Context(), interval, func(_ context.Context, budget Budget) (Outcome, error) {
				for !budget.Spent() {
					time.Sleep(step)
					steps++
				}
				return More, nil
			})
			require.NoError(t, err)
			assert.Equal(t, 4, steps, "the budget is spent after the fourth step")
			assert.Equal(t, 4*step, time.Since(start), "returns after the cycle, without waiting for the interval")
			res, finished := once.Result()
			assert.True(t, finished)
			assert.Equal(t, Result{Outcome: More}, res)
		})
	})

	t.Run("without a deadline the budget is never spent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			once := NewOnce(time.Time{})
			err := once.Run(t.Context(), interval, func(_ context.Context, budget Budget) (Outcome, error) {
				time.Sleep(24 * time.Hour)
				assert.False(t, budget.Spent())
				return Exhausted, nil
			})
			require.NoError(t, err)
			res, finished := once.Result()
			assert.True(t, finished)
			assert.Equal(t, Result{Outcome: Exhausted}, res)
		})
	})

	t.Run("records the error that ended the cycle", func(t *testing.T) {
		once := NewOnce(time.Time{})
		receiveErr := errors.New("receive failed")
		err := once.Run(t.Context(), interval, func(context.Context, Budget) (Outcome, error) {
			return 0, receiveErr
		})
		require.NoError(t, err, "the schedule ended after its cycle")
		res, finished := once.Result()
		assert.True(t, finished)
		assert.Zero(t, res.Outcome)
		require.ErrorIs(t, res.Err, receiveErr)
	})

	t.Run("a cycle with no outcome and no error failed", func(t *testing.T) {
		once := NewOnce(time.Time{})
		require.NoError(t, once.Run(t.Context(), interval, func(context.Context, Budget) (Outcome, error) {
			return 0, nil
		}))
		res, finished := once.Result()
		assert.True(t, finished)
		require.EqualError(t, res.Err, "the cycle ended with no outcome and no error")
	})

	t.Run("a cycle that returns after ctx ended is not recorded", func(t *testing.T) {
		once := NewOnce(time.Time{})
		ctx, cancel := context.WithCancel(t.Context())
		err := once.Run(ctx, interval, func(context.Context, Budget) (Outcome, error) {
			cancel()
			return Exhausted, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		_, finished := once.Result()
		assert.False(t, finished)
	})

	t.Run("does not run a cycle once ctx has ended", func(t *testing.T) {
		once := NewOnce(time.Time{})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := once.Run(ctx, interval, func(context.Context, Budget) (Outcome, error) {
			t.Fatal("no cycle runs")
			return Exhausted, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		_, finished := once.Result()
		assert.False(t, finished)
	})

	t.Run("runs one cycle only", func(t *testing.T) {
		once := NewOnce(time.Time{})
		var cycles int
		cycle := func(context.Context, Budget) (Outcome, error) {
			cycles++
			return Exhausted, nil
		}
		require.NoError(t, once.Run(t.Context(), interval, cycle))
		require.EqualError(t, once.Run(t.Context(), interval, cycle), "schedule: Once runs one cycle")
		assert.Equal(t, 1, cycles)
	})
}
