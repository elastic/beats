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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errRecoverable = errors.New("receive failed")

// cycleTimes returns a cycle that records when it ran and cancels ctx after n
// cycles, returning res every time.
func cycleTimes(cancel context.CancelFunc, n int, res RunResult, times *[]time.Time) Cycle {
	return func(_ context.Context, b Budget) (RunResult, error) {
		if b.Spent() || b.Remaining() < 24*time.Hour {
			panic("Periodic must not give a cycle a budget")
		}
		*times = append(*times, time.Now())
		if len(*times) == n {
			cancel()
		}
		return res, nil
	}
}

func TestPeriodic(t *testing.T) {
	for _, afterEnd := range []bool{false, true} {
		pace := Pace{Interval: 20 * time.Millisecond, AfterEnd: afterEnd}
		name := "from start"
		if afterEnd {
			name = "after end"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("runs a cycle now and then at its pace without a budget", func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				var times []time.Time
				err := Context{}.SchedulePeriodic(ctx, pace, cycleTimes(cancel, 3, RunResult{Outcome: OutcomeExhausted}, &times))
				require.ErrorIs(t, err, context.Canceled)
				require.Len(t, times, 3)
				assert.Less(t, times[0].Sub(start), pace.Interval, "the first cycle runs at once")
				for i := 1; i < len(times); i++ {
					assert.GreaterOrEqual(t, times[i].Sub(times[i-1]), pace.Interval-2*time.Millisecond)
				}
			})

			t.Run("does not run cycles sooner than its pace for more work", func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var times []time.Time
				err := Context{}.SchedulePeriodic(ctx, pace, cycleTimes(cancel, 2, RunResult{Outcome: OutcomeMore}, &times))
				require.ErrorIs(t, err, context.Canceled)
				require.Len(t, times, 2)
				assert.GreaterOrEqual(t, times[1].Sub(times[0]), pace.Interval-2*time.Millisecond)
			})

			t.Run("waits NextRunAfter when it is longer than the pace", func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				hint := 5 * pace.Interval
				var times []time.Time
				err := Context{}.SchedulePeriodic(ctx, pace, cycleTimes(cancel, 2, RunResult{Outcome: OutcomeMore, NextRunAfter: hint}, &times))
				require.ErrorIs(t, err, context.Canceled)
				require.Len(t, times, 2)
				assert.GreaterOrEqual(t, times[1].Sub(times[0]), hint)
			})

			t.Run("ignores NextRunAfter when it is shorter than the pace", func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var times []time.Time
				err := Context{}.SchedulePeriodic(ctx, pace, cycleTimes(cancel, 2, RunResult{Outcome: OutcomeMore, NextRunAfter: time.Millisecond}, &times))
				require.ErrorIs(t, err, context.Canceled)
				require.Len(t, times, 2)
				assert.GreaterOrEqual(t, times[1].Sub(times[0]), pace.Interval-2*time.Millisecond)
			})

			t.Run("carries on after a recoverable error", func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var times []time.Time
				err := Context{}.SchedulePeriodic(ctx, pace, cycleTimes(cancel, 3, RunResult{Outcome: OutcomeMore, Err: errRecoverable}, &times))
				require.ErrorIs(t, err, context.Canceled)
				assert.Len(t, times, 3)
			})

			t.Run("stops on a cycle error", func(t *testing.T) {
				var cycles int
				errFatal := errors.New("fatal")
				err := Context{}.SchedulePeriodic(t.Context(), pace, func(context.Context, Budget) (RunResult, error) {
					cycles++
					if cycles == 2 {
						return RunResult{}, errFatal
					}
					return RunResult{Outcome: OutcomeExhausted}, nil
				})
				require.ErrorIs(t, err, errFatal)
				assert.Equal(t, 2, cycles)
			})

			t.Run("stops without another cycle when cancelled during a wait", func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				var cycles int
				err := Context{}.SchedulePeriodic(ctx, pace, func(context.Context, Budget) (RunResult, error) {
					cycles++
					time.AfterFunc(pace.Interval/2, cancel)
					return RunResult{Outcome: OutcomeExhausted, NextRunAfter: time.Hour}, nil
				})
				require.ErrorIs(t, err, context.Canceled)
				assert.Equal(t, 1, cycles)
			})
		})
	}
}

func TestOnce(t *testing.T) {
	t.Run("runs one cycle on its budget and records the result", func(t *testing.T) {
		once := NewOnce(time.Now().Add(-time.Second))
		var cycles int
		err := Context{Scheduler: once}.Schedule(t.Context(), time.Hour, func(_ context.Context, b Budget) (RunResult, error) {
			cycles++
			assert.True(t, b.Spent())
			assert.LessOrEqual(t, b.Remaining(), time.Duration(0))
			return RunResult{Outcome: OutcomeMore, Reason: "budget spent"}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, cycles)
		res, ran := once.Result()
		assert.True(t, ran)
		assert.Equal(t, RunResult{Outcome: OutcomeMore, Reason: "budget spent"}, res)
	})

	t.Run("a budget before its deadline is not spent", func(t *testing.T) {
		once := NewOnce(time.Now().Add(time.Hour))
		assert.False(t, once.Spent())
		assert.Greater(t, once.Remaining(), 59*time.Minute)
	})

	t.Run("a zero deadline is no budget", func(t *testing.T) {
		once := NewOnce(time.Time{})
		assert.False(t, once.Spent())
		assert.Greater(t, once.Remaining(), 24*time.Hour)
	})

	t.Run("a cycle that returns after its context ended is not recorded", func(t *testing.T) {
		once := NewOnce(time.Time{})
		ctx, cancel := context.WithCancel(t.Context())
		err := once.Run(ctx, Pace{}, func(context.Context, Budget) (RunResult, error) {
			cancel()
			return RunResult{Outcome: OutcomeExhausted, Reason: "queue empty"}, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		_, ran := once.Result()
		assert.False(t, ran)
	})

	t.Run("a failed cycle is not recorded", func(t *testing.T) {
		once := NewOnce(time.Time{})
		errFatal := errors.New("fatal")
		err := once.Run(t.Context(), Pace{}, func(context.Context, Budget) (RunResult, error) {
			return RunResult{Outcome: OutcomeExhausted}, errFatal
		})
		require.ErrorIs(t, err, errFatal)
		_, ran := once.Result()
		assert.False(t, ran)
	})

	t.Run("merges the results of several sources", func(t *testing.T) {
		once := NewOnce(time.Time{})
		run := func(r RunResult) {
			require.NoError(t, once.Run(t.Context(), Pace{}, func(context.Context, Budget) (RunResult, error) { return r, nil }))
		}
		run(RunResult{Outcome: OutcomeExhausted, NextRunAfter: time.Hour})
		run(RunResult{Outcome: OutcomeMore, Reason: "rate limited", NextRunAfter: time.Minute})
		run(RunResult{Outcome: OutcomeExhausted, NextRunAfter: 2 * time.Minute, Err: errRecoverable})
		run(RunResult{Outcome: OutcomeExhausted, NextRunAfter: time.Hour, Err: errors.New("later")})
		res, ran := once.Result()
		require.True(t, ran)
		assert.Equal(t, RunResult{Outcome: OutcomeMore, Reason: "rate limited", NextRunAfter: time.Minute, Err: errRecoverable}, res)

		// A source with no opinion on when to run next is not held back.
		run(RunResult{Outcome: OutcomeExhausted})
		res, _ = once.Result()
		assert.Equal(t, time.Duration(0), res.NextRunAfter)
	})
}

func TestRunOutcomeString(t *testing.T) {
	assert.Equal(t, "unset", OutcomeUnset.String())
	assert.Equal(t, "exhausted", OutcomeExhausted.String())
	assert.Equal(t, "more", OutcomeMore.String())
}
