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

//go:build !nooteloutput

package pipeline

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/plog"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/memqueue"
	"github.com/elastic/beats/v7/pkg/logp"
)

// TestStalledOutputDoesNotBlockOtherReceivers runs two receivers' real output
// controllers on the shared pool. The first one's output works for a while and
// then hangs; its events end up held by in-flight batches that never complete,
// and fill the whole pool. The second receiver, whose output is healthy, must
// still be able to publish and have its events delivered, which only happens if
// the stalled batches' slots are handed back.
func TestStalledOutputDoesNotBlockOtherReceivers(t *testing.T) {
	const poolEvents = 200
	settings := memqueue.Settings{Events: poolEvents}

	var stall atomic.Bool
	stalledOutput, err := consumer.NewLogs(func(ctx context.Context, _ plog.Logs) error {
		if stall.Load() {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	require.NoError(t, err)

	var delivered atomic.Int64
	healthyOutput, err := consumer.NewLogs(func(_ context.Context, ld plog.Logs) error {
		delivered.Add(int64(ld.LogRecordCount()))
		return nil
	})
	require.NoError(t, err)

	c1, err := newOTelOutputController(
		beat.Info{Logger: logp.NewNopLogger(), LogConsumer: stalledOutput},
		monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err, "stalled receiver controller")
	defer c1.waitClose(cancelledContext(), false)

	c2, err := newOTelOutputController(
		beat.Info{Logger: logp.NewNopLogger(), LogConsumer: healthyOutput},
		monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err, "healthy receiver controller")
	defer c2.waitClose(cancelledContext(), false)

	acked := atomic.Int64{}
	prod1 := c1.queueProducer(queue.ProducerConfig{ACK: func(n int) { acked.Add(int64(n)) }})
	prod2 := c2.queueProducer(queue.ProducerConfig{})

	// While healthy, the first output completes batches, so its queue learns how
	// long they normally take.
	for i := range 20 {
		_, ok := prod1.Publish(testEvent(i))
		require.True(t, ok, "publish while healthy")
		time.Sleep(5 * time.Millisecond)
	}
	require.Eventually(t, func() bool { return acked.Load() == 20 }, 5*time.Second, 10*time.Millisecond,
		"healthy batches should be acknowledged")

	// The output hangs. Keep publishing until its queue holds the whole pool.
	stall.Store(true)
	fails := 0
	for i := 0; fails < 5; i++ {
		if _, ok := prod1.TryPublish(testEvent(1000 + i)); ok {
			fails = 0
		} else {
			fails++
		}
		time.Sleep(2 * time.Millisecond)
	}
	require.Equal(t, int64(20), acked.Load(), "the hung output must not have acknowledged anything more")

	// The healthy receiver gets its events through, and delivered.
	const events = 50
	start := time.Now()
	for i := range events {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := prod2.PublishContext(ctx, testEvent(i))
		cancel()
		require.NoError(t, err, "healthy receiver publish %d blocked by the stalled one", i)
	}
	assert.Less(t, time.Since(start), 5*time.Second, "healthy receiver was blocked for too long")
	require.Eventually(t, func() bool { return delivered.Load() == events }, 5*time.Second, 10*time.Millisecond,
		"healthy receiver's events should reach its output")

	// The stalled receiver is still held back: it cannot refill the slots it gave up.
	_, ok := prod1.TryPublish(testEvent(9999))
	assert.False(t, ok, "stalled receiver must stay blocked while its batches are outstanding")
}
