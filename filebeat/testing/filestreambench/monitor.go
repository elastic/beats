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
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// sampleInterval bounds how short a memory spike the sampled peaks can miss:
// harvester bursts raise and release anon memory within seconds.
const sampleInterval = 250 * time.Millisecond

const (
	seriesEvery = 4 // samples per row of samples.csv
	// probeInterval paces the probes that can take long, on their own
	// goroutine so that they never delay a memory sample: counting a
	// million open files, and filebeat's /stats under load.
	probeInterval  = time.Second
	openFilesEvery = 5 // probes per count of open files
)

// seriesRow is one row of samples.csv.
type seriesRow struct {
	Elapsed    time.Duration
	Mem        memSample
	RSS        int64
	CPUPercent float64
	Delivered  int64
	OpenFiles  int   // the latest count, -1 before the first
	HeapAlloc  int64 // the latest Go heap in use, -1 before the first
	HeapNextGC int64 // the latest heap size that triggers the next GC
}

// monitorResult is what a monitor measured.
type monitorResult struct {
	peak         memSample // each field's own maximum
	rssMax       int64
	openFilesMax int
	heapAllocMax int64
	series       []seriesRow
	err          error // the first failure to read the cgroup
}

// monitor samples filebeat's memory, CPU and progress until finish.
type monitor struct {
	start     time.Time
	pid       int
	proc      *process.Process // nil when gopsutil cannot follow the process
	cgroup    confined
	delivered func() int64
	statsURL  string // filebeat's /stats; empty to skip

	mu         sync.Mutex
	res        monitorResult
	openFiles  int
	heapAlloc  int64
	heapNextGC int64
	lastCPU    float64
	lastCPUAt  time.Time
	n          int

	stop chan struct{}
	wg   sync.WaitGroup
}

func startMonitor(pid int, cg confined, start time.Time, statsURL string, delivered func() int64) *monitor {
	m := &monitor{
		start: start, pid: pid, cgroup: cg, delivered: delivered, statsURL: statsURL,
		openFiles: -1, heapAlloc: -1, heapNextGC: -1, lastCPUAt: start, stop: make(chan struct{}),
	}
	if p, err := process.NewProcess(int32(pid)); err == nil { //nolint:gosec // pids fit in int32
		m.proc = p
	}
	m.sample()
	m.every(sampleInterval, func(int) { m.sample() })
	m.every(probeInterval, m.probe)
	return m
}

// every calls f with a tick count until the monitor stops.
func (m *monitor) every(d time.Duration, f func(n int)) {
	m.wg.Go(func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for n := 0; ; n++ {
			select {
			case <-m.stop:
				return
			case <-t.C:
				f(n)
			}
		}
	})
}

// cpuSeconds is filebeat's user plus system CPU time so far, 0 when unknown.
func (m *monitor) cpuSeconds() float64 {
	if m.proc == nil {
		return 0
	}
	t, err := m.proc.Times()
	if err != nil {
		return 0
	}
	return t.User + t.System
}

// finish stops sampling, takes a last sample and returns what was measured.
func (m *monitor) finish() monitorResult {
	close(m.stop)
	m.wg.Wait()
	m.sample()
	return m.res
}

func (m *monitor) sample() {
	now := time.Now()
	mem, ok, err := m.cgroup.memory()
	var rss int64
	if m.proc != nil {
		if mi, err := m.proc.MemoryInfo(); err == nil {
			rss = int64(mi.RSS) //nolint:gosec // RSS fits in int64
		}
	}
	cpu := m.cpuSeconds()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
	if err != nil && m.res.err == nil {
		m.res.err = err
	}
	if ok {
		p := &m.res.peak
		p.Anon, p.AnonKernel, p.WorkingSet = max(p.Anon, mem.Anon), max(p.AnonKernel, mem.AnonKernel), max(p.WorkingSet, mem.WorkingSet)
	}
	m.res.rssMax = max(m.res.rssMax, rss)
	if m.n%seriesEvery != 1 {
		return
	}
	row := seriesRow{Elapsed: now.Sub(m.start), Mem: mem, RSS: rss, OpenFiles: m.openFiles, HeapAlloc: m.heapAlloc, HeapNextGC: m.heapNextGC}
	if !ok {
		row.Mem = memSample{Current: -1, Anon: -1, AnonKernel: -1, WorkingSet: -1}
	}
	if cpu > 0 {
		if dt := now.Sub(m.lastCPUAt).Seconds(); dt > 0 {
			row.CPUPercent = max(cpu-m.lastCPU, 0) / dt * 100
		}
		m.lastCPU, m.lastCPUAt = cpu, now
	}
	if m.delivered != nil {
		row.Delivered = m.delivered()
	}
	m.res.series = append(m.res.series, row)
}

func (m *monitor) probe(n int) {
	files, counted := -1, false
	if n%openFilesEvery == 0 {
		files, counted = openFiles(m.pid)
	}
	alloc, next, ok := readHeap(m.statsURL)

	m.mu.Lock()
	defer m.mu.Unlock()
	if counted {
		m.openFiles = files
		m.res.openFilesMax = max(m.res.openFilesMax, files)
	}
	if ok {
		m.heapAlloc, m.heapNextGC = alloc, next
		m.res.heapAllocMax = max(m.res.heapAllocMax, alloc)
	}
}

// readHeap reads the Go heap in use and the next GC target from filebeat's
// /stats. It fails until filebeat's HTTP endpoint is up.
func readHeap(url string) (alloc, nextGC int64, ok bool) {
	if url == "" {
		return 0, 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeInterval)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, 0, false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, 0, false
	}
	defer resp.Body.Close()
	var stats struct {
		Beat struct {
			Memstats struct {
				Alloc  int64 `json:"memory_alloc"`
				NextGC int64 `json:"gc_next"`
			} `json:"memstats"`
		} `json:"beat"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&stats) != nil {
		return 0, 0, false
	}
	return stats.Beat.Memstats.Alloc, stats.Beat.Memstats.NextGC, true
}

// writeSeriesCSV writes the sampled series for plotting. Memory is in MiB;
// -1 means not measured yet.
func writeSeriesCSV(path string, rows []seriesRow) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create samples: %w", err)
	}
	defer f.Close()
	w := csv.NewWriter(f)
	mib := func(b int64) string {
		if b < 0 {
			return "-1"
		}
		return strconv.FormatFloat(float64(b)/(1<<20), 'f', 1, 64)
	}
	_ = w.Write([]string{
		"elapsed_s", "working_set_mib", "anon_mib", "anon_kernel_mib", "cgroup_current_mib", "rss_mib",
		"heap_alloc_mib", "heap_next_gc_mib", "cpu_percent", "lines_delivered", "open_files",
	})
	for _, r := range rows {
		_ = w.Write([]string{
			strconv.FormatFloat(r.Elapsed.Seconds(), 'f', 1, 64),
			mib(r.Mem.WorkingSet), mib(r.Mem.Anon), mib(r.Mem.AnonKernel), mib(r.Mem.Current), mib(r.RSS),
			mib(r.HeapAlloc), mib(r.HeapNextGC),
			strconv.FormatFloat(r.CPUPercent, 'f', 1, 64),
			strconv.FormatInt(r.Delivered, 10),
			strconv.Itoa(r.OpenFiles),
		})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return fmt.Errorf("write samples: %w", err)
	}
	return f.Close()
}
