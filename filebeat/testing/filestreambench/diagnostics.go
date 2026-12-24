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

package filestreambench

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/elastic/beats/v7/pkg/logp"
)

// diagnostics is what the monitor reads from filebeat besides its cgroup.
type diagnostics struct {
	statsURL   string        // filebeat's /stats; empty to skip
	statsEvery time.Duration // 0 to skip
	files      int           // harvesters to expect, one per file
	profiler   *profiler     // nil to take no profiles
	// profileEvery is the interval of periodic profiles; 0 for none.
	profileEvery time.Duration
	log          *logp.Logger
}

// statsInterval paces reading /stats: each read makes filebeat list its open
// descriptors for beat.handles, which costs about 30 ms per 100k files.
func statsInterval(files int) time.Duration {
	return 5 * time.Second * time.Duration(max(1, files/100_000))
}

// beatStats is the part of filebeat's /stats the harness records. -1 is unknown.
type beatStats struct {
	HeapAlloc         int64
	HeapNextGC        int64
	Goroutines        int64
	HarvestersRunning int64
	HarvestersStarted int64
	HarvestersClosed  int64
	EventsActive      int64 // read by harvesters and not yet acknowledged by the output
	QueueFilledPct    float64
}

var unknownStats = beatStats{-1, -1, -1, -1, -1, -1, -1, -1}

// readStats reads filebeat's /stats. It fails until filebeat's HTTP endpoint is up.
func readStats(url string, timeout time.Duration) (beatStats, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return unknownStats, false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return unknownStats, false
	}
	defer resp.Body.Close()
	var s struct {
		Beat struct {
			Memstats struct {
				Alloc  int64 `json:"memory_alloc"`
				NextGC int64 `json:"gc_next"`
			} `json:"memstats"`
			Runtime struct {
				Goroutines int64 `json:"goroutines"`
			} `json:"runtime"`
		} `json:"beat"`
		Filebeat struct {
			Harvester struct {
				Running int64 `json:"running"`
				Started int64 `json:"started"`
				Closed  int64 `json:"closed"`
			} `json:"harvester"`
		} `json:"filebeat"`
		Libbeat struct {
			Pipeline struct {
				Events struct {
					Active int64 `json:"active"`
				} `json:"events"`
				Queue struct {
					Filled struct {
						Pct float64 `json:"pct"`
					} `json:"filled"`
				} `json:"queue"`
			} `json:"pipeline"`
		} `json:"libbeat"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&s) != nil {
		return unknownStats, false
	}
	return beatStats{
		HeapAlloc:         s.Beat.Memstats.Alloc,
		HeapNextGC:        s.Beat.Memstats.NextGC,
		Goroutines:        s.Beat.Runtime.Goroutines,
		HarvestersRunning: s.Filebeat.Harvester.Running,
		HarvestersStarted: s.Filebeat.Harvester.Started,
		HarvestersClosed:  s.Filebeat.Harvester.Closed,
		EventsActive:      s.Libbeat.Pipeline.Events.Active,
		QueueFilledPct:    s.Libbeat.Pipeline.Queue.Filled.Pct * 100,
	}, true
}

// profiler saves filebeat's heap profiles: one each time anonymous and
// unreclaimable kernel memory, what an OOM kill is decided on, first crosses
// a fraction of the cap, so that a kill leaves the last view before it; and
// one at the largest Go heap of the run. One capture runs at a time.
type profiler struct {
	url       string // filebeat's HTTP endpoint
	dir       string
	memoryMax int64 // 0 when uncapped

	mu        sync.Mutex
	busy      bool
	retryAt   time.Time // after a failed capture
	next      int       // index of the next fraction to capture
	peakHeap  int64
	peakTaken time.Time
}

// capFractions are the fractions of the memory cap that trigger a profile.
var capFractions = []float64{0.5, 0.8, 0.95}

const (
	// peakGrowth is how much the heap must grow past the last peak profile
	// for a new one; peakEvery is the shortest time between them.
	peakGrowth = 1.1
	peakEvery  = 10 * time.Second
	peakFile   = "heap-peak.pb.gz"
	retryAfter = 5 * time.Second

	heapPath      = "/debug/pprof/heap"
	goroutinePath = "/debug/pprof/goroutine?debug=1" // identical stacks grouped, as text: small even with one per file
)

// profileJob is one capture: its file, and what it marks as taken on success.
type profileJob struct {
	path     string // under filebeat's HTTP endpoint
	file     string
	fraction int   // index past the highest crossed fraction; -1 for a peak profile
	heap     int64 // the heap a peak profile was taken at
}

func newProfiler(baseURL, dir string, memoryMax int64) *profiler {
	return &profiler{url: baseURL, dir: dir, memoryMax: memoryMax}
}

// due returns the profile to take now, if any, and reserves the profiler
// until done is called.
func (p *profiler) due(now time.Time, anonKernel, heap int64) (profileJob, bool) {
	if p == nil {
		return profileJob{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy || now.Before(p.retryAt) {
		return profileJob{}, false
	}
	crossed := p.next
	for p.memoryMax > 0 && crossed < len(capFractions) && float64(anonKernel) >= capFractions[crossed]*float64(p.memoryMax) {
		crossed++
	}
	var job profileJob
	switch {
	case crossed > p.next:
		// Fractions crossed between two samples share one profile, named for the highest.
		job = profileJob{path: heapPath, file: fmt.Sprintf("heap-%.0fpct.pb.gz", capFractions[crossed-1]*100), fraction: crossed}
	case heap >= 0 && float64(heap) > peakGrowth*float64(p.peakHeap) && now.Sub(p.peakTaken) >= peakEvery:
		job = profileJob{path: heapPath, file: peakFile, fraction: -1, heap: heap}
	default:
		return profileJob{}, false
	}
	p.busy = true
	return job, true
}

// done releases the profiler. A failed job is retried after a pause.
func (p *profiler) done(job profileJob, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy = false
	switch {
	case err != nil:
		p.retryAt = time.Now().Add(retryAfter)
	case job.fraction >= 0:
		p.next = job.fraction
	default:
		p.peakHeap, p.peakTaken = job.heap, time.Now()
	}
}

// capture saves job.path as job.file, replacing an older one.
func (p *profiler) capture(job profileJob) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url+job.path, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("get %s: %w", job.path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("get %s: %s", job.path, resp.Status)
	}
	if err := os.MkdirAll(p.dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(p.dir, job.file+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return fmt.Errorf("save %s: %w", job.file, err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(p.dir, job.file))
}
