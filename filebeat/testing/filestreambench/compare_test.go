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
	"bytes"
	"cmp"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata")

func assertGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *updateGolden {
		require.NoError(t, os.WriteFile(path, got, 0o644), "update golden file")
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "read golden file; run with -update to create it")
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")) // a Windows checkout may convert line endings
	assert.Equal(t, string(want), string(got), "output differs from %s; run with -update if intended", path)
}

func compareFixture() (base, head []*Result) {
	result := func(files int, memoryMax int64, rep int, reason Reason, delivery float64, ws, anon int64) *Result {
		var wsAtT, anonAtStop int64 // the working set grows after T, in the hold, and shrinks as files close
		if delivery > 0 {
			wsAtT, anonAtStop = ws*4/5, anon/2
		}
		r := &Result{
			Config: RunConfig{
				Files: files, CPUs: 4, GOMEMLIMIT: GOMEMLIMITOff, MemoryMax: memoryMax,
				TimeLimit: Duration(5 * time.Minute), Goal: memoryMax < 2<<30, Repetition: rep,
			},
			Reason:          reason,
			DeliverySeconds: delivery,
			RunSeconds:      cmp.Or(delivery, 45) + 20,
			ShutdownSeconds: 1.5,
			Delivery:        DeliveryReport{Expected: int64(files) * 15, Unique: int64(files) * 15 * 2 / 5},
			Storage:         Storage{CorpusReadP50Seconds: 0.00031},
			Memory:          MemoryResult{PeakWorkingSetBytes: ws, PeakAnonBytes: anon, CgroupPeakBytes: ws + 100<<20},
			CPU:             CPUResult{AvgPercent: 120, AfterDeliveryPercent: 15},
			Host:            HostInfo{MachineType: "n2-standard-8", CPUModel: "Intel(R) Xeon(R) CPU @ 2.80GHz", CPUs: 8, Image: "ubuntu-2204"},
		}
		r.Memory.PeakWorkingSetAtTBytes, r.Memory.AnonAtStopBytes = wsAtT, anonAtStop
		return r
	}
	base = []*Result{
		result(100_000, 1<<30, 1, ReasonOOMKilled, 0, 1<<30, 1000<<20),
		result(100_000, 8<<30, 1, ReasonPass, 52.6, 2<<30, 1900<<20),
		result(100_000, 8<<30, 2, ReasonPass, 55.0, 2200<<20, 2000<<20),
		result(100_000, 8<<30, 3, ReasonPass, 50.0, 2100<<20, 1950<<20),
		result(10_000, 8<<30, 1, ReasonPass, 12.0, 600<<20, 580<<20),
	}
	head = []*Result{
		result(100_000, 1<<30, 1, ReasonPass, 240, 900<<20, 800<<20),
		result(100_000, 8<<30, 1, ReasonPass, 40.1, 1<<30, 900<<20),
		result(100_000, 8<<30, 2, ReasonTimeout, 0, 1<<30, 950<<20),
		result(100_000, 8<<30, 3, ReasonPass, 41.0, 1100<<20, 910<<20),
	}
	head[2].ShutdownKilled = true
	head = append(head, result(10_000, 8<<30, 1, ReasonPass, 12.5, 610<<20, 590<<20))
	head[len(head)-1].Config.WarmCache = true
	for _, r := range append(base[:4:4], head[:4]...) {
		r.Config.Hold = Duration(6 * time.Minute)
	}
	// Base ran a day before head, from another build.
	t0 := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	for side, runs := range [][]*Result{base, head} {
		for i, r := range runs {
			r.StartedAt = t0.Add(time.Duration(side)*24*time.Hour + time.Duration(i)*10*time.Minute)
			r.FinishedAt = r.StartedAt.Add(8 * time.Minute)
			r.Binary = BinaryInfo{SHA256: fmt.Sprint(side), Version: fmt.Sprintf("filebeat version 9.7.0 (amd64), libbeat 9.7.0 [%d built 2026-12-0%d]", side, 6+side)}
			r.Harness.BuildURL = fmt.Sprintf("https://buildkite.com/elastic/beats-filestream-benchmark/builds/%d", 10+side)
			r.Host.Name = "ci-vm"
		}
	}
	head[len(head)-1].Binary.SHA256 = "local" // a run of another binary mixed into head
	return base, head
}

func TestWriteReport(t *testing.T) {
	_, head := compareFixture()
	var b bytes.Buffer
	require.NoError(t, WriteReport(&b, head, len(head)), "WriteReport")
	assertGolden(t, "report.golden.md", b.Bytes())
}

func TestWriteComparison(t *testing.T) {
	base, head := compareFixture()
	var b bytes.Buffer
	require.NoError(t, WriteComparison(&b, base, head), "WriteComparison")
	assertGolden(t, "compare.golden.md", b.Bytes())
}

func TestLoadResults(t *testing.T) {
	dir := t.TempDir()
	base, _ := compareFixture()
	for _, r := range base {
		out := filepath.Join(dir, r.Config.ID())
		require.NoError(t, os.MkdirAll(out, 0o755), "create run dir")
		require.NoError(t, WriteResult(out, r), "write result")
	}
	got, err := LoadResults(dir)
	require.NoError(t, err, "LoadResults of a directory")
	assert.Len(t, got, len(base), "one result per run directory")

	if runtime.GOOS != "windows" { // creating symlinks needs privileges there
		link := filepath.Join(t.TempDir(), "latest")
		require.NoError(t, os.Symlink(dir, link), "link the results dir")
		got, err = LoadResults(link)
		require.NoError(t, err, "LoadResults of a symlinked directory")
		assert.Len(t, got, len(base), "a symlinked directory is walked")
	}

	one, err := LoadResults(filepath.Join(dir, base[0].Config.ID(), ResultFile))
	require.NoError(t, err, "LoadResults of a file")
	assert.Len(t, one, 1, "a file is one result")

	_, err = LoadResults(t.TempDir())
	assert.Error(t, err, "a directory without results is an error")
}

func TestSummarizeSkipsUnmeasuredRuns(t *testing.T) {
	cfg := RunConfig{Files: 1000, GOMEMLIMIT: GOMEMLIMITOff, TimeLimit: Duration(time.Minute)}
	pass := &Result{Config: cfg, Reason: ReasonPass, DeliverySeconds: 10,
		Memory: MemoryResult{PeakWorkingSetBytes: 100, PeakAnonBytes: 80, CgroupPeakBytes: 120}, CPU: CPUResult{AvgPercent: 50}}
	broken := &Result{Config: cfg, Reason: ReasonHarnessError}
	got := summarize([]*Result{pass, broken})
	require.Len(t, got, 1, "both runs share a configuration")
	for _, s := range got {
		assert.Equal(t, []stat{newStat([]float64{100}), newStat([]float64{80}), newStat([]float64{120}), newStat([]float64{50})},
			[]stat{s.workingSet, s.anon, s.cgroupPeak, s.cpuAvg}, "a run without measurements must not count as zero")
	}
}

func TestNewStat(t *testing.T) {
	assert.Equal(t, stat{}, newStat(nil), "no values")
	assert.Equal(t, stat{n: 3, med: 2, lo: 1, hi: 3}, newStat([]float64{3, 1, 2}), "odd count")
	assert.Equal(t, stat{n: 4, med: 2.5, lo: 1, hi: 4}, newStat([]float64{4, 1, 3, 2}), "even count")
}

func TestChange(t *testing.T) {
	delivery := newStat
	tests := []struct {
		name       string
		base, head stat
		markable   bool
		want       string
	}{
		{"ranges apart", delivery([]float64{98, 100, 102}), delivery([]float64{108, 110, 112}), true, "100 → 110 (**+10.0%**)"},
		{"ranges apart, not markable", delivery([]float64{98, 100, 102}), delivery([]float64{108, 110, 112}), false, "100 → 110 (+10.0%)"},
		{"ranges overlap", delivery([]float64{90, 100, 120}), delivery([]float64{101, 115, 130}), true, "100 → 115 (+15.0%)"},
		{"median outside, ranges overlap", delivery([]float64{98, 100, 102}), delivery([]float64{101, 110, 112}), true, "100 → 110 (+10.0%)"},
		{"ranges apart but small", delivery([]float64{99, 100, 101}), delivery([]float64{103, 104, 105}), true, "100 → 104 (+4.0%)"},
		{"two base runs", delivery([]float64{99, 101}), delivery([]float64{150, 151, 152}), true, "100 → 151 (+51.0%)"},
		{"one head run", delivery([]float64{98, 100, 102}), delivery([]float64{150}), true, "100 → 150 (+50.0%)"},
		{"no head", delivery([]float64{100}), stat{}, true, "100 → n/a"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := change(tc.base, tc.head, func(v float64) string { return fmt.Sprint(v) }, tc.markable)
			assert.Equal(t, tc.want, got, "change line")
		})
	}
}

func TestInterleaved(t *testing.T) {
	at := func(host string, from, to int) *summary {
		t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
		return &summary{host: host, from: t0.Add(time.Duration(from) * time.Minute), to: t0.Add(time.Duration(to) * time.Minute)}
	}
	assert.True(t, interleaved(at("a", 0, 30), at("a", 5, 35)), "alternating runs on one host")
	assert.False(t, interleaved(at("a", 0, 30), at("a", 60, 90)), "runs an hour apart")
	assert.False(t, interleaved(at("a", 0, 30), at("b", 5, 35)), "runs at once on two hosts")
	assert.False(t, interleaved(at("", 0, 30), at("", 5, 35)), "hosts not recorded")
	assert.False(t, interleaved(at("a", 0, 30), &summary{}), "one side missing")
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		6 * time.Minute: "6m", time.Hour: "1h", 90 * time.Minute: "1h30m", 20 * time.Second: "20s", 90 * time.Second: "1m30s",
	} {
		assert.Equalf(t, want, shortDuration(d), "shortDuration(%s)", d)
	}
}

func TestReportStyle(t *testing.T) {
	result := func(goal bool, reason Reason) *Result {
		return &Result{Config: RunConfig{Goal: goal}, Reason: reason}
	}
	tests := []struct {
		name    string
		results []*Result
		want    string
	}{
		{"all pass", []*Result{result(false, ReasonPass), result(true, ReasonPass)}, StyleSuccess},
		{"goal missed", []*Result{result(false, ReasonPass), result(true, ReasonOOMKilled)}, StyleWarning},
		{"failure", []*Result{result(true, ReasonOOMKilled), result(false, ReasonLostLines)}, StyleError},
		{"harness error on a goal", []*Result{result(true, ReasonHarnessError)}, StyleError},
		{"goal timed out", []*Result{result(true, ReasonTimeout)}, StyleWarning},
		{"lines lost on a goal", []*Result{result(true, ReasonLostLines)}, StyleError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ReportStyle(tc.results, len(tc.results)))
		})
	}
	assert.Equal(t, StyleError, ReportStyle([]*Result{result(false, ReasonPass)}, 2), "a run left no results")
}

func TestWriteReportMissingRuns(t *testing.T) {
	_, head := compareFixture()
	var b bytes.Buffer
	require.NoError(t, WriteReport(&b, head, len(head)+2), "WriteReport")
	assert.Contains(t, b.String(), "Only 5 of 7 runs left results", "the shortfall is reported")
}

func TestBinariesIgnoresUnreadBinary(t *testing.T) {
	read := BinaryInfo{Version: "filebeat 9.7.0", SHA256: "abc"}
	got := binaries([]*Result{{Binary: read}, {Binary: read}, {Reason: ReasonHarnessError}})
	assert.NotContains(t, got, "different binaries", "a run refused before reading the binary is not another build")
}
