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
// AddEvent is called for its event is held back, and that eventAdded reports
// it so it can be forwarded.
func TestListenerACKForwarderHoldsEarlyACK(t *testing.T) {
	l := &recordingListener{}
	f := &listenerACKForwarder{listener: l}

	l.AddEvent(beat.Event{}, true)
	assert.False(t, f.eventAdded(), "no ACK has arrived yet")
	f.ack(2) // the queue ACKs the added event and one not yet added
	assert.Equal(t, []int{1}, l.acks, "only the added event's ACK must be forwarded")

	l.AddEvent(beat.Event{}, true)
	require.True(t, f.eventAdded(), "eventAdded must report the held ACK")
	f.forward()
	assert.Equal(t, []int{1, 1}, l.acks, "the held ACK must be forwarded once its event is added")

	assert.False(t, f.eventAdded(), "the third event has no ACK yet")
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
		assert.False(t, f.eventAdded(), "no ACK can arrive before its event is queued")
	}
	f.ack(2)
	f.ack(3)
	assert.Equal(t, []int{2, 3}, l.acks, "ACKs for added events must be forwarded as they come")
}

// TestListenerACKForwarderConcurrent races the client adding each event with
// the queue's ACK goroutine ACKing it, so the ACK sometimes arrives first.
// When eventAdded reports a held ACK, the ACK goroutine forwards it, as
// ScheduleACK arranges. After each event, its ACK must have reached the
// listener: later ACKs would hide a missed one, so each event is checked on
// its own. acker.TrackingCounter panics on an ACK for an unknown event, so an
// ACK forwarded too early fails the test.
func TestListenerACKForwarderConcurrent(t *testing.T) {
	const events = 100_000
	var acked atomic.Int64
	el := acker.TrackingCounter(func(n, _ int) { acked.Add(int64(n)) })
	f := &listenerACKForwarder{listener: el}

	queued := make(chan struct{})
	held := make(chan bool)
	stop := make(chan struct{}) // closed if the test fails
	var wg sync.WaitGroup
	wg.Go(func() {
		for range events {
			select {
			case queued <- struct{}{}: // the queue accepts the event
			case <-stop:
				return
			}
			el.AddEvent(beat.Event{}, true)
			select {
			case held <- f.eventAdded():
			case <-stop:
				return
			}
		}
	})
	wg.Go(func() {
		for i := range int64(events) {
			<-queued
			f.ack(1) // races with AddEvent and eventAdded
			if <-held {
				f.forward()
			}
			if !assert.Equal(t, i+1, acked.Load(), "event %d must be ACKed", i+1) {
				close(stop)
				return
			}
		}
	})
	wg.Wait()
}

// callLog records the listener calls it receives, in order.
type callLog struct {
	calls []string
	onACK func() // run inside every ACKEvents call
}

func (*callLog) AddEvent(beat.Event, bool) {}
func (l *callLog) ACKEvents(n int) {
	l.calls = append(l.calls, fmt.Sprintf("ack %d", n))
	if l.onACK != nil {
		l.onACK()
	}
}
func (l *callLog) ClientClosed() { l.calls = append(l.calls, "closed") }

// TestListenerACKForwarderClosesAfterACKs checks that ClientClosed comes after
// the ACKs the forwarder can send, including a held one, and is sent once.
// ACKs that arrive later are still forwarded.
func TestListenerACKForwarderClosesAfterACKs(t *testing.T) {
	l := &callLog{}
	f := &listenerACKForwarder{listener: l}

	f.ack(1)
	require.True(t, f.eventAdded(), "eventAdded must report the held ACK")
	f.close()
	f.forward()
	f.forward() // ClientClosed is sent only once
	assert.Equal(t, []string{"ack 1", "closed"}, l.calls)

	f.eventAdded()
	f.ack(1)
	assert.Equal(t, []string{"ack 1", "closed", "ack 1"}, l.calls,
		"an ACK after ClientClosed must still be forwarded")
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
