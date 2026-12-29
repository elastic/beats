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
// listener, never ahead of the events they acknowledge, and passes
// ClientClosed on after them.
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
// min(acked, reported) ACKs in all. Whoever makes the later of an event's two
// increments, of reported and of acked, finds its ACK ready, so no ACK is held
// for good.
//
// The listener is called from several goroutines: the queue's, which ACKs;
// the publisher's, which releases an ACK that arrived early once it has
// reported the event and released the client's lock, so a listener may call
// back into the client; and the one that disconnects the client. Only the one
// that sets draining calls it, until nothing is left to pass on; the others
// leave their calls to it and return without waiting, so a listener that
// calls back into the gate from its own call does not deadlock. So the
// listener's calls never overlap and arrive in order, with no lock held:
// listeners that hand an input its ACKs, such as
// acker.LastEventPrivateReporter, would otherwise let an older ACK reach the
// input after a newer one and move its cursor back.
//
// Because a goroutine may leave its ACK to another, the queue's ACK callback
// can return, and the producer report every event acknowledged, before the
// listener has the ACK. The client is disconnected only after that, so close
// passes ClientClosed through the gate: whoever drains calls it after every
// ACK that was ready when close was called, and the listener never sees
// ClientClosed ahead of them.
type ackGate struct {
	listener beat.EventListener
	reported atomic.Uint64
	acked    atomic.Uint64
	released atomic.Uint64
	draining atomic.Bool
	// closing is set by close; closed once ClientClosed was called.
	closing atomic.Bool
	closed  atomic.Bool
}

// report records that the listener was told of one more published event.
// Call it after AddEvent(e, true) returns, never before: release counts on the
// listener knowing every event reported counts. An ACK that arrived before the
// event was reported is passed on only by the next release, so call release
// afterwards, with no lock held, unless the event was reported before it was
// queued, as Publish reports it: its ACK cannot arrive first.
func (g *ackGate) report() {
	g.reported.Add(1)
}

// ack records that the queue ACKed n more events.
func (g *ackGate) ack(n int) {
	g.acked.Add(uint64(n)) //nolint:gosec // G115: n is an ACK count, never negative
	g.release()
}

// close calls the listener's ClientClosed once, after every ACK it may be
// given now. It returns at once if another goroutine is calling the listener:
// that goroutine calls ClientClosed when it is done.
func (g *ackGate) close() {
	g.closing.Store(true)
	g.release()
}

// release passes on the ACKs the listener may now be given, then ClientClosed
// if close was called. Only the goroutine that sets draining calls the
// listener, so its calls never overlap and arrive in order; any other leaves
// its calls to that goroutine.
func (g *ackGate) release() {
	for g.pending() && g.draining.CompareAndSwap(false, true) {
		for {
			released := g.released.Load()
			target := min(g.acked.Load(), g.reported.Load())
			if target > released {
				g.released.Store(target)
				g.listener.ACKEvents(int(target - released)) //nolint:gosec // G115: bounded by an ACK count
				continue
			}
			if g.closing.Load() && !g.closed.Load() {
				g.closed.Store(true)
				g.listener.ClientClosed()
				continue
			}
			break
		}
		// A call left here after the last check may have seen draining set
		// and returned: the loop condition takes it.
		g.draining.Store(false)
	}
}

// pending reports whether the listener has a call due: ACKs it may be given
// that are not passed on yet, or ClientClosed. Checking it first spares the
// common case, nothing to pass on, the compare-and-swap on draining.
func (g *ackGate) pending() bool {
	return min(g.acked.Load(), g.reported.Load()) > g.released.Load() ||
		(g.closing.Load() && !g.closed.Load())
}
