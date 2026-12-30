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

package diskqueue

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/queue"
)

type diskQueueProducer struct {
	// The disk queue that created this producer.
	queue *diskQueue

	// The configuration this producer was created with.
	config queue.ProducerConfig

	encoder *eventEncoder

	// When a producer is cancelled, cancelled is set to true and the done
	// channel is closed. (We could get by with just a done channel, but we
	// need to make sure that calling Cancel repeatedly doesn't close an
	// already-closed channel, which would panic.)
	cancelled bool
	done      chan struct{}

	// ackWait is closed once the producer is closed and the writer loop has
	// run its ACK callback for every event it published, or when the queue
	// shuts down. A producer's events are ACKed once they are written to
	// disk, not once they are read, so this waits for pending writes only.
	// A producer without an ACK callback closes it on Close.
	//
	// published counts events the queue accepted (counted before the
	// request is sent, and taken back if it is refused), acked counts events
	// whose ACK callback has returned, and closed is set by Close. The writer
	// loop reads them, so they are atomic.
	ackWait   chan struct{}
	ackOnce   sync.Once
	published atomic.Uint64
	acked     atomic.Uint64
	closed    atomic.Bool
}

var _ queue.Producer[publisher.Event] = (*diskQueueProducer)(nil)

// A request sent from a producer to the core loop to add a frame to the queue.
type producerWriteRequest struct {
	frame       *writeFrame
	shouldBlock bool
	// responseChan gets exactly one value once the core loop has received the
	// request: nil if the frame was added, else why it was not. That is an
	// error wrapping queue.ErrRejected for a frame the queue can never take,
	// errQueueFull, queue.ErrClosed or errCancelled.
	responseChan chan error
}

var (
	// errQueueFull answers a non-blocking request that does not fit.
	errQueueFull = errors.New("diskqueue: queue is full")
	// errCancelled answers a blocked request withdrawn through
	// diskQueue.producerCancelChan.
	errCancelled = errors.New("diskqueue: request cancelled")
)

//
// diskQueueProducer implementation of the queue.Producer interface
//

func (producer *diskQueueProducer) Publish(event publisher.Event) (queue.EntryID, bool) {
	return 0, producer.publish(context.Background(), event, true) == nil
}

// PublishContext is Publish, but stops waiting for room when ctx is done. See
// queue.Producer.
func (producer *diskQueueProducer) PublishContext(ctx context.Context, event publisher.Event) (queue.EntryID, error) {
	return 0, producer.publish(ctx, event, true)
}

func (producer *diskQueueProducer) TryPublish(event publisher.Event) (queue.EntryID, bool) {
	return 0, producer.publish(context.Background(), event, false) == nil
}

func (producer *diskQueueProducer) publish(
	ctx context.Context, event publisher.Event, shouldBlock bool,
) error {
	if producer.cancelled {
		return queue.ErrClosed
	}
	// Count the event before sending it, so a concurrent ACK can't make the
	// producer look fully ACKed while the event is still being written.
	producer.published.Add(1)
	err := producer.send(ctx, event, shouldBlock)
	if err != nil {
		// The queue didn't accept the event, so subtract the 1 added above.
		// atomic.Uint64 has no Sub: adding ^uint64(0) (all bits set) is -1.
		producer.published.Add(^uint64(0))
		producer.maybeCloseAckWait()
	}
	return err
}

// send encodes event and hands it to the core loop. It returns nil once the
// queue has accepted the event.
func (producer *diskQueueProducer) send(
	ctx context.Context, event publisher.Event, shouldBlock bool,
) error {
	serialized, err := producer.encoder.encode(event)
	if err != nil {
		producer.queue.logger.Errorf(
			"Couldn't serialize incoming event: %v", err)
		return fmt.Errorf("%w: serializing event: %w", queue.ErrRejected, err)
	}
	request := producerWriteRequest{
		frame: &writeFrame{
			serialized: serialized,
			producer:   producer,
		},
		shouldBlock: shouldBlock,
		// This response channel will be used by the core loop, so it must have
		// buffer size 1 to guarantee that the core loop will not need to block.
		responseChan: make(chan error, 1),
	}

	select {
	case producer.queue.producerWriteRequestChan <- request:
	case <-ctx.Done():
		return ctx.Err()
	case <-producer.queue.close:
		return queue.ErrClosed
	case <-producer.done:
		return queue.ErrClosed
	}

	// The request has been sent, so the core loop will answer it exactly once.
	select {
	case err := <-request.responseChan:
		return err
	case <-ctx.Done():
		// Withdraw the request by sending its responseChan on
		// producerCancelChan. The core loop's handleProducerCancel removes the
		// matching request from blockedProducers and answers it with
		// errCancelled. If the core loop answered first, the answer is its
		// result instead. Either way exactly one answer arrives, and shutdown
		// answers every blocked request, so this cannot hang.
		var err error
		select {
		case producer.queue.producerCancelChan <- request.responseChan:
			err = <-request.responseChan
		case err = <-request.responseChan:
		}
		if errors.Is(err, errCancelled) {
			return ctx.Err()
		}
		return err
	}
}

func (producer *diskQueueProducer) Close() {
	producer.closed.Store(true)
	if producer.config.ACK == nil {
		// No ACK callback to wait for.
		producer.ackOnce.Do(func() { close(producer.ackWait) })
	} else {
		producer.maybeCloseAckWait()
	}
	if producer.cancelled {
		return
	}
	producer.cancelled = true
	close(producer.done)
}

func (producer *diskQueueProducer) ACKWaitChan() <-chan struct{} {
	return producer.ackWait
}

// onWritten runs the producer's ACK callback for n events the writer loop
// has written, then closes ackWait if those were the last ones. Only the
// writer loop calls it.
func (producer *diskQueueProducer) onWritten(n int) {
	producer.config.ACK(n)
	producer.acked.Add(uint64(n)) //nolint:gosec // G115: n is a frame count, never negative
	producer.maybeCloseAckWait()
}

// maybeCloseAckWait closes ackWait once the producer is closed and every
// event it published has been ACKed.
func (producer *diskQueueProducer) maybeCloseAckWait() {
	if producer.closed.Load() && producer.acked.Load() >= producer.published.Load() {
		producer.forceCloseAckWait()
	}
}

// forceCloseAckWait closes ackWait and stops tracking the producer. The
// queue calls it on shutdown, once the writer loop will run no more ACK
// callbacks.
func (producer *diskQueueProducer) forceCloseAckWait() {
	producer.ackOnce.Do(func() {
		close(producer.ackWait)
		producer.queue.unregisterAckWaitProducer(producer)
	})
}
