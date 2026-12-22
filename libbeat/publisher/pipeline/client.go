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
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/processors"
	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/pkg/logp"
)

var (
	_ beat.Client           = (*client)(nil)
	_ beat.ContextPublisher = (*client)(nil)
)

// client implements beat.Client interface
// client connects a beat with the processors and pipeline queue.
//
// Shutdown is two-stage. Close (stage one, called by the client's owner) stops
// accepting new events and closes the queue producer, then returns immediately;
// acknowledgments for already-published events keep flowing. disconnect (stage
// two, called only by the owning Pipeline) stops accepting acknowledgments and
// drops all references to the client. Splitting the two lets a Beater close its
// inputs without blocking, while the Pipeline owns when acknowledgments are
// finalized — see issues #50104 and #49794.
type client struct {
	logger     *logp.Logger
	processors beat.Processor
	producer   queue.Producer[publisher.Event]
	// ctxProducer is producer when PublishContext may cancel a publish to it,
	// else nil (see cancellableProducer).
	ctxProducer queue.Producer[publisher.Event]
	// acceptingProducer is set when the client has an event listener and
	// ctxProducer can say when it takes an event: the listener then sees an
	// event only once the queue took it.
	acceptingProducer queue.AcceptingProducer[publisher.Event]
	// accepted reports an event the queue took to the listener. Kept as a
	// field so a publish does not allocate a closure.
	accepted func(publisher.Event)
	// closeCtx is cancelled by Close to release a PublishContext waiting for
	// room in the queue. Set only when ctxProducer is non-nil.
	closeCtx    context.Context
	closeCancel context.CancelFunc
	mutex       sync.Mutex

	// merged is the last context built by publishCtx, for a caller ctx whose
	// Done channel is mergedDone.
	merged       context.Context
	mergedDone   <-chan struct{}
	mergedCancel func()

	eventFlags publisher.EventFlags
	canDrop    bool

	// Open state, signaling, and sync primitives for coordinating client Close.
	isOpen       atomic.Bool // set to false during shutdown, such that no new events will be accepted anymore.
	disconnected atomic.Bool // set the first time disconnect runs, so the second stage is idempotent.

	// onRemove, if set, unregisters this client from its owning Pipeline. It is
	// run once, from disconnect.
	onRemove func()

	// requestFinalize, if set, hands this client to the owning Pipeline's reaper after
	// Close so it is finalized (stage two) as soon as its events drain, instead
	// of lingering until the whole pipeline disconnects. Run once, from Close.
	requestFinalize func()

	observer       observer
	eventListener  beat.EventListener
	clientListener beat.ClientListener
}

func (c *client) PublishAll(events []beat.Event) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for _, e := range events {
		c.publish(e)
	}
}

func (c *client) Publish(e beat.Event) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	c.publish(e)
}

// publish publishes e and reports whether it was queued or filtered out; false
// means the event was dropped.
func (c *client) publish(e beat.Event) bool {
	if !c.prepare(&e, false) {
		return c.isOpen.Load()
	}

	pubEvent := publisher.Event{
		Content: e,
		Flags:   c.eventFlags,
	}

	var published bool
	if c.canDrop {
		_, published = c.producer.TryPublish(pubEvent)
	} else {
		_, published = c.producer.Publish(pubEvent)
	}

	if published {
		c.onPublished()
	} else {
		c.onDroppedOnPublish(e)
	}
	return published
}

// PublishContext implements beat.ContextPublisher. When the publish cannot be
// cancelled (see cancellableProducer), or the client drops events on a full
// queue, it publishes like Publish.
func (c *client) PublishContext(ctx context.Context, e beat.Event) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if c.canDrop || c.ctxProducer == nil {
		switch {
		case c.publish(e):
			return nil
		case !c.isOpen.Load():
			return beat.ErrClientClosed
		case c.canDrop:
			// With DropIfFull a refused event may only mean a full queue,
			// which is not an error.
			return nil
		default:
			return beat.ErrRejected
		}
	}

	// With an accepting producer the listener sees the event once the queue
	// takes it, so a cancelled publish leaves it nothing to wait for.
	if !c.prepare(&e, c.acceptingProducer != nil) {
		if !c.isOpen.Load() {
			return beat.ErrClientClosed
		}
		return nil // filtered out
	}

	pctx := c.publishCtx(ctx)
	// The processors may have outlasted the caller's wait, and a queue with
	// room can take the event without looking at ctx, so check the caller's
	// ctx first. A Close during processing may not show in pctx yet; the
	// producer then reports the client closed.
	err := pctx.Err()
	if err == nil {
		event := publisher.Event{Content: e, Flags: c.eventFlags}
		if c.acceptingProducer != nil {
			_, err = c.acceptingProducer.PublishContextAccepted(pctx, event, c.accepted)
		} else {
			_, err = c.ctxProducer.PublishContext(pctx, event)
		}
	}
	if err != nil {
		c.onDroppedOnPublish(e)
		switch {
		case errors.Is(err, queue.ErrClosed) || c.closeCtx.Err() != nil:
			return beat.ErrClientClosed
		case errors.Is(err, queue.ErrRejected):
			// Keep the queue's reason alongside beat.ErrRejected.
			return fmt.Errorf("%w: %w", beat.ErrRejected, err)
		}
		return err
	}
	c.onPublished()
	return nil
}

// publishCtx returns a context that is done when ctx is done or the client
// closes. Callers usually pass the same ctx many times, so the merged context
// is kept and keyed on ctx's Done channel. A ctx with the same Done channel,
// such as a context.WithValue child, reuses it: its values are not visible
// through the merged context, but a producer only uses Done and Err. c.mutex
// must be held.
func (c *client) publishCtx(ctx context.Context) context.Context {
	done := ctx.Done()
	if done == nil {
		return c.closeCtx // ctx is never done
	}
	if done != c.mergedDone {
		if c.mergedCancel != nil {
			c.mergedCancel()
		}
		merged, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(c.closeCtx, cancel)
		c.merged, c.mergedDone = merged, done
		c.mergedCancel = func() {
			stop()
			cancel()
		}
	}
	return c.merged
}

// cancellableProducer returns p if a publish to it may be cancelled, else nil.
// A client with an event listener can cancel only through a
// queue.AcceptingProducer, which says when the queue takes an event, so the
// listener sees only events the queue took. Otherwise the listener would
// already have seen the event in AddEvent, and listeners that count events in
// order (acker.TrackingCounter, EventPrivateReporter) would then wait for an
// ACK that never comes.
func cancellableProducer(p queue.Producer[publisher.Event], l beat.EventListener) queue.Producer[publisher.Event] {
	if l == nil {
		return p
	}
	if _, ok := p.(queue.AcceptingProducer[publisher.Event]); ok {
		return p
	}
	return nil
}

// setCancellation sets up how PublishContext may cancel a publish to
// c.producer, for a client whose ClientConfig.EventListener is el (nil for
// none).
func (c *client) setCancellation(el beat.EventListener) {
	c.ctxProducer = cancellableProducer(c.producer, el)
	if c.ctxProducer == nil {
		return
	}
	c.closeCtx, c.closeCancel = context.WithCancel(context.Background())
	if el != nil {
		// cancellableProducer returned the producer for a client with a
		// listener only because it is an AcceptingProducer.
		c.acceptingProducer, _ = c.ctxProducer.(queue.AcceptingProducer[publisher.Event])
		c.accepted = c.onAccepted
	}
}

// onAccepted reports an event the queue took to the listener.
func (c *client) onAccepted(e publisher.Event) {
	c.eventListener.AddEvent(e.Content, true)
}

// prepare does the bookkeeping and processing shared by every publish path,
// leaving the processed event in e. It returns false, having reported the
// event, if the client is closed or the processors filtered the event out.
// With deferAdd it does not report an event to publish to the listener: the
// caller does once the queue takes it.
func (c *client) prepare(e *beat.Event, deferAdd bool) bool {
	var (
		event   = e
		publish = true
	)

	c.onNewEvent()

	if !c.isOpen.Load() {
		// client is closing down -> report event as dropped and return
		c.onDroppedOnPublish(*e)
		return false
	}

	if c.processors != nil {
		var err error

		event, err = c.processors.Run(event)
		publish = event != nil
		if err != nil {
			// If we introduce a dead-letter queue, this is where we should
			// route the event to it.
			c.logger.Errorf("Failed to publish event: %v", err)
		}
	}

	if event != nil {
		*e = *event
	}

	if !publish {
		c.eventListener.AddEvent(*e, false)
		c.onFilteredOut()
		return false
	}
	if !deferAdd {
		c.eventListener.AddEvent(*e, true)
	}
	return true
}

// Close performs stage one of shutdown: it stops the client from accepting new
// events and closes the underlying queue producer, then returns immediately. It
// does NOT wait for acknowledgments — acks for already-published events keep
// flowing through the event listener until the owning Pipeline calls disconnect.
//
// Note: unlike before, Close no longer blocks for ClientConfig.WaitClose. The
// pipeline-level shutdown (Pipeline.Disconnect, bounded by its context) is now
// responsible for waiting on outstanding acknowledgments.
func (c *client) Close() error {
	if c.closeCancel != nil {
		// Release a PublishContext waiting for room in the queue: it holds
		// the mutex.
		c.closeCancel()
	}
	// Hold the mutex so any in-progress Publish finishes before we flip isOpen.
	c.mutex.Lock()
	if !c.isOpen.Swap(false) {
		c.mutex.Unlock()
		return nil
	}
	c.onClosing()
	c.mutex.Unlock()

	c.logger.Debug("client: close queue producer")
	c.producer.Close()
	c.logger.Debug("client: done producer close")

	// Processors only run on the publish path, which is now closed, so it is
	// safe to release them here rather than deferring to disconnect.
	if c.processors != nil {
		c.logger.Debug("client: closing processors")
		err := processors.Close(c.processors)
		if err != nil {
			c.logger.Errorf("client: error closing processors: %v", err)
		}
		c.logger.Debug("client: done closing processors")
	}

	// Hand off to the pipeline reaper to finalize (stage two) once this
	// client's already-published events are acknowledged. The Pipeline also
	// finalizes any still-registered client on Disconnect, so this is a
	// best-effort early cleanup.
	if c.requestFinalize != nil {
		c.requestFinalize()
	}
	return nil
}

// disconnect performs stage two of shutdown: it stops accepting acknowledgments
// and drops all references to the client so a restarting pipeline cannot collide
// with it or leak it. It is invoked exactly once by the owning Pipeline (never
// by user code) and is idempotent.
func (c *client) disconnect() {
	if c.disconnected.Swap(true) {
		return
	}
	c.eventListener.ClientClosed()
	c.logger.Debug("client: done closing acker")
	c.onClosed()
	if c.onRemove != nil {
		c.onRemove()
	}
}

func (c *client) onClosing() {
	c.clientListener.Closing()
}

func (c *client) onClosed() {
	c.observer.clientClosed()
	c.clientListener.Closed()
}

func (c *client) onNewEvent() {
	c.observer.newEvent()
	c.clientListener.NewEvent()
}

func (c *client) onPublished() {
	c.observer.publishedEvent()
	c.clientListener.Published()
}

func (c *client) onFilteredOut() {
	c.observer.filteredEvent()
	c.clientListener.Filtered()
}

func (c *client) onDroppedOnPublish(e beat.Event) {
	c.observer.failedPublishEvent()
	c.clientListener.DroppedOnPublish(e)
}
