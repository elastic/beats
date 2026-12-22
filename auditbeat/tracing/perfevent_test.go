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

//go:build linux

package tracing

import (
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestPerfChannelNoSamplesBeforeRun checks that events opened by MonitorProbe
// record nothing until Run enables them. MonitorProbe installs each probe's
// filter after opening its event, so an event that records from the moment it
// is opened can deliver samples that were never filtered.
func TestPerfChannelNoSamplesBeforeRun(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}

	// Monitor only this thread, so the only samples are the calls made below.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	tfs, err := NewTraceFS()
	if err != nil {
		t.Skipf("tracefs is not available: %v", err)
	}
	// Each call is identified by the syscall it makes, which the Go runtime
	// does not make itself.
	beforeRun, err := tfs.LoadProbeFormat(Probe{Group: "syscalls", Name: "sys_enter_getppid"})
	if err != nil {
		t.Skipf("syscall tracepoints are not available: %v", err)
	}
	afterRun, err := tfs.LoadProbeFormat(Probe{Group: "syscalls", Name: "sys_enter_getuid"})
	if err != nil {
		t.Skipf("syscall tracepoints are not available: %v", err)
	}

	channel, err := NewPerfChannel(WithTID(unix.Gettid()), WithTimestamp(), WithPollTimeout(10*time.Millisecond))
	require.NoError(t, err, "failed to create perf channel")
	defer channel.Close()
	for _, format := range []ProbeFormat{beforeRun, afterRun} {
		require.NoError(t, channel.MonitorProbe(format, NewMapDecoder(format)), "failed to monitor %s", format.Probe.Name)
	}

	unix.Getppid()
	require.NoError(t, channel.Run(), "failed to run perf channel")
	unix.Getuid()

	// Samples are delivered in timestamp order, so a sample recorded before
	// Run would arrive before the one recorded after it.
	timeout := time.After(10 * time.Second)
	for {
		select {
		case sample := <-channel.C():
			fields, ok := sample.(map[string]any)
			require.True(t, ok, "unexpected sample type %T", sample)
			meta, ok := fields["meta"].(Metadata)
			require.True(t, ok, "sample has no metadata: %v", fields)
			switch meta.EventID {
			case beforeRun.ID:
				t.Fatal("received a sample that was recorded before Run")
			case afterRun.ID:
				return
			}
		case err := <-channel.ErrC():
			t.Fatalf("perf channel error: %v", err)
		case <-timeout:
			t.Fatal("did not receive the sample recorded after Run")
		}
	}
}
