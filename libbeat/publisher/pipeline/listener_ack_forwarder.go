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
// event listener, followed by ClientClosed once the client is disconnected.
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
// One goroutine: only the queue's ACK goroutine calls forward, which is what
// calls the listener. It runs from the producer's ACK callback, or from a
// callback the client asks for with Producer.ScheduleACK when there is
// something to forward that no ACK will trigger: a held ACK whose event has
// just been added, or ClientClosed. So listener calls never overlap and
// arrive in order. Only after the queue's ACK goroutine has stopped does
// disconnect call forward itself.
type listenerACKForwarder struct {
	listener beat.EventListener

	// added and acked only increase. The publisher adds to added and the
	// queue's ACK goroutine to acked; each reads the other.
	added   atomic.Uint64 // events passed to AddEvent as published
	acked   atomic.Uint64 // events the queue has ACKed
	closing atomic.Bool   // the client was disconnected

	// Only forward uses these.
	forwarded uint64 // ACKs passed to the listener
	closed    bool   // ClientClosed was called
}

// eventAdded records that AddEvent(e, true) was called for one more event. It
// returns true if the event's ACK has already arrived and is being held back:
// the caller must then have the queue's ACK goroutine call forward.
//
// No ACK is missed: if the queue's ACK callback read added before this
// increment, this read of acked sees that callback's ACK, because atomics are
// sequentially consistent.
func (f *listenerACKForwarder) eventAdded() bool {
	added := f.added.Add(1)
	return f.acked.Load() >= added
}

// ack records that the queue ACKed n more events, and forwards what it can.
// It runs on the queue's ACK goroutine.
func (f *listenerACKForwarder) ack(n int) {
	f.acked.Add(uint64(n)) //nolint:gosec // G115: n is an ACK count, never negative
	f.forward()
}

// close records that the client was disconnected. The next forward calls
// ClientClosed, after the ACKs it can forward.
func (f *listenerACKForwarder) close() {
	f.closing.Store(true)
}

// forward passes the listener the ACKs it may now receive, then ClientClosed
// if close was called. It must only run on the queue's ACK goroutine, or once
// that goroutine has stopped.
func (f *listenerACKForwarder) forward() {
	if target := min(f.acked.Load(), f.added.Load()); target > f.forwarded {
		n := target - f.forwarded
		f.forwarded = target
		f.listener.ACKEvents(int(n)) //nolint:gosec // G115: bounded by an ACK count
	}
	if !f.closed && f.closing.Load() {
		f.closed = true
		f.listener.ClientClosed()
	}
}
