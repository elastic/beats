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

// publishOneEventBatches publishes batchCount events with producer, then gets
// them back from testQueue as batchCount batches of one event each.
func publishOneEventBatches(t *testing.T, testQueue *Queue[int], producer queue.Producer[int], batchCount int) []queue.Batch[int] {
	t.Helper()
	for event := range batchCount {
		_, ok := producer.Publish(event)
		require.True(t, ok, "publish %d must succeed", event)
	}
	batches := make([]queue.Batch[int], batchCount)
	for batchIndex := range batches {
		batch, err := testQueue.Get(1)
		require.NoError(t, err, "Get %d must succeed", batchIndex)
		batches[batchIndex] = batch
	}
	return batches
}

// TestACKCallbackWhileAnotherWorkerCallsDone: another worker completes batch
// 2 while batch 1's ACK callback is running. Its Done must return at once,
// and its callback must wait until batch 1's returns, never running alongside
// it.
func TestACKCallbackWhileAnotherWorkerCallsDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testQueue := NewPool[int](Settings{Events: 4}, nil).Connect()
		defer testQueue.Close(true)

		// receivedCounts records the count each ACK callback receives. The
		// first callback blocks until unblockFirstCallback is closed.
		var receivedCounts []int
		unblockFirstCallback := make(chan struct{})
		producer := testQueue.Producer(queue.ProducerConfig{ACK: func(count int) {
			receivedCounts = append(receivedCounts, count)
			if len(receivedCounts) == 1 {
				<-unblockFirstCallback
			}
		}})
		batches := publishOneEventBatches(t, testQueue, producer, 2)

		// Worker 1 completes batch 1. Its callback starts and blocks.
		go batches[0].Done()
		synctest.Wait()
		require.Len(t, receivedCounts, 1, "batch 1's callback must be running")

		// Worker 2 completes batch 2 while batch 1's callback is blocked.
		secondDoneReturned := make(chan struct{})
		go func() {
			batches[1].Done()
			close(secondDoneReturned)
		}()
		synctest.Wait()
		select {
		case <-secondDoneReturned:
		default:
			t.Fatal("batch 2's Done must not wait for batch 1's callback")
		}
		assert.Len(t, receivedCounts, 1, "batch 2's callback must not run while batch 1's is running")

		// Once batch 1's callback returns, batch 2's runs.
		close(unblockFirstCallback)
		synctest.Wait()
		assert.Equal(t, []int{1, 1}, receivedCounts, "batch 2's callback must run once batch 1's returns")
	})
}

// TestACKCallbacksInPublishOrder publishes from several producers and has
// several workers complete the batches in random order. It checks that each
// producer's ACK callbacks report its batches in the order the batches left
// the queue, and never run at the same time. Run it with the race detector:
// the callbacks append to a slice per producer without a lock, so the race
// detector reports any overlap.
func TestACKCallbacksInPublishOrder(t *testing.T) {
	const (
		producerCount     = 4
		eventsPerProducer = 5_000
		workerCount       = 4
	)
	testQueue := NewPool[int](Settings{Events: 64}, nil).Connect()
	defer testQueue.Close(true)

	// Each event's value says which producer published it: producer p
	// publishes p*eventsPerProducer through (p+1)*eventsPerProducer-1, so
	// value/eventsPerProducer is the producer's index.
	producerOf := func(event int) int { return event / eventsPerProducer }

	// callbackCounts[p] records the count of each ACK callback for producer
	// p, in the order the callbacks ran.
	callbackCounts := make([][]int, producerCount)
	producers := make([]queue.Producer[int], producerCount)
	for producerIndex := range producerCount {
		producers[producerIndex] = testQueue.Producer(queue.ProducerConfig{ACK: func(count int) {
			callbackCounts[producerIndex] = append(callbackCounts[producerIndex], count)
		}})
	}

	var publishers sync.WaitGroup
	for producerIndex, producer := range producers {
		publishers.Go(func() {
			for eventIndex := range eventsPerProducer {
				_, ok := producer.Publish(producerIndex*eventsPerProducer + eventIndex)
				assert.True(t, ok, "producer %d: publish %d must succeed", producerIndex, eventIndex)
			}
		})
	}

	// The workers complete the batches they are handed, sometimes after a
	// short random delay, so batches complete out of order.
	batchesToComplete := make(chan queue.Batch[int])
	var workers sync.WaitGroup
	for workerIndex := range workerCount {
		workers.Go(func() {
			random := rand.New(rand.NewPCG(uint64(workerIndex), 1)) //nolint:gosec // G115: small test index
			for batch := range batchesToComplete {
				if random.IntN(4) == 0 {
					time.Sleep(time.Duration(random.IntN(50)) * time.Microsecond)
				}
				batch.Done()
			}
		})
	}

	// One reader gets batches of 1 to 16 events and hands each to a worker.
	// Before handing it over, it records how many events the batch holds for
	// each producer: batchCounts[p] lists producer p's count in each batch,
	// in the order the batches left the queue.
	batchCounts := make([][]int, producerCount)
	for eventsRead := 0; eventsRead < producerCount*eventsPerProducer; {
		batch, err := testQueue.Get(eventsRead%16 + 1)
		require.NoError(t, err, "Get must succeed")
		eventsPerProducerInBatch := make([]int, producerCount)
		for entryIndex := range batch.Count() {
			eventsPerProducerInBatch[producerOf(batch.Entry(entryIndex))]++
		}
		for producerIndex, count := range eventsPerProducerInBatch {
			if count > 0 {
				batchCounts[producerIndex] = append(batchCounts[producerIndex], count)
			}
		}
		eventsRead += batch.Count()
		batchesToComplete <- batch
	}
	close(batchesToComplete)
	workers.Wait()
	publishers.Wait()

	// The callbacks run on the queue's ackLoop goroutine. After a graceful
	// close, Done is closed once the last callback has returned.
	require.NoError(t, testQueue.Close(false))
	<-testQueue.Done()

	for producerIndex := range producerCount {
		assertMergedInOrder(t, batchCounts[producerIndex], callbackCounts[producerIndex], producerIndex)
	}
}

// assertMergedInOrder checks that a producer's callbackCounts match its
// batchCounts in order. The queue may merge a producer's ACKs for consecutive
// batches into one callback, so each callback's count must equal the sum of
// one or more of the next batch counts. For example, batch counts [2, 1, 3]
// may arrive as callbacks [2, 1, 3], [3, 3] or [6], but not [1, 2, 3].
func assertMergedInOrder(t *testing.T, batchCounts, callbackCounts []int, producerIndex int) {
	t.Helper()
	nextBatch := 0
	for callbackIndex, callbackCount := range callbackCounts {
		// Add up the next batch counts until they reach this callback's
		// count.
		batchSum := 0
		for batchSum < callbackCount && nextBatch < len(batchCounts) {
			batchSum += batchCounts[nextBatch]
			nextBatch++
		}
		if batchSum != callbackCount {
			t.Errorf("producer %d: callback %d reported %d events, which is not the sum of the next batch counts in the order the batches left the queue",
				producerIndex, callbackIndex, callbackCount)
			return
		}
	}
	assert.Equal(t, len(batchCounts), nextBatch, "producer %d: every batch must be acknowledged", producerIndex)
}

// TestACKCallbackCallsDone: batch 1's ACK callback completes batch 2 itself.
// Callbacks run without holding the queue's mutex, so this must not deadlock,
// and batch 2's callback must run after batch 1's returns, not inside it.
func TestACKCallbackCallsDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testQueue := NewPool[int](Settings{Events: 4}, nil).Connect()
		defer testQueue.Close(true)

		// Batch 1's callback completes batch 2.
		var batches []queue.Batch[int]
		var receivedCounts []int
		producer := testQueue.Producer(queue.ProducerConfig{ACK: func(count int) {
			receivedCounts = append(receivedCounts, count)
			if len(receivedCounts) == 1 {
				batches[1].Done()
				assert.Len(t, receivedCounts, 1, "batch 2's callback must not run inside batch 1's")
			}
		}})
		batches = publishOneEventBatches(t, testQueue, producer, 2)

		firstDoneReturned := make(chan struct{})
		go func() {
			batches[0].Done()
			close(firstDoneReturned)
		}()
		synctest.Wait()
		select {
		case <-firstDoneReturned:
		default:
			t.Fatal("a callback that completes a batch must not deadlock")
		}
		assert.Equal(t, []int{1, 1}, receivedCounts, "both callbacks must run, in order")
	})
}

// TestCloseWaitsForACKCallbacks checks that a gracefully closed queue isn't
// done while an ACK callback is still running, so every callback has finished
// when Done is closed.
func TestCloseWaitsForACKCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testQueue := NewPool[int](Settings{Events: 4}, nil).Connect()

		unblockCallback := make(chan struct{})
		producer := testQueue.Producer(queue.ProducerConfig{ACK: func(int) { <-unblockCallback }})
		batches := publishOneEventBatches(t, testQueue, producer, 1)
		require.NoError(t, testQueue.Close(false), "a graceful Close must succeed")

		// Complete the last batch. Its callback starts and blocks.
		go batches[0].Done()
		synctest.Wait()
		select {
		case <-testQueue.Done():
			t.Fatal("the queue must not be done while an ACK callback is running")
		default:
		}

		close(unblockCallback)
		synctest.Wait()
		select {
		case <-testQueue.Done():
		default:
			t.Fatal("the queue must be done once its last ACK callback returned")
		}
	})
}

// TestDoneDoesNotRunACKCallbacks checks that Done returns while an ACK
// callback is blocked. Callbacks run on the queue's own goroutine, so a slow
// callback never delays an output worker.
func TestDoneDoesNotRunACKCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testQueue := NewPool[int](Settings{Events: 4}, nil).Connect()
		defer testQueue.Close(true)

		callbackStarted := make(chan struct{})
		unblockCallback := make(chan struct{})
		producer := testQueue.Producer(queue.ProducerConfig{ACK: func(int) {
			close(callbackStarted)
			<-unblockCallback
		}})
		batches := publishOneEventBatches(t, testQueue, producer, 1)

		batches[0].Done() // would never return if it ran the callback itself
		<-callbackStarted
		close(unblockCallback)
	})
}

// TestACKLoopExitsOnForceCloseAfterGracefulClose checks that the queue's ACK
// goroutine exits when a graceful close that couldn't drain is followed by a
// force-close, as happens on a shutdown timeout. synctest fails the test if
// the goroutine is still blocked at the end.
func TestACKLoopExitsOnForceCloseAfterGracefulClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testQueue := NewPool[int](Settings{Events: 4}, nil).Connect()
		producer := testQueue.Producer(queue.ProducerConfig{ACK: func(int) {}})
		_, ok := producer.Publish(1)
		require.True(t, ok, "publish must succeed")
		_, err := testQueue.Get(1) // in flight, never completed
		require.NoError(t, err)

		require.NoError(t, testQueue.Close(false))
		synctest.Wait()
		require.NoError(t, testQueue.Close(true))
		<-testQueue.Done()
	})
}

// TestForceCloseWaitsForACKCallbacksAlreadyReady checks that Close(true) does
// not abandon batches that were done before it: their callbacks still run, and
// neither the producer's ACKWaitChan nor the queue's Done closes until they
// have returned. A client may be finalized as soon as ACKWaitChan closes, so
// closing it first would lose those ACKs.
func TestForceCloseWaitsForACKCallbacksAlreadyReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testQueue := NewPool[int](Settings{Events: 4}, nil).Connect()

		// Every callback blocks until unblockCallback is closed.
		unblockCallback := make(chan struct{})
		var callbackCounts []int
		producer := testQueue.Producer(queue.ProducerConfig{ACK: func(count int) {
			<-unblockCallback
			callbackCounts = append(callbackCounts, count)
		}})
		batches := publishOneEventBatches(t, testQueue, producer, 2)

		// Batch 1's callback starts and blocks. Batch 2 finishes while it is
		// blocked, so it waits on the ack list.
		batches[0].Done()
		synctest.Wait()
		batches[1].Done()

		require.NoError(t, testQueue.Close(true))
		synctest.Wait()
		select {
		case <-producer.ACKWaitChan():
			t.Fatal("ACKWaitChan must not close while ready batches still have callbacks to run")
		case <-testQueue.Done():
			t.Fatal("the queue must not be done while an ACK callback is running")
		default:
		}

		close(unblockCallback)
		<-producer.ACKWaitChan()
		assert.Equal(t, []int{1, 1}, callbackCounts,
			"both batches were done before the force-close, so both callbacks must run before ACKWaitChan closes")
		<-testQueue.Done()
	})
}

// TestBatchDoneAfterForceCloseRunsNoACKCallback checks that a batch completed
// after Close(true) gets no callback: the caller gave up on its events.
func TestBatchDoneAfterForceCloseRunsNoACKCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testQueue := NewPool[int](Settings{Events: 4}, nil).Connect()
		callbackCalled := false
		producer := testQueue.Producer(queue.ProducerConfig{ACK: func(int) { callbackCalled = true }})
		batches := publishOneEventBatches(t, testQueue, producer, 1)

		require.NoError(t, testQueue.Close(true))
		batches[0].Done()
		<-testQueue.Done()
		synctest.Wait()

		assert.False(t, callbackCalled, "a batch done after a force-close must not run its callback")
		assert.Zero(t, testQueue.live.Load(), "the abandoned batch must return its live-event budget")
	})
}

// TestBatchDoneBehindUnfinishedBatchReturnsBudget checks that a batch that
// finishes while an earlier batch is still at the output returns its
// live-event budget right away. The output may be waiting for more events to
// finish the earlier batch, so holding the budget would stall it.
func TestBatchDoneBehindUnfinishedBatchReturnsBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Set up a queue whose budget is full: two one-event batches are out
		// at the output.
		const liveEventLimit = 2
		testQueue := NewPool[int](Settings{Events: liveEventLimit}, nil).Connect()
		testQueue.SetTarget(liveEventLimit)
		var receivedCounts []int
		producer := testQueue.Producer(queue.ProducerConfig{ACK: func(count int) { receivedCounts = append(receivedCounts, count) }})
		batches := publishOneEventBatches(t, testQueue, producer, liveEventLimit)

		// Batch 2 finishes first. Batch 1 is still at the output.
		batches[1].Done()
		synctest.Wait()

		// Expect batch 2's budget back, so a publish fits, and no callback
		// yet: callbacks still run in publish order.
		_, ok := producer.TryPublish(100)
		assert.True(t, ok, "publishing into the budget batch 2 returned must succeed")
		assert.Empty(t, receivedCounts, "batch 2's callback must wait for batch 1")

		// Batch 1 finishes. Expect both callbacks, and the budget to count
		// only the event published above: batch 2's must not be returned twice.
		batches[0].Done()
		synctest.Wait()
		assert.Equal(t, []int{2}, receivedCounts, "both batches must be acknowledged together, in order")
		assert.Equal(t, int64(1), testQueue.live.Load(), "only the event published above should still use the budget")

		require.NoError(t, testQueue.Close(true))
		<-testQueue.Done()
	})
}

// TestSlowACKCallbackBlocksProducers checks that a slow callback makes this
// queue's producers wait, so finished batches cannot pile up behind it
// without bound. Batches waiting for ackLoop keep their live-event budget.
func TestSlowACKCallbackBlocksProducers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const liveEventLimit = 2
		testQueue := NewPool[int](Settings{Events: liveEventLimit}, nil).Connect()
		testQueue.SetTarget(liveEventLimit)

		// Every callback blocks until unblockCallback is closed.
		unblockCallback := make(chan struct{})
		producer := testQueue.Producer(queue.ProducerConfig{ACK: func(int) { <-unblockCallback }})
		batches := publishOneEventBatches(t, testQueue, producer, liveEventLimit)

		// Batch 1's callback starts and blocks, after ackLoop returned batch
		// 1's budget. Batch 2 waits on the ack list and keeps its budget.
		batches[0].Done()
		synctest.Wait()
		batches[1].Done()

		// One event fits in the budget batch 1 returned.
		_, ok := producer.Publish(100)
		require.True(t, ok, "publishing into the budget batch 1 returned must succeed")

		// The next one must wait: batch 2 and the event above use the budget.
		publishReturned := make(chan bool)
		go func() {
			_, ok := producer.Publish(101)
			publishReturned <- ok
		}()
		synctest.Wait()
		select {
		case <-publishReturned:
			t.Fatal("publish must wait while finished batches wait behind a slow ACK callback")
		default:
		}

		// Once the callback returns, ackLoop returns batch 2's budget.
		close(unblockCallback)
		assert.True(t, <-publishReturned, "publish must succeed once the callback returned")

		require.NoError(t, testQueue.Close(true))
		<-testQueue.Done()
	})
}
