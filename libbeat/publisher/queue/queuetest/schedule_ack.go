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

package queuetest

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/publisher/queue"
)

// TestScheduleACK checks a queue's Producer.ScheduleACK. The scheduled call
// must get a count of 0 and must not overlap the producer's other ACK
// callbacks. Once the queue has shut down, ScheduleACK must return false. A
// producer without an ACK callback must return false.
func TestScheduleACK(t *testing.T, queueFactory QueueFactory) {
	q := queueFactory(t)

	var (
		mu      sync.Mutex
		calls   []int
		inACK   atomic.Bool
		blocked = make(chan struct{})
		unblock = make(chan struct{})
		once    sync.Once
	)
	p := q.Producer(queue.ProducerConfig{ACK: func(n int) {
		assert.False(t, inACK.Swap(true), "ACK callbacks must not overlap")
		mu.Lock()
		calls = append(calls, n)
		mu.Unlock()
		if n > 0 {
			// Hold the queue's ACK goroutine in the first real ACK.
			once.Do(func() {
				close(blocked)
				<-unblock
			})
		}
		inACK.Store(false)
	}})
	callsNow := func() []int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}

	go func() {
		for {
			b, err := q.Get(1)
			if err != nil {
				return
			}
			b.Done()
		}
	}()

	_, ok := p.Publish(MakeEvent(countEvent(0)))
	require.True(t, ok, "the publish must succeed")
	select {
	case <-blocked:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the event was never ACKed")
	}

	require.True(t, p.ScheduleACK(), "ScheduleACK must succeed while the queue runs")
	// Give a wrong implementation, one that calls back on another goroutine,
	// time to overlap the blocked ACK callback.
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, []int{1}, callsNow(), "the scheduled call must wait for the running ACK callback")
	close(unblock)
	require.Eventually(t, func() bool { return slices.Equal(callsNow(), []int{1, 0}) },
		10*time.Second, time.Millisecond, "the scheduled call must run with a count of 0, after the real ACK")

	assert.False(t, q.Producer(queue.ProducerConfig{}).ScheduleACK(),
		"a producer without an ACK callback must return false")

	p.Close()
	require.NoError(t, q.Close(false), "the queue must close")
	<-q.Done()
	// A call accepted before the ACK goroutine stops must run before
	// ScheduleACK starts returning false.
	var callsAtStop int
	require.Eventually(t, func() bool {
		if p.ScheduleACK() {
			return false
		}
		callsAtStop = len(callsNow())
		return true
	}, 10*time.Second, time.Millisecond, "ScheduleACK must return false once the queue has shut down")
	time.Sleep(20 * time.Millisecond)
	assert.Len(t, callsNow(), callsAtStop, "no callback may run after ScheduleACK returns false")
}
