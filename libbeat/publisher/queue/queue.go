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

package queue

import (
	"context"
	"errors"
	"time"

	"github.com/elastic/beats/v7/pkg/logp"
)

// ErrClosed is returned by Producer.PublishContext when the producer or queue
// is closed.
var ErrClosed = errors.New("queue: closed")

// ErrRejected is wrapped, with the reason, by the error that
// Producer.PublishContext returns when the queue refused an entry while the
// producer and queue were open, for example because it is too large.
var ErrRejected = errors.New("queue: cannot accept entry")

// Queue is responsible for accepting, forwarding and ACKing events.
// A queue will receive and buffer single events from its producers.
// Consumers will receive events in batches from the queues buffers.
// Once a consumer has finished processing a batch, it must ACK the batch, for
// the queue to advance its buffers. Events in progress or ACKed are not readable
// from the queue.
// When the queue decides it is safe to progress (events have been ACKed by
// consumer or flush to some other intermediate storage), it will send an ACK signal
// with the number of ACKed events to the Producer (ACK happens in batches).
type Queue[T any] interface {
	// Close signals the queue to shut down, but it may keep handling requests
	// and acknowledgments for events that are already in progress.
	// Passing force=true causes the queue to drop in-flight events and acks
	// and free all resources immediately. This may block.
	// Close is idempotent and can be called multiple times safely.
	Close(force bool) error

	// Done returns a channel that unblocks when the queue is closed and all
	// its events are persisted or acknowledged.
	Done() <-chan struct{}

	QueueType() string
	BufferConfig() BufferConfig

	Producer(cfg ProducerConfig) Producer[T]

	// Get retrieves a batch of up to eventCount events. If eventCount <= 0,
	// there is no bound on the number of returned events.
	Get(eventCount int) (Batch[T], error)
}

type UnblockingQueue[T any] interface {
	Queue[T]
	// Unblocking Get retrieves a batch of up to eventCount events without blocking.
	// If the queue is empty, it returns nil.
	TryGet(eventCount int) (Batch[T], error)
	// ReadyChan returns a channel that notifies when the queue is ready to be read.
	ReadyChan() <-chan struct{}
	// GetDebounce returns the debounce time of the queue.
	GetDebounce() time.Duration
}

// If encoderFactory is provided, then the resulting queue must use it to
// encode queued events before returning them.
type QueueFactory[T any] func(
	logger *logp.Logger,
	observer Observer,
	inputQueueSize int,
	encoderFactory EncoderFactory[T],
) (Queue[T], error)

// BufferConfig returns the pipelines buffering settings,
// for the pipeline to use.
// In case of the pipeline itself storing events for reporting ACKs to clients,
// but still dropping events, the pipeline can use the buffer information,
// to define an upper bound of events being active in the pipeline.
type BufferConfig struct {
	// MaxEvents is the maximum number of events the queue can hold at capacity.
	// A value <= 0 means there is no fixed limit.
	MaxEvents int
}

// ProducerConfig as used by the Pipeline to configure some custom callbacks
// between pipeline and queue.
type ProducerConfig struct {
	// if ACK is set, the callback will be called with number of events produced
	// by the producer instance and being ACKed by the queue.
	ACK func(count int)
}

type EntryID uint64

// Producer is an interface to be used by the pipelines client to forward
// events to a queue.
type Producer[T any] interface {
	// Publish adds an entry to the queue, blocking if necessary, and returns
	// the new entry's id and true on success.
	Publish(entry T) (EntryID, bool)

	// PublishContext adds an entry to the queue like Publish, but stops waiting
	// for room when ctx is done. It returns the new entry's id and nil on
	// success, ctx.Err() if ctx ended first (the entry was not added),
	// ErrClosed if the producer or queue is closed (where Publish would return
	// false; the entry was not added), or an error wrapping ErrRejected, with
	// the reason, if the queue refused the entry. A nil error means the entry
	// was added, even if ctx is done by the time PublishContext returns. If ctx
	// is already done when PublishContext is called, an entry that fits
	// without waiting may still be added; check ctx first to avoid that.
	PublishContext(ctx context.Context, entry T) (EntryID, error)

	// TryPublish adds an entry to the queue if doing so will not block the
	// caller, otherwise it immediately returns. The reasons a publish attempt
	// might block are defined by the specific queue implementation and its
	// configuration. If the event was successfully added, returns true with
	// the event's assigned ID, and false otherwise.
	TryPublish(entry T) (EntryID, bool)

	// Close closes this Producer endpoint.
	// Note: A queue may still send ACK signals even after Close is called on
	// the originating Producer. The pipeline client must accept these ACKs.
	Close()

	// ACKWaitChan returns a channel that is closed once this producer has been
	// Closed AND every event it published has been acknowledged. Producers that
	// do not track in-memory acknowledgments (the disk queue, where events are
	// durably persisted, or producers created without an ACK callback) close it
	// as soon as Close is called.
	//
	// The channel is also closed if the underlying queue is force-closed, so a
	// caller waiting on it can never hang past queue teardown. It is never
	// closed while the producer is still open, even if every event published so
	// far has been acknowledged.
	//
	// The same channel instance is returned across calls. ACKWaitChan is safe to
	// call concurrently with Publish, TryPublish and Close.
	ACKWaitChan() <-chan struct{}
}

// AcceptingProducer is a Producer that can tell its caller that an entry will
// be added before the entry can be consumed or acknowledged. The pipeline
// client uses it to report an event to its EventListener only once the queue
// takes it, so a publish that waits for room can be cancelled without leaving
// the listener waiting for an ACK that never comes.
type AcceptingProducer[T any] interface {
	Producer[T]

	// PublishContextAccepted is PublishContext, but calls accepted with the
	// entry once the queue has room for it and before the entry can be
	// consumed, so before its ACK. accepted is not called when
	// PublishContextAccepted returns ctx.Err() or ErrRejected. It may be called
	// and the entry still not be added, with ErrClosed, if the queue closes
	// between the two; a closing queue acknowledges nothing more. accepted
	// must not block or call into the queue.
	PublishContextAccepted(ctx context.Context, entry T, accepted func(T)) (EntryID, error)
}

// Batch of entries (usually publisher.Event) to be returned to Consumers.
// The `Done` method will tell the queue that the batch has been consumed and
// its entries can be acknowledged and discarded.
type Batch[T any] interface {
	Count() int
	Entry(i int) T
	// Done signals that the consumer has successfully finished with this
	// batch: producer ACK callbacks fire and any backing storage is
	// released. This is the normal completion path.
	Done()
	// Release returns the batch's backing storage to the queue WITHOUT
	// firing producer ACK callbacks. Used by the pipeline on shutdown to
	// reclaim queue-side resources for batches the consumer is abandoning.
	// Implementations differ:
	//   - memqueue: marks the batch cancelled and advances ackLoop past
	//     it so subsequent batches' ACKs aren't stalled, but does not
	//     fire the producer ACK callback.
	//   - slabqueue: returns slot indices to the pool's free list and
	//     removes the batch from the queue's pending list. No ACK.
	//   - diskqueue: no-op; events stay on disk for next-process recovery.
	//
	// Caller contract — IMPORTANT: Release must only be invoked when no
	// further Done()s are expected from the same producer. In practice
	// that means it is only safe to call from a pipeline-wide shutdown
	// path (currently eventConsumer.run's shutdown handler and
	// queueReader.run's shutdown handler). Calling Release on a batch
	// while other batches from the same producer are still in flight
	// would leave a hole in the producer's ACK accounting: subsequent
	// Done callbacks would compute a count that includes the abandoned
	// events, causing the input registry to advance over undelivered
	// data. This invariant is honored by every caller in this repo.
	Release()
	// FreeEntries releases internal references to the contained events if
	// supported (the disk queue does not currently implement this).
	// Entry() should not be used after this call.
	FreeEntries()
}

// Outputs can provide an EncoderFactory to enable early encoding, in which
// case the queue will run the given encoder on events before they reach
// consumers.
// Encoders are provided as factories so each worker goroutine can have its own
type EncoderFactory[T any] func() Encoder[T]

type Encoder[T any] interface {
	// Return the encoded form of the entry that the output workers can use,
	// and the in-memory size of the encoded buffer.
	// EncodeEntry should return a valid entry when given one, even if the
	// encoding fails. In that case, the returned entry should contain the
	// metadata needed to report the error when the entry is consumed.
	EncodeEntry(T) (T, int)
}
