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

func TestPeriodic(t *testing.T) {
	const interval = 20 * time.Millisecond

	t.Run("runs a cycle now and then an interval after each ends, without a budget", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		var starts, ends []time.Time
		err := Context{}.SchedulePeriodic(ctx, interval, func(_ context.Context, b Budget) (RunResult, error) {
			assert.False(t, b.Spent())
			starts = append(starts, time.Now())
			time.Sleep(interval / 2)
			ends = append(ends, time.Now())
			if len(starts) == 3 {
				cancel()
			}
			return RunResult{Outcome: OutcomeExhausted}, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, starts, 3)
		assert.Less(t, starts[0].Sub(start), interval, "the first cycle runs at once")
		for i := 1; i < len(starts); i++ {
			assert.GreaterOrEqual(t, starts[i].Sub(ends[i-1]), interval)
		}
	})

	t.Run("carries on after a recoverable error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var cycles int
		err := Context{}.SchedulePeriodic(ctx, time.Millisecond, func(context.Context, Budget) (RunResult, error) {
			cycles++
			if cycles == 3 {
				cancel()
			}
			return RunResult{Outcome: OutcomeMore, Err: errors.New("receive failed")}, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 3, cycles)
	})

	t.Run("stops on a cycle error", func(t *testing.T) {
		var cycles int
		errFatal := errors.New("fatal")
		err := Context{}.SchedulePeriodic(t.Context(), time.Millisecond, func(context.Context, Budget) (RunResult, error) {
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
		err := Context{}.SchedulePeriodic(ctx, time.Hour, func(context.Context, Budget) (RunResult, error) {
			cycles++
			time.AfterFunc(interval, cancel)
			return RunResult{Outcome: OutcomeExhausted}, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, cycles)
	})
}
