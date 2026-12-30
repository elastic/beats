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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/queue"
)

// TestACKWaitChanAfterLastACK checks that a producer's ACKWaitChan, and the
// queue's Done, close only after the producer's last ACK callback has
// returned, and that no callback runs after that. It checks this when the
// producer is closed, and when the queue is force-closed with the producer
// still open.
func TestACKWaitChanAfterLastACK(t *testing.T, queueFactory QueueFactory) {
	t.Run("producer closed", func(t *testing.T) {
		q := queueFactory(t)
		defer func() {
			_ = q.Close(true)
			<-q.Done()
		}()
		callback := newBlockingACKCallback()
		producer := q.Producer(queue.ProducerConfig{ACK: callback.ack})
		consumeAll(q)

		_, ok := producer.Publish(MakeEvent(countEvent(0)))
		require.True(t, ok, "the publish must succeed")
		callback.waitUntilBlocked(t)

		producer.Close()
		assertStaysOpen(t, producer.ACKWaitChan(), "ACKWaitChan must stay open while the last ACK callback runs")

		callback.unblock()
		assertClosesSoon(t, producer.ACKWaitChan(), "ACKWaitChan must close once the last ACK callback returns")
		assert.False(t, callback.running.Load(), "no ACK callback may be running once ACKWaitChan is closed")
	})

	t.Run("queue force-closed", func(t *testing.T) {
		q := queueFactory(t)
		callback := newBlockingACKCallback()
		producer := q.Producer(queue.ProducerConfig{ACK: callback.ack})
		consumeAll(q)

		_, ok := producer.Publish(MakeEvent(countEvent(0)))
		require.True(t, ok, "the publish must succeed")
		callback.waitUntilBlocked(t)

		require.NoError(t, q.Close(true), "the queue must close")
		assertStaysOpen(t, producer.ACKWaitChan(), "ACKWaitChan must stay open while an ACK callback runs")
		assertStaysOpen(t, q.Done(), "Done must stay open while an ACK callback runs")

		callback.unblock()
		assertClosesSoon(t, producer.ACKWaitChan(), "ACKWaitChan must close once the queue has shut down")
		assertClosesSoon(t, q.Done(), "Done must close once the queue has shut down")
		callsAtDone := callback.calls.Load()
		time.Sleep(20 * time.Millisecond)
		assert.Equal(t, callsAtDone, callback.calls.Load(), "no ACK callback may run once Done is closed")
	})
}

// blockingACKCallback is an ACK callback whose first call blocks until
// unblock is called.
type blockingACKCallback struct {
	running   atomic.Bool
	calls     atomic.Int64
	blocked   chan struct{}
	unblocked chan struct{}
}

func newBlockingACKCallback() *blockingACKCallback {
	return &blockingACKCallback{blocked: make(chan struct{}), unblocked: make(chan struct{})}
}

func (c *blockingACKCallback) ack(int) {
	c.running.Store(true)
	if c.calls.Add(1) == 1 {
		close(c.blocked)
		<-c.unblocked
	}
	c.running.Store(false)
}

func (c *blockingACKCallback) waitUntilBlocked(t *testing.T) {
	t.Helper()
	select {
	case <-c.blocked:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the event was never ACKed")
	}
}

func (c *blockingACKCallback) unblock() { close(c.unblocked) }

// consumeAll reads every batch from q and marks it done, until q is closed.
func consumeAll(q queue.Queue[publisher.Event]) {
	go func() {
		for {
			batch, err := q.Get(1)
			if err != nil {
				return
			}
			batch.Done()
		}
	}()
}

// assertStaysOpen fails if ch closes within a short wait. The wait gives a
// wrong implementation time to close it early.
func assertStaysOpen(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
		assert.Fail(t, msg)
	case <-time.After(20 * time.Millisecond):
	}
}

func assertClosesSoon(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		require.FailNow(t, msg)
	}
}
