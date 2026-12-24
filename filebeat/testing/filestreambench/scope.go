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
	"cmp"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// scopeEnv is set in the harness's environment once it runs in a cgroup
// delegated to it.
const scopeEnv = "FILESTREAMBENCH_DELEGATED_CGROUP"

// errNoCgroup means the harness has no cgroup subtree of its own to confine filebeat in.
var errNoCgroup = errors.New("no delegated cgroup")

// limitSpec is what filebeat is confined to. Zero values mean no limit.
type limitSpec struct {
	MemoryMax int64
	CPUs      []int
}

// limiter starts filebeat under a limitSpec.
type limiter interface {
	start(cmd *exec.Cmd, spec limitSpec) (confined, error)
	// method describes how processes are confined, for the results.
	method() string
}

// confined is a process started by a limiter.
type confined interface {
	// memory reads the current memory use; ok is false when it is not measurable.
	memory() (s memSample, ok bool, err error)
	// peak is the kernel's high-water mark of all memory charged to the process.
	peak() (int64, bool)
	// oomKilled reports whether and why the kernel's OOM killer killed the process.
	oomKilled() (oomKind, error)
	// release frees what start set up; call it after the process exited.
	release() error
}

// oomKind tells a kill at filebeat's memory cap from one by the host.
type oomKind int

const (
	oomNone oomKind = iota
	oomAtCap
	oomHost
)

// memSample is one reading of filebeat's cgroup.
type memSample struct {
	Current    int64 // memory.current: everything charged, page cache included
	Anon       int64
	AnonKernel int64 // anon plus kernel memory that cannot be reclaimed
	WorkingSet int64 // current minus inactive_file
}

// parseKeyValues parses a cgroup file of "key value" lines.
func parseKeyValues(name string, data []byte) (map[string]int64, error) {
	out := map[string]int64{}
	for line := range strings.SplitSeq(string(data), "\n") {
		k, v, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse %s %s: %w", name, k, err)
		}
		out[k] = n
	}
	return out, nil
}

// parseMemoryStat derives a memSample from memory.current and memory.stat.
func parseMemoryStat(current int64, stat []byte) (memSample, error) {
	fields, err := parseKeyValues("memory.stat", stat)
	if err != nil {
		return memSample{}, err
	}
	anon, ok := fields["anon"]
	if !ok {
		return memSample{}, errors.New("memory.stat has no anon field")
	}
	// "kernel" (Linux 5.18+) counts reclaimable slab but not socket buffers;
	// older kernels need the sum.
	kernel, ok := fields["kernel"]
	if ok {
		kernel += fields["sock"] - fields["slab_reclaimable"]
	} else {
		for _, k := range []string{"kernel_stack", "pagetables", "sec_pagetables", "percpu", "sock", "vmalloc", "slab_unreclaimable"} {
			kernel += fields[k]
		}
	}
	return memSample{
		Current:    current,
		Anon:       anon,
		AnonKernel: anon + kernel,
		WorkingSet: max(current-fields["inactive_file"], 0),
	}, nil
}

// chooseCPUs picks n CPUs from cores, each the threads of one physical core,
// every thread of a core before the next core, so that filebeat and the
// harness share a core only when n is not a whole number of cores or covers
// every core. On a cloud VM, where a vCPU is a hyperthread, n CPUs are then
// what a VM with n vCPUs gets. Cores and threads are taken in ascending order.
func chooseCPUs(cores [][]int, n int) ([]int, error) {
	sorted := make([][]int, len(cores))
	for i, c := range cores {
		sorted[i] = slices.Sorted(slices.Values(c))
	}
	slices.SortFunc(sorted, func(a, b []int) int { return cmp.Compare(a[0], b[0]) })
	all := slices.Concat(sorted...)
	if n < 1 || n > len(all) {
		return nil, fmt.Errorf("cannot choose %d CPUs out of %d", n, len(all))
	}
	return slices.Sorted(slices.Values(all[:n])), nil
}

// formatCPUList formats CPUs as the kernel does, e.g. "0-3,6".
func formatCPUList(cpus []int) string {
	var b strings.Builder
	for i := 0; i < len(cpus); {
		j := i
		for j+1 < len(cpus) && cpus[j+1] == cpus[j]+1 {
			j++
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		if j > i {
			fmt.Fprintf(&b, "%d-%d", cpus[i], cpus[j])
		} else {
			fmt.Fprintf(&b, "%d", cpus[i])
		}
		i = j + 1
	}
	return b.String()
}

// unconfined starts processes without limits and cannot measure their cgroup.
type unconfined struct{}

func (unconfined) method() string { return "none" }

func (unconfined) start(cmd *exec.Cmd, spec limitSpec) (confined, error) {
	if spec.MemoryMax > 0 || len(spec.CPUs) > 0 {
		return nil, fmt.Errorf("cannot apply limits without a cgroup: %w", errNoCgroup)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}
	return unconfinedProc{}, nil
}

type unconfinedProc struct{}

func (unconfinedProc) memory() (memSample, bool, error) { return memSample{}, false, nil }
func (unconfinedProc) peak() (int64, bool)              { return 0, false }
func (unconfinedProc) oomKilled() (oomKind, error)      { return oomNone, nil }
func (unconfinedProc) release() error                   { return nil }
