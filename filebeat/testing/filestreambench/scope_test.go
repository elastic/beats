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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChooseCPUs(t *testing.T) {
	// Two SMT cores (0/1, 2/3) and two single-thread cores (4, 5), the
	// layout of a hybrid laptop.
	cores := [][]int{{1, 0}, {2, 3}, {4}, {5}}
	tests := []struct {
		n    int
		want []int
	}{
		{1, []int{0}},
		{2, []int{0, 1}},
		{3, []int{0, 1, 2}},
		{4, []int{0, 1, 2, 3}},
		{5, []int{0, 1, 2, 3, 4}},
		{6, []int{0, 1, 2, 3, 4, 5}},
	}
	for _, tc := range tests {
		got, err := chooseCPUs(cores, tc.n)
		require.NoError(t, err, "choose %d", tc.n)
		assert.Equal(t, tc.want, got, "whole cores first, n=%d", tc.n)
	}
	// GCP n2-standard-8: 4 cores, threads i and i+4 are siblings.
	n2 := [][]int{{0, 4}, {1, 5}, {2, 6}, {3, 7}}
	got, err := chooseCPUs(n2, 4)
	require.NoError(t, err, "choose 4 of 8 vCPUs")
	assert.Equal(t, []int{0, 1, 4, 5}, got, "two whole cores, leaving the other two to the harness")
	_, err = chooseCPUs(cores, 7)
	assert.Error(t, err, "more CPUs than the host has")
	_, err = chooseCPUs(cores, 0)
	assert.Error(t, err, "no CPUs")
}

func TestFormatCPUList(t *testing.T) {
	tests := map[string][]int{"0": {0}, "0-3": {0, 1, 2, 3}, "0,2,4-5": {0, 2, 4, 5}, "1,3,6-7,12": {1, 3, 6, 7, 12}}
	for want, cpus := range tests {
		assert.Equalf(t, want, formatCPUList(cpus), "formatCPUList(%v)", cpus)
	}
}

func TestParseMemoryStat(t *testing.T) {
	const mib = 1 << 20
	modern := []byte("anon 100\nfile 50\nkernel 40\nsock 5\nslab_reclaimable 10\ninactive_file 30\n")
	got, err := parseMemoryStat(200, modern)
	require.NoError(t, err, "parse a 5.18+ memory.stat")
	assert.Equal(t, memSample{Current: 200, Anon: 100, AnonKernel: 100 + 40 + 5 - 10, WorkingSet: 170}, got, "kernel adds sock and drops reclaimable slab")

	old := []byte("anon 100\nkernel_stack 1\npagetables 2\npercpu 3\nsock 5\nvmalloc 4\nslab_unreclaimable 6\nslab_reclaimable 7\ninactive_file 300\n")
	got, err = parseMemoryStat(200, old)
	require.NoError(t, err, "parse an older memory.stat")
	assert.Equal(t, int64(100+1+2+3+5+4+6), got.AnonKernel, "the same sum from the parts")
	assert.Equal(t, int64(0), got.WorkingSet, "the working set is never negative")

	_, err = parseMemoryStat(mib, []byte("file 1\n"))
	assert.Error(t, err, "anon is required")
}
