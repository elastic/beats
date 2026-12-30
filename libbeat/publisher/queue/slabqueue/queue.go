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
	"io"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/cpu"

	"github.com/elastic/beats/v7/libbeat/publisher/queue"
)

// DefaultGetDebounce is the coalescing window a newly connected queue starts
// with. Get waits this long after events first appear before draining the FIFO,
// so a trickle of events yields one modest batch (and one downstream Publish
// goroutine) rather than one per event. It bounds the output worker's goroutine
// fan-out to roughly downstream_round_trip / debounce without capping batch
// size, so throughput is largely unaffected.
//
// This value was tuned from the result of BenchmarkGetDebounce, which sweeps a range of
// debounce values and reports. Based on the results, 1ms was chosen.
//
// debounce=0 lets the mixed receiver case spray ~430 tiny-batch Publish goroutines,
// while any value >=~250us collapses that to ~100 with no further gain; throughput then
// declines ~1-2% per additional ms, so 1ms keeps ~98.5% of peak throughput,
// ~100 goroutines, and roughly halved CPU/event. The balance point before extra
// debounce only costs throughput.
var DefaultGetDebounce = 1 * time.Millisecond

// Queue is a per-pipeline façade over a shared Pool. It owns the FIFO of slot
// indices belonging to one pipeline; the actual event storage lives in the
// pool. Queue implements queue.Queue[T].
type Queue[T any] struct {
	pool *Pool[T]

	mu      sync.Mutex
	head    int // index of the head slot in this pipeline's FIFO, or -1
	tail    int // index of the tail slot, or -1
	count   int
	closing bool

	// producers holds the producers whose ACKWaitChan is still open. A
	// force-close needs them: events it abandons get no ACK callbacks, so
	// their producers' ACKWaitChans would otherwise never close. Guarded by
	// mu.
	//
	// forceClosedProducers holds the producers that were still open at
	// Close(true), until their ACKWaitChans are closed. That waits until
	// ackLoop has run the callbacks of batches that were already ready: a
	// client may shut down as soon as its ACKWaitChan closes, and ACKs that
	// arrive after that are dropped. forceCloseFinishing makes sure only one
	// goroutine closes them. Both guarded by mu.
	producers            map[*producer[T]]struct{}
	forceClosedProducers []*producer[T]
	forceCloseFinishing  bool

	// pendingHead/pendingTail is the intrusive FIFO of batches that have been
	// returned from Get but not yet Done()'d, threaded through batch.next in
	// publish (== Get) order. We use it to fire producer ACK callbacks in
	// publish order even when the output's workers complete batches
	// concurrently and out of order; this preserves the invariant memqueue
	// maintains via its ackLoop pendingBatches list. Done() also blocks until
	// this list drains.
	pendingHead, pendingTail *batch[T]

	// ackHead/ackTail is the list of finished batches, in publish order,
	// whose ACK callbacks have not run yet. One goroutine per queue, ackLoop,
	// runs every callback, as in memqueue, so a producer's callbacks never
	// run concurrently or out of order.
	//
	// acking is true while ackLoop runs callbacks without holding mu, so the
	// queue is not marked done while a callback is still running. Guarded by
	// mu. ackWake wakes ackLoop.
	ackHead, ackTail *batch[T]
	acking           bool
	ackWake          chan struct{}
	// ackPending and readyForACKCallback are reusable scratch space for
	// fireAndRecycle: each producer's ACK count summed so far in the current
	// pass, and the producers whose ACK callback the pass will call, in the
	// order they first appear. Only ackLoop uses them.
	ackPending          map[*producer[T]]int
	readyForACKCallback []*producer[T]
	// scheduledACKs holds the ACK callbacks producers asked for with
	// ScheduleACK. ackLoop runs them.
	scheduledACKs *queue.ScheduledACKs

	// notify wakes Get when new events arrive. It is also handed out by
	// ReadyChan so a consumer can wait for events in a select instead.
	notify chan struct{}

	// Per-queue live-event cap. This bounds the live events on this one queue
	// (see live below), independently of and in addition to the
	// shared pool budget: a producer blocks when this queue reaches its limit
	// even if the pool still has free slots. It is what lets several queues on
	// one pool each enforce their own configured size while the pool is sized to
	// the largest of them.
	//
	//   live:  events published to this queue whose budget has not been
	//          returned yet: queued, in flight at the output, or finished and
	//          waiting for ackLoop. Counting the last group is what makes a
	//          slow ACK callback block producers. Maintained as an atomic so
	//          the reserve fast path is lock-free, mirroring the pool free list.
	//   limit: this queue's cap (0 = unlimited, bounded only by the pool).
	//   limWaiters/limMu/limCond: park point for producers blocked on the cap,
	//          touched only on the blocking slow path.
	//
	// Every publish writes live, and ackLoop writes it too. The padding keeps
	// live, limit and limWaiters on their own cache line, so those writes do
	// not slow down other goroutines using the fields around them. Without it,
	// small changes to this struct moved live next to a busy field and made
	// the ACK path about 20% slower.
	_          cpu.CacheLinePad
	live       atomic.Int64
	limit      atomic.Int64
	limWaiters atomic.Int64
	_          cpu.CacheLinePad
	limMu      sync.Mutex
	limCond    *sync.Cond

	closeOnce sync.Once
	closeCh   chan struct{} // closed on Close
	doneOnce  sync.Once
	doneCh    chan struct{} // closed when fully drained or force-closed
	forced    atomic.Bool

	debounce time.Duration // coalescing window for Get
}

func newQueue[T any](pool *Pool[T]) *Queue[T] {
	q := &Queue[T]{
		pool:      pool,
		head:      -1,
		tail:      -1,
		notify:    make(chan struct{}, 1),
		ackWake:   make(chan struct{}, 1),
		closeCh:   make(chan struct{}),
		doneCh:    make(chan struct{}),
		producers: make(map[*producer[T]]struct{}),
		debounce:  DefaultGetDebounce,
	}
	q.limCond = sync.NewCond(&q.limMu)
	q.ackPending = make(map[*producer[T]]int)
	q.scheduledACKs = queue.NewScheduledACKs()
	go q.ackLoop()
	return q
}

// SetTarget sets this queue's per-queue live-event cap to n, and is safe to call
// while the queue is in use. A producer blocks when this queue reaches n live
// events even if the pool still has free slots. n <= 0 means uncapped (bounded
// only by the pool). Lowering the cap takes effect lazily as in-flight events
// drain; raising it immediately unblocks any producers parked on the old cap.
//
// Setting a queue's cap also resizes the shared pool to the largest cap among
// the queues connected to it, so the pool always tracks its queues: a queue's
// cap can never be larger than the pool that backs it, and the pool shrinks when
// the queue holding the largest cap is lowered or leaves. The pool is therefore
// driven entirely through the queues — callers set per-queue caps, not the pool
// size directly.
func (q *Queue[T]) SetTarget(n int) {
	if n < 0 {
		n = 0
	}
	q.limit.Store(int64(n))
	// Resize the pool first (a raised cap grows the pool), then wake producers
	// parked on the cap so they find both the budget and a pool slot available.
	q.pool.syncTargetToQueues()
	q.wakeLimitWaiters()
}

// tryReserve takes one unit of this queue's live-event budget if it is under the
// cap, without blocking. It is the lock-free fast path: a CAS on the live
// counter, with limit==0 meaning unlimited.
func (q *Queue[T]) tryReserve() bool {
	for {
		lim := q.limit.Load()
		if lim <= 0 {
			q.live.Add(1)
			return true
		}
		cur := q.live.Load()
		if cur >= lim {
			return false
		}
		if q.live.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// reserve takes one unit of this queue's live-event budget, blocking until the
// queue is under its cap, the queue is closed, or ctx is done. It returns
// queue.ErrClosed when the queue is closing and ctx.Err() when ctx ends first.
// Like the pool's acquire, it re-checks after registering as a waiter so a
// release between the failed fast path and the park is not lost. limCond is
// only ever Broadcast, so a waiter leaving on ctx consumes no wake-up that
// another waiter needed.
func (q *Queue[T]) reserve(ctx context.Context) error {
	if q.tryReserve() {
		return nil
	}
	return q.reserveSlow(ctx)
}

// reserveSlow is reserve's blocking path, kept separate so the fast path
// carries no defer.
func (q *Queue[T]) reserveSlow(ctx context.Context) error {
	if ctx.Done() != nil {
		// Wake parked producers when ctx ends so this one sees ctx.Err().
		stop := context.AfterFunc(ctx, func() {
			q.limMu.Lock()
			q.limCond.Broadcast()
			q.limMu.Unlock()
		})
		defer stop()
	}
	for {
		q.limMu.Lock()
		q.limWaiters.Add(1)
		if q.tryReserve() {
			q.limWaiters.Add(-1)
			q.limMu.Unlock()
			return nil
		}
		if q.isClosing() {
			q.limWaiters.Add(-1)
			q.limMu.Unlock()
			return queue.ErrClosed
		}
		err := ctx.Err()
		if err != nil {
			q.limWaiters.Add(-1)
			q.limMu.Unlock()
			return err
		}
		q.limCond.Wait()
		q.limWaiters.Add(-1)
		q.limMu.Unlock()
		if q.isClosing() {
			return queue.ErrClosed
		}
		if q.tryReserve() {
			return nil
		}
	}
}

// releaseLive returns n units to this queue's live-event budget and wakes a
// producer parked on the cap.
func (q *Queue[T]) releaseLive(n int) {
	if n <= 0 {
		return
	}
	q.live.Add(int64(-n))
	q.wakeLimitWaiters()
}

// wakeLimitWaiters wakes producers parked on the per-queue cap, but only if one
// might be waiting. The racy waiters read is safe for the same reason the pool's
// signal is: a parked producer registers as a waiter before re-checking the cap.
func (q *Queue[T]) wakeLimitWaiters() {
	if q.limWaiters.Load() == 0 {
		return
	}
	q.limMu.Lock()
	q.limCond.Broadcast()
	q.limMu.Unlock()
}

// isClosing reports whether Close has been called on this queue.
func (q *Queue[T]) isClosing() bool { return chClosed(q.closeCh) }

// Producer returns a producer that publishes to this queue. Each producer is
// given a stable home shard for the pool's free list, spread across shards by
// a pool-global counter so concurrent producers tend to land on different
// shards.
func (q *Queue[T]) Producer(cfg queue.ProducerConfig) queue.Producer[T] {
	home := int((q.pool.homeCounter.Add(1) - 1) & uint64(q.pool.free.mask)) //nolint:gosec // G115: masked by the shard count, always a small non-negative index
	p := &producer[T]{queue: q, cfg: cfg, home: home, ackWait: make(chan struct{})}
	q.mu.Lock()
	if q.closing {
		// The queue is already (force-)closing. A producer created now will
		// never see its events drain, so hand back one whose ackWait is
		// already closed rather than registering it for a fan-out that has
		// already happened.
		q.mu.Unlock()
		p.forceCloseAckWait()
		return p
	}
	q.producers[p] = struct{}{}
	q.mu.Unlock()
	return p
}

func (q *Queue[T]) ReadyChan() <-chan struct{} {
	return q.notify
}

// removeProducer unregisters a producer from the force-close fan-out set. Called
// from producer.Close; safe to call for a producer that was never registered
// (e.g. one created after the queue began closing).
func (q *Queue[T]) removeProducer(p *producer[T]) {
	q.mu.Lock()
	delete(q.producers, p)
	q.mu.Unlock()
}

// Get returns a batch of events from this pipeline's FIFO. It blocks until at
// least one event is available, applies the queue's debounce coalescing window,
// then returns everything currently queued. It returns io.EOF once the queue is
// closed and drained.
func (q *Queue[T]) Get(maxEvents int) (queue.Batch[T], error) {
	debounced := false
	for {
		q.mu.Lock()
		if q.count > 0 {
			if !debounced && q.debounce > 0 && !q.closing && !q.forced.Load() {
				q.mu.Unlock()
				timer := time.NewTimer(q.debounce)
				select {
				case <-timer.C:
				case <-q.closeCh:
					timer.Stop()
				case <-q.pool.closed:
					timer.Stop()
					return nil, io.EOF
				}
				debounced = true
				continue
			}
			n := q.count
			if maxEvents > 0 {
				n = min(n, maxEvents)
			}
			b := q.buildBatchLocked(n)
			q.mu.Unlock()
			q.pool.observer.ConsumeEvents(n, 0)
			return b, nil
		}
		if q.forced.Load() || q.closing {
			q.mu.Unlock()
			return nil, io.EOF
		}
		q.mu.Unlock()

		select {
		case <-q.ReadyChan():
			// Loop and try to drain.
		case <-q.closeCh:
			// Loop; the closing/forced flags are now set, the next iteration
			// will either drain remaining events or return EOF.
		case <-q.pool.closed:
			return nil, io.EOF
		}
	}
}

// TryGet returns up to maxEvents events from the queue without blocking. It returns
// (nil, nil) when the queue is open but empty, and io.EOF once the queue is
// closed and drained.
//
// Unlike Get it applies no debounce coalescing window, so a caller that wants
// Get's batching behaviour has to impose the delay itself.
//
// When maxEvents caps the batch and events are left in the queue, TryGet
// re-signals ReadyChan before returning.
func (q *Queue[T]) TryGet(maxEvents int) (queue.Batch[T], error) {
	q.mu.Lock()
	if q.count > 0 {
		n := q.count
		if maxEvents > 0 {
			n = min(n, maxEvents)
		}
		b := q.buildBatchLocked(n)
		remaining := q.count
		q.mu.Unlock()
		q.pool.observer.ConsumeEvents(n, 0)
		if remaining > 0 {
			q.signal()
		}
		return b, nil
	}
	if q.forced.Load() || q.closing {
		q.mu.Unlock()
		return nil, io.EOF
	}
	q.mu.Unlock()

	return nil, nil
}

func (q *Queue[T]) GetDebounce() time.Duration {
	return q.debounce
}

// buildBatchLocked removes the first n events from this pipeline's FIFO and
// returns them as a recycled batch, appended to the pending-ack list so
// producer ACK callbacks still fire in publish order. It must be called with
// q.mu held and 0 < n <= q.count.
func (q *Queue[T]) buildBatchLocked(n int) *batch[T] {
	b := q.pool.getBatch()
	b.queue = q
	d := q.pool.dir.Load()
	cur := q.head
	for range n {
		b.indices = append(b.indices, cur)
		cur = d.slot(cur).next
	}
	q.head = cur
	if cur == -1 {
		q.tail = -1
	}
	q.count -= n
	if q.pendingTail != nil {
		q.pendingTail.next = b
	} else {
		q.pendingHead = b
	}
	q.pendingTail = b
	return b
}

// Close shuts down the queue.
//
// With force=false the queue continues to deliver already-queued events;
// once they all drain (Get returns them and the resulting batches are
// acked), Done() unblocks and producer ACK callbacks fire normally for
// every event that was delivered.
//
// With force=true any events still in the FIFO are released back to the
// pool without ACK callbacks, and batches still held by workers get no ACK
// callbacks when their Done eventually runs: the caller gave up on these
// events. Batches that were already done and ready for ackLoop still get
// their callbacks, because their events were delivered. Once ackLoop has
// finished those callbacks, every producer's ACKWaitChan is closed and then
// Done() unblocks, so after Done() no callback is running and none will
// start.
func (q *Queue[T]) Close(force bool) error {
	q.mu.Lock()
	if force {
		// Set under q.mu so that Done, which reads it under q.mu, either
		// moves its batch to the ack list before the force-close or not at
		// all.
		q.forced.Store(true)
	}
	q.closing = true
	// On force-close, move the producer set aside so finishForceClose can
	// close every producer's ackWait once ackLoop is idle. A graceful close
	// leaves the set intact: events keep draining and each producer's ackWait
	// closes naturally as its events are acked (and a later force-close, e.g.
	// on timeout, can still close them).
	var releaseIndices []int
	abandonedLive := 0
	if force {
		if len(q.producers) > 0 {
			for p := range q.producers {
				q.forceClosedProducers = append(q.forceClosedProducers, p)
			}
			q.producers = make(map[*producer[T]]struct{})
		}
		if q.count > 0 {
			// Walk the FIFO and gather the slots so we can release them back to
			// the pool below, outside the lock, to keep the critical section short.
			cur := q.head
			for cur != -1 {
				releaseIndices = append(releaseIndices, cur)
				cur = q.pool.slot(cur).next
			}
			q.head = -1
			q.tail = -1
			q.count = 0
		}
		// Drop the in-flight batch list. Batches still held by workers
		// return their own budget when their Done runs, and get no ACK
		// callbacks (see batch.Done). Batches that are done but waiting
		// behind an unfinished one never reach ackLoop now, so return
		// their budget here. Batches already on the ack list keep it until
		// ackLoop runs their callbacks.
		for pending := q.pendingHead; pending != nil; pending = pending.next {
			if pending.done {
				abandonedLive += len(pending.indices)
			}
		}
		q.pendingHead = nil
		q.pendingTail = nil
	}
	q.mu.Unlock()

	// Wake any blocked Get, and any producer parked waiting for a free slot on
	// this queue so it can observe closeCh and return.
	q.closeOnce.Do(func() {
		close(q.closeCh)
		q.pool.free.wakeAll()
		// Wake producers parked on this queue's per-queue cap so they observe
		// closeCh and return.
		q.wakeLimitWaiters()
	})
	q.signal()
	// Wake ackLoop so it can exit once there is nothing left to run.
	select {
	case q.ackWake <- struct{}{}:
	default: // ackLoop is already due to run
	}

	if len(releaseIndices) > 0 {
		var zero T
		for _, i := range releaseIndices {
			s := q.pool.slot(i)
			s.event = zero
			s.producer = nil
			s.next = -1
		}
		q.pool.observer.RemoveEvents(len(releaseIndices), 0)
		q.pool.releaseSlots(releaseIndices)
		// These FIFO events left circulation; return their per-queue budget.
		q.releaseLive(len(releaseIndices))
	}
	q.releaseLive(abandonedLive)

	if force {
		// If ackLoop is idle, finish now. Otherwise ackLoop finishes once it
		// has run the callbacks of batches already on the ack list.
		q.finishForceClose()
	} else {
		// Signal Done if the FIFO is empty and no batches or callbacks are
		// left.
		q.mu.Lock()
		q.maybeMarkDone()
		q.mu.Unlock()
	}

	q.pool.disconnect(q)
	return nil
}

// Done returns a channel that is closed once the queue is fully shut down and
// no ACK callback is running or left to run. With force=false that is when the
// last in-flight batch is acked; with force=true it is when ackLoop finishes
// the callbacks it already had (see Close).
func (q *Queue[T]) Done() <-chan struct{} { return q.doneCh }

// QueueType identifies the implementation.
func (q *Queue[T]) QueueType() string { return QueueType }

// BufferConfig reports this queue's effective maximum live events: the smaller
// of its per-queue cap (if set) and the shared pool budget. With no per-queue
// cap it is just the pool budget.
func (q *Queue[T]) BufferConfig() queue.BufferConfig {
	maxEvents := q.pool.Target()
	if lim := int(q.limit.Load()); lim > 0 {
		maxEvents = min(maxEvents, lim)
	}
	return queue.BufferConfig{MaxEvents: maxEvents}
}

// signal wakes a goroutine blocked in Get, or one waiting on ReadyChan.
// Non-blocking: at most one pending wake-up is buffered.
func (q *Queue[T]) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// maybeMarkDone closes doneCh if the queue is closing and fully drained: no
// events left in the FIFO, no batches still in flight at the consumer, and no
// ACK callbacks left to run. So when Done is closed, every callback has
// finished. After a force-close it does nothing: finishForceClose closes
// doneCh instead. It must be called with q.mu held.
func (q *Queue[T]) maybeMarkDone() {
	if q.forced.Load() {
		return
	}
	if q.closing && q.count == 0 && q.pendingHead == nil && q.ackHead == nil && !q.acking {
		q.markDone()
	}
}

// finishForceClose closes the ackWait of every producer that was open at
// Close(true), then closes doneCh, once ackLoop has run the callbacks of every
// batch already on the ack list. Closing ackWait any earlier would let a
// client be finalized before those callbacks deliver its ACKs.
//
// Close and ackLoop both call it, without q.mu held. Only one of them does the
// work; doneCh is closed after the ackWaits, so Done still means everything is
// finished.
func (q *Queue[T]) finishForceClose() {
	q.mu.Lock()
	if !q.forced.Load() || q.forceCloseFinishing || q.ackHead != nil || q.acking {
		q.mu.Unlock()
		return
	}
	q.forceCloseFinishing = true
	producers := q.forceClosedProducers
	q.forceClosedProducers = nil
	q.mu.Unlock()

	// Call forceCloseAckWait without q.mu held. A producer that is closing
	// its own ackWait at the same moment holds the same sync.Once while it
	// waits for q.mu, so holding q.mu here would deadlock.
	for _, p := range producers {
		p.forceCloseAckWait()
	}
	q.markDone()
}

// markDone closes doneCh idempotently.
func (q *Queue[T]) markDone() {
	q.doneOnce.Do(func() { close(q.doneCh) })
}

// moveReadyLocked moves finished batches from the front of the pending list
// to the ack list and wakes ackLoop to run their callbacks. It stops at the
// first batch that isn't finished, so callbacks always run in publish order.
// It also checks whether the queue is now fully drained. Must be called with
// q.mu held.
func (q *Queue[T]) moveReadyLocked() {
	moved := false
	for q.pendingHead != nil && q.pendingHead.done {
		ready := q.pendingHead
		q.pendingHead = ready.next
		ready.next = nil
		if q.ackTail == nil {
			q.ackHead = ready
		} else {
			q.ackTail.next = ready
		}
		q.ackTail = ready
		moved = true
	}
	if q.pendingHead == nil {
		q.pendingTail = nil
	}
	if moved {
		select {
		case q.ackWake <- struct{}{}:
		default: // ackLoop is already due to run
		}
	}
	q.maybeMarkDone()
}

// ackLoop runs the ACK callbacks of the batches on the ack list, in publish
// order. It runs them without holding q.mu, so a callback can publish to the
// queue or complete a batch without deadlocking. It returns when the queue is
// closing and fully drained, or force-closed, and its callbacks have finished.
// It also runs the callbacks producers schedule with ScheduleACK, which Done
// doesn't wait for.
//
// A callback must not wait for this queue's Done: Done waits for the
// callbacks to finish, so it would deadlock.
func (q *Queue[T]) ackLoop() {
	for {
		// Done and Release wake ackLoop when they add batches. Close always
		// wakes it, so it can exit. ScheduleACK wakes it through
		// scheduledACKs.
		select {
		case <-q.ackWake:
		case <-q.scheduledACKs.Wake():
		}
		q.scheduledACKs.Run()
		q.mu.Lock()
		for q.ackHead != nil {
			head := q.ackHead
			q.ackHead, q.ackTail = nil, nil
			q.acking = true
			q.mu.Unlock()
			q.fireAndRecycle(head)
			q.mu.Lock()
		}
		q.acking = false
		q.maybeMarkDone()
		exit := q.closing && q.count == 0 && q.pendingHead == nil
		q.mu.Unlock()
		q.finishForceClose()
		if exit {
			q.scheduledACKs.Stop()
			return
		}
	}
}
