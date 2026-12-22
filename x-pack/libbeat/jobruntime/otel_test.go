// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/pdata/plog"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/acker"
	"github.com/elastic/beats/v7/libbeat/otel/otelctx"
	"github.com/elastic/beats/v7/libbeat/processors"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// recordingConsumer is a consumer.Logs that records the records it accepts,
// as body maps, and answers each call with answer, if set.
type recordingConsumer struct {
	answer func(ctx context.Context, call int) error

	mu       sync.Mutex
	calls    int
	batches  []int // the size of every call
	accepted []map[string]any
}

func (c *recordingConsumer) consumer(t *testing.T) consumer.Logs {
	t.Helper()
	logs, err := consumer.NewLogs(func(ctx context.Context, ld plog.Logs) error {
		c.mu.Lock()
		c.calls++
		call := c.calls
		c.batches = append(c.batches, ld.LogRecordCount())
		c.mu.Unlock()
		if c.answer != nil {
			if err := c.answer(ctx, call); err != nil {
				return err
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, rl := range ld.ResourceLogs().All() {
			for _, sl := range rl.ScopeLogs().All() {
				for _, lr := range sl.LogRecords().All() {
					c.accepted = append(c.accepted, lr.Body().Map().AsRaw())
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
	return logs
}

func (c *recordingConsumer) received() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.accepted...)
}

func (c *recordingConsumer) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *recordingConsumer) batchSizes() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int(nil), c.batches...)
}

// newOTelPipeline returns an OTelPipeline that retries fast, disconnected when
// the test ends.
func newOTelPipeline(t *testing.T, next consumer.Logs, edit func(*OTelSettings)) *OTelPipeline {
	t.Helper()
	s := OTelSettings{
		Info:      beat.Info{Beat: "testbeat", Version: "9.9.9", Logger: testLogger(t)},
		Consumer:  next,
		MaxBatch:  10,
		RetryInit: time.Millisecond,
		RetryMax:  5 * time.Millisecond,
	}
	if edit != nil {
		edit(&s)
	}
	p, err := NewOTelPipeline(s)
	require.NoError(t, err, "the pipeline must build")
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = p.Disconnect(ctx)
	})
	return p
}

func TestOTelPipeline(t *testing.T) {
	t.Run("a job ends once the consumer accepted every event and the cursor is written", func(t *testing.T) {
		rc := &recordingConsumer{}
		p := newOTelPipeline(t, rc.consumer(t), nil)

		var (
			mu      sync.Mutex
			cursor  int
			private []int
		)
		listener := acker.EventPrivateReporter(func(_ int, data []any) {
			mu.Lock()
			defer mu.Unlock()
			for _, d := range data {
				i, _ := d.(int)
				private = append(private, i)
			}
			cursor, _ = data[len(data)-1].(int)
		})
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

		require.NoError(t, rep.Err, "the job succeeds")
		assert.EqualValues(t, 25, rep.Published, "every event is published")
		assert.EqualValues(t, 25, rep.Acked, "every event is acknowledged")
		assert.Equal(t, Succeeded, rep.Result, "the job succeeded, its events all acknowledged")
		mu.Lock()
		assert.Equal(t, 25, cursor, "the last event's cursor is written before the job returns")
		assert.Len(t, private, 25, "every event is acknowledged once")
		mu.Unlock()

		received := rc.received()
		require.Len(t, received, 25, "the consumer receives every event")
		for i, body := range received {
			assert.EqualValues(t, i, body["i"], "events are sent in the order they were published")
		}
		for _, n := range rc.batchSizes() {
			assert.LessOrEqual(t, n, 10, "a batch carries at most MaxBatch events")
		}
		require.NoError(t, p.Disconnect(t.Context()), "nothing was abandoned")
	})

	t.Run("events carry the client's processing and the Beat's builtin fields", func(t *testing.T) {
		var gotCtx atomic.Pointer[context.Context]
		rc := &recordingConsumer{answer: func(ctx context.Context, _ int) error {
			gotCtx.Store(&ctx)
			return nil
		}}
		type destKey struct{}
		p := newOTelPipeline(t, rc.consumer(t), func(s *OTelSettings) {
			s.Decorate = func(ctx context.Context) context.Context {
				return context.WithValue(ctx, destKey{}, "tenant-a")
			}
		})

		procs, err := processors.New(processors.PluginConfig{
			conf.MustNewConfigFrom(map[string]any{
				"drop_event": map[string]any{"when": map[string]any{"equals": map[string]any{"drop": true}}},
			}),
			conf.MustNewConfigFrom(map[string]any{
				"add_fields": map[string]any{"target": "agent", "fields": map[string]any{"name": "agentless-policy"}},
			}),
		}, logp.NewNopLogger())
		require.NoError(t, err)

		rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: time.Minute}, func(ctx context.Context, env Env) error {
			client, err := env.Pipeline.ConnectWith(beat.ClientConfig{
				Processing: beat.ProcessingConfig{
					Processor:     procs,
					Meta:          mapstr.M{"pipeline": "ingest-pipeline"},
					EventMetadata: mapstr.EventMetadata{Tags: []string{"from-job"}},
				},
				EventListener: acker.Counting(func(int) {}),
			})
			if err != nil {
				return err
			}
			defer client.Close()
			return env.Scheduler.Run(ctx, time.Minute, func(context.Context, schedule.Budget) (schedule.Outcome, error) {
				e := event(0)
				e.Fields["data_stream"] = mapstr.M{"type": "logs", "dataset": "aws.cloudtrail", "namespace": "default"}
				client.Publish(e)
				client.Publish(dropped())
				return schedule.Exhausted, nil
			})
		})

		require.NoError(t, rep.Err, "the job succeeds")
		assert.EqualValues(t, 1, rep.Published, "one event is published")
		assert.EqualValues(t, 1, rep.Dropped, "one event is dropped by the processors")

		received := rc.received()
		require.Len(t, received, 1, "the consumer receives the event the processors kept")
		body := received[0]
		assert.Equal(t, []any{"from-job"}, body["tags"], "tags come from the client's event metadata")
		agent, _ := body["agent"].(map[string]any)
		assert.Equal(t, "agentless-policy", agent["name"], "the builtin agent fields do not overwrite the input's")
		assert.Equal(t, "testbeat", agent["type"], "the builtin agent fields are added")
		assert.Contains(t, body, "ecs", "ecs.version is added")
		assert.Contains(t, body, "@timestamp", "the mapping adds @timestamp")

		ctxPtr := gotCtx.Load()
		require.NotNil(t, ctxPtr, "the consumer was called")
		assert.Equal(t, "tenant-a", (*ctxPtr).Value(destKey{}), "Decorate adds to the consumer's context")
		assert.Equal(t, "9.9.9", otelctx.GetBeatVersion(*ctxPtr), "the Beat metadata is on the consumer's context")
	})

	t.Run("a batch refused with a permanent error is dropped and acknowledged", func(t *testing.T) {
		rc := &recordingConsumer{answer: func(_ context.Context, call int) error {
			if call == 1 {
				return consumererror.NewPermanent(errors.New("cannot decode"))
			}
			return nil
		}}
		p := newOTelPipeline(t, rc.consumer(t), nil)

		rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: time.Minute}, testInput{
			listener: acker.Counting(func(int) {}),
			cycle:    publishN(15),
		}.run())

		require.NoError(t, rep.Err, "the job succeeds, as Filebeat goes on past events its output refuses for good")
		assert.EqualValues(t, 15, rep.Acked, "the dropped batch is acknowledged")
		first := rc.batchSizes()[0]
		assert.EqualValues(t, first, p.PermanentlyDropped(), "the first batch is dropped")
		assert.Len(t, rc.received(), 15-first, "the batches after it are delivered")
	})

	t.Run("a batch that fails with a retryable error is sent again", func(t *testing.T) {
		rc := &recordingConsumer{answer: func(_ context.Context, call int) error {
			if call <= 3 {
				return errors.New("connection refused")
			}
			return nil
		}}
		p := newOTelPipeline(t, rc.consumer(t), nil)

		rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: time.Minute}, testInput{
			listener: acker.Counting(func(int) {}),
			cycle:    publishN(5),
		}.run())

		require.NoError(t, rep.Err, "the job succeeds once the batch is accepted")
		assert.EqualValues(t, 5, rep.Acked, "every event is acknowledged")
		received := rc.received()
		require.Len(t, received, 5, "every event is delivered once")
		for i, body := range received {
			assert.EqualValues(t, i, body["i"], "a retried batch keeps its place")
		}
		assert.GreaterOrEqual(t, rc.callCount(), 4, "three failed attempts, then the batches that succeeded")
		assert.Zero(t, p.PermanentlyDropped(), "nothing is dropped")
	})

	t.Run("a consumer that never accepts does not hold the job past its shutdown timeout", func(t *testing.T) {
		for name, answer := range map[string]func(context.Context, int) error{
			"failing":       func(context.Context, int) error { return errors.New("no route to host") },
			"not answering": func(ctx context.Context, _ int) error { <-ctx.Done(); return ctx.Err() },
		} {
			t.Run(name, func(t *testing.T) {
				rc := &recordingConsumer{answer: answer}
				// A small queue, so the input ends up blocked publishing.
				p := newOTelPipeline(t, rc.consumer(t), func(s *OTelSettings) { s.MaxQueued = 20 })

				var acked atomic.Int64
				const (
					budget          = 100 * time.Millisecond
					shutdownTimeout = 200 * time.Millisecond
				)
				input := testInput{
					listener: acker.Counting(func(n int) { acked.Add(int64(n)) }),
					cycle: func(ctx context.Context, budget schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
						for i := 0; ; i++ {
							if budget.Spent() {
								return schedule.More, nil
							}
							if ctx.Err() != nil {
								return schedule.More, ctx.Err()
							}
							publish(event(i))
						}
					},
				}.run()
				returned := make(chan struct{})
				start := time.Now()
				rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget, ShutdownTimeout: shutdownTimeout}, func(ctx context.Context, env Env) error {
					defer close(returned)
					return input(ctx, env)
				})

				// The input is blocked publishing when its budget is spent,
				// so it reaches no safe point: the job cancels it at the end
				// of its shutdown timeout.
				require.ErrorContains(t, rep.Err, "the input did not stop", "the job fails")
				// Unlike on a libbeat pipeline, cancelling the job releases
				// the input's publish, so the input returns without waiting
				// for the consumer.
				select {
				case <-returned:
				case <-time.After(5 * time.Second):
					t.Fatal("the cancelled input is still blocked publishing")
				}
				assert.Equal(t, TimedOut, rep.Result, "the job timed out")
				assert.Zero(t, rep.Acked, "nothing is acknowledged")
				assert.Less(t, time.Since(start), budget+shutdownTimeout+time.Second, "the job ends within its budget and shutdown timeout")

				// The host disconnects the pipeline after the job: that
				// ends the retries at once.
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				disconnected := time.Now()
				err := p.Disconnect(ctx)
				require.ErrorContains(t, err, "abandoned", "the queued events are abandoned")
				assert.Less(t, time.Since(disconnected), time.Second, "Disconnect cancels the sends in progress")
				assert.Zero(t, acked.Load(), "an abandoned event is never acknowledged")
			})
		}
	})

	t.Run("PublishContext gives up waiting for room when its context ends", func(t *testing.T) {
		release := make(chan struct{})
		rc := &recordingConsumer{answer: func(ctx context.Context, _ int) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		// The batch being sent counts in the queue until it is accepted.
		p := newOTelPipeline(t, rc.consumer(t), func(s *OTelSettings) { s.MaxBatch, s.MaxQueued = 1, 2 })

		var added atomic.Int64
		client, err := p.ConnectWith(beat.ClientConfig{EventListener: &addCounter{added: &added}})
		require.NoError(t, err)
		cp, ok := client.(beat.ContextPublisher)
		require.True(t, ok, "clients implement beat.ContextPublisher")

		require.NoError(t, cp.PublishContext(t.Context(), event(0)), "the first event is being sent")
		require.NoError(t, cp.PublishContext(t.Context(), event(1)), "the second event fills the queue")
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		assert.ErrorIs(t, cp.PublishContext(ctx, event(2)), context.DeadlineExceeded, "the third event finds no room")
		assert.EqualValues(t, 2, added.Load(), "the listener only sees queued events")

		require.NoError(t, client.Close())
		assert.ErrorIs(t, cp.PublishContext(t.Context(), event(3)), beat.ErrClientClosed, "a closed client accepts nothing")
		close(release)
		require.NoError(t, p.Disconnect(t.Context()), "the queued events are sent")
		assert.Len(t, rc.received(), 2, "both queued events are delivered")
	})

	t.Run("closed clients are forgotten", func(t *testing.T) {
		rc := &recordingConsumer{}
		p := newOTelPipeline(t, rc.consumer(t), nil)
		for i := range 50 {
			c, err := p.Connect()
			require.NoError(t, err)
			c.Publish(event(i))
			require.NoError(t, c.Close())
		}
		assert.Eventually(t, func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			return len(p.clients) == 0
		}, 5*time.Second, 5*time.Millisecond, "each client is dropped once it sent its events")
		assert.Len(t, rc.received(), 50, "every event is delivered")

		require.NoError(t, p.Disconnect(t.Context()))
		_, err := p.Connect()
		assert.Error(t, err, "a disconnected pipeline accepts no clients")
	})
}

// addCounter is an EventListener that counts the events added to it.
type addCounter struct {
	added *atomic.Int64
}

func (l *addCounter) AddEvent(_ beat.Event, published bool) {
	if published {
		l.added.Add(1)
	}
}
func (l *addCounter) ACKEvents(int) {}
func (l *addCounter) ClientClosed() {}
