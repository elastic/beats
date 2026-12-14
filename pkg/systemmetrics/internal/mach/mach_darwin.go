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

// Package mach wraps the few Mach kernel calls the system metrics need that
// have no syscall equivalent. They are resolved from libSystem at runtime with
// purego, so no cgo is required.
package mach

import (
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const (
	libSystemPath = "/usr/lib/libSystem.B.dylib"

	kernSuccess = 0
	hostVMInfo  = 2 // HOST_VM_INFO flavor
	// hostVMInfoCount is HOST_VM_INFO_COUNT: sizeof(vm_statistics_data_t) / sizeof(integer_t).
	hostVMInfoCount = 15
)

// VMStatistics holds the page counts from the leading fields of
// vm_statistics_data_t.
type VMStatistics struct {
	FreeCount     uint32
	ActiveCount   uint32
	InactiveCount uint32
	WireCount     uint32
}

// vmStatisticsData mirrors vm_statistics_data_t (60 bytes).
type vmStatisticsData struct {
	VMStatistics
	_ [44]byte
}

// Timebase is the ratio that converts Mach absolute-time units to nanoseconds.
type Timebase struct {
	Numer, Denom uint32
}

type machFuncs struct {
	hostSelf       func() uint32
	hostStatistics func(host uint32, flavor int32, out unsafe.Pointer, count *uint32) int32
	timebaseInfo   func(info *Timebase) int32

	host uint32
	// kernelPageSize is the address of the vm_kernel_page_size variable.
	kernelPageSize uintptr
}

var (
	loadOnce sync.Once
	funcs    machFuncs
	loadErr  error
)

func load() (*machFuncs, error) {
	loadOnce.Do(func() {
		// purego.RegisterLibFunc panics when a symbol cannot be resolved; report
		// that as an error so a metrics collection failure cannot crash the process.
		defer func() {
			if r := recover(); r != nil {
				loadErr = fmt.Errorf("resolving Mach functions from %s: %v", libSystemPath, r)
			}
		}()
		lib, err := purego.Dlopen(libSystemPath, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			loadErr = fmt.Errorf("loading %s: %w", libSystemPath, err)
			return
		}
		purego.RegisterLibFunc(&funcs.hostSelf, lib, "mach_host_self")
		purego.RegisterLibFunc(&funcs.hostStatistics, lib, "host_statistics")
		purego.RegisterLibFunc(&funcs.timebaseInfo, lib, "mach_timebase_info")
		// mach_host_self takes a new port reference on every call; fetch it once.
		funcs.host = funcs.hostSelf()
		funcs.kernelPageSize, err = purego.Dlsym(lib, "vm_kernel_page_size")
		if err != nil {
			loadErr = fmt.Errorf("resolving vm_kernel_page_size: %w", err)
		}
	})
	if loadErr != nil {
		return nil, loadErr
	}
	return &funcs, nil
}

// HostVMStatistics returns the system-wide virtual memory page counts.
func HostVMStatistics() (VMStatistics, error) {
	f, err := load()
	if err != nil {
		return VMStatistics{}, err
	}
	var data vmStatisticsData
	count := uint32(hostVMInfoCount)
	if status := f.hostStatistics(f.host, hostVMInfo, unsafe.Pointer(&data), &count); status != kernSuccess {
		return VMStatistics{}, fmt.Errorf("host_statistics=%d", status)
	}
	return data.VMStatistics, nil
}

// KernelPageSize returns the page size, in bytes, that host_statistics counts
// are expressed in. It is 16 KiB on Apple Silicon. Unlike the user page size
// (hw.pagesize, os.Getpagesize) it stays 16 KiB for amd64 processes running
// under Rosetta, where the user page size is 4 KiB.
func KernelPageSize() (uint64, error) {
	f, err := load()
	if err != nil {
		return 0, err
	}
	// Dlsym returns the address of the variable; read it through a pointer to
	// the uintptr to keep go vet's unsafe.Pointer checks happy.
	size := **(**uint64)(unsafe.Pointer(&f.kernelPageSize))
	if size == 0 {
		return 0, fmt.Errorf("vm_kernel_page_size is 0")
	}
	return size, nil
}

// appleSiliconTimebase is the timebase of every Apple Silicon chip so far.
var appleSiliconTimebase = Timebase{Numer: 125, Denom: 3}

// TimebaseInfo returns the ratio that converts the absolute times reported by
// the kernel (such as the CPU times from proc_info) to nanoseconds. It is 1/1
// on Intel Macs and 125/3 on Apple Silicon.
//
// Under Rosetta mach_timebase_info reports 1/1, but the kernel still reports
// times in the Apple Silicon timebase, so the real call cannot be used there.
func TimebaseInfo() (Timebase, error) {
	if isTranslated() {
		return appleSiliconTimebase, nil
	}
	f, err := load()
	if err != nil {
		return Timebase{}, err
	}
	var tb Timebase
	if status := f.timebaseInfo(&tb); status != kernSuccess || tb.Denom == 0 {
		return Timebase{}, fmt.Errorf("mach_timebase_info=%d denom=%d", status, tb.Denom)
	}
	return tb, nil
}

// isTranslated reports whether this process runs under Rosetta.
func isTranslated() bool {
	// The sysctl does not exist on Intel Macs, so an error means not translated.
	translated, _ := unix.SysctlUint32("sysctl.proc_translated")
	return translated == 1
}

// FallbackTimebase returns a best-effort timebase for when TimebaseInfo fails,
// based on the CPU architecture: a native arm64 process is on Apple Silicon.
func FallbackTimebase() Timebase {
	return fallbackTimebase(runtime.GOARCH)
}

func fallbackTimebase(goarch string) Timebase {
	if goarch == "arm64" {
		return appleSiliconTimebase
	}
	return Timebase{Numer: 1, Denom: 1}
}
