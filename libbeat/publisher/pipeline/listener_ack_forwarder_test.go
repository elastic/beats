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
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/acker"
)

// recordingListener records the ACK counts it receives and how many events
// were added to it as published.
type recordingListener struct {
	added int
	acks  []int
}

func (l *recordingListener) AddEvent(_ beat.Event, published bool) {
	if published {
		l.added++
	}
}
func (l *recordingListener) ACKEvents(n int) { l.acks = append(l.acks, n) }
func (*recordingListener) ClientClosed()     {}

// TestListenerACKForwarderHoldsEarlyACK checks that an ACK that arrives before
// AddEvent is called for its event is held back, then forwarded once it is.
func TestListenerACKForwarderHoldsEarlyACK(t *testing.T) {
	l := &recordingListener{}
	f := &listenerACKForwarder{listener: l}

	l.AddEvent(beat.Event{}, true)
	f.eventAdded()
	f.forward()
	f.ack(2) // the queue ACKs the added event and one not yet added
	assert.Equal(t, []int{1}, l.acks, "only the added event's ACK must be forwarded")

	l.AddEvent(beat.Event{}, true)
	f.eventAdded()
	f.forward()
	assert.Equal(t, []int{1, 1}, l.acks, "the held ACK must be forwarded once its event is added")

	f.ack(0)
	f.eventAdded() // added, never ACKed: nothing to forward
	f.forward()
	assert.Equal(t, []int{1, 1}, l.acks, "no ACK must be forwarded without one from the queue")
}

// TestListenerACKForwarderPassesACKsThrough checks that ACKs for events that
// were already added (as Publish does) are forwarded right away.
func TestListenerACKForwarderPassesACKsThrough(t *testing.T) {
	l := &recordingListener{}
	f := &listenerACKForwarder{listener: l}
	for range 5 {
		l.AddEvent(beat.Event{}, true)
		f.eventAdded()
		f.forward()
	}
	f.ack(2)
	f.ack(3)
	assert.Equal(t, []int{2, 3}, l.acks, "ACKs for added events must be forwarded as they come")
}

// TestListenerACKForwarderConcurrent adds events from one goroutine (the
// client) while another ACKs them (the queue), sometimes before they are
// added. Every event must be ACKed exactly once. acker.TrackingCounter panics
// on an ACK for an unknown event, so an ACK forwarded too early fails the test.
func TestListenerACKForwarderConcurrent(t *testing.T) {
	const events = 200_000
	var acked atomic.Int64
	el := acker.TrackingCounter(func(n, _ int) { acked.Add(int64(n)) })
	f := &listenerACKForwarder{listener: el}

	// queued counts the events the "queue" has accepted. The queue may ACK an
	// event as soon as it accepts it, before the client adds it.
	var queued atomic.Int64
	var wg sync.WaitGroup
	wg.Go(func() {
		for range events {
			queued.Add(1)
			el.AddEvent(beat.Event{}, true)
			f.eventAdded()
			f.forward()
		}
	})
	wg.Go(func() {
		rng := rand.New(rand.NewPCG(1, 2))
		var sent int64
		for sent < events {
			n := min(queued.Load()-sent, rng.Int64N(8)+1)
			if n > 0 {
				f.ack(int(n))
				sent += n
			}
		}
	})
	wg.Wait()

	require.EqualValues(t, events, acked.Load(), "every event must be ACKed exactly once")
	assert.EqualValues(t, events, f.forwarded.Load(), "the forwarder must have forwarded every ACK")
}

// TestListenerACKForwarderCallsListenerInOrder blocks the queue goroutine
// inside a listener call while the publisher forwards a held ACK. The publisher
// must leave that ACK to the queue goroutine, so the listener gets its ACKs in
// order.
func TestListenerACKForwarderCallsListenerInOrder(t *testing.T) {
	var (
		mu           sync.Mutex
		cursor       int
		calls        atomic.Int32
		firstEntered = make(chan struct{})
		unblockFirst = make(chan struct{})
	)
	f := &listenerACKForwarder{listener: acker.LastEventPrivateReporter(func(_ int, d any) {
		if calls.Add(1) == 1 {
			close(firstEntered)
			<-unblockFirst
		}
		v, ok := d.(int)
		assert.True(t, ok, "the private must be the event's cursor")
		mu.Lock()
		cursor = v
		mu.Unlock()
	})}

	// Event 1 is added. The queue then ACKs events 1 and 2 before event 2
	// is added, so the queue goroutine forwards event 1's ACK and blocks
	// in the listener.
	f.listener.AddEvent(beat.Event{Private: 1}, true)
	f.eventAdded()
	f.forward()
	queueDone := make(chan struct{})
	go func() {
		defer close(queueDone)
		f.ack(2)
	}()
	<-firstEntered

	// Event 2 is added and its held ACK forwarded.
	f.listener.AddEvent(beat.Event{Private: 2}, true)
	f.eventAdded()
	f.forward()
	assert.Equal(t, int32(1), calls.Load(), "the publisher must not call the listener while the queue goroutine is in it")

	close(unblockFirst)
	<-queueDone
	assert.Equal(t, int32(2), calls.Load(), "the queue goroutine must pass on the ACK the publisher left it")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, cursor, "both events were ACKed, so the cursor must be at the last one")
}

// callLog records the listener calls it receives, in order. Its first ACKEvents
// call can block until unblock is closed. calls has no lock on purpose: the
// forwarder should never overlap listener calls, and the race detector reports
// it if it does.
type callLog struct {
	calls   []string
	entered chan struct{} // closed when the first ACKEvents call starts
	unblock chan struct{} // nil: never block
	onACK   func()        // run inside every ACKEvents call
}

func (*callLog) AddEvent(beat.Event, bool) {}
func (l *callLog) ACKEvents(n int) {
	l.calls = append(l.calls, fmt.Sprintf("ack %d", n))
	if l.entered != nil {
		close(l.entered)
		l.entered = nil
		if l.unblock != nil {
			<-l.unblock
		}
	}
	if l.onACK != nil {
		l.onACK()
	}
}
func (l *callLog) ClientClosed() { l.calls = append(l.calls, "closed") }

// TestListenerACKForwarderClosesAfterLeftACK checks that ClientClosed comes
// after an ACK that the queue left for another goroutine to forward. While a
// publisher is forwarding an earlier ACK, the queue's ACK callback returns
// right away, so the client can be disconnected before the listener has that
// ACK.
func TestListenerACKForwarderClosesAfterLeftACK(t *testing.T) {
	entered := make(chan struct{})
	l := &callLog{entered: entered, unblock: make(chan struct{})}
	f := &listenerACKForwarder{listener: l}

	// A PublishContext event, ACKed before it was added. Its publisher
	// forwards the ACK and blocks inside the listener.
	f.ack(1)
	f.eventAdded()
	forwarded := make(chan struct{})
	go func() {
		defer close(forwarded)
		f.forward()
	}()
	<-entered

	// A Publish event. The queue ACKs it and its callback returns without
	// calling the listener. Then the client is disconnected.
	f.eventAdded()
	f.ack(1)
	f.close()

	close(l.unblock)
	<-forwarded
	assert.Equal(t, []string{"ack 1", "ack 1", "closed"}, l.calls,
		"ClientClosed must come after every ACK the queue sent")
}

// TestListenerACKForwarderClosesAfterHeldACK checks that close forwards an
// early ACK whose event was added but not yet forwarded. PublishContext
// forwards it only after unlocking the client, and Close can run in between.
func TestListenerACKForwarderClosesAfterHeldACK(t *testing.T) {
	l := &callLog{}
	f := &listenerACKForwarder{listener: l}

	f.ack(1)
	f.eventAdded() // added under the client's lock; not forwarded yet
	f.close()
	f.forward() // the publisher, late: nothing left to forward
	f.close()   // ClientClosed is sent only once
	assert.Equal(t, []string{"ack 1", "closed"}, l.calls)
}

// TestListenerACKForwarderCloseFromListener checks that disconnecting the
// client from inside ACKEvents doesn't deadlock, and that ClientClosed comes
// after that ACKEvents call returns.
func TestListenerACKForwarderCloseFromListener(t *testing.T) {
	l := &callLog{}
	f := &listenerACKForwarder{listener: l}
	l.onACK = f.close

	f.eventAdded()
	f.ack(1)
	assert.Equal(t, []string{"ack 1", "closed"}, l.calls)
}
