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
// were reported to it as published.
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

// TestACKGateHoldsEarlyACK checks that an ACK that arrives before its event
// is reported is held back, then forwarded once the event is reported.
func TestACKGateHoldsEarlyACK(t *testing.T) {
	l := &recordingListener{}
	g := &ackGate{listener: l}

	l.AddEvent(beat.Event{}, true)
	g.report()
	g.release()
	g.ack(2) // the queue ACKs the reported event and one not yet reported
	assert.Equal(t, []int{1}, l.acks, "only the reported event's ACK must be passed on")

	l.AddEvent(beat.Event{}, true)
	g.report()
	g.release()
	assert.Equal(t, []int{1, 1}, l.acks, "the held ACK must be passed on once its event is reported")

	g.ack(0)
	g.report() // reported, never ACKed: nothing to pass on
	g.release()
	assert.Equal(t, []int{1, 1}, l.acks, "no ACK must be passed on without one from the queue")
}

// TestACKGatePassesACKsThrough checks that ACKs for events that were already
// reported (as Publish does) are forwarded right away.
func TestACKGatePassesACKsThrough(t *testing.T) {
	l := &recordingListener{}
	g := &ackGate{listener: l}
	for range 5 {
		l.AddEvent(beat.Event{}, true)
		g.report()
		g.release()
	}
	g.ack(2)
	g.ack(3)
	assert.Equal(t, []int{2, 3}, l.acks, "ACKs for reported events must be passed on as they come")
}

// TestACKGateConcurrent reports events from one goroutine (the client) while
// another ACKs them (the queue), sometimes before they are reported.
// acker.TrackingCounter panics on an ACK for an unknown event. Every event
// must be ACKed exactly once.
func TestACKGateConcurrent(t *testing.T) {
	const events = 200_000
	var acked atomic.Int64
	el := acker.TrackingCounter(func(n, _ int) { acked.Add(int64(n)) })
	g := &ackGate{listener: el}

	// queued counts the events the "queue" has accepted. The queue may ACK an
	// event as soon as it accepts it, before the client reports it.
	var queued atomic.Int64
	var wg sync.WaitGroup
	wg.Go(func() {
		for range events {
			queued.Add(1)
			el.AddEvent(beat.Event{}, true)
			g.report()
			g.release()
		}
	})
	wg.Go(func() {
		rng := rand.New(rand.NewPCG(1, 2))
		var sent int64
		for sent < events {
			n := min(queued.Load()-sent, rng.Int64N(8)+1)
			if n > 0 {
				g.ack(int(n))
				sent += n
			}
		}
	})
	wg.Wait()

	require.EqualValues(t, events, acked.Load(), "every event must be ACKed exactly once")
	assert.EqualValues(t, events, g.released.Load(), "the gate must have released every ACK")
}

// TestACKGateCallsListenerInOrder blocks the queue goroutine inside a listener
// call while the publisher releases a held ACK. The publisher must leave that
// ACK to the queue goroutine, so the listener gets its ACKs in order.
func TestACKGateCallsListenerInOrder(t *testing.T) {
	var (
		mu           sync.Mutex
		cursor       int
		calls        atomic.Int32
		firstEntered = make(chan struct{})
		releaseFirst = make(chan struct{})
	)
	g := &ackGate{listener: acker.LastEventPrivateReporter(func(_ int, d any) {
		if calls.Add(1) == 1 {
			close(firstEntered)
			<-releaseFirst
		}
		v, ok := d.(int)
		assert.True(t, ok, "the private must be the event's cursor")
		mu.Lock()
		cursor = v
		mu.Unlock()
	})}

	// Event 1 is reported. The queue then ACKs events 1 and 2 before event 2
	// is reported, so the queue goroutine forwards event 1's ACK and blocks
	// in the listener.
	g.listener.AddEvent(beat.Event{Private: 1}, true)
	g.report()
	g.release()
	queueDone := make(chan struct{})
	go func() {
		defer close(queueDone)
		g.ack(2)
	}()
	<-firstEntered

	// Event 2 is reported and its held ACK released.
	g.listener.AddEvent(beat.Event{Private: 2}, true)
	g.report()
	g.release()
	assert.Equal(t, int32(1), calls.Load(), "the publisher must not call the listener while the queue goroutine is in it")

	close(releaseFirst)
	<-queueDone
	assert.Equal(t, int32(2), calls.Load(), "the queue goroutine must pass on the ACK the publisher left it")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, cursor, "both events were ACKed, so the cursor must be at the last one")
}

// callLog records the listener calls it receives, in order. Its first
// ACKEvents call can block until unblock is closed. calls has no lock on
// purpose: the gate should never overlap listener calls, and the race detector
// reports it if it does.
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

// TestACKGateClosesAfterLeftACK checks that ClientClosed comes after an ACK
// that the queue left for another goroutine to forward. While a publisher is
// forwarding an earlier ACK, the queue's ACK callback returns right away, so
// the client can be disconnected before the listener has that ACK.
func TestACKGateClosesAfterLeftACK(t *testing.T) {
	entered := make(chan struct{})
	l := &callLog{entered: entered, unblock: make(chan struct{})}
	g := &ackGate{listener: l}

	// A PublishContext event, ACKed before it was reported. Its publisher
	// forwards the ACK and blocks inside the listener.
	g.ack(1)
	g.report()
	released := make(chan struct{})
	go func() {
		defer close(released)
		g.release()
	}()
	<-entered

	// A Publish event. The queue ACKs it and its callback returns without
	// calling the listener. Then the client is disconnected.
	g.report()
	g.ack(1)
	g.close()

	close(l.unblock)
	<-released
	assert.Equal(t, []string{"ack 1", "ack 1", "closed"}, l.calls,
		"ClientClosed must come after every ACK the queue reported")
}

// TestACKGateClosesAfterHeldACK checks that close forwards an early ACK whose
// event was reported but not yet released. PublishContext releases it only
// after unlocking the client, and Close can run in between.
func TestACKGateClosesAfterHeldACK(t *testing.T) {
	l := &callLog{}
	g := &ackGate{listener: l}

	g.ack(1)
	g.report() // reported under the client's lock; no release yet
	g.close()
	g.release() // the publisher, late: nothing left to pass on
	g.close()   // ClientClosed is passed on once
	assert.Equal(t, []string{"ack 1", "closed"}, l.calls)
}

// TestACKGateCloseFromListener checks that disconnecting the client from
// inside ACKEvents doesn't deadlock, and that ClientClosed comes after that
// ACKEvents call returns.
func TestACKGateCloseFromListener(t *testing.T) {
	l := &callLog{}
	g := &ackGate{listener: l}
	l.onACK = g.close

	g.report()
	g.ack(1)
	assert.Equal(t, []string{"ack 1", "closed"}, l.calls)
}
