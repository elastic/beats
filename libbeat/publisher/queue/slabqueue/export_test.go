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

import "time"

// Reclaim modes for SetReclaimForTest.
const (
	ReclaimOff     = int(reclaimOff)
	ReclaimFixed   = int(reclaimFixed)
	ReclaimLearned = int(reclaimLearned)
)

// SetReclaimForTest selects the early-release mode for pools created afterwards:
// fixedAge is the threshold in ReclaimFixed mode, and unknownAge the threshold
// for a queue that has not learned its latency yet (0 keeps the default). It
// returns a function restoring the previous settings.
func SetReclaimForTest(mode int, fixedAge, unknownAge time.Duration) (restore func()) {
	prev := reclaimDefaults
	reclaimDefaults.mode = reclaimModeT(mode)
	reclaimDefaults.fixedAge = fixedAge
	if unknownAge > 0 {
		reclaimDefaults.unknownAge = unknownAge
	}
	return func() { reclaimDefaults = prev }
}

// ReclaimStats reports how many batches the pool released early, and the peak
// number of early-released slots outstanding at once.
func ReclaimStats[T any](p *Pool[T]) (batches, peakSlots int64) {
	return p.reclaimed.Load(), p.overflowPeak.Load()
}

// OverflowNow reports the early-released slots currently outstanding.
func OverflowNow[T any](p *Pool[T]) int64 { return p.overflow.Load() }

// builtinReclaim is what production pools use, captured before any test changes it.
var builtinReclaim = reclaimDefaults

// Tuning selects which mechanisms are on and overrides their constants for
// pools created afterwards. A zero constant keeps the built-in value.
type Tuning struct {
	EarlyRelease bool
	ReclaimK     float64       // early release: stale after K x (srtt + 4 rttvar)
	UnknownAge   time.Duration // early release: stale age before latency is learned
	// StarveAfter is how long a producer may wait for a slot before old
	// batches are released to it: 0 keeps the built-in value, negative disables.
	StarveAfter time.Duration
}

// SetTuningForTest applies t and returns a function restoring the previous
// settings.
func SetTuningForTest(t Tuning) (restore func()) {
	prev := reclaimDefaults
	reclaimDefaults = builtinReclaim
	if !t.EarlyRelease {
		reclaimDefaults.mode = reclaimOff
	}
	if t.ReclaimK > 0 {
		reclaimDefaults.k = t.ReclaimK
	}
	if t.UnknownAge > 0 {
		reclaimDefaults.unknownAge = t.UnknownAge
	}
	switch {
	case t.StarveAfter < 0:
		reclaimDefaults.starveAfter = 0
	case t.StarveAfter > 0:
		reclaimDefaults.starveAfter = t.StarveAfter
	}
	return func() { reclaimDefaults = prev }
}

// QueueLive reports the events published to q and not yet released.
func QueueLive[T any](q *Queue[T]) int64 { return q.live.Load() }
