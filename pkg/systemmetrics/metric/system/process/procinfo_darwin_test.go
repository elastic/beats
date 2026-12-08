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

//go:build darwin

package process

import (
	"os"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The struct mirrors are copied from the XNU headers; these sizes were checked
// against the SDK and guard against an accidental layout change.
func TestProcInfoStructSizes(t *testing.T) {
	assert.Equal(t, uintptr(136), unsafe.Sizeof(procBSDInfo{}), "proc_bsdinfo size")
	assert.Equal(t, uintptr(96), unsafe.Sizeof(procTaskInfo{}), "proc_taskinfo size")
	assert.Equal(t, uintptr(232), unsafe.Sizeof(procTaskAllInfo{}), "proc_taskallinfo size")
	assert.Equal(t, uintptr(96), unsafe.Sizeof(rusageInfoV0Data{}), "rusage_info_v0 size")

	assert.Equal(t, uintptr(12), unsafe.Offsetof(procBSDInfo{}.Pid), "pbi_pid offset")
	assert.Equal(t, uintptr(48), unsafe.Offsetof(procBSDInfo{}.Comm), "pbi_comm offset")
	assert.Equal(t, uintptr(100), unsafe.Offsetof(procBSDInfo{}.Pgid), "pbi_pgid offset")
	assert.Equal(t, uintptr(120), unsafe.Offsetof(procBSDInfo{}.StartTvsec), "pbi_start_tvsec offset")
	assert.Equal(t, uintptr(84), unsafe.Offsetof(procTaskInfo{}.Threadnum), "pti_threadnum offset")
	assert.Equal(t, uintptr(136), unsafe.Offsetof(procTaskAllInfo{}.Task), "ptinfo offset")
	assert.Equal(t, uintptr(72), unsafe.Offsetof(rusageInfoV0Data{}.PhysFootprint), "ri_phys_footprint offset")
}

func TestPidTaskAllInfoSelf(t *testing.T) {
	var info procTaskAllInfo
	require.NoError(t, pidTaskAllInfo(os.Getpid(), &info), "reading task info for own pid")

	assert.Equal(t, uint32(os.Getpid()), info.BSD.Pid, "pid")
	assert.Equal(t, uint32(os.Getppid()), info.BSD.Ppid, "ppid")
	assert.Equal(t, uint32(os.Getuid()), info.BSD.UID, "uid")
	assert.NotEmpty(t, unix.ByteSliceToString(info.BSD.Comm[:]), "process name")
	assert.NotZero(t, info.BSD.StartTvsec, "start time")
	assert.NotZero(t, info.Task.ResidentSize, "resident size")
	assert.NotZero(t, info.Task.VirtualSize, "virtual size")
	assert.NotZero(t, info.Task.Threadnum, "thread count")
}

func TestPidTaskAllInfoMissingPid(t *testing.T) {
	var info procTaskAllInfo
	assert.Error(t, pidTaskAllInfo(1<<30, &info), "a pid that does not exist must fail")
}

func TestPidRusageV0Self(t *testing.T) {
	var info rusageInfoV0Data
	require.NoError(t, pidRusageV0(os.Getpid(), &info), "reading rusage for own pid")
	assert.NotZero(t, info.PhysFootprint, "physical footprint")
}

func TestListPIDs(t *testing.T) {
	size, err := listPIDs(nil)
	require.NoError(t, err, "sizing the pid list")
	require.Positive(t, size, "pid list size")

	buf := make([]byte, size)
	n, err := listPIDs(buf)
	require.NoError(t, err, "listing pids")
	require.Positive(t, n, "bytes returned")

	self := int32(os.Getpid())
	found := false
	for i := 0; i+4 <= n; i += 4 {
		if *(*int32)(unsafe.Pointer(&buf[i])) == self {
			found = true
			break
		}
	}
	assert.True(t, found, "own pid %d should be in the list", self)
}

// CPU times from proc_info are in Mach absolute-time units. A wrong timebase,
// such as the 1/1 that mach_timebase_info reports under Rosetta, makes them
// tens of times too small.
func TestSelfCPUTimeUnits(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	const burn = 300 * time.Millisecond
	start := time.Now()
	for time.Since(start) < burn {
	}

	var info procTaskAllInfo
	require.NoError(t, pidTaskAllInfo(os.Getpid(), &info), "reading task info for own pid")
	ms := machTimeToMs(info.Task.TotalUser)
	assert.GreaterOrEqual(t, ms, uint64(burn.Milliseconds()/2),
		"user CPU time %dms is far below the %v spent spinning", ms, burn)
}
