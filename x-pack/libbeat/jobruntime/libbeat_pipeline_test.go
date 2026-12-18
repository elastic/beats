// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/acker"
	"github.com/elastic/beats/v7/libbeat/outputs"
	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/pipeline"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// These tests run a job against the libbeat publisher pipeline, as a Beat
// would supply it, to check that its clients report events the way the
// job pipeline counts them.

// heldOutput is an output that acknowledges every batch, or, while held,
// keeps the batches until it is released.
type heldOutput struct {
	mu      sync.Mutex
	held    bool
	batches []publisher.Batch
}

func (o *heldOutput) Publish(_ context.Context, b publisher.Batch) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.held {
		o.batches = append(o.batches, b)
		return nil
	}
	b.ACK()
	return nil
}

func (o *heldOutput) release() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.held = false
	for _, b := range o.batches {
		b.ACK()
	}
	o.batches = nil
}

func (o *heldOutput) Close() error   { return nil }
func (o *heldOutput) String() string { return "held" }

func newLibbeatPipeline(t *testing.T, out outputs.Client, queueEvents int) *pipeline.Pipeline {
	t.Helper()
	queue := conf.Namespace{}
	require.NoError(t, queue.Unpack(conf.MustNewConfigFrom(map[string]any{
		"mem": map[string]any{"events": queueEvents, "flush.min_events": 1, "flush.timeout": 0},
	})))
	p, err := pipeline.New(
		beat.Info{Logger: logp.NewNopLogger()},
		pipeline.Monitors{},
		queue,
		outputs.Group{Clients: []outputs.Client{out}, BatchSize: 10},
		pipeline.Settings{},
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Disconnect(ctx)
	})
	return p
}

func TestRunWithLibbeatPipeline(t *testing.T) {
	t.Run("the job ends once every event is acknowledged and its cursor written", func(t *testing.T) {
		out := &heldOutput{held: true}
		p := newLibbeatPipeline(t, out, 100)

		var (
			mu     sync.Mutex
			cursor int
		)
		listener := acker.EventPrivateReporter(func(_ int, private []any) {
			mu.Lock()
			defer mu.Unlock()
			cursor, _ = private[len(private)-1].(int)
		})
		go func() {
			// Acknowledge everything only well after the component
			// returned: the job must wait for it.
			time.Sleep(200 * time.Millisecond)
			out.release()
		}()
		rep := Run(t.Context(), Job{Pipeline: p, Budget: time.Minute}, component{
			listener: listener,
			cycle: func(_ context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
				for i := range 25 {
					e := event(i)
					e.Private = i + 1
					publish(e)
				}
				return schedule.Exhausted, nil
			},
		}.input())

		require.NoError(t, rep.Err)
		assert.True(t, rep.Complete())
		assert.EqualValues(t, 25, rep.Published)
		assert.EqualValues(t, 25, rep.Acked)
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 25, cursor, "the last event's cursor is written before the job returns")
	})

	t.Run("a component blocked on a full queue does not hold the job past its drain timeout", func(t *testing.T) {
		out := &heldOutput{held: true}
		p := newLibbeatPipeline(t, out, 32)
		defer out.release() // lets the abandoned component return

		const (
			budget       = 100 * time.Millisecond
			hardStop     = 100 * time.Millisecond
			drainTimeout = 100 * time.Millisecond
		)
		start := time.Now()
		rep := Run(t.Context(), Job{Pipeline: p, Budget: budget, HardStop: hardStop, DrainTimeout: drainTimeout}, component{
			listener: acker.Counting(func(int) {}),
			cycle: func(ctx context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
				for i := 0; ctx.Err() == nil; i++ {
					publish(event(i))
				}
				return schedule.Exhausted, nil
			},
		}.input())

		// A libbeat pipeline client with an EventListener cannot release a
		// Publish blocked on a full queue, so the component is abandoned.
		require.ErrorContains(t, rep.Err, "the component did not return")
		assert.True(t, rep.Cancelled)
		assert.False(t, rep.Drained)
		assert.Less(t, time.Since(start), budget+hardStop+drainTimeout+time.Second)
	})
}
