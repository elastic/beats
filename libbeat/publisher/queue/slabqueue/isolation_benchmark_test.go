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
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/slabqueue"
)

// BenchmarkOutputIsolation reproduces elastic/elastic-agent#18241 and
// elastic/beats#53696: receivers feeding different outputs share one slabqueue
// Pool, so a slow or stalled output that holds the pool's slots starves a
// healthy output.
//
// Two outputs are modelled, each with its own Queue façade, producer and
// consumer:
//
//   - "slow" produces as fast as it can, and its consumer acknowledges each
//     batch only after a delay (slow) or not until the window ends (stalled).
//   - "healthy" produces as fast as it can, and its consumer acknowledges
//     immediately.
//
// The reported metric is healthy_events/s over a fixed window. Topologies:
//
//   - alone:    healthy output only; the upper bound.
//   - shared:   both outputs on one Pool (production behaviour today).
//   - isolated: one Pool per output (the fix proposed in #18241). Each pool has
//     the same capacity as the shared one, so it costs 2x the memory.
//
// With a stalled slow output, shared drops to 0 healthy_late_events/s while
// isolated stays at the alone rate. Run with:
//
//	go test -run '^$' -bench BenchmarkOutputIsolation -benchtime=10x ./libbeat/publisher/queue/slabqueue/
func BenchmarkOutputIsolation(b *testing.B) {
	// The slow output is slow from its first event, so it never learns a latency;
	// give such a queue a short cold-start threshold to fit the short window.
	defer slabqueue.SetReclaimForTest(slabqueue.ReclaimLearned, 0, 100*time.Millisecond)()
	const (
		poolEvents = 4096
		window     = 300 * time.Millisecond
	)
	slowModes := []struct {
		name  string
		delay time.Duration // 0 with stalled=true means never ack in the window
		stall bool
	}{
		{name: "slow=20ms", delay: 20 * time.Millisecond},
		{name: "slow=stalled", stall: true},
	}
	for _, sm := range slowModes {
		for _, topo := range []string{"alone", "shared", "isolated"} {
			b.Run(fmt.Sprintf("%s/%s", sm.name, topo), func(b *testing.B) {
				if topo == "alone" && sm.stall {
					b.Skip("same as slow=20ms/alone: no slow output present")
				}
				var healthyTotal, lateTotal, slowTotal int64
				for range b.N {
					h, l, s := runIsolation(b, topo, poolEvents, window, sm.delay, sm.stall)
					healthyTotal += h
					lateTotal += l
					slowTotal += s
				}
				elapsed := float64(b.N) * window.Seconds()
				b.ReportMetric(float64(healthyTotal)/elapsed, "healthy_events/s")
				// The first slots of a shared pool are free, so a stalled output
				// only starves the healthy one once the pool fills. The second
				// half of the window is steady state.
				b.ReportMetric(float64(lateTotal)/(elapsed/2), "healthy_late_events/s")
				b.ReportMetric(float64(slowTotal)/elapsed, "slow_events/s")
			})
		}
	}
}

// runIsolation runs one fixed window and returns how many events the healthy
// output published in the whole window and in its second half, and how many
// events the slow output had acknowledged.
func runIsolation(b *testing.B, topo string, poolEvents int, window, slowDelay time.Duration, stall bool) (healthy, healthyLate, slow int64) {
	b.Helper()

	var healthyQ, slowQ *slabqueue.Queue[benchEvent]
	var pools []*slabqueue.Pool[benchEvent]
	switch topo {
	case "shared":
		p := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
		pools = append(pools, p)
		healthyQ, slowQ = p.Connect(), p.Connect()
		healthyQ.SetTarget(poolEvents)
		slowQ.SetTarget(poolEvents)
	case "isolated", "alone":
		hp := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
		sp := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
		pools = append(pools, hp, sp)
		healthyQ, slowQ = hp.Connect(), sp.Connect()
	}
	withSlow := topo != "alone"

	ctx, cancel := context.WithTimeout(context.Background(), window)
	defer cancel()
	// release unblocks a stalled consumer once the window is over.
	release := ctx.Done()

	var wg sync.WaitGroup
	var healthyAcked, slowAcked atomic.Int64

	consume := func(q *slabqueue.Queue[benchEvent], acked *atomic.Int64, delay time.Duration, stalled bool) {
		defer wg.Done()
		var held []queue.Batch[benchEvent]
		defer func() { runtime.KeepAlive(held) }() // a hung output never completes its batches
		_ = release
		for {
			batch, err := q.Get(128)
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				b.Errorf("Get: %v", err)
				return
			}
			n := int64(batch.Count())
			batch.FreeEntries() // the pipeline copies events out right away
			if stalled {
				// A hung output keeps taking batches from the queue and holds them
				// without completing them, as the otel output's per-batch
				// goroutines do.
				held = append(held, batch)
				continue
			}
			if delay > 0 {
				time.Sleep(delay)
			}
			batch.Done()
			acked.Add(n)
		}
	}
	produce := func(q *slabqueue.Queue[benchEvent], published *atomic.Int64) {
		defer wg.Done()
		prod := asCtxPublisher(b, q.Producer(queue.ProducerConfig{}))
		for ctx.Err() == nil {
			if _, err := prod.PublishContext(ctx, benchEvent{}); err == nil {
				published.Add(1)
			}
		}
	}

	var healthyPublished, slowPublished atomic.Int64
	wg.Add(2)
	go consume(healthyQ, &healthyAcked, 0, false)
	go produce(healthyQ, &healthyPublished)
	if withSlow {
		wg.Add(2)
		go consume(slowQ, &slowAcked, slowDelay, stall)
		go produce(slowQ, &slowPublished)
	}

	time.Sleep(window / 2)
	midpoint := healthyPublished.Load()
	<-ctx.Done()
	_ = healthyQ.Close(true)
	_ = slowQ.Close(true)
	wg.Wait()
	for _, p := range pools {
		p.Shutdown()
	}
	return healthyPublished.Load(), healthyPublished.Load() - midpoint, slowAcked.Load()
}

// BenchmarkOutputIsolationFanout is BenchmarkOutputIsolation with many healthy
// receivers next to one stalled output, to check that isolation holds as the
// receiver count grows. receivers=N is one stalled output plus N-1 healthy
// ones, all on one Pool (shared) or each on its own (isolated).
//
// Reported, over the second half of the window:
//   - healthy_late_events/s: aggregate healthy throughput
//   - min_recv_late_events/s: the slowest healthy receiver, which is the one a
//     stalled neighbor would starve
func BenchmarkOutputIsolationFanout(b *testing.B) {
	defer slabqueue.SetReclaimForTest(slabqueue.ReclaimLearned, 0, 100*time.Millisecond)()
	const (
		poolEvents = 6400
		window     = 400 * time.Millisecond
	)
	for _, n := range []int{16, 32, 64} {
		for _, topo := range []string{"shared", "isolated"} {
			b.Run(fmt.Sprintf("receivers=%d/%s", n, topo), func(b *testing.B) {
				var total, minRecv float64
				for range b.N {
					t, m := runFanout(b, topo, n, poolEvents, window)
					total += t
					minRecv += m
				}
				secs := float64(b.N) * window.Seconds() / 2
				b.ReportMetric(total/secs, "healthy_late_events/s")
				b.ReportMetric(minRecv/secs, "min_recv_late_events/s")
			})
		}
	}
}

// runFanout runs one window with one stalled output and n-1 healthy ones and
// returns the healthy receivers' summed and minimum second-half publish counts.
func runFanout(b *testing.B, topo string, n, poolEvents int, window time.Duration) (total, minRecv float64) {
	b.Helper()

	queues := make([]*slabqueue.Queue[benchEvent], n)
	var pools []*slabqueue.Pool[benchEvent]
	if topo == "shared" {
		p := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
		pools = append(pools, p)
		for i := range queues {
			queues[i] = p.Connect()
			queues[i].SetTarget(poolEvents)
		}
	} else {
		for i := range queues {
			p := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
			pools = append(pools, p)
			queues[i] = p.Connect()
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), window)
	defer cancel()

	var wg sync.WaitGroup
	published := make([]atomic.Int64, n)
	for i, q := range queues {
		stalled := i == 0
		wg.Add(2)
		go func() {
			defer wg.Done()
			var held []queue.Batch[benchEvent]
			defer func() { runtime.KeepAlive(held) }()
			for {
				batch, err := q.Get(128)
				if errors.Is(err, io.EOF) || err != nil {
					return
				}
				batch.FreeEntries() // the pipeline copies events out right away
				if stalled {
					held = append(held, batch) // hung: keep taking batches, never complete them
					continue
				}
				batch.Done()
			}
		}()
		go func() {
			defer wg.Done()
			prod := asCtxPublisher(b, q.Producer(queue.ProducerConfig{}))
			for ctx.Err() == nil {
				if _, err := prod.PublishContext(ctx, benchEvent{}); err == nil {
					published[i].Add(1)
				}
			}
		}()
	}

	time.Sleep(window / 2)
	mid := make([]int64, n)
	for i := range mid {
		mid[i] = published[i].Load()
	}
	<-ctx.Done()
	for _, q := range queues {
		_ = q.Close(true)
	}
	wg.Wait()
	for _, p := range pools {
		p.Shutdown()
	}

	minRecv = -1
	for i := 1; i < n; i++ { // 0 is the stalled output
		late := float64(published[i].Load() - mid[i])
		total += late
		if minRecv < 0 || late < minRecv {
			minRecv = late
		}
	}
	return total, minRecv
}

// BenchmarkOutputIsolationSlowLong is the slow=20ms case of
// BenchmarkOutputIsolation over a longer window, comparing the shared pool with
// and without the starvation rule against the alone and isolated references.
func BenchmarkOutputIsolationSlowLong(b *testing.B) {
	const (
		poolEvents = 4096
		window     = 4 * time.Second
		delay      = 20 * time.Millisecond
	)
	for _, tc := range []struct {
		name, topo string
		tuning     slabqueue.Tuning
	}{
		{"alone", "alone", slabqueue.Tuning{}},
		{"shared-nostarve", "shared", slabqueue.Tuning{EarlyRelease: true, StarveAfter: -1}},
		{"shared-starve", "shared", slabqueue.Tuning{EarlyRelease: true}},
		{"isolated", "isolated", slabqueue.Tuning{}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			defer slabqueue.SetTuningForTest(tc.tuning)()
			var healthyTotal, lateTotal, slowTotal int64
			for range b.N {
				h, l, s := runIsolation(b, tc.topo, poolEvents, window, delay, false)
				healthyTotal += h
				lateTotal += l
				slowTotal += s
			}
			elapsed := float64(b.N) * window.Seconds()
			b.ReportMetric(float64(healthyTotal)/elapsed, "healthy_events/s")
			b.ReportMetric(float64(lateTotal)/(elapsed/2), "healthy_late_events/s")
			b.ReportMetric(float64(slowTotal)/elapsed, "slow_events/s")
		})
	}
}
