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

package slabqueue_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/slabqueue"
)

// BenchmarkPublishWithConnectedQueues measures the per-event cost of one busy
// queue as the number of other connected queues grows. The others each hold an
// open producer (so they count as active) but publish nothing. It guards
// against any per-publish cost that scales with the receiver count.
func BenchmarkPublishWithConnectedQueues(b *testing.B) {
	for _, n := range []int{1, 2, 8, 64, 512, 4096} {
		b.Run(fmt.Sprintf("queues=%d", n), func(b *testing.B) {
			const poolEvents = 6400
			// No coalescing delay, so the consumer doesn't mask publish cost.
			prev := slabqueue.DefaultGetDebounce
			slabqueue.DefaultGetDebounce = 0
			b.Cleanup(func() { slabqueue.DefaultGetDebounce = prev })
			pool := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
			defer pool.Shutdown()

			busy := pool.Connect()
			busy.SetTarget(poolEvents)
			prod := busy.Producer(queue.ProducerConfig{})
			for range n - 1 {
				q := pool.Connect()
				q.SetTarget(poolEvents)
				q.Producer(queue.ProducerConfig{})
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					batch, err := busy.Get(128)
					if errors.Is(err, io.EOF) {
						return
					}
					batch.FreeEntries()
					batch.Done()
				}
			}()

			b.ResetTimer()
			for range b.N {
				prod.Publish(benchEvent{})
			}
			b.StopTimer()
			_ = busy.Close(true)
			<-done
		})
	}
}

// BenchmarkBusyReceiverWithSilentReceivers measures what connected but silent
// receivers cost a busy one. It guards against any mechanism that would hold
// back pool slots for receivers that publish nothing.
//
// The busy receiver's output acknowledges each batch ackLatency after reading
// it, so its throughput is bounded by how many events it may keep in flight in
// the pool (about pool/ackLatency), which makes any withheld slots visible.
// silent=0 is the baseline; the other rows should match it.
//
//	go test -run '^$' -bench BusyReceiverWithSilentReceivers ./libbeat/publisher/queue/slabqueue/
func BenchmarkBusyReceiverWithSilentReceivers(b *testing.B) {
	const (
		poolEvents = 6400
		ackLatency = 20 * time.Millisecond
		warmup     = 200 * time.Millisecond
		window     = time.Second
		producers  = 4
	)
	for _, silent := range []int{0, 1, 8, 32, 64, 100, 200} {
		b.Run(fmt.Sprintf("silent=%d", silent), func(b *testing.B) {
			var total float64
			for range b.N {
				pool := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
				busy := pool.Connect()
				busy.SetTarget(poolEvents)
				for range silent {
					q := pool.Connect()
					q.SetTarget(poolEvents)
					q.Producer(queue.ProducerConfig{}) // open producer, never publishes
				}

				ctx, cancel := context.WithCancel(context.Background())
				var published atomic.Int64
				var wg sync.WaitGroup
				wg.Add(1 + producers)
				go func() {
					defer wg.Done()
					for {
						batch, err := busy.Get(1600)
						if errors.Is(err, io.EOF) || err != nil {
							return
						}
						time.AfterFunc(ackLatency, func() {
							batch.FreeEntries()
							batch.Done()
						})
					}
				}()
				for range producers {
					prod := busy.Producer(queue.ProducerConfig{})
					go func() {
						defer wg.Done()
						for ctx.Err() == nil {
							if _, ok := prod.Publish(benchEvent{}); ok {
								published.Add(1)
							}
						}
					}()
				}

				time.Sleep(warmup)
				start := published.Load()
				time.Sleep(window)
				total += float64(published.Load() - start)
				cancel()
				pool.Shutdown()
				wg.Wait()
			}
			b.ReportMetric(total/(float64(b.N)*window.Seconds()), "busy_events/s")
		})
	}
}

// ctxPublisher is the context-aware publish method of the slabqueue producer.
type ctxPublisher interface {
	PublishContext(context.Context, benchEvent) (queue.EntryID, error)
}

// asCtxPublisher returns p as a ctxPublisher, failing the benchmark if it is not.
func asCtxPublisher(b testing.TB, p queue.Producer[benchEvent]) ctxPublisher {
	b.Helper()
	cp, ok := p.(ctxPublisher)
	if !ok {
		b.Fatalf("producer %T does not support PublishContext", p)
	}
	return cp
}
