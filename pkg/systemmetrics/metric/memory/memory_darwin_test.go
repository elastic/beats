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

//go:build !integration && darwin && cgo

package memory

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/elastic/beats/v7/pkg/systemmetrics/metric/system/resolve"
)

// freePages returns the free page count as host_statistics reports it:
// free plus speculative pages.
func freePages(t *testing.T) uint64 {
	t.Helper()
	free, err := unix.SysctlUint32("vm.page_free_count")
	require.NoError(t, err, "reading vm.page_free_count")
	spec, err := unix.SysctlUint32("vm.page_speculative_count")
	require.NoError(t, err, "reading vm.page_speculative_count")
	return uint64(free) + uint64(spec)
}

// TestGetMemoryUsesKernelPageSize checks that page counts are converted to
// bytes with the kernel page size, which is 16 KiB on Apple Silicon.
func TestGetMemoryUsesKernelPageSize(t *testing.T) {
	// vm.pagesize is the kernel page size; hw.pagesize is the page size of the
	// calling process, which is 4 KiB for x86_64 binaries running under Rosetta.
	pageSize, err := unix.SysctlUint32("vm.pagesize")
	require.NoError(t, err, "reading vm.pagesize")

	before := freePages(t)
	mem, err := get(resolve.NewTestResolver(""))
	require.NoError(t, err, "getting memory metrics")
	after := freePages(t)

	// The free page count changes between the reads, so only check that the
	// reported value is in the right range, not off by a factor of 4.
	low := min(before, after) * uint64(pageSize) / 2
	high := max(before, after) * uint64(pageSize) * 2
	free := mem.Free.ValueOr(0)
	assert.GreaterOrEqual(t, free, low, "free memory too low for a %d byte page size (free pages: %d, %d)", pageSize, before, after)
	assert.LessOrEqual(t, free, high, "free memory too high for a %d byte page size (free pages: %d, %d)", pageSize, before, after)
}
