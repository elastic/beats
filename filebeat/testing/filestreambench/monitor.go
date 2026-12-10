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
	"encoding/csv"
	"fmt"
	"os"
	"slices"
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
	// openFilesInterval paces counting filebeat's descriptors. Probes run on
	// goroutines of their own, so that they never delay a memory sample.
	openFilesInterval = 5 * time.Second
)

// seriesRow is one row of samples.csv.
type seriesRow struct {
	Elapsed    time.Duration
	Mem        memSample
	RSS        int64
	CPUPercent float64
	Delivered  int64
	OpenFiles  int       // the latest count, -1 before the first
	Stats      beatStats // the latest from filebeat's /stats
}

// monitorResult is what a monitor measured.
type monitorResult struct {
	peak memSample // each field's own maximum
	// workingSetAtT is the working set peak when the last line arrived, and
	// anonAtStop anon memory before SIGTERM; zero when delivery did not complete.
	workingSetAtT, anonAtStop int64
	rssMax                    int64
	openFilesMax              int
	heapAllocMax              int64
	// allStartedAt is when filebeat had started a harvester for every file,
	// zero when not observed.
	allStartedAt time.Duration
	profiles     []ProfileInfo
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
	diag      diagnostics
	batchAt   int // minute of the last periodic batch; only the periodic goroutine uses it

	mu        sync.Mutex
	res       monitorResult
	last      memSample // the latest sample
	openFiles int
	stats     beatStats
	lastCPU   float64
	lastCPUAt time.Time
	n         int

	stop chan struct{}
	wg   sync.WaitGroup
}

func startMonitor(pid int, cg confined, start time.Time, diag diagnostics, delivered func() int64) *monitor {
	m := &monitor{
		start: start, pid: pid, cgroup: cg, delivered: delivered, diag: diag,
		openFiles: -1, stats: unknownStats, lastCPUAt: start, stop: make(chan struct{}),
	}
	if p, err := process.NewProcess(int32(pid)); err == nil { //nolint:gosec // pids fit in int32
		m.proc = p
	}
	m.sample()
	m.every(sampleInterval, m.sample)
	m.every(openFilesInterval, m.countOpenFiles)
	if diag.statsURL != "" && diag.statsEvery > 0 {
		m.every(diag.statsEvery, m.readStats)
	}
	if diag.profileEvery > 0 {
		m.every(diag.profileEvery, m.periodicProfiles)
	}
	return m
}

// periodicProfiles show where filebeat spends CPU and where it waits: a CPU
// profile cannot show time blocked on a lock or the disk.
func (m *monitor) periodicProfiles() {
	// A slow batch can start the next one late, at a minute already used.
	at := max(int(time.Since(m.start).Truncate(time.Minute).Minutes()), m.batchAt+1)
	m.batchAt = at
	// The heap goes first: the batch records memory as it was when it began.
	m.snapshot([]profileJob{
		{path: heapPath, file: fmt.Sprintf("heap-%03dm.pb.gz", at)},
		{path: "/debug/pprof/profile?seconds=20", file: fmt.Sprintf("cpu-%03dm.pb.gz", at)},
		{path: goroutinePath, file: fmt.Sprintf("goroutines-%03dm.txt", at)},
		{path: "/debug/pprof/mutex", file: fmt.Sprintf("mutex-%03dm.pb.gz", at)},
		{path: "/debug/pprof/block", file: fmt.Sprintf("block-%03dm.pb.gz", at)},
	})
}

// every calls f every d until the monitor stops.
func (m *monitor) every(d time.Duration, f func()) {
	m.wg.Go(func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-t.C:
				f()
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

// markDelivered keeps the peaks so far as the peaks of ingestion.
func (m *monitor) markDelivered() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.res.workingSetAtT = m.res.peak.WorkingSet
}

// markStopping reads the memory filebeat holds before it stops.
func (m *monitor) markStopping() {
	mem, ok, _ := m.cgroup.memory()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !ok {
		mem = m.last
	}
	m.res.anonAtStop = mem.Anon
}

// finish stops sampling, takes a last sample and returns what was measured.
func (m *monitor) finish() monitorResult {
	close(m.stop)
	m.wg.Wait()
	m.diag.profiler = nil // filebeat has exited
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

	m.profile(now, mem)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
	if err != nil && m.res.err == nil {
		m.res.err = err
	}
	if ok {
		m.last = mem
		p := &m.res.peak
		p.Anon, p.AnonKernel, p.WorkingSet = max(p.Anon, mem.Anon), max(p.AnonKernel, mem.AnonKernel), max(p.WorkingSet, mem.WorkingSet)
	}
	m.res.rssMax = max(m.res.rssMax, rss)
	if m.n%seriesEvery != 1 {
		return
	}
	row := seriesRow{Elapsed: now.Sub(m.start), Mem: mem, RSS: rss, OpenFiles: m.openFiles, Stats: m.stats}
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

func (m *monitor) countOpenFiles() {
	files, ok := openFiles(m.pid)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.openFiles = files
	m.res.openFilesMax = max(m.res.openFilesMax, files)
}

func (m *monitor) readStats() {
	stats, ok := readStats(m.diag.statsURL, m.diag.statsEvery)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stats = stats
	m.res.heapAllocMax = max(m.res.heapAllocMax, stats.HeapAlloc)
	// A closed harvester may have been restarted, which started counts again.
	if m.res.allStartedAt == 0 && stats.HarvestersStarted >= int64(m.diag.files) && stats.HarvestersClosed == 0 {
		m.res.allStartedAt = time.Since(m.start)
	}
}

// timeoutProfiles show whether a run that ran out of time was stuck or slow.
var timeoutProfiles = []profileJob{
	{path: goroutinePath, file: "goroutines-timeout.txt"},
	{path: heapPath, file: "heap-timeout.pb.gz"},
}

// endProfiles show what filebeat keeps once delivery is over; with a hold
// past close.on_state_change.inactive, for files it has closed. No forced GC:
// filebeat must stop as it would have without the profile.
var endProfiles = []profileJob{
	{path: heapPath, file: "heap-end.pb.gz"},
}

// snapshot saves jobs now, alongside any capture in progress.
func (m *monitor) snapshot(jobs []profileJob) {
	if m.diag.profiler == nil {
		return
	}
	m.mu.Lock()
	mem, heap := m.last, m.stats.HeapAlloc
	m.mu.Unlock()
	now := time.Now()
	for _, job := range jobs {
		if err := m.diag.profiler.capture(job); err != nil {
			m.diag.log.Warnw("Cannot save profile", "file", job.file, "error", err)
			continue
		}
		m.addProfile(job.file, now, mem, heap)
	}
}

// addProfile records a saved profile with the memory when it was taken.
func (m *monitor) addProfile(file string, at time.Time, mem memSample, heap int64) {
	info := ProfileInfo{
		File: file, ElapsedSeconds: at.Sub(m.start).Seconds(),
		WorkingSetBytes: mem.WorkingSet, AnonKernelBytes: mem.AnonKernel, HeapAllocBytes: heap,
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.res.profiles = slices.DeleteFunc(m.res.profiles, func(p ProfileInfo) bool { return p.File == file })
	m.res.profiles = append(m.res.profiles, info)
}

// profile starts a heap profile on a goroutine of its own when one is due.
func (m *monitor) profile(now time.Time, mem memSample) {
	m.mu.Lock()
	heap := m.stats.HeapAlloc
	m.mu.Unlock()
	job, ok := m.diag.profiler.due(now, mem.AnonKernel, heap)
	if !ok {
		return
	}
	m.wg.Go(func() {
		err := m.diag.profiler.capture(job)
		m.diag.profiler.done(job, err)
		if err != nil {
			m.diag.log.Warnw("Cannot save heap profile", "file", job.file, "error", err)
			return
		}
		m.addProfile(job.file, now, mem, heap)
	})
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
	num := func(v int64) string { return strconv.FormatInt(v, 10) }
	_ = w.Write([]string{
		"elapsed_s", "working_set_mib", "anon_mib", "anon_kernel_mib", "cgroup_current_mib", "rss_mib",
		"heap_alloc_mib", "heap_next_gc_mib", "cpu_percent", "lines_delivered", "open_files",
		"goroutines", "harvesters_running", "harvesters_started", "harvesters_closed", "events_active", "queue_filled_pct",
	})
	for _, r := range rows {
		_ = w.Write([]string{
			strconv.FormatFloat(r.Elapsed.Seconds(), 'f', 1, 64),
			mib(r.Mem.WorkingSet), mib(r.Mem.Anon), mib(r.Mem.AnonKernel), mib(r.Mem.Current), mib(r.RSS),
			mib(r.Stats.HeapAlloc), mib(r.Stats.HeapNextGC),
			strconv.FormatFloat(r.CPUPercent, 'f', 1, 64),
			num(r.Delivered),
			strconv.Itoa(r.OpenFiles),
			num(r.Stats.Goroutines), num(r.Stats.HarvestersRunning), num(r.Stats.HarvestersStarted), num(r.Stats.HarvestersClosed),
			num(r.Stats.EventsActive), strconv.FormatFloat(r.Stats.QueueFilledPct, 'f', 1, 64),
		})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return fmt.Errorf("write samples: %w", err)
	}
	return f.Close()
}
