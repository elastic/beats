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

package mach

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVMStatisticsDataSize(t *testing.T) {
	// Must match sizeof(vm_statistics_data_t), which host_statistics fills in.
	assert.Equal(t, uintptr(hostVMInfoCount*4), unsafe.Sizeof(vmStatisticsData{}),
		"vmStatisticsData must be HOST_VM_INFO_COUNT integers")
}

func TestHostVMStatistics(t *testing.T) {
	stats, err := HostVMStatistics()
	require.NoError(t, err, "HostVMStatistics failed")
	assert.NotZero(t, stats.FreeCount, "expected some free pages")
	assert.NotZero(t, stats.ActiveCount, "expected some active pages")
	assert.NotZero(t, stats.WireCount, "expected some wired pages")
}

func TestTimebaseInfo(t *testing.T) {
	tb, err := TimebaseInfo()
	require.NoError(t, err, "TimebaseInfo failed")
	assert.NotZero(t, tb.Numer, "numerator must be set")
	assert.NotZero(t, tb.Denom, "denominator must be set")

	// Under Rosetta mach_timebase_info reports 1/1, but kernel times are still
	// in the Apple Silicon timebase.
	if isTranslated() || runtime.GOARCH == "arm64" {
		assert.Equal(t, appleSiliconTimebase, tb, "Apple Silicon timebase")
	}
}

func TestFallbackTimebase(t *testing.T) {
	assert.Equal(t, Timebase{Numer: 125, Denom: 3}, fallbackTimebase("arm64"), "native arm64")
	assert.Equal(t, Timebase{Numer: 1, Denom: 1}, fallbackTimebase("amd64"), "native amd64")

	if runtime.GOARCH == "arm64" {
		tb, err := TimebaseInfo()
		require.NoError(t, err, "TimebaseInfo failed")
		assert.Equal(t, tb, FallbackTimebase(), "fallback should match the real timebase on arm64")
	}
}

func TestKernelPageSize(t *testing.T) {
	size, err := KernelPageSize()
	require.NoError(t, err, "KernelPageSize failed")
	assert.GreaterOrEqual(t, size, uint64(4096), "page size")
	assert.Zero(t, size&(size-1), "page size %d must be a power of two", size)
	if runtime.GOARCH == "arm64" {
		assert.Equal(t, uint64(16384), size, "Apple Silicon kernel pages are 16 KiB")
	}
}
