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

// RunConfig identifies a run. Runs with the same Key are comparable.
type RunConfig struct {
	Files      int      `json:"files"`
	CPUs       int      `json:"cpus"`             // 0: unlimited
	GOMEMLIMIT string   `json:"gomemlimit"`       // GOMEMLIMITOff, GOMEMLIMITCap or a size
	MemoryMax  int64    `json:"memory_max_bytes"` // 0: uncapped
	TimeLimit  Duration `json:"time_limit"`
	Repetition int      `json:"repetition"`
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
	return fmt.Sprintf("%s-files_mem-%s_time-%s_cpus-%s_gomemlimit-%s", FormatCount(c.Files), mem, c.TimeLimit, cpus, c.GOMEMLIMIT)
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
	// FirstLineSeconds is from filebeat's start to the arrival of the first line.
	FirstLineSeconds float64        `json:"first_line_seconds"`
	Delivery         DeliveryReport `json:"delivery"`

	Memory           MemoryResult `json:"memory"`
	CPU              CPUResult    `json:"cpu"`
	RegistryBytes    int64        `json:"registry_bytes"`
	FilebeatExitCode int          `json:"filebeat_exit_code"`

	Limits    Limits     `json:"limits"`
	Host      HostInfo   `json:"host"`
	Binary    BinaryInfo `json:"binary"`
	ColdCache bool       `json:"cold_cache"`
}

// Pass reports whether the run met its limits with exact delivery.
func (r *Result) Pass() bool { return r.Reason == ReasonPass }

// Outcome grades a run, from best to worst.
type Outcome int

const (
	OutcomePass         Outcome = iota
	OutcomeFailed               // the benchmark failed
	OutcomeHarnessError         // the harness could not run or measure
)

// ExitCode is the CLI exit code of an outcome.
func (o Outcome) ExitCode() int { return [...]int{0, 1, 2}[o] }

// Outcome grades the run.
func (r *Result) Outcome() Outcome {
	switch r.Reason {
	case ReasonPass:
		return OutcomePass
	case ReasonHarnessError, "":
		return OutcomeHarnessError
	default:
		return OutcomeFailed
	}
}

// MemoryResult holds peaks of filebeat's cgroup. Sampled peaks can miss spikes
// shorter than the sampling interval; CgroupPeakBytes cannot.
type MemoryResult struct {
	// PeakWorkingSetBytes is memory.current minus inactive_file.
	PeakWorkingSetBytes int64 `json:"peak_working_set_bytes"`
	// PeakAnonBytes is anonymous memory: mostly the Go heap and stacks.
	PeakAnonBytes int64 `json:"peak_anon_bytes"`
	// PeakAnonKernelBytes adds kernel memory the cgroup cannot reclaim:
	// page tables, kernel stacks, socket buffers and unreclaimable slab.
	PeakAnonKernelBytes int64 `json:"peak_anon_kernel_bytes"`
	// CgroupPeakBytes is the kernel's memory.peak, page cache included.
	CgroupPeakBytes int64 `json:"cgroup_peak_bytes"`
	RSSMaxBytes     int64 `json:"rss_max_bytes"`
}

// CPUResult is filebeat's CPU use over its whole run.
type CPUResult struct {
	Seconds    float64 `json:"seconds"`     // user plus system
	AvgPercent float64 `json:"avg_percent"` // 100 is one CPU
}

// Limits records what was applied to filebeat, which may differ from what was asked.
type Limits struct {
	Method         string `json:"method"` // how filebeat was confined, e.g. "systemd-run --user --scope"
	MemoryMaxBytes int64  `json:"memory_max_bytes"`
	SwapMaxBytes   int64  `json:"swap_max_bytes"`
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
	CPUModel    string `json:"cpu_model,omitempty"`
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
