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

// recordingListener records the ACK counts it is given and how many events it
// was told of.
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

// TestACKGateHoldsEarlyACK checks that an ACK for an event the listener was
// not told of yet is held back until it is, and then passed on once.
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

// TestACKGatePassesACKsThrough checks that ACKs for events already reported,
// as Publish reports them, pass straight through.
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

// TestACKGateConcurrent reports events from one goroutine, as a client
// publishes, while another ACKs them, as a queue does, sometimes before they
// are reported. acker.TrackingCounter panics on an ACK for an event it was not
// told of; every event must end up ACKed exactly once.
func TestACKGateConcurrent(t *testing.T) {
	const events = 200_000
	var acked atomic.Int64
	el := acker.TrackingCounter(func(n, _ int) { acked.Add(int64(n)) })
	g := &ackGate{listener: el}

	// queued counts the events the "queue" took. The queue may ACK an event
	// as soon as it took it, before the client reports it.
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

// TestACKGateCallsListenerInOrder holds the queue goroutine in its listener
// call while the publisher releases a held ACK: the publisher must leave that
// ACK to the queue goroutine, so the input sees its ACKs in order.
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

	// Event 1 is reported, then the queue ACKs events 1 and 2 before event
	// 2's publish returns: the queue goroutine passes on event 1's ACK and is
	// held in the listener.
	g.listener.AddEvent(beat.Event{Private: 1}, true)
	g.report()
	g.release()
	queueDone := make(chan struct{})
	go func() {
		defer close(queueDone)
		g.ack(2)
	}()
	<-firstEntered

	// Event 2's publish returns and releases its held ACK.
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

// callLog records the listener calls it is given, in order. Its first
// ACKEvents call may block until unblock is closed. The gate never overlaps
// listener calls, so calls needs no lock: the race detector reports any
// overlap.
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

// TestACKGateClosesAfterLeftACK checks that ClientClosed reaches the listener
// after an ACK that the queue left to another goroutine. The queue's ACK
// callback returns at once while a publisher passes an earlier ACK on, so
// the producer counts the event acknowledged, and the client may be
// disconnected, before the listener has its ACK.
func TestACKGateClosesAfterLeftACK(t *testing.T) {
	entered := make(chan struct{})
	l := &callLog{entered: entered, unblock: make(chan struct{})}
	g := &ackGate{listener: l}

	// A PublishContext event: ACKed before it was reported. Its publisher
	// passes the ACK on, and is held inside the listener.
	g.ack(1)
	g.report()
	released := make(chan struct{})
	go func() {
		defer close(released)
		g.release()
	}()
	<-entered

	// A Publish event: the queue ACKs it, and its callback returns without
	// calling the listener. The client is then disconnected.
	g.report()
	g.ack(1)
	g.close()

	close(l.unblock)
	<-released
	assert.Equal(t, []string{"ack 1", "ack 1", "closed"}, l.calls,
		"ClientClosed must come after every ACK the queue reported")
}

// TestACKGateClosesAfterHeldACK checks that close passes on an early ACK
// whose event was reported but whose publisher has not released it yet:
// PublishContext releases it only after unlocking the client, and Close may
// run in between.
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

// TestACKGateCloseFromListener checks that a listener that leads to the
// client's disconnect from within ACKEvents does not deadlock, and gets
// ClientClosed after that ACKEvents returns.
func TestACKGateCloseFromListener(t *testing.T) {
	l := &callLog{}
	g := &ackGate{listener: l}
	l.onACK = g.close

	g.report()
	g.ack(1)
	assert.Equal(t, []string{"ack 1", "closed"}, l.calls)
}
