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
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/slabqueue"
)

// Real-time scenarios. The micro benchmarks elsewhere in this package run for
// seconds with compressed periods; these run at the timescales the constants in
// reclaim.go were chosen for (acks that take seconds, metric
// periods of 10s, outputs that change behaviour part way through), so they take
// minutes. Run one scenario and one configuration per process:
//
//	go test -run '^$' -bench 'BenchmarkRealTime/slow-to-stuck/default$' -benchtime=1x -timeout 30m
//
// Each scenario drives a "logs" receiver flat out into an output whose drain
// rate follows a list of phases (rate 0 means the output is stuck: it takes
// batches and never acknowledges them), next to a "metrics" receiver on its own
// healthy output that sends a 300-event burst every 10s, and ten silent
// receivers so the pool is shared. The last phase always lets the output
// recover, and the run ends by checking that every published event was
// acknowledged: nothing may be lost.
//
// Results are printed as "RESULT|..." lines, one per phase.

type realPhase struct {
	name string
	dur  time.Duration
	rate int64 // events/s the output drains; 0 = stuck
}

type realScenario struct {
	name   string
	phases []realPhase
	// latency is how long after being drained a batch is acknowledged; nil
	// means a steady 100ms.
	latency func() time.Duration
	// second, if set, adds another receiver that publishes flat out into its own
	// output, so two saturated receivers share the pool next to the metrics one.
	second *secondReceiver
}

// secondReceiver is the extra saturated receiver of a scenario. rates has one
// drain rate per phase of the scenario (0 = stuck).
type secondReceiver struct {
	rates []int64
}

const (
	fastRate = 50000
	slowRate = 1000
)

var realScenarios = []realScenario{
	{name: "slow-500", phases: []realPhase{{"slow", 150 * time.Second, 500}}},
	{name: "slow-2000", phases: []realPhase{{"slow", 150 * time.Second, 2000}}},
	{name: "fast-to-slow", phases: []realPhase{{"fast", 60 * time.Second, fastRate}, {"slow", 120 * time.Second, slowRate}}},
	{name: "slow-to-fast", phases: []realPhase{{"slow", 120 * time.Second, slowRate}, {"fast", 60 * time.Second, fastRate}}},
	{name: "fast-to-stuck", phases: []realPhase{{"fast", 60 * time.Second, fastRate}, {"stuck", 90 * time.Second, 0}, {"recovered", 60 * time.Second, fastRate}}},
	{name: "slow-to-stuck", phases: []realPhase{{"slow", 90 * time.Second, slowRate}, {"stuck", 90 * time.Second, 0}, {"recovered", 90 * time.Second, slowRate}}},
	// Never learned anything: the cold-start case.
	{name: "stuck-from-start", phases: []realPhase{{"stuck", 60 * time.Second, 0}, {"recovered", 60 * time.Second, fastRate}}},
	// Healthy outputs whose acknowledgements are just slow: nothing here may be
	// throttled or mistaken for stuck.
	{name: "high-latency-3s", phases: []realPhase{{"healthy", 120 * time.Second, fastRate}}, latency: func() time.Duration { return 3 * time.Second }},
	// The very slow healthy output: every batch takes 90s to be acknowledged.
	{name: "latency-90s", phases: []realPhase{{"healthy", 1200 * time.Second, fastRate}}, latency: func() time.Duration { return 90 * time.Second }},
	{name: "jittery-10s", phases: []realPhase{{"healthy", 120 * time.Second, fastRate}}, latency: func() time.Duration {
		return 100*time.Millisecond + rand.N(10*time.Second)
	}},
	{name: "jittery-latency", phases: []realPhase{{"healthy", 120 * time.Second, fastRate}}, latency: func() time.Duration {
		return 100*time.Millisecond + rand.N(3*time.Second)
	}},
}

// Two saturated receivers: the stress case for the memory bound, since the
// slots released from one stalled or slow queue can be refilled at full speed by
// the other. Check live_max in the results against the pool size (6400).
func init() {
	slowPhase := []realPhase{{"slow", 150 * time.Second, slowRate}}
	stuckPhases := []realPhase{{"fast", 30 * time.Second, fastRate}, {"stuck", 90 * time.Second, 0}, {"recovered", 30 * time.Second, fastRate}}
	realScenarios = append(realScenarios,
		// Both receivers on slow outputs.
		realScenario{name: "two-sat-two-slow", phases: slowPhase, second: &secondReceiver{rates: []int64{slowRate}}},
		// One slow output, one healthy fast one.
		realScenario{name: "two-sat-one-slow", phases: slowPhase, second: &secondReceiver{rates: []int64{fastRate}}},
		// One output stuck, the other healthy.
		realScenario{name: "two-sat-one-stuck", phases: stuckPhases, second: &secondReceiver{rates: []int64{fastRate, fastRate, fastRate}}},
		// Both outputs stuck at the same time.
		realScenario{name: "two-sat-two-stuck", phases: stuckPhases, second: &secondReceiver{rates: []int64{fastRate, 0, fastRate}}},
	)
}

type realConfig struct {
	name string
	t    slabqueue.Tuning
}

var realConfigs = []realConfig{
	{"off", slabqueue.Tuning{}},
	// Early release by learned latency only: what the first commit does.
	{"early-only", slabqueue.Tuning{EarlyRelease: true, StarveAfter: -1}},
	// Early release plus the starvation rule, at several waits.
	{"starve-250ms", slabqueue.Tuning{EarlyRelease: true, StarveAfter: 250 * time.Millisecond}},
	{"starve-500ms", slabqueue.Tuning{EarlyRelease: true}},
	{"starve-1s", slabqueue.Tuning{EarlyRelease: true, StarveAfter: time.Second}},
}

// BenchmarkRealTime runs the scenarios above; see the comment on realPhase.
func BenchmarkRealTime(b *testing.B) {
	for _, sc := range realScenarios {
		for _, cfg := range realConfigs {
			b.Run(sc.name+"/"+cfg.name, func(b *testing.B) {
				defer slabqueue.SetTuningForTest(cfg.t)()
				for range b.N {
					runRealTime(b, sc, cfg.name)
				}
			})
		}
	}
}

// fifoOutput models an output that drains rate events/s (re-read continuously,
// so phases can change it, and 0 means stuck) and acknowledges each batch
// latency after it has been drained. Batches are taken from the queue as soon
// as they appear, like the otel output's per-batch goroutines, and drained in
// order.
func fifoOutput(q *slabqueue.Queue[benchEvent], rate *atomic.Int64, latency func() time.Duration, onAck func(int), wg *sync.WaitGroup) {
	work := make(chan queue.Batch[benchEvent], 1<<20)
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer close(work)
		for {
			batch, err := q.Get(1600)
			if err != nil {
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
			remaining := float64(n)
			last := time.Now()
			for remaining > 0 {
				time.Sleep(10 * time.Millisecond)
				now := time.Now()
				remaining -= float64(rate.Load()) * now.Sub(last).Seconds()
				last = now
			}
			lat := latency()
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(lat)
				batch.Done()
				onAck(n)
			}()
		}
	}()
}

type burstSample struct {
	at, took time.Duration
}

func runRealTime(b *testing.B, sc realScenario, cfgName string) {
	b.Helper()
	const (
		poolEvents  = 6400
		receivers   = 12
		burstEvents = 300
		burstEvery  = 10 * time.Second
		healthyLat  = 100 * time.Millisecond
	)
	pool := slabqueue.NewPool[benchEvent](slabqueue.Settings{Events: poolEvents}, nil)
	defer pool.Shutdown()
	queues := make([]*slabqueue.Queue[benchEvent], receivers)
	for i := range queues {
		queues[i] = pool.Connect()
		queues[i].SetTarget(poolEvents)
		if i > 1 && !(i == 2 && sc.second != nil) {
			queues[i].Producer(queue.ProducerConfig{}) // silent receivers
		}
	}
	logsQ, metricsQ := queues[0], queues[1]

	// SLABQUEUE_REALTIME_SCALE shrinks the phases for a quick check that the
	// harness works; the numbers are only meaningful at the default scale of 1.
	scale := 1.0
	if v, err := strconv.ParseFloat(os.Getenv("SLABQUEUE_REALTIME_SCALE"), 64); err == nil && v > 0 {
		scale = v
	}
	phases := append([]realPhase(nil), sc.phases...)
	var total time.Duration
	for i := range phases {
		phases[i].dur = time.Duration(float64(phases[i].dur) * scale)
		total += phases[i].dur
	}
	sc.phases = phases
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	var logsRate, metricsRate atomic.Int64
	var published, acked atomic.Int64
	var published2, acked2, rate2 atomic.Int64 // the second saturated receiver
	logsRate.Store(sc.phases[0].rate)
	metricsRate.Store(fastRate)
	logsLat := func() time.Duration { return healthyLat }
	if sc.latency != nil {
		logsLat = sc.latency
	}
	fifoOutput(logsQ, &logsRate, logsLat, func(n int) { acked.Add(int64(n)) }, &wg)
	if sc.second != nil {
		rate2.Store(sc.second.rates[0])
		fifoOutput(queues[2], &rate2, func() time.Duration { return healthyLat }, func(n int) { acked2.Add(int64(n)) }, &wg)
	}
	fifoOutput(metricsQ, &metricsRate, func() time.Duration { return healthyLat }, func(int) {}, &wg)

	// Logs: flat out, the hardest case for the pool.
	prodCtx, stopProducing := context.WithCancel(ctx)
	var prodWG sync.WaitGroup
	prodWG.Add(1)
	go func() {
		defer prodWG.Done()
		prod := logsQ.Producer(queue.ProducerConfig{}).(interface {
			PublishContext(context.Context, benchEvent) (queue.EntryID, error)
		})
		for prodCtx.Err() == nil {
			if _, err := prod.PublishContext(prodCtx, benchEvent{}); err == nil {
				published.Add(1)
			}
		}
	}()

	t0 := time.Now()
	// Phase changes.
	var snapshots []string
	var snapMu sync.Mutex
	wg.Add(1)
	go func() {
		defer wg.Done()
		var at time.Duration
		for i, p := range sc.phases {
			if i > 0 {
				logsRate.Store(p.rate)
				if sc.second != nil {
					rate2.Store(sc.second.rates[i])
				}
			}
			at += p.dur
			select {
			case <-time.After(time.Until(t0.Add(at)) - time.Second):
			case <-ctx.Done():
				return
			}
			// State just before the phase ends.
			rb, peak := slabqueue.ReclaimStats(pool)
			snapMu.Lock()
			snapshots = append(snapshots, fmt.Sprintf("live=%d reclaimed=%d overflow_peak=%d", slabqueue.QueueLive(logsQ), rb, peak))
			snapMu.Unlock()
			select {
			case <-time.After(time.Until(t0.Add(at))):
			case <-ctx.Done():
				return
			}
		}
	}()

	// Logs acknowledgements, sampled each second.
	ackedAt := make([]int64, 0, int(total/time.Second)+2)
	acked2At := make([]int64, 0, int(total/time.Second)+2)
	// Early-released slots outstanding, sampled with the acknowledgements.
	overflowAt := make([]int64, 0, int(total/time.Second)+2)
	// Events actually alive across queues (published, not yet acknowledged):
	// the real memory, which may exceed the pool size once slots are borrowed.
	liveAt := make([]int64, 0, int(total/time.Second)+2)
	var ackMu sync.Mutex
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				ackMu.Lock()
				ackedAt = append(ackedAt, acked.Load())
				acked2At = append(acked2At, acked2.Load())
				overflowAt = append(overflowAt, slabqueue.OverflowNow(pool))
				l := slabqueue.QueueLive(logsQ) + slabqueue.QueueLive(metricsQ)
				if sc.second != nil {
					l += slabqueue.QueueLive(queues[2])
				}
				liveAt = append(liveAt, l)
				ackMu.Unlock()
			case <-ctx.Done():
				return
			}
		}
	}()

	if sc.second != nil {
		prodWG.Add(1)
		go func() {
			defer prodWG.Done()
			prod := queues[2].Producer(queue.ProducerConfig{}).(interface {
				PublishContext(context.Context, benchEvent) (queue.EntryID, error)
			})
			for prodCtx.Err() == nil {
				if _, err := prod.PublishContext(prodCtx, benchEvent{}); err == nil {
					published2.Add(1)
				}
			}
		}()
	}

	// Metrics: a burst every burstEvery, timed from the first publish to the last.
	var bursts []burstSample
	metricsProd := metricsQ.Producer(queue.ProducerConfig{}).(interface {
		PublishContext(context.Context, benchEvent) (queue.EntryID, error)
	})
	for next := 5 * time.Second; next < total-5*time.Second; next += burstEvery {
		time.Sleep(time.Until(t0.Add(next)))
		bctx, bcancel := context.WithTimeout(ctx, 60*time.Second)
		start := time.Now()
		for range burstEvents {
			if _, err := metricsProd.PublishContext(bctx, benchEvent{}); err != nil {
				break
			}
		}
		bursts = append(bursts, burstSample{at: start.Sub(t0), took: time.Since(start)})
		bcancel()
	}
	time.Sleep(time.Until(t0.Add(total)))

	// Integrity: stop publishing; every event must be acknowledged now that the
	// output is healthy again.
	stopProducing()
	prodWG.Wait()
	deadline := time.Now().Add(6 * time.Minute)
	for acked.Load()+acked2.Load() != published.Load()+published2.Load() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	lost := published.Load() + published2.Load() - acked.Load() - acked2.Load()

	ackMu.Lock()
	series := append([]int64(nil), ackedAt...)
	series2 := append([]int64(nil), acked2At...)
	ackMu.Unlock()
	rateOf := func(series []int64, from, to int) float64 { // events/s acknowledged between seconds from and to
		if to > len(series) {
			to = len(series)
		}
		if from >= to || from < 1 {
			return 0
		}
		return float64(series[to-1]-series[from-1]) / float64(to-from)
	}
	rate := func(from, to int) float64 { return rateOf(series, from, to) }

	var start time.Duration
	for i, p := range sc.phases {
		end := start + p.dur
		var n, late, veryLate int
		var sum, max time.Duration
		for _, s := range bursts {
			if s.at < start || s.at >= end {
				continue
			}
			n++
			sum += s.took
			if s.took > max {
				max = s.took
			}
			if s.took > time.Second {
				late++
			}
			if s.took > 5*time.Second {
				veryLate++
			}
		}
		// Seconds until the logs output is acknowledging at 80% of the phase's
		// rate, averaged over 3s; -1 if it never gets there.
		t80 := -1
		if p.rate > 0 {
			for s := int(start / time.Second); s+3 <= int(end/time.Second); s++ {
				if rate(s+1, s+4) >= 0.8*float64(p.rate) {
					t80 = s - int(start/time.Second)
					break
				}
			}
		}
		mean := time.Duration(0)
		if n > 0 {
			mean = sum / time.Duration(n)
		}
		// Average early-released slots over the phase, and the share of seconds
		// with any outstanding: the extra memory held beyond the pool.
		var ovSum int64
		var ovN, ovNonZero int
		var liveSum, liveMax int64
		ackMu.Lock()
		for sec := int(start / time.Second); sec < int(end/time.Second) && sec < len(overflowAt); sec++ {
			liveSum += liveAt[sec]
			if liveAt[sec] > liveMax {
				liveMax = liveAt[sec]
			}
			ovSum += overflowAt[sec]
			ovN++
			if overflowAt[sec] > 0 {
				ovNonZero++
			}
		}
		ackMu.Unlock()
		ovAvg, ovPct := 0.0, 0.0
		if ovN > 0 {
			ovAvg = float64(ovSum) / float64(ovN)
			ovPct = 100 * float64(ovNonZero) / float64(ovN)
		}
		snapMu.Lock()
		snap := ""
		if i < len(snapshots) {
			snap = snapshots[i]
		}
		snapMu.Unlock()
		fmt.Printf("RESULT|%s|%s|%s|rate=%d|bursts=%d|mean_ms=%.0f|max_ms=%.0f|late_gt1s=%d|late_gt5s=%d|logs_evs=%.0f|t80_s=%d|lost=%d|overflow_avg=%.0f|overflow_nonzero_pct=%.0f|live_avg=%.0f|live_max=%d|logs2_evs=%.0f|%s\n",
			sc.name, cfgName, p.name, p.rate, n, float64(mean)/1e6, float64(max)/1e6, late, veryLate,
			rate(int(start/time.Second)+1, int(end/time.Second)+1), t80, lost, ovAvg, ovPct, float64(liveSum)/float64(ovN+boolInt(ovN == 0)), liveMax,
			rateOf(series2, int(start/time.Second)+1, int(end/time.Second)+1), snap)
		start = end
	}

	var tl []string
	for sec := 10; sec+10 <= int(total/time.Second); sec += 10 {
		tl = append(tl, fmt.Sprintf("%.0f", rate(sec+1, sec+11)))
	}
	fmt.Printf("TIMELINE|%s|%s|logs ev/s per 10s|%s\n", sc.name, cfgName, strings.Join(tl, ","))

	cancel()
	for _, q := range queues {
		_ = q.Close(true)
	}
	wg.Wait()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
