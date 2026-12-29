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
	g.eventReported()
	g.ack(2) // the queue ACKs the reported event and one not yet reported
	assert.Equal(t, []int{1}, l.acks, "only the reported event's ACK must be passed on")

	l.AddEvent(beat.Event{}, true)
	g.eventReported()
	assert.Equal(t, []int{1, 1}, l.acks, "the held ACK must be passed on once its event is reported")

	g.ack(0)
	g.eventReported() // reported, never ACKed: nothing to pass on
	assert.Equal(t, []int{1, 1}, l.acks, "no ACK must be passed on without one from the queue")
}

// TestACKGatePassesACKsThrough checks that ACKs for events already reported,
// as Publish reports them, pass straight through.
func TestACKGatePassesACKsThrough(t *testing.T) {
	l := &recordingListener{}
	g := &ackGate{listener: l}
	for range 5 {
		l.AddEvent(beat.Event{}, true)
		g.eventReported()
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
			g.eventReported()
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
