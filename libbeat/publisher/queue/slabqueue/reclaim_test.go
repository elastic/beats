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

package slabqueue

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

func withReclaim(t *testing.T, mode reclaimModeT, age time.Duration) {
	t.Helper()
	prev := reclaimDefaults
	reclaimDefaults.mode, reclaimDefaults.fixedAge = mode, age
	t.Cleanup(func() { reclaimDefaults = prev })
}

// stalledPool returns a pool whose "stalled" queue has every slot held by
// in-flight batches that were freed (as the pipeline does) and never completed.
func stalledPool(t *testing.T, events int) (*Pool[int], *Queue[int], *Queue[int], []queue.Batch[int], *atomic.Int64) {
	t.Helper()
	pool := NewPool[int](Settings{Events: events}, nil)
	t.Cleanup(pool.Shutdown)
	stalled, healthy := pool.Connect(), pool.Connect()
	stalled.SetTarget(events)
	healthy.SetTarget(events)
	var acked atomic.Int64
	ps := stalled.Producer(queue.ProducerConfig{ACK: func(n int) { acked.Add(int64(n)) }})
	for i := range events {
		_, ok := ps.TryPublish(i)
		require.True(t, ok, "publish %d", i)
	}
	var batches []queue.Batch[int]
	for stalled.count > 0 {
		b, err := stalled.TryGet(100)
		require.NoError(t, err, "TryGet")
		b.FreeEntries()
		batches = append(batches, b)
	}
	return pool, stalled, healthy, batches, &acked
}

// A queue whose in-flight batches never complete must not pin the pool: after
// they have been outstanding for the threshold, another queue can publish.
func TestStalledInflightBatchesAreReclaimed(t *testing.T) {
	withReclaim(t, reclaimFixed, 50*time.Millisecond)
	pool, stalled, healthy, batches, acked := stalledPool(t, 400)
	ph := healthy.Producer(queue.ProducerConfig{})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := ph.PublishContext(ctx, 1)
	require.NoError(t, err, "healthy publish must succeed once stalled slots are reclaimed")
	assert.Greater(t, time.Since(start), 40*time.Millisecond, "should have waited for the threshold")
	assert.Greater(t, OverflowNow(pool), int64(0), "slots were handed back early")

	// The stalled queue is still charged for its events, so it cannot refill.
	_, ok := stalled.Producer(queue.ProducerConfig{}).TryPublish(-1)
	assert.False(t, ok, "stalled queue must stay blocked while its batches are outstanding")

	// Completing the batches later acknowledges every event exactly once.
	for _, b := range batches {
		b.Done()
	}
	assert.Equal(t, int64(400), acked.Load(), "all events acknowledged after late Done")
	assert.Equal(t, int64(0), OverflowNow(pool), "overflow returns to zero")
	assert.Equal(t, int64(1), healthy.live.Load(), "healthy queue's single event is still live")
}

// Batches that were not freed still hold event data in their slots and must not
// be handed back.
func TestUnfreedBatchesAreNotReclaimed(t *testing.T) {
	withReclaim(t, reclaimFixed, 20*time.Millisecond)
	pool := NewPool[int](Settings{Events: 100}, nil)
	defer pool.Shutdown()
	stalled, healthy := pool.Connect(), pool.Connect()
	stalled.SetTarget(100)
	healthy.SetTarget(100)
	ps := stalled.Producer(queue.ProducerConfig{})
	for i := range 100 {
		_, ok := ps.TryPublish(i)
		require.True(t, ok)
	}
	b, err := stalled.TryGet(100)
	require.NoError(t, err)
	require.NotNil(t, b)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err = healthy.Producer(queue.ProducerConfig{}).PublishContext(ctx, 1)
	assert.ErrorIs(t, err, context.DeadlineExceeded, "unfreed batch must keep its slots")
	assert.Equal(t, int64(0), OverflowNow(pool), "nothing was released")
	assert.Equal(t, 0, b.Entry(0), "event data intact")
	b.Done()
}

// The early-release overflow is capped at the pool size.
func TestReclaimOverflowIsCapped(t *testing.T) {
	withReclaim(t, reclaimFixed, 20*time.Millisecond)
	pool, _, healthy, batches, _ := stalledPool(t, 200)
	ph := healthy.Producer(queue.ProducerConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for i := range 200 {
		_, err := ph.PublishContext(ctx, i)
		require.NoError(t, err, "publish %d", i)
	}
	assert.LessOrEqual(t, OverflowNow(pool), int64(200), "overflow never exceeds the pool")
	for _, b := range batches {
		b.Done()
	}
	assert.Equal(t, int64(0), OverflowNow(pool))
}

func TestLatencyEstimatorLearns(t *testing.T) {
	var e latencyEstimator
	_, ok := e.timeout()
	assert.False(t, ok, "no estimate before samples")
	for range 20 {
		e.observe(int64(100 * time.Millisecond))
	}
	rto, ok := e.timeout()
	require.True(t, ok, "estimate after samples")
	assert.InDelta(t, float64(100*time.Millisecond), float64(rto), float64(30*time.Millisecond), "steady latency gives about that latency")
	e.observe(int64(2 * time.Second)) // a slow but successful batch raises it
	rto2, _ := e.timeout()
	assert.Greater(t, rto2, rto, "a late completion raises the estimate")
}

// A producer starved by another queue's slow (not stalled) output must not wait
// for that output's learned latency: after the starvation wait it is given the
// slots of batches that are merely old.
func TestStarvedProducerGetsSlotsFromOldBatches(t *testing.T) {
	for _, tc := range []struct {
		name        string
		starveAfter time.Duration
		wantWait    bool
	}{
		{"starvation rule on", 100 * time.Millisecond, true},
		{"starvation rule off", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := reclaimDefaults
			reclaimDefaults.mode = reclaimLearned
			reclaimDefaults.unknownAge = time.Hour // as if the latency learned is huge
			reclaimDefaults.starveAfter = tc.starveAfter
			t.Cleanup(func() { reclaimDefaults = prev })

			pool, _, healthy, batches, acked := stalledPool(t, 400)
			ph := healthy.Producer(queue.ProducerConfig{})
			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := ph.PublishContext(ctx, 1)
			if tc.wantWait {
				require.NoError(t, err, "starved producer must get a slot")
				assert.GreaterOrEqual(t, time.Since(start), 90*time.Millisecond, "it should wait out the starvation period first")
				assert.Greater(t, OverflowNow(pool), int64(0), "slots were handed back")
			} else {
				assert.ErrorIs(t, err, context.DeadlineExceeded, "without the rule the batches are not stale yet")
			}
			for _, b := range batches {
				b.Done()
			}
			assert.Equal(t, int64(400), acked.Load(), "every event is still acknowledged once")
			assert.Equal(t, int64(0), OverflowNow(pool), "overflow returns to zero")
		})
	}
}

// The early-release metrics must show slots borrowed from a stalled queue, a
// queue refused new events because its output is stuck, and return to zero once
// the output acknowledges again.
func TestEarlyReleaseMetrics(t *testing.T) {
	withReclaim(t, reclaimFixed, 50*time.Millisecond)
	reg := monitoring.NewRegistry()
	const events = 400
	pool := NewPool[int](Settings{Events: events}, queue.NewQueueObserver(reg))
	t.Cleanup(pool.Shutdown)
	stalled, healthy := pool.Connect(), pool.Connect()
	stalled.SetTarget(events)
	healthy.SetTarget(events)
	ps := stalled.Producer(queue.ProducerConfig{})
	for i := range events {
		_, ok := ps.TryPublish(i)
		require.True(t, ok, "publish %d", i)
	}
	var batches []queue.Batch[int]
	for stalled.count > 0 {
		b, err := stalled.TryGet(100)
		require.NoError(t, err, "TryGet")
		b.FreeEntries()
		batches = append(batches, b)
	}
	metric := func(name string) uint64 {
		return uint64(monitoring.CollectFlatSnapshot(reg, monitoring.Full, false).Ints["queue."+name])
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := healthy.Producer(queue.ProducerConfig{}).PublishContext(ctx, 1)
	require.NoError(t, err, "healthy publish must succeed once stalled slots are released")
	assert.Equal(t, uint64(events), metric("overflow.events"), "all stalled slots were released early")
	assert.Positive(t, metric("overflow.released_batches"), "released batches are counted")

	_, ok := ps.TryPublish(-1)
	assert.False(t, ok, "the stalled queue must not refill the slots released from it")
	assert.Equal(t, uint64(1), metric("blocked_queues"), "the stalled queue is counted as blocked")

	for _, b := range batches {
		b.Done()
	}
	assert.Equal(t, uint64(0), metric("overflow.events"), "late acknowledgements return the overflow to zero")
	_, ok = ps.TryPublish(-1)
	assert.True(t, ok, "the queue publishes again once its output acknowledges")
	assert.Equal(t, uint64(0), metric("blocked_queues"), "the queue is no longer blocked")
}
