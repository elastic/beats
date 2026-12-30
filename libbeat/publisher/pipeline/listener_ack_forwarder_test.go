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

	"github.com/elastic/beats/v7/libbeat/beat"
)

// callLog records the listener calls it receives, in order. AddEvent records
// the event's Private value.
type callLog struct {
	calls []string
}

func (l *callLog) AddEvent(e beat.Event, published bool) {
	l.calls = append(l.calls, fmt.Sprintf("add %v published=%v", e.Private, published))
}
func (l *callLog) ACKEvents(n int) { l.calls = append(l.calls, fmt.Sprintf("ack %d", n)) }
func (l *callLog) ClientClosed()   { l.calls = append(l.calls, "closed") }

// TestListenerACKForwarderAcceptedPublish checks the usual order: the queue
// accepts the event, PublishContext reports it, then its ACK arrives.
func TestListenerACKForwarderAcceptedPublish(t *testing.T) {
	l := &callLog{}
	f := &listenerACKForwarder{listener: l}

	f.startPublish(beat.Event{Private: "a"})
	f.publishAccepted()
	f.ack(1)

	assert.Equal(t, []string{"add a published=true", "ack 1"}, l.calls)
}

// TestListenerACKForwarderEarlyACK checks that when an event's ACK arrives
// before PublishContext reports the event, the ACK goroutine reports it first,
// and PublishContext doesn't report it again.
func TestListenerACKForwarderEarlyACK(t *testing.T) {
	l := &callLog{}
	f := &listenerACKForwarder{listener: l}

	f.startPublish(beat.Event{Private: "a"})
	f.ack(1) // the queue ACKs the event before PublishContext returns
	f.publishAccepted()

	assert.Equal(t, []string{"add a published=true", "ack 1"}, l.calls)
}

// TestListenerACKForwarderFailedPublish checks that an event the queue did
// not accept never reaches the listener, and doesn't shift the events after
// it.
func TestListenerACKForwarderFailedPublish(t *testing.T) {
	l := &callLog{}
	f := &listenerACKForwarder{listener: l}

	f.startPublish(beat.Event{Private: "cancelled"})
	f.publishFailed()
	f.startPublish(beat.Event{Private: "b"})
	f.ack(1) // b's ACK, arriving early
	f.publishAccepted()

	assert.Equal(t, []string{"add b published=true", "ack 1"}, l.calls)
}

// TestListenerACKForwarderAfterPublish checks a PublishContext event that
// follows one from Publish, which reported its event before queueing it. The
// first ACK covers only the Publish event, so it must not report the
// PublishContext event. The second one does.
func TestListenerACKForwarderAfterPublish(t *testing.T) {
	l := &callLog{}
	f := &listenerACKForwarder{listener: l}

	l.AddEvent(beat.Event{Private: "from Publish"}, true) // as prepare does
	f.eventQueued()
	f.startPublish(beat.Event{Private: "from PublishContext"})
	f.ack(1)
	f.ack(1)
	f.publishAccepted()

	assert.Equal(t, []string{
		"add from Publish published=true",
		"ack 1",
		"add from PublishContext published=true",
		"ack 1",
	}, l.calls)
}

// orderCheckingListener fails the test if it gets an ACK for an event that
// AddEvent hasn't reported yet. It is safe for concurrent use.
type orderCheckingListener struct {
	t     *testing.T
	added atomic.Int64
	acked atomic.Int64
}

func (l *orderCheckingListener) AddEvent(_ beat.Event, published bool) {
	if published {
		l.added.Add(1)
	}
}

func (l *orderCheckingListener) ACKEvents(n int) {
	acked := l.acked.Add(int64(n))
	assert.LessOrEqual(l.t, acked, l.added.Load(), "an ACK arrived before its event was reported")
}

func (*orderCheckingListener) ClientClosed() {}

// TestListenerACKForwarderConcurrent races PublishContext reporting each event
// with the queue's ACK goroutine ACKing it, so either can come first. Run it
// with the race detector. After each event the listener must have seen it
// reported exactly once and ACKed once, never ACKed before it was reported.
func TestListenerACKForwarderConcurrent(t *testing.T) {
	const events = 100_000
	l := &orderCheckingListener{t: t}
	f := &listenerACKForwarder{listener: l}

	accepted := make(chan struct{}) // the queue accepted the next event
	reported := make(chan struct{}) // PublishContext finished with it
	var wg sync.WaitGroup
	wg.Go(func() { // the publishing goroutine
		for range events {
			f.startPublish(beat.Event{})
			accepted <- struct{}{}
			f.publishAccepted() // races with ack below
			reported <- struct{}{}
		}
	})
	wg.Go(func() { // the queue's ACK goroutine
		for event := range int64(events) {
			<-accepted
			f.ack(1)
			<-reported
			if !assert.Equal(t, event+1, l.added.Load(), "event %d must be reported once", event+1) ||
				!assert.Equal(t, event+1, l.acked.Load(), "event %d must be ACKed once", event+1) {
				// Let the publishing goroutine finish, then stop.
				for range int64(events) - event - 1 {
					<-accepted
					<-reported
				}
				return
			}
		}
	})
	wg.Wait()
}
