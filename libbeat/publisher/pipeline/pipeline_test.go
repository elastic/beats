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
	"context"
	"maps"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/libbeat/tests/resources"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

func TestPipelineAcceptsAnyNumberOfClients(t *testing.T) {
	routinesChecker := resources.NewGoroutinesChecker()
	defer routinesChecker.Check(t)

	pipeline := makePipeline(t, Settings{}, makeDiscardQueue())

	defer func() { _ = pipeline.Disconnect(t.Context()) }()

	n := 66000
	clients := []beat.Client{}
	for range n {
		c, err := pipeline.ConnectWith(beat.ClientConfig{})
		if err != nil {
			t.Fatalf("Could not connect to pipeline: %s", err)
		}
		clients = append(clients, c)
	}

	for i, c := range clients {
		c.Publish(beat.Event{
			Fields: mapstr.M{
				"count": i,
			},
		})
	}

	// Close the first 105 clients
	nn := 105
	clientsToClose := clients[:n]
	clients = clients[nn:]

	for _, c := range clientsToClose {
		c.Close()
	}

	// Let other goroutines run
	runtime.Gosched()
	runtime.Gosched()

	// Make sure all clients are closed
	for _, c := range clients {
		c.Close()
	}
}

func TestPipelineWaitCloseThenForce(t *testing.T) {
	closed := make(chan struct{})
	forceClosed := make(chan struct{})
	queueDone := make(chan struct{})
	mockQueue := &testQueue{
		close: func(force bool) error {
			if force {
				close(forceClosed)
				close(queueDone)
			} else {
				close(closed)
			}
			return nil
		},
		done: queueDone,
	}
	settings := Settings{
		WaitCloseMode: WaitOnPipelineCloseThenForce,
		WaitClose:     time.Millisecond,
	}
	pipeline := makePipeline(t, settings, mockQueue)
	require.NoError(t, pipeline.Disconnect(t.Context()))
	<-closed
	<-forceClosed
}

// makeDiscardQueue returns a queue that always discards all events
// the producers are assigned an unique incremental ID, when their
// close method is called, this ID is returned
func makeDiscardQueue() queue.Queue[publisher.Event] {
	var wg sync.WaitGroup
	var producerID atomic.Int64

	return &testQueue{
		close: func(_ bool) error {
			//  Wait for all producers to finish
			wg.Wait()
			return nil
		},
		get: func(count int) (queue.Batch[publisher.Event], error) {
			return nil, nil
		},

		producer: func(cfg queue.ProducerConfig) queue.Producer[publisher.Event] {
			producerID.Add(1)

			// count is a counter that increments on every published event
			// it's also the returned Event ID
			count := uint64(0)
			producer := &testProducer{
				publish: func(try bool, event publisher.Event) (queue.EntryID, bool) {
					count++
					return queue.EntryID(count), true
				},
				cancel: func() {
					wg.Done()
				},
			}

			wg.Add(1)
			return producer
		},
	}
}

type testQueue struct {
	close        func(bool) error
	bufferConfig func() queue.BufferConfig
	producer     func(queue.ProducerConfig) queue.Producer[publisher.Event]
	get          func(sz int) (queue.Batch[publisher.Event], error)
	done         chan struct{}
}

type testProducer struct {
	publish func(try bool, event publisher.Event) (queue.EntryID, bool)
	cancel  func()
	// ackWait, when non-nil, is returned by ACKWaitChan; otherwise a pre-closed
	// channel is returned so callers selecting on it never block.
	ackWait chan struct{}
}

func (q *testQueue) Close(force bool) error {
	if q.close != nil {
		return q.close(force)
	}
	return nil
}

func (q *testQueue) Done() <-chan struct{} {
	return q.done
}

func (q *testQueue) QueueType() string {
	return "test"
}

func (q *testQueue) BufferConfig() queue.BufferConfig {
	if q.bufferConfig != nil {
		return q.bufferConfig()
	}
	return queue.BufferConfig{}
}

func (q *testQueue) Producer(cfg queue.ProducerConfig) queue.Producer[publisher.Event] {
	if q.producer != nil {
		return q.producer(cfg)
	}
	return nil
}

func (q *testQueue) Get(sz int) (queue.Batch[publisher.Event], error) {
	if q.get != nil {
		return q.get(sz)
	}
	return nil, nil
}

func (p *testProducer) Publish(event publisher.Event) (queue.EntryID, bool) {
	if p.publish != nil {
		return p.publish(false, event)
	}
	return 0, false
}

// PublishContext ignores ctx and reports a refused event as queue.ErrRejected.
func (p *testProducer) PublishContext(_ context.Context, event publisher.Event) (queue.EntryID, error) {
	id, ok := p.Publish(event)
	if !ok {
		return 0, queue.ErrRejected
	}
	return id, nil
}

func (p *testProducer) TryPublish(event publisher.Event) (queue.EntryID, bool) {
	if p.publish != nil {
		return p.publish(true, event)
	}
	return 0, false
}

func (p *testProducer) Close() {
	if p.cancel != nil {
		p.cancel()
	}
}

func (p *testProducer) ScheduleACK() bool { return false }

func (p *testProducer) ACKWaitChan() <-chan struct{} {
	if p.ackWait != nil {
		return p.ackWait
	}
	return closedChan
}

func makeTestQueue() queue.Queue[publisher.Event] {
	var mux sync.Mutex
	var wg sync.WaitGroup
	producers := map[queue.Producer[publisher.Event]]struct{}{}

	return &testQueue{
		close: func(_ bool) error {
			// Close the producers without holding mux: their Close takes it.
			mux.Lock()
			open := slices.Collect(maps.Keys(producers))
			mux.Unlock()
			for _, producer := range open {
				producer.Close()
			}

			wg.Wait()
			return nil
		},
		get: func(count int) (queue.Batch[publisher.Event], error) {
			//<-done
			return nil, nil
		},

		producer: func(cfg queue.ProducerConfig) queue.Producer[publisher.Event] {
			var producer *testProducer
			p := blockingProducer(cfg)
			producer = &testProducer{
				publish: func(try bool, event publisher.Event) (queue.EntryID, bool) {
					if try {
						return p.TryPublish(event)
					}
					return p.Publish(event)
				},
				// Like a memqueue producer, closing releases a blocked
				// Publish. Both the client and the queue close it, so
				// only the first Close counts.
				cancel: func() {
					mux.Lock()
					defer mux.Unlock()
					if _, ok := producers[producer]; !ok {
						return
					}
					delete(producers, producer)
					p.Close()
					wg.Done()
				},
			}

			mux.Lock()
			defer mux.Unlock()
			producers[producer] = struct{}{}
			wg.Add(1)
			return producer
		},
	}
}

func blockingProducer(_ queue.ProducerConfig) queue.Producer[publisher.Event] {
	sig := make(chan struct{})
	var waiting atomic.Int64

	return &testProducer{
		publish: func(_ bool, _ publisher.Event) (queue.EntryID, bool) {
			waiting.Add(1)
			<-sig
			return 0, false
		},

		cancel: func() {
			close(sig)
		},
	}
}
