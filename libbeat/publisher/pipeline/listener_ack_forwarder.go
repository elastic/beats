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
	"sync/atomic"

	"github.com/elastic/beats/v7/libbeat/beat"
)

// listenerACKForwarder forwards a client's ACKs from the queue to the client's
// event listener. It handles two problems.
//
// Early ACKs: PublishContext calls the listener's AddEvent only after the queue
// accepts the event, so a cancelled publish never reaches the listener. But the
// queue can ACK the event before AddEvent has been called. Listeners match ACKs
// to the events passed to AddEvent, in order, so an ACK that arrives before its
// event would be counted against the wrong event, or against none.
// acker.EventPrivateReporter, for example, would have no private data to
// report for it. So the forwarder holds an ACK back until AddEvent has been
// called for its event.
//
// Ordering: ACKs can be forwarded from several goroutines: the queue's ACK
// callback, PublishContext (for an early ACK), and disconnect (for
// ClientClosed). The forwarder lets only one goroutine at a time call the
// listener, so calls never overlap and arrive in order. Otherwise a listener
// such as acker.LastEventPrivateReporter could give an input an older cursor
// after a newer one.
//
// Three counters track progress. They only increase:
//   - added: events passed to AddEvent as published
//   - acked: events the queue has ACKed
//   - forwarded: ACKs forwarded to the listener
//
// The listener may receive min(acked, added) ACKs in total.
//
// The goroutine that sets draining does all pending listener calls. Any other
// goroutine returns right away instead of waiting, so a listener can call back
// into the client, for example to close it, without deadlocking. As a result,
// the queue's ACK callback can return before the listener has received that
// ACK. That is why ClientClosed also goes through the forwarder: it is always
// the listener's last call.
type listenerACKForwarder struct {
	listener  beat.EventListener
	added     atomic.Uint64
	acked     atomic.Uint64
	forwarded atomic.Uint64
	draining  atomic.Bool
	closing   atomic.Bool // close was called
	closed    atomic.Bool // ClientClosed was called
}

// eventAdded records that AddEvent(e, true) was called for one more event.
// Call it after AddEvent returns. If the event's ACK may already have arrived,
// as with PublishContext, call forward afterwards, without holding the
// client's lock.
func (f *listenerACKForwarder) eventAdded() {
	f.added.Add(1)
}

// ack records that the queue ACKed n more events, and forwards what it can.
func (f *listenerACKForwarder) ack(n int) {
	f.acked.Add(uint64(n)) //nolint:gosec // G115: n is an ACK count, never negative
	f.forward()
}

// close calls the listener's ClientClosed once, after any ACKs that can be
// forwarded now. If another goroutine is calling the listener, close returns
// right away and that goroutine calls ClientClosed when it finishes.
func (f *listenerACKForwarder) close() {
	f.closing.Store(true)
	f.forward()
}

// forward sends the listener the ACKs it may now receive, then ClientClosed
// if close was called. If another goroutine is already doing this, forward
// returns and leaves the work to it.
func (f *listenerACKForwarder) forward() {
	for f.pending() && f.draining.CompareAndSwap(false, true) {
		for {
			forwarded := f.forwarded.Load()
			target := min(f.acked.Load(), f.added.Load())
			if target > forwarded {
				f.forwarded.Store(target)
				f.listener.ACKEvents(int(target - forwarded)) //nolint:gosec // G115: bounded by an ACK count
				continue
			}
			if f.closing.Load() && !f.closed.Load() {
				f.closed.Store(true)
				f.listener.ClientClosed()
				continue
			}
			break
		}
		f.draining.Store(false)
		// Check again: another goroutine may have added work after our last
		// check, seen draining set, and returned without doing it.
	}
}

// pending reports whether there is anything to forward. Checking it before
// the compare-and-swap keeps the common case, nothing to do, cheap.
//
// Its loads aren't atomic together, which is fine: the counters only grow, so
// a stale read only delays work, and the goroutine holding draining re-reads
// them before calling the listener.
func (f *listenerACKForwarder) pending() bool {
	return min(f.acked.Load(), f.added.Load()) > f.forwarded.Load() ||
		(f.closing.Load() && !f.closed.Load())
}
