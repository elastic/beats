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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/plog"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/memqueue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/slabqueue"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

// nopLogConsumer is a consumer.Logs that drops every batch it receives.
func nopLogConsumer(t *testing.T) consumer.Logs {
	t.Helper()
	c, err := consumer.NewLogs(func(context.Context, plog.Logs) error { return nil })
	require.NoError(t, err)
	return c
}

// beatInfoForTest returns a beat.Info wired with a nop LogConsumer so the
// otelconsumer worker does not panic when receiving batches.
func beatInfoForTest(t *testing.T) beat.Info {
	return beat.Info{Logger: logp.NewNopLogger(), LogConsumer: nopLogConsumer(t)}
}

// beatInfoNoDrain returns a beat.Info whose LogConsumer blocks until its
// context is cancelled (which the output worker does on Close). This keeps the
// controller's background consumer and workers from acking events while a test
// inspects the queue or pool budget: nopLogConsumer acks almost immediately,
// which races budget assertions and makes them flaky. Published events stay
// live until cleanup, where waitClose cancels the worker context to release it.
func beatInfoNoDrain(t *testing.T) beat.Info {
	t.Helper()
	c, err := consumer.NewLogs(func(ctx context.Context, _ plog.Logs) error {
		<-ctx.Done()
		return ctx.Err()
	})
	require.NoError(t, err)
	return beat.Info{Logger: logp.NewNopLogger(), LogConsumer: c}
}

// monitorsForTest returns a fresh Monitors with its own metrics registry. Each
// controller must get its own registry because loadOutput registers stats
// under fixed names that would collide if reused.
func monitorsForTest() Monitors {
	return Monitors{Logger: logp.NewNopLogger(), Metrics: monitoring.NewRegistry()}
}

// sharedPoolRegistered reports whether the process-global slabqueue pool is
// currently alive (at least one receiver connected).
func sharedPoolRegistered() bool {
	otelSharedPool.Lock()
	defer otelSharedPool.Unlock()
	return otelSharedPool.pool != nil
}

func TestOTelQueueMetrics(t *testing.T) {
	// More thorough testing of queue metrics is in the queue package; here we
	// just want to make sure that they appear under the right monitoring
	// namespace.
	reg := monitoring.NewRegistry()
	settings := memqueue.Settings{Events: 1000}
	controller, err := newOTelOutputController(
		beatInfoForTest(t),
		Monitors{
			Logger:  logp.NewNopLogger(),
			Metrics: reg,
		},
		nilObserver,
		nil, // queueFactory unused on the slabqueue pool path
		settings,
	)
	require.NoError(t, err, "creating OTel output controller should succeed")
	defer controller.waitClose(context.Background(), true)
	entry := reg.Get("pipeline.queue.max_events")
	require.NotNil(t, entry, "pipeline.queue.max_events must exist")
	value, ok := entry.(*monitoring.Uint)
	require.True(t, ok, "pipeline.queue.max_events must be a *monitoring.Uint")
	assert.Equal(t, uint64(1000), value.Get(), "pipeline.queue.max_events should match the events configuration key")
}

// TestReceiversShareGlobalPool verifies that two receivers share the single
// process-global pool, matching what a production deployment sees.
func TestReceiversShareGlobalPool(t *testing.T) {
	settings := memqueue.Settings{Events: 8}

	c1, err := newOTelOutputController(
		beatInfoForTest(t),
		monitorsForTest(),
		nilObserver,
		nil, // queueFactory unused on the slabqueue pool path
		settings,
	)
	require.NoError(t, err)
	defer c1.waitClose(cancelledContext(), false)

	c2, err := newOTelOutputController(
		beatInfoForTest(t),
		monitorsForTest(),
		nilObserver,
		nil, // queueFactory unused on the slabqueue pool path
		settings,
	)
	require.NoError(t, err)
	defer c2.waitClose(cancelledContext(), false)

	assert.Same(t, c1.poolForTest(), c2.poolForTest(),
		"receivers must share the single process-global pool")
}

// TestSharedPoolBudgetIsolatesPipelines verifies that pipelines connected to
// the shared pool share a single event budget, but each pipeline has its own
// independent Queue façade so a slow consumer on one pipeline cannot block
// deliveries on another.
func TestSharedPoolBudgetIsolatesPipelines(t *testing.T) {
	const flushTimeout = time.Second
	settings := memqueue.Settings{
		Events:        5,
		MaxGetRequest: 2,
		FlushTimeout:  flushTimeout,
	}

	c1, err := newOTelOutputController(
		beatInfoNoDrain(t),
		monitorsForTest(),
		nilObserver,
		nil, // queueFactory unused on the slabqueue pool path
		settings,
	)
	require.NoError(t, err, "first controller creation should succeed")
	defer c1.waitClose(cancelledContext(), false)

	c2, err := newOTelOutputController(
		beatInfoNoDrain(t),
		monitorsForTest(),
		nilObserver,
		nil, // queueFactory unused on the slabqueue pool path
		settings,
	)
	require.NoError(t, err, "second controller creation should succeed")
	defer c2.waitClose(cancelledContext(), false)

	assert.Same(t, c1.poolForTest(), c2.poolForTest(),
		"controllers must share the same pool")

	prod1 := c1.queueProducer(queue.ProducerConfig{})
	prod2 := c2.queueProducer(queue.ProducerConfig{})

	// Fill the entire pool budget through c1, leaving zero slots for c2.
	for i := 0; i < settings.Events; i++ {
		_, ok := prod1.TryPublish(testEvent(i))
		require.True(t, ok, "TryPublish should succeed while the pool has slots")
	}

	// A further TryPublish on either producer must fail because the pool
	// budget is fully consumed.
	_, ok := prod2.TryPublish(testEvent(100))
	assert.False(t, ok, "TryPublish should fail when the shared pool budget is exhausted")
}

// TestSharedPoolGrowsToMax verifies that receivers requesting different event
// budgets no longer conflict: the shared pool grows to the largest requested
// budget and every receiver connects.
func TestSharedPoolGrowsToMax(t *testing.T) {
	c1, err := newOTelOutputController(
		beatInfoForTest(t),
		monitorsForTest(),
		nilObserver,
		nil, // queueFactory unused on the slabqueue pool path
		memqueue.Settings{Events: 5},
	)
	require.NoError(t, err, "first output controller creation should succeed")
	defer c1.waitClose(cancelledContext(), false)

	require.Equal(t, 5, c1.poolForTest().Target(), "pool starts at the first receiver's budget")

	// A second receiver asks for a larger budget. Instead of erroring on the
	// mismatch, the shared pool must grow to the maximum.
	c2, err := newOTelOutputController(
		beatInfoForTest(t),
		monitorsForTest(),
		nilObserver,
		nil,
		memqueue.Settings{Events: 10},
	)
	require.NoError(t, err, "a differing budget must grow the shared pool, not fail")
	defer c2.waitClose(cancelledContext(), false)

	require.Same(t, c1.poolForTest(), c2.poolForTest(), "both receivers share the pool")
	assert.Equal(t, 10, c1.poolForTest().Target(), "pool grows to the largest requested budget")
	assert.Equal(t, 10, c1.poolForTest().Capacity(), "growth is immediate")

	// A smaller late joiner rides the larger pool without changing the budget.
	c3, err := newOTelOutputController(
		beatInfoForTest(t),
		monitorsForTest(),
		nilObserver,
		nil,
		memqueue.Settings{Events: 3},
	)
	require.NoError(t, err)
	defer c3.waitClose(cancelledContext(), false)
	assert.Equal(t, 10, c1.poolForTest().Target(), "a smaller joiner does not shrink the pool")
}

// TestSharedPoolShrinksWhenLargestLeaves verifies that when the receiver
// holding the maximum budget leaves, the pool's target drops to the new running
// maximum (shrink converges lazily under the hood).
func TestSharedPoolShrinksWhenLargestLeaves(t *testing.T) {
	c1, err := newOTelOutputController(
		beatInfoForTest(t), monitorsForTest(), nilObserver, nil,
		memqueue.Settings{Events: 4},
	)
	require.NoError(t, err)
	defer c1.waitClose(cancelledContext(), false)

	c2, err := newOTelOutputController(
		beatInfoForTest(t), monitorsForTest(), nilObserver, nil,
		memqueue.Settings{Events: 20},
	)
	require.NoError(t, err)

	pool := c1.poolForTest()
	require.Equal(t, 20, pool.Target(), "pool sized to the larger receiver")

	// The larger receiver leaves; the budget must fall back to the smaller one.
	require.NoError(t, c2.waitClose(cancelledContext(), false))
	assert.Equal(t, 4, pool.Target(), "budget drops to the remaining receiver's request")
	assert.Eventually(t, func() bool { return pool.Capacity() == 4 }, time.Second, time.Millisecond,
		"capacity converges down to the new target once high slots are free")
}

// TestSharedPoolCapsPerReceiver verifies that, on a shared pool sized to the
// largest receiver, each receiver's own queue is still capped at its own
// requested size: the smaller receiver cannot use more than its budget even
// though the pool has room.
func TestSharedPoolCapsPerReceiver(t *testing.T) {
	c1, err := newOTelOutputController(
		beatInfoNoDrain(t), monitorsForTest(), nilObserver, nil,
		memqueue.Settings{Events: 4},
	)
	require.NoError(t, err)
	defer c1.waitClose(cancelledContext(), false)

	c2, err := newOTelOutputController(
		beatInfoNoDrain(t), monitorsForTest(), nilObserver, nil,
		memqueue.Settings{Events: 8},
	)
	require.NoError(t, err)
	defer c2.waitClose(cancelledContext(), false)

	pool := c1.poolForTest()
	require.Same(t, pool, c2.poolForTest())
	require.Equal(t, 8, pool.Target(), "pool sized to the larger receiver")

	// The small receiver (Events=4) must cap at 4 live events even though the
	// pool has 8 slots.
	p1 := c1.queueProducer(queue.ProducerConfig{})
	for i := range 4 {
		_, ok := p1.TryPublish(testEvent(i))
		require.True(t, ok, "publish %d within the small receiver's cap should succeed", i)
	}
	_, ok := p1.TryPublish(testEvent(99))
	assert.False(t, ok, "the small receiver must cap at 4 even though the pool has room")
	assert.Equal(t, 4, pool.Available(), "pool still has 4 free slots; only the per-queue cap blocked it")

	// The larger receiver (Events=8) can use the remaining pool budget.
	p2 := c2.queueProducer(queue.ProducerConfig{})
	for i := range 4 {
		_, ok := p2.TryPublish(testEvent(i))
		require.True(t, ok, "the larger receiver can use the rest of the shared pool")
	}
	assert.Equal(t, 0, pool.Available(), "pool now fully used: 4 + 4 = 8")
}

// TestNonMemQueueOptsOutOfPool verifies that a non-memory queue config
// (e.g. queue.disk in production) opts the receiver out of the slabqueue
// pool and uses the user-supplied queueFactory instead. The receiver
// controller must not be backed by a pool in this mode.
func TestNonMemQueueOptsOutOfPool(t *testing.T) {
	type fakeNonMemqueueSettings struct{ Path string }

	// On the non-mem path the controller calls queueFactory; we substitute
	// an in-memory factory so the test doesn't perform real disk I/O. The
	// point of the test is that the slabqueue pool is skipped, not what
	// the factory actually returns.
	stubFactory := memqueue.FactoryForSettings[publisher.Event](memqueue.Settings{Events: 4})
	c, err := newOTelOutputController(
		beatInfoForTest(t),
		monitorsForTest(),
		nilObserver,
		stubFactory,
		fakeNonMemqueueSettings{Path: "/tmp/dq"},
	)
	require.NoError(t, err, "non-mem queue config must take the queueFactory path")
	defer c.waitClose(cancelledContext(), false)

	assert.Nil(t, c.poolForTest(),
		"non-mem queue receiver must not be backed by an slabqueue pool")
}

// TestSharedPoolRefCount verifies that the shared pool is only shut down once
// the last pipeline disconnects.
func TestSharedPoolRefCount(t *testing.T) {
	settings := memqueue.Settings{Events: 4}

	c1, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)
	c2, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)

	pool := c1.poolForTest()
	require.Same(t, pool, c2.poolForTest(), "both controllers should share the pool")

	// First close: pool must remain alive for the second connection.
	require.NoError(t, c1.waitClose(cancelledContext(), false))
	assert.True(t, sharedPoolRegistered(), "pool must remain registered while at least one pipeline uses it")

	// Second close: pool must be torn down.
	require.NoError(t, c2.waitClose(cancelledContext(), false))
	assert.False(t, sharedPoolRegistered(), "pool must be torn down once the last pipeline disconnects")
}

// TestPipelineQueuesAreIndependent verifies that closing or stalling one
// pipeline's Queue does not block the other pipeline. We close c1's queue and
// confirm c2 can still publish through its own queue.
func TestPipelineQueuesAreIndependent(t *testing.T) {
	settings := memqueue.Settings{Events: 10}

	c1, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)
	c2, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)
	defer c2.waitClose(cancelledContext(), false)

	// Close c1's pipeline-local queue. The shared pool stays alive (c2 still
	// holds a ref) and c2's queue must remain usable.
	require.NoError(t, c1.waitClose(cancelledContext(), false))

	prod2 := c2.queueProducer(queue.ProducerConfig{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, ok := prod2.TryPublish(testEvent(1))
		assert.True(t, ok, "c2 must still be able to publish after c1 is closed")
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("c2 publish did not return; pipeline queues are not independent")
	}
}

// TestConcurrentControllerCreate stresses the acquire/release path under
// concurrency to exercise the global pool locking.
func TestConcurrentControllerCreate(t *testing.T) {
	settings := memqueue.Settings{Events: 4}

	const n = 16
	controllers := make([]*otelOutputController, n)
	infos := make([]beat.Info, n)
	mons := make([]Monitors, n)
	for i := range n {
		infos[i] = beatInfoForTest(t)
		mons[i] = monitorsForTest()
	}
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func() {
			defer wg.Done()
			c, err := newOTelOutputController(infos[i], mons[i], nilObserver, nil, settings)
			require.NoError(t, err)
			controllers[i] = c
		}()
	}
	wg.Wait()

	// All controllers should share the same pool.
	first := controllers[0].poolForTest()
	for _, c := range controllers[1:] {
		assert.Same(t, first, c.poolForTest(), "all controllers must share the same pool")
	}

	// Release all of them; the pool must end up torn down.
	for _, c := range controllers {
		require.NoError(t, c.waitClose(cancelledContext(), false))
	}
	assert.False(t, sharedPoolRegistered(), "pool must be torn down once every controller closes")
}

// TestProducerTrackingUntracksOnClose verifies that a producer the client
// closes itself is removed from the controller's tracking set, so the
// controller does not hold or re-close producers that are already gone.
func TestProducerTrackingUntracksOnClose(t *testing.T) {
	settings := memqueue.Settings{Events: 8}
	c, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)
	defer c.waitClose(cancelledContext(), false)

	prod := c.queueProducer(queue.ProducerConfig{})
	assert.Equal(t, 1, c.trackedProducerCountForTest(), "vended producer must be tracked")

	prod.Close()
	assert.Equal(t, 0, c.trackedProducerCountForTest(), "closing a producer must untrack it")

	// Close is idempotent and must not corrupt the tracking set.
	prod.Close()
	assert.Equal(t, 0, c.trackedProducerCountForTest(), "double close must be a no-op")
}

// TestWaitCloseClosesOpenProducers verifies that producers a client never
// closed are closed by the controller when the pipeline disconnects: the
// tracking set is emptied and the closed producers reject further publishes.
func TestWaitCloseClosesOpenProducers(t *testing.T) {
	settings := memqueue.Settings{Events: 8}
	c, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)

	prod := c.queueProducer(queue.ProducerConfig{})
	require.Equal(t, 1, c.trackedProducerCountForTest(), "vended producer must be tracked")

	// Disconnect the pipeline without the client closing its producer.
	require.NoError(t, c.waitClose(cancelledContext(), false))

	assert.Equal(t, 0, c.trackedProducerCountForTest(),
		"waitClose must close and untrack every still-open producer")
	_, ok := prod.TryPublish(testEvent(1))
	assert.False(t, ok, "a producer closed by waitClose must reject further publishes")
}

// TestWaitCloseGracefulSuccess verifies the graceful drain path: with this
// pipeline's events resolved, waitClose completes via success (its producers'
// ACKWaitChans close and the queue drains) before the context deadline, rather
// than via the force-close timeout path.
func TestWaitCloseGracefulSuccess(t *testing.T) {
	settings := memqueue.Settings{Events: 8}
	c, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)

	// A vended-but-unused producer: waitClose closes it (0 events, so its
	// ACKWaitChan resolves immediately) and the empty queue's Done fires at
	// once, so a graceful waitClose succeeds well within the deadline.
	c.queueProducer(queue.ProducerConfig{})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, c.waitClose(ctx, false))

	assert.NoError(t, ctx.Err(), "graceful waitClose must complete before the context deadline (success path, not timeout)")
	assert.Equal(t, 0, c.trackedProducerCountForTest(), "producers must be closed and untracked")
}

// TestWaitCloseIsBoundedByContext verifies that disconnecting a pipeline with
// still-pending events does not hang: waitClose is bounded by the context, and
// when it expires it force-closes this pipeline's queue, untracks its producers
// and releases the shared pool — without ever blocking on another pipeline.
func TestWaitCloseIsBoundedByContext(t *testing.T) {
	settings := memqueue.Settings{Events: 8}
	c1, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)
	c2, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)
	defer c2.waitClose(cancelledContext(), false)

	// Publish events into c1 that may not drain before the deadline.
	prod := c1.queueProducer(queue.ProducerConfig{})
	for i := range 4 {
		_, _ = prod.TryPublish(testEvent(i))
	}
	require.Equal(t, 1, c1.trackedProducerCountForTest(), "vended producer must be tracked")

	// An already-expired context must not cause waitClose to hang.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c1.waitClose(cancelledContext(), false)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("waitClose must be bounded by its context and not hang on pending events")
	}

	assert.Equal(t, 0, c1.trackedProducerCountForTest(), "all producers must be closed and untracked after waitClose")

	// The shared pool must remain alive for the still-connected c2.
	assert.True(t, sharedPoolRegistered(), "disconnecting one pipeline must not shut down the shared pool")
}

// TestCloseProducersClosesTracked verifies closeProducers closes and untracks
// every still-open producer (the safety-net path that runs when producers were
// not already closed earlier in waitClose).
func TestCloseProducersClosesTracked(t *testing.T) {
	settings := memqueue.Settings{Events: 4}
	c, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, settings)
	require.NoError(t, err)
	defer c.waitClose(cancelledContext(), false)

	c.queueProducer(queue.ProducerConfig{})
	require.Equal(t, 1, c.trackedProducerCountForTest(), "vended producer must be tracked")

	c.closeProducers()
	assert.Equal(t, 0, c.trackedProducerCountForTest(), "closeProducers must close and untrack tracked producers")
}

// TestNewForReceiverConnects verifies the receiver pipeline constructor wires up
// a working pipeline backed by the slabqueue pool and can be disconnected.
func TestNewForReceiverConnects(t *testing.T) {
	p, err := NewForReceiver(beatInfoForTest(t), monitorsForTest(), conf.Namespace{}, Settings{})
	require.NoError(t, err, "NewForReceiver should succeed with a default (in-memory) queue config")
	require.NotNil(t, p)

	client, err := p.ConnectWith(beat.ClientConfig{})
	require.NoError(t, err)
	require.NoError(t, client.Close())

	require.NoError(t, p.Disconnect(context.Background()))
}

// TestReceiverClientPublishContextCancel checks that a Beat receiver client can
// cancel a publish blocked on a full queue, with or without an event listener.
// The receiver pipeline wraps its producers in trackedProducer, which must
// forward PublishContext. The listener must never count the cancelled event.
func TestReceiverClientPublishContextCancel(t *testing.T) {
	const events = 32 // the smallest queue.mem.events allowed
	for _, withListener := range []bool{false, true} {
		t.Run(fmt.Sprintf("event listener %v", withListener), func(t *testing.T) {
			var queueCfg conf.Namespace
			err := conf.MustNewConfigFrom(map[string]any{
				"mem": map[string]any{"events": events, "flush.min_events": 1},
			}).Unpack(&queueCfg)
			require.NoError(t, err, "the queue config must unpack")
			p, err := NewForReceiver(beatInfoNoDrain(t), monitorsForTest(), queueCfg, Settings{})
			require.NoError(t, err, "NewForReceiver must succeed")
			var added atomic.Int64
			cfg := beat.ClientConfig{}
			if withListener {
				cfg.EventListener = countingAddListener{added: &added}
			}
			bc, err := p.ConnectWith(cfg)
			require.NoError(t, err, "ConnectWith must succeed")
			defer bc.Close()
			// Deferred after bc.Close, so it runs first. It force-closes the
			// queue, so a publish that ignored its ctx can't block bc.Close.
			defer func() { _ = p.Disconnect(cancelledContext()) }()

			cp, ok := bc.(beat.ContextPublisher)
			require.True(t, ok, "the receiver client must implement beat.ContextPublisher")
			for i := range events {
				require.NoError(t, cp.PublishContext(t.Context(), beat.Event{}), "publish %d must fit in the queue", i)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			errc := make(chan error, 1)
			go func() { errc <- cp.PublishContext(ctx, beat.Event{}) }()
			select {
			case err := <-errc:
				assert.ErrorIs(t, err, context.DeadlineExceeded, "a publish on a full receiver queue must stop at its ctx deadline")
			case <-time.After(10 * time.Second):
				t.Fatal("PublishContext on a full receiver queue ignored its ctx deadline")
			}
			if withListener {
				assert.EqualValues(t, events, added.Load(), "the listener must be told of the queued events only")
			}
		})
	}
}

// countingAddListener counts the events reported to it as published.
type countingAddListener struct {
	added *atomic.Int64
}

func (l countingAddListener) AddEvent(_ beat.Event, published bool) {
	if published {
		l.added.Add(1)
	}
}
func (countingAddListener) ACKEvents(int) {}
func (countingAddListener) ClientClosed() {}

// TestClientPublishContextReceiverClosed checks that a Beat receiver's client,
// whose trackedProducer wraps a slabqueue producer, reports beat.ErrClientClosed
// once the client is closed or the controller has closed its producer.
func TestClientPublishContextReceiverClosed(t *testing.T) {
	tests := []struct {
		name          string
		closeClient   bool
		closeProducer bool
	}{
		{name: "client closed", closeClient: true},
		// The controller closes producers left open when the pipeline
		// disconnects, while their clients are still open.
		{name: "producer closed by controller", closeProducer: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := slabqueue.NewPool[publisher.Event](slabqueue.Settings{Events: 4}, nil).Connect()
			defer q.Close(true)
			listener := &mockClientListener{}
			p := &trackedProducer{
				Producer:   q.Producer(queue.ProducerConfig{}),
				controller: &otelOutputController{},
			}
			c := newContextTestClient(fixedProducer(p), listener, nil)
			if tc.closeClient {
				require.NoError(t, c.Close(), "Close must succeed")
			}
			if tc.closeProducer {
				p.Close()
			}

			err := c.PublishContext(t.Context(), beat.Event{})
			assert.ErrorIs(t, err, beat.ErrClientClosed, "PublishContext must report the closed client or producer")
			assert.Equal(t, 1, listener.eventsDroppedOnPublish, "the refused event must be reported as dropped")
			assert.Equal(t, 0, listener.eventsPublished, "no event must be published")
		})
	}
}

func testEvent(i int) publisher.Event {
	return publisher.Event{
		Content: beat.Event{Private: i},
	}
}

func cancelledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

type countingClient struct {
	published atomic.Int32
	closed    atomic.Bool
}

func (c *countingClient) String() string { return "countingClient" }
func (c *countingClient) Close() error   { c.closed.Store(true); return nil }
func (c *countingClient) Publish(ctx context.Context, b publisher.Batch) error {
	<-ctx.Done()
	c.published.Add(1)
	return nil
}

// TestSpawningDispatcherCloseWaitsForPublish verifies dispatch never blocks and
// Close cancels the publish context, waits for in-flight publishes, then closes
// the client.
func TestSpawningDispatcherCloseWaitsForPublish(t *testing.T) {
	client := &countingClient{}
	d := newSpawningDispatcher(client)

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.dispatch(nil)
		d.dispatch(&ttlBatch{})
		d.dispatch(&ttlBatch{})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatch blocked while publishes were in flight")
	}

	require.NoError(t, d.Close(), "Close should succeed")
	assert.Equal(t, int32(2), client.published.Load(), "Close should wait for in-flight publishes")
	assert.True(t, client.closed.Load(), "Close should close the client")
}

// TestWaitCloseGivesUpOnStuckACKCallback checks that a force-close does not
// hang shutdown when an ACK callback never returns.
func TestWaitCloseGivesUpOnStuckACKCallback(t *testing.T) {
	t.Parallel()

	// Set up a controller with one producer whose ACK callback hangs. The
	// controller's own consumer delivers events and acknowledges them.
	controller, err := newOTelOutputController(beatInfoForTest(t), monitorsForTest(), nilObserver, nil, memqueue.Settings{Events: 8})
	require.NoError(t, err)
	controller.forceCloseGracePeriod = testForceCloseGracePeriod
	callback := newStuckACKCallback(t)
	producer := controller.queueProducer(queue.ProducerConfig{ACK: callback.ack})

	// Publish an event and wait for its acknowledgement to start the callback.
	_, published := producer.Publish(testEvent(1))
	require.True(t, published, "publishing to an open queue should succeed")
	callback.waitUntilRunning(t)

	// Shut down with an expired context, so waitClose force-closes the queue.
	requireFinishesAfterGracePeriod(t, testForceCloseGracePeriod, func() {
		assert.NoError(t, controller.waitClose(cancelledContext(), true))
	})
}
