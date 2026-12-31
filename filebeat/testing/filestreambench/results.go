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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// resultSchemaVersion changes when a results.json field changes meaning.
const resultSchemaVersion = 1

// ResultFile is the name of a run's results.
const ResultFile = "results.json"

// Reason explains a verdict. The first one that applies, in the order listed,
// wins, except that an OOM kill after the time limit counts as a timeout.
type Reason string

const (
	ReasonHarnessError    Reason = "harness_error"    // the harness could not run or measure
	ReasonOOMKilled       Reason = "oom_killed"       // the kernel killed filebeat at the memory cap
	ReasonFilebeatExited  Reason = "filebeat_exited"  // filebeat exited before delivery completed
	ReasonTimeout         Reason = "timeout"          // the time limit passed with lines missing
	ReasonDuplicatedLines Reason = "duplicated_lines" // delivery completed but some lines arrived twice
	ReasonMalformedLines  Reason = "malformed_lines"  // delivery completed but some lines arrived split, merged or altered
	ReasonLostLines       Reason = "lost_lines"       // delivery completed but lines are missing from the sink
	ReasonUncleanShutdown Reason = "unclean_shutdown" // filebeat did not exit with code 0 within 30 s of SIGTERM
	ReasonPass            Reason = "pass"
)

// Duration is a time.Duration that reads and writes JSON as "5m0s".
type Duration time.Duration

func (d Duration) String() string { return time.Duration(d).String() }

func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", b, err)
	}
	*d = Duration(v)
	return nil
}

// GOMEMLIMIT modes of RunConfig.
const (
	GOMEMLIMITOff = "off" // filebeat runs without GOMEMLIMIT
	GOMEMLIMITCap = "cap" // GOMEMLIMIT equals the memory cap
)

// RunConfig identifies a run. Runs with the same Key are comparable: it holds
// what changes the measurements, not the time limit, so that a trend survives
// a new limit.
type RunConfig struct {
	Files      int      `json:"files"`
	CPUs       int      `json:"cpus"`             // 0: unlimited
	GOMEMLIMIT string   `json:"gomemlimit"`       // GOMEMLIMITOff, GOMEMLIMITCap or a size
	MemoryMax  int64    `json:"memory_max_bytes"` // 0: uncapped
	TimeLimit  Duration `json:"time_limit"`
	// Hold keeps filebeat running after delivery, so that memory is also
	// measured while idle files are closed.
	Hold Duration `json:"hold,omitempty"`
	// WarmCache leaves the corpus in the page cache.
	WarmCache bool `json:"warm_cache,omitempty"`
	// NoStats skips reading filebeat's /stats, to measure what reading it costs.
	NoStats bool `json:"no_stats,omitempty"`
	// ProfileEvery takes CPU, mutex and block profiles and a goroutine dump
	// at this interval. Mutex and block profiling cost filebeat some speed.
	ProfileEvery Duration `json:"profile_every,omitempty"`
	// Goal marks a run against a goal not met yet: its failure is expected
	// and reported as a warning.
	Goal       bool `json:"goal,omitempty"`
	Repetition int  `json:"repetition"`
}

// Key names the configuration without the repetition.
func (c RunConfig) Key() string {
	mem := "uncapped"
	if c.MemoryMax > 0 {
		mem = FormatSize(c.MemoryMax)
	}
	cpus := "all"
	if c.CPUs > 0 {
		cpus = strconv.Itoa(c.CPUs)
	}
	key := fmt.Sprintf("%s-files_mem-%s_cpus-%s_gomemlimit-%s", FormatCount(c.Files), mem, cpus, c.GOMEMLIMIT)
	if c.Hold > 0 {
		key += "_hold-" + c.Hold.String()
	}
	if c.WarmCache {
		key += "_warm-cache"
	}
	if c.NoStats {
		key += "_no-stats"
	}
	if c.ProfileEvery > 0 {
		key += "_profile-every-" + c.ProfileEvery.String()
	}
	return key
}

// ID names the run, unique among the repetitions of a configuration.
func (c RunConfig) ID() string {
	return fmt.Sprintf("%s_rep-%d", c.Key(), c.Repetition)
}

// Result is everything a run measured. It is written to results.json.
type Result struct {
	SchemaVersion int       `json:"schema_version"`
	Config        RunConfig `json:"config"`
	Reason        Reason    `json:"reason"`
	Detail        string    `json:"detail,omitempty"`
	// Enforced is false when the memory cap or the CPU limit could not be
	// applied, which makes the verdict informational.
	Enforced   bool      `json:"enforced"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`

	// DeliverySeconds is T: from filebeat's start to the arrival of the last
	// expected line. Zero when delivery did not complete.
	DeliverySeconds float64 `json:"delivery_seconds"`
	// RunSeconds is from filebeat's start to its exit: when a failed run ended.
	RunSeconds float64 `json:"run_seconds"`
	// FirstLineSeconds is from filebeat's start to the arrival of the first line.
	FirstLineSeconds float64 `json:"first_line_seconds"`
	// HarvestersStartedSeconds is from filebeat's start until it had started
	// a harvester for every file; absent when not observed.
	HarvestersStartedSeconds float64        `json:"harvesters_started_seconds,omitempty"`
	Delivery                 DeliveryReport `json:"delivery"`

	Memory           MemoryResult `json:"memory"`
	CPU              CPUResult    `json:"cpu"`
	RegistryBytes    int64        `json:"registry_bytes"`
	FilebeatExitCode int          `json:"filebeat_exit_code"`
	// ShutdownSeconds is from the stop signal to filebeat's exit.
	ShutdownSeconds float64 `json:"shutdown_seconds"`
	// ShutdownKilled is true when filebeat did not exit after the stop signal.
	ShutdownKilled bool `json:"shutdown_killed"`
	// OpenFilesMax is the most file descriptors filebeat held in a sample.
	OpenFilesMax int `json:"open_files_max"`
	// Profiles are the heap profiles saved under profiles/.
	Profiles []ProfileInfo `json:"profiles,omitempty"`

	Limits    Limits      `json:"limits"`
	Host      HostInfo    `json:"host"`
	Storage   Storage     `json:"storage"`
	Binary    BinaryInfo  `json:"binary"`
	Harness   HarnessInfo `json:"harness"`
	ColdCache bool        `json:"cold_cache"`
}

// Pass reports whether the run met its limits with exact delivery.
func (r *Result) Pass() bool { return r.Reason == ReasonPass }

// Outcome grades a run, from best to worst.
type Outcome int

const (
	OutcomePass         Outcome = iota
	OutcomeGoalMissed           // a --goal run exceeded its memory cap or time limit, as expected until the goal is met
	OutcomeFailed               // the benchmark failed
	OutcomeHarnessError         // the harness could not run or measure
)

// ExitCode is the CLI exit code of an outcome.
func (o Outcome) ExitCode() int { return [...]int{0, 3, 1, 2}[o] }

// Outcome grades the run.
func (r *Result) Outcome() Outcome {
	switch {
	case r.Reason == ReasonPass:
		return OutcomePass
	case r.Reason == ReasonHarnessError || r.Reason == "":
		return OutcomeHarnessError
	case r.Config.Goal && (r.Reason == ReasonOOMKilled || r.Reason == ReasonTimeout) && r.Delivery.Duplicates == 0:
		// Duplicates fail the run even when it also missed the goal.
		return OutcomeGoalMissed
	default:
		return OutcomeFailed
	}
}

// MemoryResult holds peaks of filebeat's cgroup. Sampled peaks can miss spikes
// shorter than the sampling interval; CgroupPeakBytes cannot.
type MemoryResult struct {
	// PeakWorkingSetBytes is memory.current minus inactive_file.
	PeakWorkingSetBytes int64 `json:"peak_working_set_bytes"`
	// PeakWorkingSetAtTBytes is the working set peak from the start until T,
	// absent when delivery did not complete. Above it is growth in the hold.
	PeakWorkingSetAtTBytes int64 `json:"peak_working_set_at_t_bytes,omitempty"`
	// PeakAnonBytes is anonymous memory: mostly the Go heap and stacks.
	PeakAnonBytes int64 `json:"peak_anon_bytes"`
	// AnonAtStopBytes is anonymous memory just before SIGTERM, absent when
	// delivery did not complete.
	AnonAtStopBytes int64 `json:"anon_at_stop_bytes,omitempty"`
	// PeakAnonKernelBytes adds kernel memory the cgroup cannot reclaim:
	// page tables, kernel stacks, socket buffers and unreclaimable slab.
	PeakAnonKernelBytes int64 `json:"peak_anon_kernel_bytes"`
	// CgroupPeakBytes is the kernel's memory.peak, page cache included.
	CgroupPeakBytes int64 `json:"cgroup_peak_bytes"`
	RSSMaxBytes     int64 `json:"rss_max_bytes"`
	// PeakHeapAllocBytes is the Go heap in use as filebeat's /stats reports
	// it; absent when /stats was never read.
	PeakHeapAllocBytes int64 `json:"peak_heap_alloc_bytes,omitempty"`
}

// CPUResult is filebeat's CPU use over its whole run.
type CPUResult struct {
	Seconds float64 `json:"seconds"` // user plus system, over the whole run
	// AvgPercent is CPU use while delivering, until T, or over the whole run
	// when delivery did not complete. 100 is one CPU.
	AvgPercent float64 `json:"avg_percent"`
	// StealSeconds is the time the hypervisor gave filebeat's CPUs to other
	// guests over the same span as AvgPercent; absent when unknown.
	StealSeconds *float64 `json:"steal_seconds,omitempty"`
	// AfterDeliveryPercent is CPU use from T until the stop, while filebeat
	// has nothing left to read; absent when delivery did not complete.
	AfterDeliveryPercent float64 `json:"after_delivery_avg_percent,omitempty"`
}

// Limits records what was applied to filebeat, which may differ from what was asked.
type Limits struct {
	Method         string `json:"method"` // how filebeat was confined, e.g. "systemd-run --user --scope"
	MemoryMaxBytes int64  `json:"memory_max_bytes"`
	CPUList        string `json:"cpu_list,omitempty"`
	GOMEMLIMIT     string `json:"gomemlimit,omitempty"`
	NoFileSoft     uint64 `json:"nofile_soft,omitempty"`
	NoFileHard     uint64 `json:"nofile_hard,omitempty"`
}

// HostInfo describes the machine the run used.
type HostInfo struct {
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Kernel      string `json:"kernel,omitempty"`
	CPUs        int    `json:"cpus"`
	MemoryBytes int64  `json:"memory_bytes,omitempty"`
	MachineType string `json:"machine_type,omitempty"`
	Image       string `json:"image,omitempty"` // the VM image, e.g. on Buildkite
	CPUModel    string `json:"cpu_model,omitempty"`
	// Name is the hostname: T compares only between runs on one host.
	Name string `json:"name,omitempty"`
	// LRUGen is the multi-generation LRU setting, which decides what page
	// cache counts as active and so as working set.
	LRUGen string `json:"lru_gen,omitempty"`
}

// Storage describes the filesystems filebeat reads from and writes to. Slow
// registry syncs change how fast files are processed, and so the memory peak.
type Storage struct {
	CorpusFS string `json:"corpus_fs"`
	HomeFS   string `json:"home_fs"` // registry and logs
	SinkFS   string `json:"sink_fs"`
	// FsyncP50Seconds and FsyncMaxSeconds time a 4 KiB write and fsync in
	// the registry's directory before filebeat starts.
	FsyncP50Seconds float64 `json:"fsync_p50_seconds"`
	FsyncMaxSeconds float64 `json:"fsync_max_seconds"`
	// CorpusReadP50Seconds and CorpusReadMaxSeconds time reading the first
	// 4 KiB of 100 corpus files, after the cache was dropped when cold_cache.
	CorpusReadP50Seconds float64 `json:"corpus_read_p50_seconds"`
	CorpusReadMaxSeconds float64 `json:"corpus_read_max_seconds"`
}

// HarnessInfo identifies the harness build, so that a harness change is not
// mistaken for a filebeat change.
type HarnessInfo struct {
	Revision string `json:"revision,omitempty"`
	Modified bool   `json:"modified,omitempty"`
	BuildURL string `json:"build_url,omitempty"`
}

// ProfileInfo is a heap profile and the memory when it was taken. The heap
// is the latest /stats reading, which can be seconds old.
type ProfileInfo struct {
	File            string  `json:"file"`
	ElapsedSeconds  float64 `json:"elapsed_seconds"`
	WorkingSetBytes int64   `json:"working_set_bytes"`
	AnonKernelBytes int64   `json:"anon_kernel_bytes"`
	HeapAllocBytes  int64   `json:"heap_alloc_bytes"`
}

// BinaryInfo identifies the filebeat under test.
type BinaryInfo struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size_bytes"`
	Version string `json:"version,omitempty"`
}

// WriteResult writes results.json to dir.
func WriteResult(dir string, r *Result) error {
	r.SchemaVersion = resultSchemaVersion
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encode result: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ResultFile), append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write result: %w", err)
	}
	return nil
}

// ReadResult reads a results.json written by WriteResult.
func ReadResult(path string) (*Result, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read result: %w", err)
	}
	var r Result
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("decode result %s: %w", path, err)
	}
	if r.SchemaVersion != resultSchemaVersion {
		return nil, fmt.Errorf("result %s has schema version %d, want %d", path, r.SchemaVersion, resultSchemaVersion)
	}
	return &r, nil
}
