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

// ackGate passes the queue's ACKs for one client on to the client's event
// listener, never ahead of the events they acknowledge.
//
// An ACK from the queue is only a count, which the listener matches, in order,
// to the events it was told of with AddEvent(e, true): acker.TrackingCounter
// panics on an ACK for an event it was not told of. PublishContext tells the
// listener of an event only once the queue took it, so that a cancelled
// publish leaves the listener nothing to wait for. A consumer may read and ACK
// the event before the producer returns it to the client, so its ACK can
// arrive first: ackGate holds such an ACK back until the event is reported.
//
// The three counts only grow. reported counts the events reported to the
// listener as published, acked the events the queue ACKed, and released the
// ACKs passed on to the listener. The listener may be given
// min(acked, reported) ACKs in all. release claims the ones not yet given by
// moving released with a compare-and-swap, so no ACK is given twice, and calls
// the listener with no lock held. Whoever makes the later of an event's two
// increments, of reported and of acked, then releases its ACK or finds it
// released, so no ACK is held for good.
//
// The listener is called from two goroutines: the queue's, which ACKs, and the
// publisher's, which releases an ACK it held. Their calls can overlap only
// when an ACK arrived before its event was reported, and then pass on
// disjoint ACKs.
type ackGate struct {
	listener beat.EventListener
	reported atomic.Uint64
	acked    atomic.Uint64
	released atomic.Uint64
}

// eventReported records that the listener was told of one more published
// event. Call it after AddEvent(e, true) returns, never before: release counts
// on the listener knowing every event reported counts.
func (g *ackGate) eventReported() {
	g.reported.Add(1)
	g.release()
}

// ack records that the queue ACKed n more events.
func (g *ackGate) ack(n int) {
	g.acked.Add(uint64(n)) //nolint:gosec // G115: n is an ACK count, never negative
	g.release()
}

// release passes on the ACKs the listener may now be given.
func (g *ackGate) release() {
	for {
		released := g.released.Load()
		// Either load may be stale, which only makes target smaller: a
		// later increment's own release passes on the rest.
		target := min(g.acked.Load(), g.reported.Load())
		if target <= released {
			return
		}
		if g.released.CompareAndSwap(released, target) {
			g.listener.ACKEvents(int(target - released)) //nolint:gosec // G115: bounded by an ACK count
			return
		}
	}
}
