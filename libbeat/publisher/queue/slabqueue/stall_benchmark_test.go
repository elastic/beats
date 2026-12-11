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

// BenchmarkStallAfterLearning measures what happens when a logs output that has
// been healthy for a while, and so has "earned" the whole pool, suddenly stops
// acknowledging, while a metrics receiver keeps bursting next to it.
//
// The logs producer runs at a fixed rate. Both outputs batch like the real
// exporter: a batch is flushed when it reaches 1600 events or after a flush
// timeout, and is acknowledged a network latency later. Once stalled, the logs
// output never acknowledges again.
//
// The protections compared:
//
//   - unprotected:     no early release, no limit (the behaviour before the fix).
//   - adaptive-freeze: no early release. A controller models an adaptive limit
//     detecting the stall from the acknowledgements alone: when the logs queue
//     has events in flight and none has been acknowledged for 3x the largest
//     gap between acknowledgements seen while healthy, its limit is frozen at
//     what it holds, so it cannot take more.
//   - early-fixed-*:   stalled in-flight batches hand their pool slots back
//     once older than a fixed age.
//   - early-learned:   the same, with the age learned per queue from its own
//     acknowledgement latency (the default).
//
// Reported, measured over the stall:
//
//   - healthy_held_pct / healthy_burst_ms: the same two figures just before the
//     stall, to show whether logs was already saturating the pool while healthy
//   - held_pct:     share of the pool the stalled logs queue holds at the end
//   - frozen_pct:   share it held when the controller froze it (0 if never)
//   - burst_ms:     mean time for a metrics burst to get into the queue
//   - blocked_pct:  bursts that timed out or took longer than a period
//
// Run with:
//
//	go test -run '^$' -bench BenchmarkStallAfterLearning -benchtime=1x ./libbeat/publisher/queue/slabqueue/
func BenchmarkStallAfterLearning(b *testing.B) {
	for _, rate := range []int{5000, 20000, 100000} {
		for _, mode := range stallModes {
			b.Run(fmt.Sprintf("logs=%dev/s/%s", rate, mode), func(b *testing.B) {
				defer applyMode(mode)()
				var r stallResult
				for range b.N {
					x := runStall(b, rate, mode)
					r.held += x.held
					r.frozen += x.frozen
					r.burstMS += x.burstMS
					r.blocked += x.blocked
					r.healthyHeld += x.healthyHeld
					r.healthyBurstMS += x.healthyBurstMS
					r.overflowPeak += x.overflowPeak
					r.reclaimed += x.reclaimed
				}
				n := float64(b.N)
				b.ReportMetric(r.healthyHeld/n, "healthy_held_pct")
				b.ReportMetric(r.healthyBurstMS/n, "healthy_burst_ms")
				b.ReportMetric(r.overflowPeak/n, "overflow_peak_pct")
				b.ReportMetric(r.reclaimed/n, "reclaimed_batches")
				b.ReportMetric(r.held/n, "held_pct")
				b.ReportMetric(r.frozen/n, "frozen_pct")
				b.ReportMetric(r.burstMS/n, "burst_ms")
				b.ReportMetric(r.blocked/n, "blocked_pct")
			})
		}
	}
}

// stallModes are the protections compared by the stall benchmarks. All but
// early+starve run with the starvation rule off, so each row isolates one
// mechanism.
var stallModes = []string{"unprotected", "adaptive-freeze", "early-fixed-250ms", "early-fixed-2s", "early-learned", "early+starve"}

// applyMode configures the package for a mode and returns a function undoing it.
func applyMode(mode string) func() {
	var undo []func()
	undo = append(undo, slabqueue.SetTuningForTest(slabqueue.Tuning{StarveAfter: -1}))
	switch mode {
	case "unprotected", "adaptive-freeze":
		undo = append(undo, slabqueue.SetReclaimForTest(slabqueue.ReclaimOff, 0, 0))
	case "early-fixed-250ms":
		undo = append(undo, slabqueue.SetReclaimForTest(slabqueue.ReclaimFixed, 250*time.Millisecond, 0))
	case "early-fixed-2s":
		undo = append(undo, slabqueue.SetReclaimForTest(slabqueue.ReclaimFixed, 2*time.Second, 0))
	case "early-learned":
		undo = append(undo, slabqueue.SetReclaimForTest(slabqueue.ReclaimLearned, 0, 0))
	case "early+starve":
		undo = append(undo, slabqueue.SetTuningForTest(slabqueue.Tuning{EarlyRelease: true}))
	}
	return func() {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
	}
}

type stallResult struct {
	held, frozen, burstMS, blocked, healthyHeld, healthyBurstMS float64
	overflowPeak, reclaimed                                     float64
}

// batchingOutput models the exporter in front of an output: it acknowledges
// events a latency after a batch of minBatch events, or the flush timeout,
// closes it. Once hung is set it never acknowledges anything again.
func batchingOutput(q *slabqueue.Queue[benchEvent], hung *atomic.Bool, minBatch int, flush, latency time.Duration, onAck func(n int), wg *sync.WaitGroup) {
	in := make(chan queue.Batch[benchEvent])
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer close(in)
		for {
			batch, err := q.Get(1600)
			if errors.Is(err, io.EOF) || err != nil {
				return
			}
			in <- batch
		}
	}()
	go func() {
		defer wg.Done()
		var pending []queue.Batch[benchEvent]
		pendingN := 0
		timer := time.NewTimer(time.Hour)
		timer.Stop()
		flushNow := func() {
			batches, n := pending, pendingN
			pending, pendingN = nil, 0
			timer.Stop()
			time.AfterFunc(latency, func() {
				if hung.Load() {
					return
				}
				for _, bt := range batches {
					bt.Done()
				}
				onAck(n)
			})
		}
		for {
			select {
			case bt, ok := <-in:
				if !ok {
					return
				}
				bt.FreeEntries() // the pipeline copies events out right away
				if hung.Load() {
					continue // the output is hung: hold the batch forever
				}
				if pendingN == 0 {
					timer.Reset(flush)
				}
				pending = append(pending, bt)
				pendingN += bt.Count()
				if pendingN >= minBatch {
					flushNow()
				}
			case <-timer.C:
				if pendingN > 0 {
					flushNow()
				}
			}
		}
	}()
}

// stallTiming sets the time scale of a stall run: how often metrics burst, the
// exporter's flush timeout and network latency, and how long to run healthy and
// stalled. The default is compressed about 20x from a real agent so a run takes
// seconds; realisticTiming matches the exporter's defaults.
type stallTiming struct {
	period, flush, latency, warmup, minStall time.Duration
}

var (
	compressedTiming = stallTiming{period: 500 * time.Millisecond, flush: 500 * time.Millisecond, latency: 50 * time.Millisecond, warmup: 3 * time.Second, minStall: 6 * time.Second}
	realisticTiming  = stallTiming{period: 10 * time.Second, flush: 10 * time.Second, latency: 200 * time.Millisecond, warmup: 40 * time.Second, minStall: 60 * time.Second}
)

func runStall(b *testing.B, rate int, mode string) stallResult {
	return runStallTiming(b, rate, mode, compressedTiming)
}

func runStallTiming(b *testing.B, rate int, mode string, tm stallTiming) stallResult {
	b.Helper()
	const (
		poolEvents  = 6400
		receivers   = 12 // logs + metrics + 10 idle, as in a small agent policy
		burstEvents = 300
	)
	period, flush, latency, warmup := tm.period, tm.flush, tm.latency, tm.warmup
	// Long enough for the logs producer to fill the pool, with margin.
	stallFor := max(tm.minStall, time.Duration(1.5*float64(poolEvents)/float64(rate)*float64(time.Second)))

	pool := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
	defer pool.Shutdown()
	queues := make([]*slabqueue.Queue[benchEvent], receivers)
	for i := range queues {
		queues[i] = pool.Connect()
		queues[i].SetTarget(poolEvents)
		if i > 1 {
			queues[i].Producer(queue.ProducerConfig{}) // idle but active receivers
		}
	}
	logsQ, metricsQ := queues[0], queues[1]

	ctx, cancel := context.WithCancel(context.Background())
	var hung atomic.Bool
	var wg sync.WaitGroup

	// Logs bookkeeping: live = published - acked.
	var logsPublished, logsAcked atomic.Int64
	var lastAckNS atomic.Int64
	var maxGapNS atomic.Int64
	var acks atomic.Int64
	onLogsAck := func(n int) {
		now := time.Now().UnixNano()
		prev := lastAckNS.Swap(now)
		// Learn the gap only from the third ack on, once the pipeline is warm.
		if c := acks.Add(1); c > 3 && prev != 0 {
			if gap := now - prev; gap > maxGapNS.Load() {
				maxGapNS.Store(gap)
			}
		}
		logsAcked.Add(int64(n))
	}
	batchingOutput(logsQ, &hung, 1600, flush, latency, onLogsAck, &wg)
	var metricsHung atomic.Bool // never set: the metrics output stays healthy
	batchingOutput(metricsQ, &metricsHung, 1600, flush, latency, func(int) {}, &wg)

	// Logs producer: a fixed rate, in 1ms steps.
	perTick := max(rate/1000, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		prod := logsQ.Producer(queue.ProducerConfig{}).(interface {
			PublishContext(context.Context, benchEvent) (queue.EntryID, error)
		})
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			for range perTick {
				if _, err := prod.PublishContext(ctx, benchEvent{}); err == nil {
					logsPublished.Add(1)
				}
			}
		}
	}()

	// Controller modelling an adaptive limit: freeze the logs queue when its
	// acknowledgements stop for much longer than they ever did while healthy.
	var frozenAt atomic.Int64
	if mode == "adaptive-freeze" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				live := logsPublished.Load() - logsAcked.Load()
				gap := maxGapNS.Load()
				last := lastAckNS.Load()
				if gap == 0 || last == 0 || live <= 0 || frozenAt.Load() != 0 {
					continue
				}
				if time.Now().UnixNano()-last > 3*gap {
					frozenAt.Store(live)
					logsQ.SetTarget(int(live))
				}
			}
		}()
	}

	metricsProd := metricsQ.Producer(queue.ProducerConfig{}).(interface {
		PublishContext(context.Context, benchEvent) (queue.EntryID, error)
	})
	burst := func() (time.Duration, bool) {
		bctx, bcancel := context.WithTimeout(ctx, 4*period)
		defer bcancel()
		start := time.Now()
		for range burstEvents {
			if _, err := metricsProd.PublishContext(bctx, benchEvent{}); err != nil {
				return time.Since(start), true
			}
		}
		return time.Since(start), false
	}

	tick := time.NewTicker(period)
	defer tick.Stop()
	warmEnd := time.Now().Add(warmup)
	var healthySum time.Duration
	var healthyN int
	for time.Now().Before(warmEnd) {
		<-tick.C
		d, _ := burst()
		if time.Until(warmEnd) < warmup/2 { // second half: pipeline is warm
			healthySum += d
			healthyN++
		}
	}
	healthyHeld := float64(logsPublished.Load()-logsAcked.Load()) / poolEvents * 100
	hung.Store(true)

	var sum time.Duration
	var bursts, blocked int
	stallEnd := time.Now().Add(stallFor)
	for time.Now().Before(stallEnd) {
		<-tick.C
		d, timedOut := burst()
		sum += d
		bursts++
		if timedOut || d > period {
			blocked++
		}
	}
	held := float64(logsPublished.Load()-logsAcked.Load()) / poolEvents * 100
	frozen := float64(frozenAt.Load()) / poolEvents * 100

	rb, rp := slabqueue.ReclaimStats(pool)
	cancel()
	for _, q := range queues {
		_ = q.Close(true)
	}
	wg.Wait()
	return stallResult{
		overflowPeak: float64(rp) / poolEvents * 100,
		reclaimed:    float64(rb),
		held:         held,
		frozen:       frozen,
		burstMS:      float64(sum) / float64(bursts) / float64(time.Millisecond),
		blocked:      100 * float64(blocked) / float64(bursts),

		healthyHeld:    healthyHeld,
		healthyBurstMS: float64(healthySum) / float64(max(healthyN, 1)) / float64(time.Millisecond),
	}
}

// BenchmarkSaturatedHealthyOverflow checks that early release does not fire all
// the time for a healthy output. The logs producer runs far faster than its
// output can drain, so logs keeps the pool full, and a metrics receiver bursts
// next to it. Nothing is stalled: every batch is eventually acknowledged.
//
// Early release should stay quiet. Reported:
//
//   - logs_events/s:      events acknowledged for logs, to see throughput kept
//   - overflow_peak_pct:  the most slots ever handed back early, as a share of the pool
//   - overflow_avg_pct:   the average over the run
//   - reclaimed_batches:  batches released early
//   - burst_ms, blocked_pct: as in BenchmarkStallAfterLearning
func BenchmarkSaturatedHealthyOverflow(b *testing.B) {
	for _, mode := range stallModes {
		b.Run(mode, func(b *testing.B) {
			defer applyMode(mode)()
			var sum [6]float64
			for range b.N {
				r := runSaturated(b, mode)
				for i, v := range r {
					sum[i] += v
				}
			}
			n := float64(b.N)
			b.ReportMetric(sum[0]/n, "logs_events/s")
			b.ReportMetric(sum[1]/n, "overflow_peak_pct")
			b.ReportMetric(sum[2]/n, "overflow_avg_pct")
			b.ReportMetric(sum[3]/n, "reclaimed_batches")
			b.ReportMetric(sum[4]/n, "burst_ms")
			b.ReportMetric(sum[5]/n, "blocked_pct")
		})
	}
}

func runSaturated(b *testing.B, mode string) [6]float64 {
	b.Helper()
	const (
		poolEvents  = 6400
		receivers   = 12
		rate        = 200000 // far above what the output can drain
		burstEvents = 300
		period      = 500 * time.Millisecond
		flush       = 500 * time.Millisecond
		latency     = 50 * time.Millisecond
		warmup      = 2 * time.Second
		measure     = 6 * time.Second
	)
	pool := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
	defer pool.Shutdown()
	queues := make([]*slabqueue.Queue[benchEvent], receivers)
	for i := range queues {
		queues[i] = pool.Connect()
		queues[i].SetTarget(poolEvents)
		if i > 1 {
			queues[i].Producer(queue.ProducerConfig{})
		}
	}
	logsQ, metricsQ := queues[0], queues[1]

	ctx, cancel := context.WithCancel(context.Background())
	var never, never2 atomic.Bool
	var logsAcked atomic.Int64
	var wg sync.WaitGroup
	batchingOutput(logsQ, &never, 1600, flush, latency, func(n int) { logsAcked.Add(int64(n)) }, &wg)
	batchingOutput(metricsQ, &never2, 1600, flush, latency, func(int) {}, &wg)

	perTick := rate / 1000
	wg.Add(1)
	go func() {
		defer wg.Done()
		prod := logsQ.Producer(queue.ProducerConfig{}).(interface {
			PublishContext(context.Context, benchEvent) (queue.EntryID, error)
		})
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			for range perTick {
				_, _ = prod.PublishContext(ctx, benchEvent{})
			}
		}
	}()

	// Sample the overflow outstanding every 10ms during the measured window.
	var ovSum, ovN float64
	var sampling atomic.Bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(10 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if sampling.Load() {
					ovSum += float64(slabqueue.OverflowNow(pool))
					ovN++
				}
			}
		}
	}()

	metricsProd := metricsQ.Producer(queue.ProducerConfig{}).(interface {
		PublishContext(context.Context, benchEvent) (queue.EntryID, error)
	})
	burst := func() (time.Duration, bool) {
		bctx, bcancel := context.WithTimeout(ctx, 2*time.Second)
		defer bcancel()
		start := time.Now()
		for range burstEvents {
			if _, err := metricsProd.PublishContext(bctx, benchEvent{}); err != nil {
				return time.Since(start), true
			}
		}
		return time.Since(start), false
	}
	tick := time.NewTicker(period)
	defer tick.Stop()
	for end := time.Now().Add(warmup); time.Now().Before(end); {
		<-tick.C
		burst()
	}

	startAcked := logsAcked.Load()
	sampling.Store(true)
	var sum time.Duration
	var bursts, blocked int
	for end := time.Now().Add(measure); time.Now().Before(end); {
		<-tick.C
		d, timedOut := burst()
		sum += d
		bursts++
		if timedOut || d > period {
			blocked++
		}
	}
	sampling.Store(false)
	acked := float64(logsAcked.Load() - startAcked)
	rb, rp := slabqueue.ReclaimStats(pool)
	avg := 0.0
	if ovN > 0 {
		avg = ovSum / ovN
	}

	cancel()
	for _, q := range queues {
		_ = q.Close(true)
	}
	wg.Wait()
	return [6]float64{
		acked / measure.Seconds(),
		float64(rp) / poolEvents * 100,
		avg / poolEvents * 100,
		float64(rb),
		float64(sum) / float64(bursts) / float64(time.Millisecond),
		100 * float64(blocked) / float64(bursts),
	}
}

// BenchmarkStallRealisticTiming repeats BenchmarkStallAfterLearning at the
// exporter's real time scale (10s flush, 10s scrape period) instead of the
// compressed one, for the modes that matter. Each run takes minutes:
//
//	go test -run '^$' -bench BenchmarkStallRealisticTiming -benchtime=1x -timeout 30m ./libbeat/publisher/queue/slabqueue/
func BenchmarkStallRealisticTiming(b *testing.B) {
	for _, rate := range []int{2000, 20000} {
		for _, mode := range []string{"unprotected", "early-learned"} {
			b.Run(fmt.Sprintf("logs=%dev/s/%s", rate, mode), func(b *testing.B) {
				defer applyMode(mode)()
				r := runStallTiming(b, rate, mode, realisticTiming)
				b.ReportMetric(r.healthyHeld, "healthy_held_pct")
				b.ReportMetric(r.healthyBurstMS, "healthy_burst_ms")
				b.ReportMetric(r.overflowPeak, "overflow_peak_pct")
				b.ReportMetric(r.reclaimed, "reclaimed_batches")
				b.ReportMetric(r.burstMS, "burst_ms")
				b.ReportMetric(r.blocked, "blocked_pct")
			})
		}
	}
}

// BenchmarkSlowButAliveOutput covers an output that is working but drains
// slower than its producer fills: logs publishes flat out into an output that
// accepts only drainRate events/s, so logs keeps the pool full of events that
// are all eventually acknowledged. Next to it a metrics receiver, on its own
// healthy output, bursts 300 events per period.
//
// Nothing is stalled, so early release has nothing to release; this measures
// what such a neighbor costs the metrics receiver. Reported: how long a metrics
// burst takes to get into the queue, how many bursts overran the period, how
// many batches early release gave back, and how much logs drained.
func BenchmarkSlowButAliveOutput(b *testing.B) {
	for _, drain := range []int{500, 2000, 8000, 32000} {
		for _, mode := range []string{"unprotected", "early-learned", "early+starve"} {
			b.Run(fmt.Sprintf("drain=%dev/s/%s", drain, mode), func(b *testing.B) {
				defer applyMode(mode)()
				var sum [4]float64
				for range b.N {
					r := runSlowAlive(b, drain)
					for i, v := range r {
						sum[i] += v
					}
				}
				n := float64(b.N)
				b.ReportMetric(sum[0]/n, "burst_ms")
				b.ReportMetric(sum[1]/n, "blocked_pct")
				b.ReportMetric(sum[2]/n, "reclaimed_batches")
				b.ReportMetric(sum[3]/n, "logs_events/s")
			})
		}
	}
}

// rateLimitedOutput models an output that accepts drainRate events/s: batches
// are taken from the queue as fast as they appear (like the otel output's
// per-batch goroutines) and completed one after another at that rate.
func rateLimitedOutput(q *slabqueue.Queue[benchEvent], drainRate int, onAck func(n int), wg *sync.WaitGroup) {
	work := make(chan queue.Batch[benchEvent], 1<<20)
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer close(work)
		for {
			batch, err := q.Get(1600)
			if errors.Is(err, io.EOF) || err != nil {
				return
			}
			batch.FreeEntries() // the pipeline copies events out right away
			work <- batch
		}
	}()
	go func() {
		defer wg.Done()
		for batch := range work {
			n := batch.Count()
			time.Sleep(time.Duration(float64(n) / float64(drainRate) * float64(time.Second)))
			batch.Done()
			onAck(n)
		}
	}()
}

func runSlowAlive(b *testing.B, drainRate int) [4]float64 {
	b.Helper()
	const (
		poolEvents  = 6400
		receivers   = 12
		burstEvents = 300
		period      = 500 * time.Millisecond
		measure     = 8 * time.Second
	)
	// The queue learns its rate from a few acknowledged batches, and the backlog
	// that built up before then has to drain at that rate: allow for both, so
	// the measurement is of steady state. (Cold start is a limitation, not what
	// this benchmark is about.)
	warmup := max(3*time.Second, time.Duration((1.3*poolEvents+4*1600)/float64(drainRate)*float64(time.Second)))
	pool := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
	defer pool.Shutdown()
	queues := make([]*slabqueue.Queue[benchEvent], receivers)
	for i := range queues {
		queues[i] = pool.Connect()
		queues[i].SetTarget(poolEvents)
		if i > 1 {
			queues[i].Producer(queue.ProducerConfig{})
		}
	}
	logsQ, metricsQ := queues[0], queues[1]

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var logsAcked atomic.Int64
	rateLimitedOutput(logsQ, drainRate, func(n int) { logsAcked.Add(int64(n)) }, &wg)
	var healthy atomic.Bool
	batchingOutput(metricsQ, &healthy, 1600, 500*time.Millisecond, 50*time.Millisecond, func(int) {}, &wg)

	wg.Add(1)
	go func() {
		defer wg.Done()
		prod := logsQ.Producer(queue.ProducerConfig{}).(interface {
			PublishContext(context.Context, benchEvent) (queue.EntryID, error)
		})
		for ctx.Err() == nil {
			_, _ = prod.PublishContext(ctx, benchEvent{})
		}
	}()

	metricsProd := metricsQ.Producer(queue.ProducerConfig{}).(interface {
		PublishContext(context.Context, benchEvent) (queue.EntryID, error)
	})
	burst := func() (time.Duration, bool) {
		bctx, bcancel := context.WithTimeout(ctx, 4*period)
		defer bcancel()
		start := time.Now()
		for range burstEvents {
			if _, err := metricsProd.PublishContext(bctx, benchEvent{}); err != nil {
				return time.Since(start), true
			}
		}
		return time.Since(start), false
	}
	tick := time.NewTicker(period)
	defer tick.Stop()
	for end := time.Now().Add(warmup); time.Now().Before(end); {
		<-tick.C
		burst()
	}
	startAcked := logsAcked.Load()
	var sum time.Duration
	var bursts, blocked int
	for end := time.Now().Add(measure); time.Now().Before(end); {
		<-tick.C
		d, timedOut := burst()
		sum += d
		bursts++
		if timedOut || d > period {
			blocked++
		}
	}
	acked := float64(logsAcked.Load() - startAcked)
	rb, _ := slabqueue.ReclaimStats(pool)

	cancel()
	for _, q := range queues {
		_ = q.Close(true)
	}
	wg.Wait()
	return [4]float64{
		float64(sum) / float64(bursts) / float64(time.Millisecond),
		100 * float64(blocked) / float64(bursts),
		float64(rb),
		acked / measure.Seconds(),
	}
}

// BenchmarkHighLatencyHealthyOutput checks that the backlog cap does not
// throttle an output that is healthy but slow to acknowledge. Sustaining a rate
// R needs R x latency events in flight, so an output whose acknowledgements take
// seconds (a large exporter flush interval, a slow bulk request) needs a big
// share of the pool. Batches complete concurrently, as the otel output does, so
// the output itself is never the bottleneck: throughput is pool / latency.
//
// A second queue is connected but silent, so the cap is in force. Reported:
// events/s through the output against what an uncapped pool allows.
func BenchmarkHighLatencyHealthyOutput(b *testing.B) {
	for _, lat := range []time.Duration{100 * time.Millisecond, time.Second, 3 * time.Second} {
		for _, mode := range []string{"unprotected", "early+starve"} {
			b.Run(fmt.Sprintf("latency=%s/%s", lat, mode), func(b *testing.B) {
				defer applyMode(mode)()
				var sum float64
				for range b.N {
					sum += runHighLatency(b, lat)
				}
				b.ReportMetric(sum/float64(b.N), "events/s")
			})
		}
	}
}

func runHighLatency(b *testing.B, latency time.Duration) float64 {
	b.Helper()
	const (
		poolEvents = 6400
		warmup     = 10 * time.Second
		measure    = 10 * time.Second
	)
	pool := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
	defer pool.Shutdown()
	q, silent := pool.Connect(), pool.Connect()
	q.SetTarget(poolEvents)
	silent.SetTarget(poolEvents)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var acked atomic.Int64
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			batch, err := q.Get(1600)
			if err != nil {
				return
			}
			n := int64(batch.Count())
			batch.FreeEntries()
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(latency)
				batch.Done()
				acked.Add(n)
			}()
		}
	}()
	go func() {
		defer wg.Done()
		prod := q.Producer(queue.ProducerConfig{}).(interface {
			PublishContext(context.Context, benchEvent) (queue.EntryID, error)
		})
		for ctx.Err() == nil {
			_, _ = prod.PublishContext(ctx, benchEvent{})
		}
	}()

	time.Sleep(warmup)
	start := acked.Load()
	t0 := time.Now()
	time.Sleep(measure)
	rate := float64(acked.Load()-start) / time.Since(t0).Seconds()
	cancel()
	_ = q.Close(true)
	_ = silent.Close(true)
	wg.Wait()
	return rate
}
