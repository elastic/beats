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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func TestReadStats(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("testdata", "stats.json"))
	require.NoError(t, err, "read a /stats sample from filebeat")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()

	got, ok := readStats(srv.URL, time.Second)
	require.True(t, ok, "a /stats response must parse")
	assert.Equal(t, beatStats{
		HeapAlloc: 2009769952, HeapNextGC: 3665958698, Goroutines: 60794, HarvestersRunning: 61250,
		HarvestersStarted: 61250, HarvestersClosed: 0, EventsActive: 65279, QueueFilledPct: 100,
	}, got, "fields from the sample")

	srv.Close()
	got, ok = readStats(srv.URL, time.Second)
	assert.False(t, ok, "filebeat not listening")
	assert.Equal(t, unknownStats, got, "unknown values are -1")
}

func TestStatsInterval(t *testing.T) {
	assert.Equal(t, 5*time.Second, statsInterval(1000), "small corpora")
	assert.Equal(t, 5*time.Second, statsInterval(100_000), "100k files")
	assert.Equal(t, 50*time.Second, statsInterval(1_000_000), "slower as listing descriptors gets dearer")
}

func TestProfilerDue(t *testing.T) {
	const gib = 1 << 30
	now := time.Now()
	take := func(p *profiler, anonKernel, heap int64) string {
		job, ok := p.due(now, anonKernel, heap)
		if !ok {
			return ""
		}
		p.done(job, nil)
		return job.file
	}
	p := newProfiler("http://unused", t.TempDir(), gib)
	assert.Equal(t, peakFile, take(p, 0, 10), "the first heap reading is the largest so far")
	assert.Empty(t, take(p, 0, 100), "a larger heap within 10s of the last peak profile waits")
	p.peakTaken = now.Add(-time.Minute)
	assert.Empty(t, take(p, 0, 10), "a heap that did not grow 10% needs no new peak profile")
	assert.Equal(t, peakFile, take(p, 0, 100), "a heap 10x larger after 10s")
	p.peakTaken = now.Add(-time.Minute)
	assert.Empty(t, take(p, 0, -1), "an unknown heap triggers nothing")

	assert.Equal(t, "heap-50pct.pb.gz", take(p, gib/2, -1), "half the cap")
	assert.Empty(t, take(p, gib/2, -1), "each fraction once")
	assert.Equal(t, "heap-95pct.pb.gz", take(p, gib, -1), "a jump past 80% and 95% takes one profile, named for the highest")
	assert.Empty(t, take(p, gib, -1), "no fractions left")

	uncapped := newProfiler("http://unused", t.TempDir(), 0)
	assert.Equal(t, peakFile, take(uncapped, 100*gib, 1), "uncapped runs take only peak profiles")

	var none *profiler
	_, ok := none.due(now, gib, gib)
	assert.False(t, ok, "a nil profiler takes nothing")
}

func TestProfilerRetries(t *testing.T) {
	const gib = 1 << 30
	p := newProfiler("http://unused", t.TempDir(), gib)
	now := time.Now()
	job, ok := p.due(now, gib, -1)
	require.True(t, ok, "95% of the cap")
	_, ok = p.due(now, gib, -1)
	assert.False(t, ok, "one capture at a time")
	p.done(job, assert.AnError)
	_, ok = p.due(now, gib, -1)
	assert.False(t, ok, "a failed capture pauses before the retry")
	job, ok = p.due(now.Add(time.Minute), gib, -1)
	require.True(t, ok, "a failed capture is retried")
	assert.Equal(t, "heap-95pct.pb.gz", job.file, "the same profile again")
}

func TestProfilerCapture(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/debug/pprof/heap", r.URL.Path, "the heap profile endpoint")
		_, _ = w.Write([]byte("profile"))
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "profiles")
	p := newProfiler(srv.URL, dir, 0)
	job := profileJob{path: heapPath, file: peakFile, fraction: -1}
	require.NoError(t, p.capture(job), "capture")
	require.NoError(t, p.capture(job), "a second capture replaces the first")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err, "list profiles")
	require.Len(t, entries, 1, "one file per profile name, no temporary files left")
	data, err := os.ReadFile(filepath.Join(dir, peakFile))
	require.NoError(t, err, "read profile")
	assert.Equal(t, "profile", string(data), "the profile is saved as served")

	srv.Close()
	assert.Error(t, p.capture(profileJob{path: heapPath, file: "heap-80pct.pb.gz"}), "filebeat not listening")
}

func TestMonitorSnapshot(t *testing.T) {
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.URL.RequestURI())
		_, _ = w.Write([]byte("profile"))
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "profiles")
	m := &monitor{start: time.Now(), last: memSample{WorkingSet: 42}, stats: unknownStats,
		diag: diagnostics{profiler: newProfiler(srv.URL, dir, 0), log: logptest.NewTestingLogger(t, "")}}
	m.snapshot(timeoutProfiles)

	for i, job := range timeoutProfiles {
		assert.FileExists(t, filepath.Join(dir, job.file), "snapshot file")
		if assert.Greater(t, len(requested), i, "one request per snapshot file") {
			assert.Equal(t, job.path, requested[i], "%s is read from its endpoint", job.file)
		}
	}
	require.Len(t, m.res.profiles, len(timeoutProfiles), "results.json lists every snapshot file")
	assert.Equal(t, int64(42), m.res.profiles[0].WorkingSetBytes, "with the memory of the latest sample")
}

func TestMonitorPeriodicProfiles(t *testing.T) {
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.URL.RequestURI())
		_, _ = w.Write([]byte("profile"))
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "profiles")
	m := &monitor{start: time.Now().Add(-10 * time.Minute), stats: unknownStats,
		diag: diagnostics{profiler: newProfiler(srv.URL, dir, 0), log: logptest.NewTestingLogger(t, "")}}
	m.periodicProfiles()

	assert.Equal(t, []string{
		heapPath, "/debug/pprof/profile?seconds=20", goroutinePath, "/debug/pprof/mutex", "/debug/pprof/block",
	}, requested, "endpoints read")
	for _, f := range []string{"cpu-010m.pb.gz", "goroutines-010m.txt", "mutex-010m.pb.gz", "block-010m.pb.gz", "heap-010m.pb.gz"} {
		assert.FileExists(t, filepath.Join(dir, f), "named by the minute they were taken")
	}
	assert.Len(t, m.res.profiles, 5, "results.json lists every file")

	m.periodicProfiles()
	assert.FileExists(t, filepath.Join(dir, "heap-011m.pb.gz"), "a batch that starts in a used minute takes the next one")
}
