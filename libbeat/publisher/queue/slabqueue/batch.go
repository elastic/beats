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

// batch is a queue.Batch[T] over a (possibly non-contiguous) slice of slot
// indices into the pool's backing array.
//
// Concurrency: a batch instance flows along a strict hand-off path —
// Queue.Get creates it, the eventConsumer hands it to an output worker
// via a synchronizing channel send, and the worker is the sole caller
// of FreeEntries (via newBatch in the pipeline package) and Done. Each
// hand-off is a happens-before edge, so the non-atomic state below
// (`freed`, and the post-Done sweep state) is safe without atomic ops.
// The only multi-goroutine interaction is the sweep of pendingBatches
// at the tail of Done, which is serialized through Queue.mu.
type batch[T any] struct {
	queue   *Queue[T]
	indices []int
	freed   bool // true after FreeEntries has cleared the events; read/written by a single goroutine, ordering provided by the consumer→worker channel hand-off

	// next links this batch into Queue.pendingHead/pendingTail, an intrusive
	// FIFO of in-flight batches in publish order. Set under Queue.mu in Get
	// and only cleared by Done's sweep as the front of the list drains.
	next *batch[T]

	// Filled in by Done() before marking the batch ready. The owning Queue
	// invokes these in publish order as the pending list's prefix drains.
	// Reads happen under Queue.mu in the sweep, after `done` is set true.
	done bool
	// liveReturned is true once Done has returned this batch's live-event
	// budget, so ackLoop and Close don't return it again. Guarded by
	// Queue.mu.
	liveReturned bool
	ackProducers []*producer[T]
	ackCounts    []int
}

// Count returns the number of events in the batch.
func (b *batch[T]) Count() int { return len(b.indices) }

// Entry returns the i-th event. Must not be called after FreeEntries.
func (b *batch[T]) Entry(i int) T {
	return b.queue.pool.slot(b.indices[i]).event
}

// FreeEntries clears the event field in each slot to allow the GC to collect
// the event data while the batch is still in flight at the output. The slot
// itself is not yet returned to the pool; that happens in Done.
//
// FreeEntries must not be called after Done or Release. The b.queue == nil
// check below only catches some of those calls; see Done.
func (b *batch[T]) FreeEntries() {
	if b.freed || b.queue == nil {
		return
	}
	var zero T
	for _, i := range b.indices {
		b.queue.pool.slot(i).event = zero
	}
	b.freed = true
}

// Done acknowledges the batch. Slots are returned to the pool immediately so
// new publishes can proceed, but producer ACK callbacks wait until every
// earlier batch is also done. As with memqueue, callbacks run in publish
// order, so order-sensitive consumers such as filestream's registry see
// counts that match the events they published.
//
// Call Done or Release exactly once per batch. Nothing enforces this: a
// second call made before the batch is recycled would return its slots to
// the pool twice, and two later events could then share a slot. The
// b.queue == nil check below only catches some calls made after recycling,
// because a recycled batch may already have been reused.
func (b *batch[T]) Done() {
	if b.queue == nil {
		return
	}
	pool := b.queue.pool

	// Walk slots: collect per-producer counts, clear slot state. Most
	// batches come from a single producer so the linear search stays
	// small. Reuse b's own slice backing arrays (set by Get from a
	// recycled batch) to avoid allocating per Done. The directory only
	// grows under growMu and always covers an index this batch holds, so
	// load it once instead of per slot.
	var zero T
	b.ackProducers = b.ackProducers[:0]
	b.ackCounts = b.ackCounts[:0]
	d := pool.dir.Load()
	for _, i := range b.indices {
		s := d.slot(i)
		if s.producer != nil {
			found := false
			for j, p := range b.ackProducers {
				if p == s.producer {
					b.ackCounts[j]++
					found = true
					break
				}
			}
			if !found {
				b.ackProducers = append(b.ackProducers, s.producer)
				b.ackCounts = append(b.ackCounts, 1)
			}
		}
		if !b.freed {
			s.event = zero
		}
		s.producer = nil
		s.next = -1
	}

	// Return the slots to the shared pool now. Every queue on the pool draws
	// from the same slots, so other queues should not wait for this queue's
	// ACK callbacks.
	//
	// This queue's own live-event budget is usually not returned here. ackLoop
	// returns it when it takes the batch to run its callbacks (see
	// fireAndRecycle). That way, if a callback is slow, finished batches
	// waiting for ackLoop still count against this queue's limit, and its
	// producers eventually block. memqueue gives the same backpressure.
	pool.observer.RemoveEvents(len(b.indices), 0)
	pool.releaseSlots(b.indices)

	// Mark this batch done and pass any batches that are now ready to the
	// queue's ackLoop, which runs their ACK callbacks in publish order and
	// recycles them.
	q := b.queue
	// Read the count before marking the batch done. Once it is done, another
	// batch's Done can pass it to ackLoop, which may recycle it at any time.
	eventCount := len(b.indices)
	q.mu.Lock()
	b.done = true
	// Two cases return the live-event budget here instead of in ackLoop.
	//
	// A batch that finishes after a force-close gets no ACK callbacks, so it
	// never goes to ackLoop.
	//
	// A batch that finishes while an earlier batch is still at the output
	// can't go to ackLoop until that batch finishes too. It is waiting for
	// the output, not for a callback, so holding its budget gives no
	// backpressure against slow callbacks. It would only stop producers from
	// sending the events the output may be waiting for. For example, an
	// output that groups several batches into one request waits for more
	// events before sending a partly full request.
	abandoned := q.forced.Load()
	waitingBehindUnfinishedBatch := !abandoned && q.pendingHead != b
	if waitingBehindUnfinishedBatch {
		b.liveReturned = true
	}
	if !abandoned {
		q.moveReadyLocked()
	}
	q.mu.Unlock()
	if abandoned || waitingBehindUnfinishedBatch {
		q.releaseLive(eventCount)
	}
}

// fireAndRecycle runs the producer ACK callbacks for a list of batches in
// publish order, then returns the batches to the recycle pool. Only ackLoop
// calls it. The list is no longer reachable from the queue, so it is safe to
// read without q.mu, and a callback can publish to the queue without
// deadlocking.
//
// Each producer's callback is called once for the whole list, with the total
// count, as memqueue's ackLoop does. Each producer still gets its ACKs in
// order, and when ackLoop falls behind it makes fewer calls, not more.
//
// Every batch on the list gets its callbacks, even if Close(true) runs while it
// waits: its events were delivered before the force-close. Batches that finish
// after a force-close never reach this list (see Done).
func (q *Queue[T]) fireAndRecycle(head *batch[T]) {
	// Add up each producer's counts, and the list's event count.
	readyForACKCallback := q.readyForACKCallback[:0]
	eventCount := 0
	for ab := head; ab != nil; ab = ab.next {
		if !ab.liveReturned {
			eventCount += len(ab.indices)
		}
		for producerIndex, pr := range ab.ackProducers {
			if _, seen := q.ackPending[pr]; !seen {
				// First ACK for pr in this pass: list it once, in the
				// order producers first appear, so callbacks run in
				// that order. Its count keeps adding up in ackPending.
				readyForACKCallback = append(readyForACKCallback, pr)
			}
			q.ackPending[pr] += ab.ackCounts[producerIndex]
		}
	}

	// Return the live-event budget of every batch in the list before running
	// any callback. memqueue also frees buffer space before its callbacks run.
	//
	// Returning it before rather than after matters when a callback publishes
	// to this same queue. If the queue were full, that publish would wait for
	// budget, and only this goroutine can return it, so it would wait forever.
	//
	// Batches that finished behind an unfinished batch already returned their
	// budget in Done. The others return it only when ackLoop takes them. While
	// a slow callback runs, batches that finish behind it wait on the ack list
	// and keep their budget. Once this queue reaches its limit, its producers
	// block until the callback returns. Without that, finished batches would
	// pile up on the ack list with no limit.
	q.releaseLive(eventCount)

	// Call each producer's callback and advance its finished count so its
	// ackWait can close. After a force-close, Queue.Close has already closed
	// every producer's ackWait and finishN does nothing more.
	for _, pr := range readyForACKCallback {
		count := q.ackPending[pr]
		if pr.cfg.ACK != nil {
			pr.cfg.ACK(count)
		}
		pr.finishN(count)
	}
	clear(readyForACKCallback) // drop the producer references
	q.readyForACKCallback = readyForACKCallback[:0]
	clear(q.ackPending)

	// Capture next before putBatch clears the .next field.
	for ab := head; ab != nil; {
		next := ab.next
		q.pool.putBatch(ab)
		ab = next
	}
}

// Release returns this batch's slot indices to the pool's free list
// without firing producer ACK callbacks. Used by the pipeline on
// shutdown when the consumer is abandoning a batch it cannot deliver;
// pool slots must be reclaimed (otherwise the pool's effective capacity
// shrinks for the process lifetime) but the producer must not be told
// the events were delivered.
//
// Release is safe to call concurrently with Done on different batches;
// it takes Queue.mu to remove this batch from the pending FIFO if it's
// still there. Calling Release on a batch whose Done has already run
// (slots already in pool.free) would double-release, so Release should
// only be called on batches the consumer is *abandoning* — never after
// any Done/Drop path.
//
// Caller contract — IMPORTANT: see queue.Batch.Release. Release must
// only be invoked when no further batches from the same producer are
// in flight. In this repo Release is reached only on pipeline
// shutdown, where that invariant holds.
func (b *batch[T]) Release() {
	// Only catches some repeat calls; see Done.
	if b.queue == nil {
		return
	}
	pool := b.queue.pool

	// Clear slot state and gather per-producer counts. Unlike Done we do not fire
	// producer ACK callbacks for these abandoned events, but we still collect
	// counts so we can advance each producer's finished count below: an abandoned
	// event is "finished" for ackWait purposes, so a producer whose tail batch is
	// Released does not strand its ACKWaitChan.
	var zero T
	d := pool.dir.Load()
	b.ackProducers = b.ackProducers[:0]
	b.ackCounts = b.ackCounts[:0]
	for _, i := range b.indices {
		s := d.slot(i)
		if s.producer != nil {
			found := false
			for j, pr := range b.ackProducers {
				if pr == s.producer {
					b.ackCounts[j]++
					found = true
					break
				}
			}
			if !found {
				b.ackProducers = append(b.ackProducers, s.producer)
				b.ackCounts = append(b.ackCounts, 1)
			}
		}
		if !b.freed {
			s.event = zero
		}
		s.producer = nil
		s.next = -1
	}

	// Return slots to the pool.
	pool.observer.RemoveEvents(len(b.indices), 0)
	n := len(b.indices)
	pool.releaseSlots(b.indices)
	// Return the per-queue budget for the abandoned events.
	b.queue.releaseLive(n)

	// Remove the batch from the pending FIFO if it's still there. Done's sweep
	// relies on the per-batch `done` flag and walks from the head; for a Released
	// batch we splice it out wherever it sits, then drain the now-exposed ready
	// prefix exactly as Done would — otherwise completed-but-stalled successors
	// behind us would sit in pendingHead indefinitely, blocking q.Done() and
	// leaking their ACK callbacks + batch objects.
	q := b.queue
	q.mu.Lock()
	var prev *batch[T]
	for cur := q.pendingHead; cur != nil; cur = cur.next {
		if cur == b {
			if prev == nil {
				q.pendingHead = cur.next
			} else {
				prev.next = cur.next
			}
			if q.pendingTail == cur {
				q.pendingTail = prev
			}
			break
		}
		prev = cur
	}
	b.next = nil
	// Removing b may have unblocked finished batches behind it. Pass them to
	// ackLoop, which runs their ACK callbacks in publish order and recycles
	// them.
	q.moveReadyLocked()
	q.mu.Unlock()

	// Advance finished accounting for this batch's own (abandoned) events so a
	// producer whose tail batch is Released still has its ackWait closed. Done
	// outside q.mu because finishN may close ackWait and call removeProducer
	// (which takes q.mu). No ACK callback fires for abandoned events. Under
	// force-close ackWait is already closed by Queue.Close, so finishN here is
	// a harmless no-op.
	for i, pr := range b.ackProducers {
		pr.finishN(b.ackCounts[i])
	}

	// b is no longer reachable from the queue, so it is safe to recycle. It
	// was removed above and never marked done, so it never reaches the ack
	// list and its callbacks never run, which is the point of Release.
	pool.putBatch(b)
}
