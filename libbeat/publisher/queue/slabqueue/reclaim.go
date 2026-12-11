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
	"sync/atomic"
	"time"
)

var clockStart = time.Now()

// monoNow is a monotonic timestamp in nanoseconds.
func monoNow() int64 { return int64(time.Since(clockStart)) }

// refreshSnapshotLocked rebuilds the lock-free queue snapshot. p.mu must be held.
func (p *Pool[T]) refreshSnapshotLocked() {
	qs := make([]*Queue[T], 0, len(p.queues))
	for q := range p.queues {
		qs = append(qs, q)
	}
	p.snapshot.Store(&qs)
}

// Early release of the pool slots held by stalled in-flight batches.
//
// A batch handed to the output keeps its slots until the output acknowledges
// it, but by then the pipeline has copied the events out and called
// FreeEntries, so the slots hold no data: they are only a claim on the pool's
// budget. When the output stalls, those claims pin the pool and block every
// other queue, although the events themselves are safe in the output's memory.
//
// When a producer has been waiting for a slot, batches that have been in flight
// much longer than their queue normally takes are handed back to the pool. The
// per-queue live count stays charged until the batch really completes, so the
// stalled queue still cannot publish more, and a pool-wide cap on early-released
// slots keeps the memory held outside the pool at most one pool's worth.

// reclaimModeT selects when a batch counts as stalled.
type reclaimModeT int

const (
	reclaimOff     reclaimModeT = iota // never release early
	reclaimFixed                       // older than reclaimFixedAge
	reclaimLearned                     // older than reclaimK x the queue's learned latency
)

// reclaimConfig holds the early-release settings. Each pool takes a copy when
// it is created, so settings never change under a running pool.
type reclaimConfig struct {
	mode reclaimModeT
	// fixedAge is the threshold in reclaimFixed mode.
	fixedAge time.Duration
	// k scales the learned retransmission-style timeout in reclaimLearned mode.
	k float64
	// minAge is the floor of the learned threshold; unknownAge applies until a
	// queue has completed enough batches to have an estimate, so a queue whose
	// output is down from the start is reclaimed after this long.
	minAge     time.Duration
	unknownAge time.Duration
	// starveAfter bounds how long a producer waits for a slot while other queues
	// hold slots in batches already handed to their outputs: once a producer has
	// waited this long, batches older than this are released whatever their
	// queue's learned latency says. It makes the wait independent of why the
	// output is slow (stalled, slow, or just slow to acknowledge). 0 disables it.
	starveAfter time.Duration
	// tick is how often, while producers wait for slots, the pool checks for
	// stalled batches.
	tick time.Duration
}

// reclaimDefaults is what new pools use. The learned threshold is the default:
// it follows each queue's own latency, so a healthy output that is merely slow
// is not mistaken for a stalled one. It is a variable only so tests and
// benchmarks can compare settings; change it before creating a pool.
var reclaimDefaults = reclaimConfig{
	mode:        reclaimLearned,
	fixedAge:    2 * time.Second,
	k:           2.0,
	minAge:      50 * time.Millisecond,
	unknownAge:  5 * time.Second,
	starveAfter: 500 * time.Millisecond,
	tick:        25 * time.Millisecond,
}

const (
	batchActive     int32 = iota // slots held by the batch
	batchCompleting              // claimed by Done or Release
	batchReleased                // slots handed back early
)

// latencyEstimator tracks a queue's smoothed batch latency and its variation,
// like TCP's round-trip estimator, from the time between Get and Done. It is
// updated without locks; occasional lost updates only blur the estimate.
type latencyEstimator struct {
	srtt   atomic.Int64
	rttvar atomic.Int64
	n      atomic.Int64
}

const minLatencySamples = 3

func (e *latencyEstimator) observe(age int64) {
	if age < 0 {
		return
	}
	if e.n.Add(1) == 1 {
		e.srtt.Store(age)
		e.rttvar.Store(age / 2)
		return
	}
	srtt := e.srtt.Load()
	diff := age - srtt
	e.srtt.Store(srtt + diff/8)
	if diff < 0 {
		diff = -diff
	}
	v := e.rttvar.Load()
	e.rttvar.Store(v + (diff-v)/4)
}

// timeout returns srtt+4*rttvar, and false until there are enough samples.
func (e *latencyEstimator) timeout() (int64, bool) {
	if e.n.Load() < minLatencySamples {
		return 0, false
	}
	return e.srtt.Load() + 4*e.rttvar.Load(), true
}

// staleAfter returns how old a batch of q must be before it is considered
// stalled.
func (q *Queue[T]) staleAfter() int64 {
	cfg := &q.pool.reclaimCfg
	switch cfg.mode {
	case reclaimFixed:
		return int64(cfg.fixedAge)
	case reclaimLearned:
		if rto, ok := q.lat.timeout(); ok {
			return max(int64(float64(rto)*cfg.k), int64(cfg.minAge))
		}
		return int64(cfg.unknownAge)
	}
	return 1<<62 - 1
}

// outputStuck reports whether q's output has made no acknowledgement for longer
// than a batch of q normally takes, so its released slots will not come back
// soon.
func (q *Queue[T]) outputStuck() bool {
	return monoNow()-q.lastAck.Load() > q.staleAfter()
}

// armReclaim schedules a check for stalled batches unless one is already
// scheduled. A producer calls it before it waits for a slot. The check re-arms
// itself while anyone is still waiting, so when the pool never fills nothing
// runs, and when many producers wait there is still one timer, not one each.
func (p *Pool[T]) armReclaim() {
	if p.reclaimCfg.mode == reclaimOff || !p.reclaimArmed.CompareAndSwap(false, true) {
		return
	}
	time.AfterFunc(p.reclaimCfg.tick, func() {
		p.reclaimArmed.Store(false)
		if p.isClosed() {
			return
		}
		p.reclaimStale()
		if p.free.waiters.Load() > 0 {
			p.armReclaim()
		}
	})
}

// reclaimStale hands back the slots of stalled batches on every queue. One pass
// runs at a time.
func (p *Pool[T]) reclaimStale() {
	if !p.reclaiming.CompareAndSwap(false, true) {
		return
	}
	defer p.reclaiming.Store(false)
	qs := p.snapshot.Load()
	if qs == nil {
		return
	}
	limit := p.target.Load()
	now := monoNow()
	// Track how long the pool has had waiting producers. The stamp is set when a
	// producer starts waiting; this also repairs it if a race cleared it.
	if p.free.waiters.Load() == 0 {
		p.waitSince.Store(0)
		return
	}
	p.waitSince.CompareAndSwap(0, now)
	for _, q := range *qs {
		if p.overflow.Load() >= limit {
			return
		}
		q.reclaimStale(now, limit)
	}
}

// reclaimStale releases the slots of q's batches older than its threshold,
// oldest first, while the pool-wide overflow stays within limit.
func (q *Queue[T]) reclaimStale(now, limit int64) {
	pool := q.pool
	threshold := q.staleAfter()
	// A producer that has been starved for a while may take slots from batches
	// that are merely old, not stalled.
	if sa := int64(pool.reclaimCfg.starveAfter); sa > 0 {
		if ws := pool.waitSince.Load(); ws != 0 && now-ws >= sa && sa < threshold {
			threshold = sa
		}
	}
	var released [][]int

	q.mu.Lock()
	for b := q.pendingHead; b != nil; b = b.next {
		if now-b.getAt <= threshold {
			break // later batches are younger
		}
		n := int64(len(b.indices))
		if b.done || !b.freed.Load() || pool.overflow.Load()+n > limit {
			continue
		}
		// Claim the batch so a concurrent Done or Release leaves the slots alone.
		if !b.state.CompareAndSwap(batchActive, batchReleased) {
			continue
		}
		// Capture the acknowledgement counts Done would take from the slots, then
		// clear them: once handed back, other queues may reuse them at once.
		var zero T
		d := pool.dir.Load()
		b.ackProducers = b.ackProducers[:0]
		b.ackCounts = b.ackCounts[:0]
		for _, i := range b.indices {
			s := d.slot(i)
			if s.producer != nil {
				found := false
				for j, pr := range b.ackProducers {
					if pr == s.producer {
						b.ackCounts[j]++
						found = true
						break
					}
				}
				if !found {
					b.ackProducers = append(b.ackProducers, s.producer)
					b.ackCounts = append(b.ackCounts, 1)
				}
			}
			s.event = zero
			s.producer = nil
			s.next = -1
		}
		q.releasedLive.Add(n)
		pool.observer.Overflow(int(n))
		pool.observer.EarlyReleasedBatch()
		if o := pool.overflow.Add(n); o > pool.overflowPeak.Load() {
			pool.overflowPeak.Store(o)
		}
		pool.reclaimed.Add(1)
		released = append(released, append([]int(nil), b.indices...))
	}
	q.mu.Unlock()

	for _, idx := range released {
		pool.releaseSlots(idx)
	}
}
