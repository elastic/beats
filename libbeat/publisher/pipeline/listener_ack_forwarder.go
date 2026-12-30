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
	"sync"

	"github.com/elastic/beats/v7/libbeat/beat"
)

// listenerACKForwarder passes a client's ACKs from the queue to the client's
// event listener, making sure the listener hears about each event in AddEvent
// before any ACK that covers it.
//
// Publish calls AddEvent before queueing an event, so the event's ACK can't
// arrive first. PublishContext calls AddEvent only after the queue accepts the
// event, so that a cancelled publish is never reported to the listener. But
// the queue may ACK the event before PublishContext gets to call AddEvent.
// Listeners match ACKs to the events passed to AddEvent, in order, so an ACK
// that arrived first would be counted against the wrong event, or against
// none.
//
// So PublishContext records its event here before publishing it. If an ACK
// that covers the event arrives first, the queue's ACK goroutine calls
// AddEvent for it, then ACKEvents. Otherwise PublishContext calls AddEvent
// once the queue has accepted the event. Either way AddEvent is called once,
// before the ACK.
//
// ACKEvents always runs on the queue's ACK goroutine, never on the publishing
// goroutine: the publisher may hold locks that the listener's ACK handling
// needs.
type listenerACKForwarder struct {
	listener beat.EventListener

	// queued counts the client's events the queue has accepted. Only the
	// publish paths use it, and the client runs them one at a time.
	queued uint64

	// mu guards the fields below. It also makes AddEvent for the pending
	// event run once, from whichever goroutine gets there first.
	mu sync.Mutex
	// acked counts the client's events the queue has ACKed.
	acked uint64
	// pending is the event PublishContext is publishing, while hasPending is
	// true. pendingIndex is the number of events queued before it, so once
	// more than pendingIndex events are ACKed, the ACKs cover it.
	pending      beat.Event
	pendingIndex uint64
	hasPending   bool
}

// eventQueued records that the queue accepted an event whose AddEvent has
// already been called, as Publish does.
func (f *listenerACKForwarder) eventQueued() {
	f.queued++
}

// startPublish records e, which PublishContext is about to publish. The
// caller must then call publishAccepted or publishFailed.
func (f *listenerACKForwarder) startPublish(e beat.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending = e
	f.pendingIndex = f.queued
	f.hasPending = true
}

// publishAccepted records that the queue accepted the event passed to
// startPublish, and calls AddEvent for it unless its ACK already did.
func (f *listenerACKForwarder) publishAccepted() {
	f.mu.Lock()
	if f.hasPending {
		f.addPendingLocked()
	}
	f.mu.Unlock()
	f.queued++
}

// publishFailed records that the queue did not accept the event passed to
// startPublish. The queue will never ACK it, so the listener never hears of
// it.
func (f *listenerACKForwarder) publishFailed() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clearPendingLocked()
}

// ack passes n more ACKs to the listener. It runs on the queue's ACK
// goroutine. If the ACKs cover the pending event, it calls AddEvent for that
// event first.
func (f *listenerACKForwarder) ack(n int) {
	f.mu.Lock()
	f.acked += uint64(n) //nolint:gosec // G115: n is an ACK count, never negative
	if f.hasPending && f.acked > f.pendingIndex {
		f.addPendingLocked()
	}
	f.mu.Unlock()
	f.listener.ACKEvents(n)
}

// addPendingLocked calls AddEvent for the pending event. AddEvent runs with
// f.mu held, so the publishing goroutine waits for it before it can report
// its next event, and the listener sees events in order.
func (f *listenerACKForwarder) addPendingLocked() {
	f.listener.AddEvent(f.pending, true)
	f.clearPendingLocked()
}

func (f *listenerACKForwarder) clearPendingLocked() {
	f.pending = beat.Event{} // drop the event's references
	f.hasPending = false
}
