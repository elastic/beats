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

package pipeline

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/acker"
	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/diskqueue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/memqueue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/slabqueue"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/paths"
)

// newContextTestClient returns an open client set up like Pipeline.ConnectWith,
// with el as its event listener (nil for none). newProducer creates the
// producer from the client's queue.ProducerConfig, whose ACK callback forwards
// ACKs to el through the client's listenerACKForwarder.
func newContextTestClient(newProducer func(queue.ProducerConfig) queue.Producer[publisher.Event], l beat.ClientListener, el beat.EventListener) *client {
	if el == nil {
		el = acker.Nil()
	}
	c := &client{
		logger:         logp.NewNopLogger(),
		observer:       nilObserver,
		eventListener:  el,
		clientListener: l,
	}
	c.listenerACKs.listener = el
	c.producer = newProducer(queue.ProducerConfig{ACK: c.onQueueACK})
	c.closeCtx, c.closeCancel = context.WithCancel(context.Background())
	c.isOpen.Store(true)
	return c
}

// fixedProducer returns a producer constructor for newContextTestClient that
// ignores the client's ACK callback and returns p.
func fixedProducer(p queue.Producer[publisher.Event]) func(queue.ProducerConfig) queue.Producer[publisher.Event] {
	return func(queue.ProducerConfig) queue.Producer[publisher.Event] { return p }
}

// TestClientPublishContextCancelReleasesClose checks that cancelling a
// PublishContext blocked on a full queue returns the ctx error and releases
// the client, so Close no longer waits behind it.
func TestClientPublishContextCancelReleasesClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := slabqueue.NewPool[publisher.Event](slabqueue.Settings{Events: 1}, nil)
		q := pool.Connect()
		defer q.Close(true)
		listener := &mockClientListener{}
		c := newContextTestClient(q.Producer, listener, nil)

		cp, ok := beat.Client(c).(beat.ContextPublisher)
		require.True(t, ok, "the pipeline client must implement beat.ContextPublisher")
		require.NoError(t, cp.PublishContext(t.Context(), beat.Event{}), "the first publish must fill the queue")

		ctx, cancel := context.WithCancel(t.Context())
		errc := make(chan error, 1)
		go func() { errc <- cp.PublishContext(ctx, beat.Event{}) }()
		synctest.Wait()
		select {
		case err := <-errc:
			t.Fatalf("PublishContext returned %v on a full queue; want it to block", err)
		default:
		}

		cancel()
		assert.ErrorIs(t, <-errc, context.Canceled, "a cancelled PublishContext must return the ctx error")
		assert.Equal(t, 1, listener.eventsPublished, "only the first event must be published")
		assert.Equal(t, 1, listener.eventsDroppedOnPublish, "the cancelled event must be reported as dropped")

		// A sync.Mutex wait is not durable in a synctest bubble, so a held
		// mutex would hang Close below instead of failing; check it first.
		require.True(t, c.mutex.TryLock(), "a cancelled PublishContext must release the client mutex")
		c.mutex.Unlock()

		closed := make(chan struct{})
		go func() {
			defer close(closed)
			assert.NoError(t, c.Close(), "Close must succeed")
		}()
		select {
		case <-closed:
		case <-time.After(50 * time.Millisecond):
			t.Error("Close did not return within 50ms of a cancelled PublishContext")
		}
	})
}

// TestClientPublishContextNewContext checks that a publish waits on the ctx it
// is given, not on a cancelled ctx from an earlier call.
func TestClientPublishContextNewContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := slabqueue.NewPool[publisher.Event](slabqueue.Settings{Events: 1}, nil)
		q := pool.Connect()
		defer q.Close(true)
		c := newContextTestClient(q.Producer, &mockClientListener{}, nil)
		require.NoError(t, c.PublishContext(t.Context(), beat.Event{}), "the first publish must fill the queue")

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.ErrorIs(t, c.PublishContext(ctx, beat.Event{}), context.Canceled, "a publish with a cancelled ctx on a full queue must return the ctx error")

		errc := make(chan error, 1)
		go func() { errc <- c.PublishContext(t.Context(), beat.Event{}) }()
		synctest.Wait()
		select {
		case err := <-errc:
			t.Fatalf("PublishContext with a live ctx returned %v on a full queue; want it to wait", err)
		default:
		}
		ackBatch(t, q)
		assert.NoError(t, <-errc, "the publish must succeed once the queue has room")
	})
}

// TestClientPublishContextRefused checks the error PublishContext reports, and
// that it counts the event as dropped, when the client is closed and when the
// producer refuses the event, with and without an event listener.
func TestClientPublishContextRefused(t *testing.T) {
	tests := []struct {
		name    string
		close   bool
		canDrop bool
		el      beat.EventListener
		want    error
	}{
		{name: "client closed", close: true, want: beat.ErrClientClosed},
		{name: "client closed with DropIfFull", close: true, canDrop: true, want: beat.ErrClientClosed},
		{name: "client closed with event listener", close: true, el: acker.Nil(), want: beat.ErrClientClosed},
		{name: "producer rejects", want: beat.ErrRejected},
		{name: "producer rejects with event listener", el: acker.Nil(), want: beat.ErrRejected},
		{name: "producer full with DropIfFull", canDrop: true, want: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			listener := &mockClientListener{}
			c := newContextTestClient(fixedProducer(&testProducer{
				publish: func(bool, publisher.Event) (queue.EntryID, bool) { return 0, false },
			}), listener, tc.el)
			c.canDrop = tc.canDrop
			if tc.close {
				require.NoError(t, c.Close(), "Close must succeed")
			}

			cp, ok := beat.Client(c).(beat.ContextPublisher)
			require.True(t, ok, "the pipeline client must implement beat.ContextPublisher")
			err := cp.PublishContext(t.Context(), beat.Event{})
			assert.ErrorIs(t, err, tc.want, "PublishContext must report why the event was refused")
			assert.Equal(t, 1, listener.eventsDroppedOnPublish, "the refused event must be reported as dropped")
		})
	}
}

// TestClientPublishContextClosedQueues checks, with real queue producers, that
// PublishContext reports ErrClientClosed, and counts the event as dropped, when
// the queue or the client is closed.
func TestClientPublishContextClosedQueues(t *testing.T) {
	queues := []struct {
		name string
		new  func() queue.Queue[publisher.Event]
	}{
		{name: "slabqueue", new: func() queue.Queue[publisher.Event] {
			return slabqueue.NewPool[publisher.Event](slabqueue.Settings{Events: 4}, nil).Connect()
		}},
		{name: "memqueue", new: func() queue.Queue[publisher.Event] {
			return memqueue.NewQueue[publisher.Event](logp.NewNopLogger(), nil, memqueue.Settings{
				Events: 4, MaxGetRequest: 1, FlushTimeout: time.Millisecond,
			}, 0, nil)
		}},
	}
	for _, qc := range queues {
		for _, closeClient := range []bool{false, true} {
			name := qc.name + "/queue closed"
			if closeClient {
				name = qc.name + "/client closed"
			}
			t.Run(name, func(t *testing.T) {
				q := qc.new()
				defer q.Close(true)
				listener := &mockClientListener{}
				c := newContextTestClient(q.Producer, listener, nil)
				if closeClient {
					require.NoError(t, c.Close(), "Close must succeed")
				} else {
					require.NoError(t, q.Close(false), "closing the queue must succeed")
				}

				// Several publishes: the first one to a closed memqueue may
				// still hand its request to the run loop before failing.
				const publishes = 3
				for i := range publishes {
					err := c.PublishContext(t.Context(), beat.Event{})
					assert.ErrorIs(t, err, beat.ErrClientClosed, "publish %d must report the closed client or queue", i)
				}
				assert.Equal(t, publishes, listener.eventsDroppedOnPublish, "every refused event must be reported as dropped")
				assert.Equal(t, 0, listener.eventsPublished, "no event must be published")
			})
		}
	}
}

// TestClientCloseReleasesPublishContext checks that Close releases a
// PublishContext blocked on a full queue whose ctx is never cancelled: Close
// returns promptly and the publish reports ErrClientClosed.
func TestClientCloseReleasesPublishContext(t *testing.T) {
	tests := []struct {
		name string
		ctx  context.Context
	}{
		{name: "background ctx", ctx: context.Background()},
		{name: "cancellable ctx", ctx: t.Context()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := slabqueue.NewPool[publisher.Event](slabqueue.Settings{Events: 1}, nil)
			q := pool.Connect()
			defer q.Close(true) // releases the publish if Close does not
			entered := make(chan struct{}, 2)
			p := &signallingProducer{Producer: q.Producer(queue.ProducerConfig{}), entered: entered}
			listener := &mockClientListener{}
			c := newContextTestClient(fixedProducer(p), listener, nil)
			require.NoError(t, c.PublishContext(tc.ctx, beat.Event{}), "the first publish must fill the queue")
			<-entered

			errc := make(chan error, 1)
			go func() { errc <- c.PublishContext(tc.ctx, beat.Event{}) }()
			<-entered // the publish holds the client mutex
			closed := make(chan error, 1)
			go func() { closed <- c.Close() }()
			select {
			case err := <-closed:
				assert.NoError(t, err, "Close must succeed")
			case <-time.After(5 * time.Second):
				t.Fatal("Close did not release the in-flight PublishContext within 5s")
			}
			assert.ErrorIs(t, <-errc, beat.ErrClientClosed, "a publish released by Close must report the closed client")
			assert.Equal(t, 1, listener.eventsPublished, "only the first event must be published")
			assert.Equal(t, 1, listener.eventsDroppedOnPublish, "the released event must be reported as dropped")
		})
	}
}

// TestClientPublishContextDiskQueue checks that a client over a disk queue
// producer publishes through its PublishContext: a publish blocked on the full
// queue is released by ctx cancellation and by Close, and an event the queue
// can never take is reported as beat.ErrRejected with the queue's reason.
func TestClientPublishContextDiskQueue(t *testing.T) {
	const payloadSize = 4 * 1024
	tests := []struct {
		name string
		// fill makes the queue full before the publish.
		fill bool
		// release, if set, is run once the publish is blocked.
		release func(t *testing.T, c *client, cancel context.CancelFunc)
		event   beat.Event
		want    error
		reason  string
	}{
		{
			name:    "ctx cancelled",
			fill:    true,
			release: func(_ *testing.T, _ *client, cancel context.CancelFunc) { cancel() },
			event:   diskQueueTestEvent(payloadSize),
			want:    context.Canceled,
		},
		{
			name: "client closed",
			fill: true,
			release: func(t *testing.T, c *client, _ context.CancelFunc) {
				go func() { assert.NoError(t, c.Close(), "Close must succeed") }()
			},
			event: diskQueueTestEvent(payloadSize),
			want:  beat.ErrClientClosed,
		},
		{
			name:   "event too large",
			event:  diskQueueTestEvent(32 * 1024),
			want:   beat.ErrRejected,
			reason: "exceeds the segment buffer limit",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				settings := diskqueue.DefaultSettings()
				settings.Path = t.TempDir()
				settings.MaxBufferSize = 64 * 1024
				settings.MaxSegmentSize = 16 * 1024
				q, err := diskqueue.NewQueue(logp.NewNopLogger(), nil, settings, nil, &paths.Path{})
				require.NoError(t, err, "the disk queue must be created")
				defer func() {
					assert.NoError(t, q.Close(false), "closing the disk queue must succeed")
					<-q.Done()
				}()
				p := q.Producer(queue.ProducerConfig{})
				if tc.fill {
					for i := 0; ; i++ {
						require.Less(t, i, 100, "the disk queue must fill up")
						_, ok := p.TryPublish(publisher.Event{Content: diskQueueTestEvent(payloadSize)})
						if !ok {
							break
						}
					}
				}
				listener := &mockClientListener{}
				c := newContextTestClient(fixedProducer(p), listener, nil)
				defer c.Close()

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				errc := make(chan error, 1)
				go func() { errc <- c.PublishContext(ctx, tc.event) }()
				if tc.release != nil {
					synctest.Wait()
					select {
					case err := <-errc:
						t.Fatalf("PublishContext returned %v on a full queue; want it to block", err)
					default:
					}
					tc.release(t, c, cancel)
				}

				err = <-errc
				assert.ErrorIs(t, err, tc.want, "PublishContext must report why the event was not queued")
				if tc.reason != "" {
					assert.ErrorContains(t, err, tc.reason, "the error must include the queue's reason")
				}
				assert.Equal(t, 1, listener.eventsDroppedOnPublish, "the event must be reported as dropped")
				assert.Equal(t, 0, listener.eventsPublished, "no event must be published")
			})
		})
	}
}

func diskQueueTestEvent(payloadSize int) beat.Event {
	return beat.Event{Fields: mapstr.M{"payload": strings.Repeat("x", payloadSize)}}
}

// signallingProducer sends on entered each time PublishContext starts, so a
// test knows the client holds its mutex.
type signallingProducer struct {
	queue.Producer[publisher.Event]
	entered chan<- struct{}
}

func (p *signallingProducer) PublishContext(ctx context.Context, e publisher.Event) (queue.EntryID, error) {
	p.entered <- struct{}{}
	return p.Producer.PublishContext(ctx, e)
}

// TestClientPublishContextFiltered checks that an event dropped by processors
// is not an error.
func TestClientPublishContextFiltered(t *testing.T) {
	pool := slabqueue.NewPool[publisher.Event](slabqueue.Settings{Events: 1}, nil)
	q := pool.Connect()
	defer q.Close(true)
	listener := &mockClientListener{}
	c := newContextTestClient(q.Producer, listener, nil)
	c.processors = &testProcessor{
		processorFn: func(*beat.Event) (*beat.Event, error) { return nil, nil },
	}

	assert.NoError(t, c.PublishContext(t.Context(), beat.Event{}), "a filtered event must not be an error")
	assert.Equal(t, 1, listener.eventsFiltered, "the event must be reported as filtered")
	assert.Equal(t, 0, listener.eventsDroppedOnPublish, "a filtered event must not be reported as dropped")
}

// TestClientPublishContextCancelledByProcessors checks that a publish whose ctx
// is cancelled while the processors run is not queued, even though the queue
// has room.
func TestClientPublishContextCancelledByProcessors(t *testing.T) {
	queued := 0
	listener := &mockClientListener{}
	c := newContextTestClient(fixedProducer(&testProducer{
		publish: func(bool, publisher.Event) (queue.EntryID, bool) {
			queued++
			return 0, true
		},
	}), listener, nil)
	ctx, cancel := context.WithCancel(t.Context())
	c.processors = &testProcessor{
		processorFn: func(e *beat.Event) (*beat.Event, error) {
			cancel()
			return e, nil
		},
	}

	assert.ErrorIs(t, c.PublishContext(ctx, beat.Event{}), context.Canceled, "a publish cancelled during processing must return the ctx error")
	assert.Equal(t, 0, queued, "a publish cancelled during processing must not reach the queue")
	assert.Equal(t, 1, listener.eventsDroppedOnPublish, "the cancelled event must be reported as dropped")
	assert.Equal(t, 0, listener.eventsPublished, "no event must be published")
}

// contextTestQueues are the queues the event listener tests run on: a
// slabqueue (used by Beat receivers) and a memqueue (used by Beats), each
// with room for one event.
var contextTestQueues = []struct {
	name string
	new  func() queue.Queue[publisher.Event]
}{
	{name: "slabqueue", new: func() queue.Queue[publisher.Event] {
		return slabqueue.NewPool[publisher.Event](slabqueue.Settings{Events: 1}, nil).Connect()
	}},
	{name: "memqueue", new: func() queue.Queue[publisher.Event] {
		return memqueue.NewQueue[publisher.Event](logp.NewNopLogger(), nil, memqueue.Settings{
			Events: 1, MaxGetRequest: 1,
		}, 0, nil)
	}},
}

// closeQueue force-closes q and waits for it to finish, so none of its
// goroutines are left when a synctest test ends.
func closeQueue(t *testing.T, q queue.Queue[publisher.Event]) {
	t.Helper()
	assert.NoError(t, q.Close(true), "closing the queue must succeed")
	<-q.Done()
}

// TestClientPublishContextWithEventListener checks that a client with an event
// listener can cancel a publish that is waiting for room, and that the
// listener never sees the cancelled event. So an input's cursor doesn't move
// past it, and nothing waits for its ACK.
func TestClientPublishContextWithEventListener(t *testing.T) {
	for _, qc := range contextTestQueues {
		t.Run(qc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := qc.new()
				defer closeQueue(t, q)
				var reported []any
				el := acker.EventPrivateReporter(func(_ int, data []any) { reported = append(reported, data...) })
				listener := &mockClientListener{}
				c := newContextTestClient(q.Producer, listener, el)
				require.NoError(t, c.PublishContext(t.Context(), beat.Event{Private: "a"}), "the first publish must fill the queue")

				ctx, cancel := context.WithCancel(t.Context())
				errc := make(chan error, 1)
				go func() { errc <- c.PublishContext(ctx, beat.Event{Private: "b"}) }()
				synctest.Wait()
				select {
				case err := <-errc:
					t.Fatalf("PublishContext returned %v on a full queue; want it to wait", err)
				default:
				}
				cancel()
				assert.ErrorIs(t, <-errc, context.Canceled, "a publish waiting for room must be cancelled")

				ackBatch(t, q)
				require.NoError(t, c.PublishContext(t.Context(), beat.Event{Private: "c"}), "a publish must succeed once the queue has room")
				ackBatch(t, q)
				assert.Equal(t, []any{"a", "c"}, reported, "the listener must report the ACKed events, and never the cancelled one")
				assert.Equal(t, 2, listener.eventsPublished, "two events must be published")
				assert.Equal(t, 1, listener.eventsDroppedOnPublish, "the cancelled event must be reported as dropped")
			})
		})
	}
}

// fakeACKLoop runs a fake producer's ACK callbacks on one goroutine, as a
// real queue does.
type fakeACKLoop struct {
	calls chan func()
}

func newFakeACKLoop(t testing.TB) *fakeACKLoop {
	l := &fakeACKLoop{calls: make(chan func(), 1024)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for f := range l.calls {
			f()
		}
	}()
	t.Cleanup(func() {
		close(l.calls)
		<-done
	})
	return l
}

// run queues f and returns without waiting for it.
func (l *fakeACKLoop) run(f func()) { l.calls <- f }

// runAndWait queues f and waits for it to finish.
func (l *fakeACKLoop) runAndWait(f func()) {
	done := make(chan struct{})
	l.calls <- func() {
		f()
		close(done)
	}
	<-done
}

// wait returns once everything queued before it has run.
func (l *fakeACKLoop) wait() { l.runAndWait(func() {}) }

// instantACKProducer ACKs each event before its PublishContext returns. This
// is the earliest a real queue could ACK an event.
type instantACKProducer struct {
	nopProducer
}

func (p instantACKProducer) PublishContext(context.Context, publisher.Event) (queue.EntryID, error) {
	p.acks.runAndWait(func() { p.ack(1) })
	return 0, nil
}

// newInstantACKProducer returns a constructor for newContextTestClient whose
// producer ACKs on acks.
func newInstantACKProducer(acks *fakeACKLoop) func(queue.ProducerConfig) queue.Producer[publisher.Event] {
	return func(cfg queue.ProducerConfig) queue.Producer[publisher.Event] {
		return instantACKProducer{nopProducer{ack: cfg.ACK, acks: acks}}
	}
}

// TestClientPublishContextACKBeforeAddEvent checks that when an event's ACK
// arrives before PublishContext can call AddEvent, the listener still hears
// of the event first: the ACK goroutine calls AddEvent for it. acker.
// TrackingCounter panics on an ACK for an unknown event, so the test fails if
// the ACK reaches the listener first.
func TestClientPublishContextACKBeforeAddEvent(t *testing.T) {
	var acked int
	el := acker.TrackingCounter(func(n, _ int) { acked += n })
	acks := newFakeACKLoop(t)
	c := newContextTestClient(newInstantACKProducer(acks), &mockClientListener{}, el)
	for range 3 {
		require.NoError(t, c.PublishContext(t.Context(), beat.Event{}), "the publish must succeed")
	}
	acks.wait()
	assert.Equal(t, 3, acked, "every event must be ACKed")
}

// closingListener closes its client from its first ACK callback, like an
// input that stops once its events are acknowledged. It closes added when
// AddEvent is first called.
type closingListener struct {
	beat.EventListener
	client    *client
	added     chan struct{}
	addOnce   sync.Once
	closeOnce sync.Once
}

func (l *closingListener) AddEvent(e beat.Event, published bool) {
	l.EventListener.AddEvent(e, published)
	l.addOnce.Do(func() { close(l.added) })
}

func (l *closingListener) ACKEvents(n int) {
	l.EventListener.ACKEvents(n)
	l.closeOnce.Do(func() { _ = l.client.Close() })
}

// earlyACKProducer ACKs each event on acks before PublishContext returns, and
// returns once the listener has heard of the event. Unlike
// instantACKProducer it doesn't wait for the listener's ACKEvents to return,
// as no real queue waits for its ACK callbacks while publishing.
type earlyACKProducer struct {
	nopProducer
	added <-chan struct{}
}

func (p earlyACKProducer) PublishContext(context.Context, publisher.Event) (queue.EntryID, error) {
	p.acks.run(func() { p.ack(1) })
	<-p.added
	return 0, nil
}

// TestClientPublishContextEarlyACKCallsBackIntoClient checks that a listener
// can close its client from the callback for an early ACK, while the
// publishing goroutine still holds the client's lock. The ACK goroutine calls
// ACKEvents without holding any lock the publisher waits for.
func TestClientPublishContextEarlyACKCallsBackIntoClient(t *testing.T) {
	var acked atomic.Int64
	l := &closingListener{
		EventListener: acker.TrackingCounter(func(n, _ int) { acked.Add(int64(n)) }),
		added:         make(chan struct{}),
	}
	acks := newFakeACKLoop(t)
	c := newContextTestClient(func(cfg queue.ProducerConfig) queue.Producer[publisher.Event] {
		return earlyACKProducer{ack: cfg.ACK, acks: acks, added: l.added}
	}, &mockClientListener{}, l)
	l.client = c

	done := make(chan error, 1)
	go func() { done <- c.PublishContext(t.Context(), beat.Event{}) }()
	select {
	case err := <-done:
		assert.NoError(t, err, "the publish must succeed")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "PublishContext deadlocked: the listener's ACK callback ran with the client's lock held")
	}
	acks.wait()
	assert.Equal(t, int64(1), acked.Load(), "the event must be ACKed")
	assert.False(t, c.isOpen.Load(), "the listener must have closed the client")
}

// TestClientPublishAndPublishContextWithEventListener checks that a client
// with a listener can mix Publish (which calls AddEvent before queueing an
// event) and PublishContext (which calls it after). Every event must be ACKed
// once, in order.
func TestClientPublishAndPublishContextWithEventListener(t *testing.T) {
	var reported []any
	el := acker.EventPrivateReporter(func(_ int, data []any) { reported = append(reported, data...) })
	acks := newFakeACKLoop(t)
	c := newContextTestClient(newInstantACKProducer(acks), &mockClientListener{}, el)
	c.Publish(beat.Event{Private: 1})
	require.NoError(t, c.PublishContext(t.Context(), beat.Event{Private: 2}), "the publish must succeed")
	c.Publish(beat.Event{Private: 3})
	require.NoError(t, c.PublishContext(t.Context(), beat.Event{Private: 4}), "the publish must succeed")
	acks.wait()
	assert.Equal(t, []any{1, 2, 3, 4}, reported, "every event must be ACKed once, in order")
}

// TestClientPublishContextWithEventListenerConcurrent publishes from many
// clients with listeners, cancelling publishes at random, while several
// workers ACK batches. Run it with the race detector. Each listener must end
// up with exactly its published events ACKed and no cancelled ones.
// acker.TrackingCounter panics on an ACK for an unknown event, so an ACK that
// reaches a listener too early fails the test.
func TestClientPublishContextWithEventListenerConcurrent(t *testing.T) {
	const (
		clients   = 8
		perClient = 500
		workers   = 4
	)
	pool := slabqueue.NewPool[publisher.Event](slabqueue.Settings{Events: 4}, nil)
	q := pool.Connect()
	defer q.Close(true)

	// One reader hands batches to several workers, which ACK them in any
	// order, like an output's workers.
	batches := make(chan queue.Batch[publisher.Event])
	var consumers sync.WaitGroup
	consumers.Go(func() {
		defer close(batches)
		for {
			b, err := q.Get(3)
			if err != nil {
				return
			}
			batches <- b
		}
	})
	for range workers {
		consumers.Go(func() {
			for b := range batches {
				b.Done()
			}
		})
	}

	type result struct {
		published int
		acked     atomic.Int64
		total     atomic.Int64
	}
	results := make([]*result, clients)
	var wg sync.WaitGroup
	for i := range clients {
		r := &result{}
		results[i] = r
		el := acker.TrackingCounter(func(acked, total int) {
			r.acked.Add(int64(acked))
			r.total.Add(int64(total))
		})
		c := newContextTestClient(q.Producer, &mockClientListener{}, el)
		wg.Go(func() {
			for n := range perClient {
				ctx, cancel := context.WithCancel(context.Background())
				if n%3 == 0 {
					// Cancel while the publish may be waiting for room.
					time.AfterFunc(time.Duration(n%5)*time.Microsecond, cancel)
				}
				if c.PublishContext(ctx, beat.Event{}) == nil {
					r.published++
				}
				cancel()
			}
		})
	}
	wg.Wait()

	require.Eventually(t, func() bool {
		for _, r := range results {
			if r.acked.Load() != int64(r.published) {
				return false
			}
		}
		return true
	}, 10*time.Second, time.Millisecond, "every published event must be ACKed")
	q.Close(true)
	consumers.Wait()
	for i, r := range results {
		assert.Equal(t, int64(r.published), r.acked.Load(), "client %d: ACKed events", i)
		assert.Equal(t, int64(r.published), r.total.Load(), "client %d: the listener must count only events the queue took", i)
	}
}

// ackBatch reads the queued events and ACKs them.
func ackBatch(t *testing.T, q queue.Queue[publisher.Event]) {
	t.Helper()
	b, err := q.Get(1)
	require.NoError(t, err, "Get must return the queued events")
	b.Done()
	synctest.Wait()
}

// TestConnectWithEventListenerCancellablePublish uses ConnectWith with a
// memqueue to check that a client with an event listener can cancel a publish
// waiting for room, and that the listener counts only the event the queue
// accepted.
func TestConnectWithEventListenerCancellablePublish(t *testing.T) {
	q := memqueue.NewQueue[publisher.Event](logp.NewNopLogger(), nil, memqueue.Settings{
		Events: 1, MaxGetRequest: 1,
	}, 0, nil)
	defer closeQueue(t, q)
	p := makePipeline(t, Settings{}, q)
	defer func() { _ = p.Disconnect(cancelledContext()) }()

	var added atomic.Int64
	bc, err := p.ConnectWith(beat.ClientConfig{EventListener: countingAddListener{added: &added}})
	require.NoError(t, err, "ConnectWith must succeed")
	defer bc.Close()
	cp, ok := bc.(beat.ContextPublisher)
	require.True(t, ok, "the pipeline client must implement beat.ContextPublisher")
	require.NoError(t, cp.PublishContext(t.Context(), beat.Event{}), "the first publish must fill the queue")

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- cp.PublishContext(ctx, beat.Event{}) }()
	select {
	case err := <-errc:
		assert.ErrorIs(t, err, context.DeadlineExceeded, "a publish on a full queue must stop at its ctx deadline")
	case <-time.After(10 * time.Second):
		t.Fatal("PublishContext on a full queue ignored its ctx deadline")
	}
	assert.EqualValues(t, 1, added.Load(), "the listener must be told of the queued event only")
}

// BenchmarkClientPublish measures the client's own publish overhead, with a
// producer that accepts every event at once.
func BenchmarkClientPublish(b *testing.B) {
	newClient := func() *client {
		return newContextTestClient(fixedProducer(&nopProducer{}), noopClientListener{}, nil)
	}
	b.Run("Publish", func(b *testing.B) {
		c := newClient()
		b.ReportAllocs()
		for b.Loop() {
			c.Publish(beat.Event{})
		}
	})
	b.Run("PublishContext/background", func(b *testing.B) {
		c := newClient()
		ctx := context.Background()
		b.ReportAllocs()
		for b.Loop() {
			_ = c.PublishContext(ctx, beat.Event{})
		}
	})
	b.Run("PublishContext/cancellable", func(b *testing.B) {
		c := newClient()
		ctx := b.Context()
		b.ReportAllocs()
		for b.Loop() {
			_ = c.PublishContext(ctx, beat.Event{})
		}
	})
}

// nopProducer accepts every event immediately. If ack is set, Publish ACKs
// the event on acks before returning, like instantACKProducer.PublishContext.
type nopProducer struct {
	ack  func(int)
	acks *fakeACKLoop
}

func (p nopProducer) Publish(publisher.Event) (queue.EntryID, bool) {
	if p.ack != nil {
		p.acks.runAndWait(func() { p.ack(1) })
	}
	return 0, true
}

func (nopProducer) TryPublish(publisher.Event) (queue.EntryID, bool) { return 0, true }
func (nopProducer) PublishContext(context.Context, publisher.Event) (queue.EntryID, error) {
	return 0, nil
}
func (nopProducer) Close()                       {}
func (nopProducer) ACKWaitChan() <-chan struct{} { return closedChan }

// lockedCallLog records listener calls with a lock, so the test can read
// them while the queue's ACK goroutine adds to them.
type lockedCallLog struct {
	mu     sync.Mutex
	acked  int
	closed int
	late   bool // an ACK arrived after ClientClosed
}

func (*lockedCallLog) AddEvent(beat.Event, bool) {}
func (l *lockedCallLog) ACKEvents(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.acked += n
	l.late = l.late || l.closed > 0
}
func (l *lockedCallLog) ClientClosed() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed++
}
func (l *lockedCallLog) get() (acked, closed int, late bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.acked, l.closed, l.late
}

// TestClientClosedAfterACKs checks, with real queues, that a disconnected
// client's listener gets every ACK and then ClientClosed exactly once. The
// pipeline disconnects a client either once its events are ACKed, or once
// the queue is done. In the second case the queue is closed right after the
// last publish, so its Done must wait for the last ACK callbacks.
func TestClientClosedAfterACKs(t *testing.T) {
	queues := map[string]func(t *testing.T) queue.Queue[publisher.Event]{
		"memqueue": func(t *testing.T) queue.Queue[publisher.Event] {
			return memqueue.NewQueue[publisher.Event](logp.NewNopLogger(), nil, memqueue.Settings{
				Events: 8, MaxGetRequest: 2,
			}, 0, nil)
		},
		"slabqueue": func(t *testing.T) queue.Queue[publisher.Event] {
			pool := slabqueue.NewPool[publisher.Event](slabqueue.Settings{Events: 8}, nil)
			t.Cleanup(pool.Shutdown)
			return pool.Connect()
		},
	}
	for name, newQueue := range queues {
		for _, stopQueueFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stopQueueFirst=%v", name, stopQueueFirst), func(t *testing.T) {
				const events = 100
				q := newQueue(t)
				defer q.Close(true)
				consumed := make(chan struct{})
				go func() {
					defer close(consumed)
					for {
						b, err := q.Get(2)
						if err != nil {
							return
						}
						b.Done()
					}
				}()

				l := &lockedCallLog{}
				c := newContextTestClient(q.Producer, &mockClientListener{}, l)
				for range events {
					require.NoError(t, c.PublishContext(t.Context(), beat.Event{}), "the publish must succeed")
				}
				require.NoError(t, c.Close(), "the client must close")
				if stopQueueFirst {
					// Like Pipeline.Disconnect: close the queue, wait for it.
					require.NoError(t, q.Close(false), "the queue must close")
					<-q.Done()
					<-consumed
				} else {
					// Like the reaper: wait for the producer's ACKWaitChan.
					<-c.producer.ACKWaitChan()
				}
				c.disconnect()

				acked, closed, late := l.get()
				assert.Equal(t, events, acked, "every event must be ACKed once")
				assert.Equal(t, 1, closed, "ClientClosed must be sent once")
				assert.False(t, late, "no ACK may come after ClientClosed")
			})
		}
	}
}
