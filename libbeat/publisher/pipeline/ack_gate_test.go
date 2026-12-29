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
