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

package slabqueue

import (
	"math/rand/v2"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/publisher/queue"
)

// getBatches publishes n entries with p, then gets them back as n batches of
// one entry each.
func getBatches(t *testing.T, q *Queue[int], p queue.Producer[int], n int) []queue.Batch[int] {
	t.Helper()
	for i := range n {
		_, ok := p.Publish(i)
		require.True(t, ok, "publish %d must succeed", i)
	}
	batches := make([]queue.Batch[int], n)
	for i := range batches {
		b, err := q.Get(1)
		require.NoError(t, err, "Get %d must succeed", i)
		batches[i] = b
	}
	return batches
}

// TestACKCallbacksRunOneAtATime checks that when two workers complete batches
// at once, the second batch's ACK callback waits for the first one's to
// return instead of running beside it, and that its Done does not wait.
func TestACKCallbacksRunOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewPool[int](Settings{Events: 4}, nil).Connect()
		defer q.Close(true)

		var calls []int
		release := make(chan struct{})
		p := q.Producer(queue.ProducerConfig{ACK: func(n int) {
			calls = append(calls, n)
			if len(calls) == 1 {
				<-release // batch 1's callback stays running
			}
		}})
		batches := getBatches(t, q, p, 2)

		go batches[0].Done() // worker A runs batch 1's callback, which blocks
		synctest.Wait()
		require.Len(t, calls, 1, "batch 1's callback must be running")

		done2 := make(chan struct{})
		go func() { // worker B
			batches[1].Done()
			close(done2)
		}()
		synctest.Wait()
		select {
		case <-done2:
		default:
			t.Fatal("batch 2's Done must not wait for batch 1's callback")
		}
		assert.Len(t, calls, 1, "batch 2's callback must not run while batch 1's is running")

		close(release)
		synctest.Wait()
		assert.Equal(t, []int{1, 1}, calls, "batch 2's callback must run once batch 1's returns")
	})
}

// TestACKCallbacksInPublishOrder completes batches from several producers on
// several workers, in random order, for the race detector. Each producer's
// callbacks must never overlap, and must report the producer's ACK counts in
// the order its batches left the queue. The callbacks append to a slice per
// producer without a lock, so the race detector reports any overlap. The
// queue may merge consecutive ACKs of a producer into one callback.
func TestACKCallbacksInPublishOrder(t *testing.T) {
	const (
		producers   = 4
		perProducer = 5_000
		workers     = 4
	)
	q := NewPool[int](Settings{Events: 64}, nil).Connect()
	defer q.Close(true)

	got := make([][]int, producers)
	prods := make([]queue.Producer[int], producers)
	for i := range producers {
		prods[i] = q.Producer(queue.ProducerConfig{ACK: func(n int) {
			got[i] = append(got[i], n)
		}})
	}

	var publishers sync.WaitGroup
	for i, p := range prods {
		publishers.Go(func() {
			for n := range perProducer {
				_, ok := p.Publish(i*perProducer + n)
				assert.True(t, ok, "producer %d: publish %d must succeed", i, n)
			}
		})
	}

	// One reader records each batch's count per producer, in the order the
	// batches leave the queue, and hands the batch to a worker. The workers
	// complete batches in any order.
	want := make([][]int, producers)
	batches := make(chan queue.Batch[int])
	var workersWG sync.WaitGroup
	for w := range workers {
		workersWG.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 1)) //nolint:gosec // G115: small test index
			for b := range batches {
				if rng.IntN(4) == 0 {
					time.Sleep(time.Duration(rng.IntN(50)) * time.Microsecond)
				}
				b.Done()
			}
		})
	}
	for read := 0; read < producers*perProducer; {
		b, err := q.Get(rng16(read))
		require.NoError(t, err, "Get must succeed")
		counts := make([]int, producers)
		for i := range b.Count() {
			counts[b.Entry(i)/perProducer]++
		}
		for i, n := range counts {
			if n > 0 {
				want[i] = append(want[i], n)
			}
		}
		read += b.Count()
		batches <- b
	}
	close(batches)
	workersWG.Wait()
	publishers.Wait()
	// The queue's ackLoop runs the callbacks; a graceful close reports Done
	// once the last has returned.
	require.NoError(t, q.Close(false))
	<-q.Done()

	for i := range producers {
		assertMergedInOrder(t, want[i], got[i], i)
	}
}

// assertMergedInOrder checks that got is want with runs of consecutive counts
// summed: the queue may merge a producer's ACKs for batches it acknowledges
// together, but must not reorder them.
func assertMergedInOrder(t *testing.T, want, got []int, producer int) {
	t.Helper()
	w := 0
	for k, n := range got {
		sum := 0
		for sum < n && w < len(want) {
			sum += want[w]
			w++
		}
		if sum != n {
			t.Errorf("producer %d: ACK %d is %d, not a sum of the next counts in the order its batches left the queue", producer, k, n)
			return
		}
	}
	assert.Equal(t, len(want), w, "producer %d: every batch must be acknowledged", producer)
}

// rng16 varies the batch size between 1 and 16.
func rng16(i int) int { return i%16 + 1 }

// TestACKCallbackCompletesBatch checks that an ACK callback may complete
// another batch of the same queue without deadlocking, and that the batch's
// callback then runs after the current one returns.
func TestACKCallbackCompletesBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewPool[int](Settings{Events: 4}, nil).Connect()
		defer q.Close(true)

		var batches []queue.Batch[int]
		var calls []int
		p := q.Producer(queue.ProducerConfig{ACK: func(n int) {
			calls = append(calls, n)
			if len(calls) == 1 {
				batches[1].Done()
				assert.Len(t, calls, 1, "batch 2's callback must not run inside batch 1's")
			}
		}})
		batches = getBatches(t, q, p, 2)

		done := make(chan struct{})
		go func() {
			batches[0].Done()
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("a callback that completes a batch must not deadlock")
		}
		assert.Equal(t, []int{1, 1}, calls, "both callbacks must run, in order")
	})
}

// TestCloseWaitsForACKCallbacks checks that a gracefully closed queue is not
// done while an ACK callback is still running, so whoever waits on Done sees
// every callback finished.
func TestCloseWaitsForACKCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewPool[int](Settings{Events: 4}, nil).Connect()

		release := make(chan struct{})
		p := q.Producer(queue.ProducerConfig{ACK: func(int) { <-release }})
		batches := getBatches(t, q, p, 1)
		require.NoError(t, q.Close(false), "a graceful Close must succeed")

		go batches[0].Done()
		synctest.Wait()
		select {
		case <-q.Done():
			t.Fatal("the queue must not be done while an ACK callback is running")
		default:
		}

		close(release)
		synctest.Wait()
		select {
		case <-q.Done():
		default:
			t.Fatal("the queue must be done once its last ACK callback returned")
		}
	})
}

// TestDoneDoesNotRunACKCallbacks checks that an output worker's Done returns
// while an ACK callback is blocked: the queue's own goroutine runs the
// callbacks, so a slow callback never holds a worker away from its next
// batch.
func TestDoneDoesNotRunACKCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewPool[int](Settings{Events: 4}, nil).Connect()
		defer q.Close(true)

		entered := make(chan struct{})
		release := make(chan struct{})
		p := q.Producer(queue.ProducerConfig{ACK: func(int) {
			close(entered)
			<-release
		}})
		batches := getBatches(t, q, p, 1)

		batches[0].Done() // would never return if it ran the callback itself
		<-entered
		close(release)
	})
}

// TestACKLoopExitsOnForceCloseAfterGracefulClose checks that the queue's ACK
// goroutine returns when a graceful close that could not drain is followed by
// a force-close, as on a shutdown timeout. synctest fails the test if the
// goroutine is left blocked.
func TestACKLoopExitsOnForceCloseAfterGracefulClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewPool[int](Settings{Events: 4}, nil).Connect()
		p := q.Producer(queue.ProducerConfig{ACK: func(int) {}})
		_, ok := p.Publish(1)
		require.True(t, ok, "publish must succeed")
		_, err := q.Get(1) // in flight, never completed
		require.NoError(t, err)

		require.NoError(t, q.Close(false))
		synctest.Wait()
		require.NoError(t, q.Close(true))
		<-q.Done()
	})
}
