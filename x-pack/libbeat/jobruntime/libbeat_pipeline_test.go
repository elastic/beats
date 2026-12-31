// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/acker"
	"github.com/elastic/beats/v7/libbeat/outputs"
	"github.com/elastic/beats/v7/libbeat/processors"
	_ "github.com/elastic/beats/v7/libbeat/processors/actions" // drop_event and add_fields
	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/pipeline"
	"github.com/elastic/beats/v7/libbeat/publisher/processing"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// These tests run a job against the libbeat publisher pipeline, as a Beat
// would supply it, to check that its clients report events the way the
// job pipeline counts them.

// heldOutput is an output that acknowledges every batch, or, while held,
// keeps the batches until it is released. It records the events it is given.
type heldOutput struct {
	mu      sync.Mutex
	held    bool
	batches []publisher.Batch
	events  []beat.Event
}

func (o *heldOutput) Publish(_ context.Context, b publisher.Batch) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, e := range b.Events() {
		o.events = append(o.events, e.Content)
	}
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

func (o *heldOutput) received() []beat.Event {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.events)
}

func (o *heldOutput) Close() error   { return nil }
func (o *heldOutput) String() string { return "held" }

// newLibbeatPipeline returns a publisher pipeline built as a Beat builds
// it, with the Beat's processing support: clients' processors, fields and
// tags run in it, and it adds the fields a Beat adds to every event.
func newLibbeatPipeline(t *testing.T, out outputs.Client, queueEvents int) *pipeline.Pipeline {
	t.Helper()
	info := beat.Info{Beat: "testbeat", Logger: logp.NewNopLogger()}
	support, err := processing.MakeDefaultBeatSupport(true)(info, info.Logger, conf.NewConfig())
	require.NoError(t, err)
	t.Cleanup(func() { _ = support.Close() })
	queue := conf.Namespace{}
	require.NoError(t, queue.Unpack(conf.MustNewConfigFrom(map[string]any{
		"mem": map[string]any{"events": queueEvents, "flush.min_events": 1, "flush.timeout": 0},
	})))
	p, err := pipeline.New(
		info,
		pipeline.Monitors{},
		queue,
		outputs.Group{Clients: []outputs.Client{out}, BatchSize: 10},
		pipeline.Settings{Processors: support},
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
			// Acknowledge everything only well after the input
			// returned: the job must wait for it.
			time.Sleep(200 * time.Millisecond)
			out.release()
		}()
		rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: time.Minute}, testInput{
			listener: listener,
			cycle: func(_ context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
				for i := range 25 {
					e := event(i)
					e.Private = i + 1
					publish(e)
				}
				return schedule.Exhausted, nil
			},
		}.run())

		require.NoError(t, rep.Err)
		assert.EqualValues(t, 25, rep.Published)
		assert.EqualValues(t, 25, rep.Acked)
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 25, cursor, "the last event's cursor is written before the job returns")
	})

	t.Run("an input blocked on a full queue is released when the job ends", func(t *testing.T) {
		out := &heldOutput{held: true}
		p := newLibbeatPipeline(t, out, 32)

		const (
			budget          = 100 * time.Millisecond
			shutdownTimeout = 100 * time.Millisecond
		)
		input := testInput{
			listener: acker.Counting(func(int) {}),
			cycle: func(ctx context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
				for i := 0; ctx.Err() == nil; i++ {
					publish(event(i))
				}
				return schedule.Exhausted, nil
			},
		}.run()
		returned := make(chan struct{})
		// Its events are acknowledged after the job ended, and maybe after
		// the test: log to the observer only.
		log, logs := logptest.NewTestingLoggerWithObserver(t, "")
		start := time.Now()
		rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: log, Pipeline: p, Budget: budget, ShutdownTimeout: shutdownTimeout}, func(ctx context.Context, env Env) error {
			defer close(returned)
			return input(ctx, env)
		})

		// The input is blocked publishing when its budget is spent, so it
		// reaches no safe point: the job cancels it at the end of its
		// shutdown timeout.
		require.ErrorContains(t, rep.Err, "the input did not stop")
		assert.Equal(t, TimedOut, rep.Result)
		assert.Less(t, time.Since(start), budget+shutdownTimeout+time.Second)

		// Closing the job's clients releases the publish, though its client
		// has an EventListener, so the input returns while the output still
		// holds every event.
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatal("the cancelled input is still blocked publishing")
		}

		// The events the job left in the queue are delivered once the output
		// takes events again.
		out.release()
		unacked := int(rep.Published - rep.Acked)
		assert.Eventually(t, func() bool {
			late := 0
			for _, entry := range logs.FilterMessageSnippet("Events acknowledged after the job ended: ").All() {
				n, _ := strconv.Atoi(strings.TrimPrefix(entry.Message, "Events acknowledged after the job ended: "))
				late += n
			}
			return late >= unacked
		}, 10*time.Second, 10*time.Millisecond, "the %d events left in the queue were not acknowledged", unacked)
	})

	t.Run("the client's processors run behind the job pipeline", func(t *testing.T) {
		out := &heldOutput{}
		p := newLibbeatPipeline(t, out, 100)

		// As Filebeat sets them from an input's processors, fields and
		// tags settings.
		procs, err := processors.New(processors.PluginConfig{
			conf.MustNewConfigFrom(map[string]any{
				"drop_event": map[string]any{"when": map[string]any{"equals": map[string]any{"drop": true}}},
			}),
			conf.MustNewConfigFrom(map[string]any{
				"add_fields": map[string]any{"target": "", "fields": map[string]any{"processed": true}},
			}),
		}, logp.NewNopLogger())
		require.NoError(t, err)
		clientProcessing := beat.ProcessingConfig{
			Processor:     procs,
			EventMetadata: mapstr.EventMetadata{Tags: []string{"from-job"}},
		}

		rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: time.Minute}, func(ctx context.Context, env Env) error {
			client, err := env.Pipeline.ConnectWith(beat.ClientConfig{
				Processing:    clientProcessing,
				EventListener: acker.Counting(func(int) {}),
			})
			if err != nil {
				return err
			}
			defer client.Close()
			return env.Scheduler.Run(ctx, time.Minute, func(context.Context, schedule.Budget) (schedule.Outcome, error) {
				client.Publish(event(0))
				client.Publish(dropped())
				client.Publish(event(1))
				client.Publish(dropped())
				client.Publish(event(2))
				return schedule.Exhausted, nil
			})
		})

		require.NoError(t, rep.Err)
		assert.EqualValues(t, 3, rep.Published)
		assert.EqualValues(t, 2, rep.Dropped)
		assert.EqualValues(t, 3, rep.Acked)

		received := out.received()
		require.Len(t, received, 3)
		for _, e := range received {
			assert.Equal(t, true, e.Fields["processed"], "added by the client's add_fields")
			assert.Equal(t, []string{"from-job"}, e.Fields["tags"], "added from the client's event metadata")
			assert.Contains(t, e.Fields, "agent", "added by the Beat's processing")
			assert.NotContains(t, e.Fields, "drop")
		}
	})
}
