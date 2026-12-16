// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package schedule

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPeriodic(t *testing.T) {
	const interval = 20 * time.Millisecond

	t.Run("runs a cycle now and then an interval after each ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		var starts, ends []time.Time
		err := Periodic.Run(ctx, interval, func(context.Context) {
			starts = append(starts, time.Now())
			time.Sleep(interval / 2)
			ends = append(ends, time.Now())
			if len(starts) == 3 {
				cancel()
			}
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, starts, 3)
		assert.Less(t, starts[0].Sub(start), interval, "the first cycle runs at once")
		for i := 1; i < len(starts); i++ {
			assert.GreaterOrEqual(t, starts[i].Sub(ends[i-1]), interval)
		}
	})

	t.Run("stops without another cycle when cancelled during a wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var cycles int
		err := Periodic.Run(ctx, time.Hour, func(context.Context) {
			cycles++
			time.AfterFunc(interval, cancel)
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, cycles)
	})
}
