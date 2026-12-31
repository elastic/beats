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

package auditd

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/auditbeat/ab"
	"github.com/elastic/beats/v7/metricbeat/mb"
	mbtest "github.com/elastic/beats/v7/metricbeat/mb/testing"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/go-libaudit/v2"
	"github.com/elastic/go-libaudit/v2/auparse"
)

// However Run returns, the receive goroutine must be gone by then and the data
// client must be closed, in that order: close(2) does not wake a reader blocked
// in recvfrom, and when it wakes later it reads from whatever the descriptor
// number refers to by then.
func TestRunStopsReceiver(t *testing.T) {
	// unicastData returns a data socket that answers initClient and then
	// leaves the reader blocked, as the kernel does.
	unicastData := func() *MockNetlinkSendReceiver {
		return NewMock().
			returnACK().returnStatus().returnACK().returnACK().
			returnACK().returnACK().returnACK().
			closeLikeKernel()
	}

	tests := []struct {
		name string
		// control and data hold the replies queued on the two sockets.
		control, data *MockNetlinkSendReceiver
		immutable     bool
		// reporterDone makes the test wait for the reader to block in
		// Receive and then end the reporter. Without it Run has to return,
		// and stop the reader, on its own.
		reporterDone bool
		wantReceiver bool
		wantErrors   bool
	}{
		{
			name: "reporter done while the reader is blocked in Receive",
			// Get Status response for Run.
			control:      NewMock().returnACK().returnStatus(),
			data:         unicastData(),
			reporterDone: true,
			wantReceiver: true,
		},
		{
			// Run gives up before it starts the receive goroutine. The
			// data client still has to be closed.
			name:       "audit status cannot be read",
			control:    NewMock().returnReceiveError(syscall.EPERM),
			data:       NewMock(),
			wantErrors: true,
		},
		{
			// Run gives up right after starting the goroutine, which has
			// usually not reached Receive by then and returns on the stop
			// channel alone.
			name: "kernel refuses to make the configuration immutable",
			// Get Status response for Run, then the refusal.
			control:      NewMock().returnACK().returnStatus().returnNACK(),
			data:         unicastData(),
			immutable:    true,
			wantReceiver: true,
			wantErrors:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := getConfig()
			config["immutable"] = tc.immutable
			ms, ok := mbtest.NewPushMetricSetV2WithRegistry(t, config, ab.Registry).(*MetricSet)
			require.True(t, ok, "expected an auditd MetricSet")
			ms.control.Close()
			ms.control = &libaudit.AuditClient{Netlink: tc.control}
			ms.client.Close()
			ms.client = &libaudit.AuditClient{Netlink: tc.data}

			r := &testPushReporter{done: make(chan struct{})}
			returned := runInBackground(ms, r)
			if tc.reporterDone {
				require.Eventually(t, func() bool { return tc.data.blocked.Load() == 1 },
					5*time.Second, time.Millisecond, "the receive goroutine should block in Receive")
				close(r.done)
			}
			waitFor(t, returned, "Run to return")

			if tc.wantReceiver {
				assertReceiverReturned(t, ms, "Run")
			} else {
				assert.Nil(t, ms.receiverDone, "the receive goroutine should not have been started")
			}
			assert.False(t, tc.data.closedUnderReceive.Load(),
				"the data client was closed while the receive goroutine was blocked in Receive")
			assertClosed(t, tc.data, true, "data client")
			assert.Equal(t, tc.immutable, tc.control.sentImmutable(),
				"request to make the configuration immutable sent")
			if tc.wantErrors {
				assert.NotEmpty(t, r.errors(), "Run should report the failure")
			} else {
				assert.Empty(t, r.errors(), "Run should not report errors")
			}
		})
	}
}

// TestStopReceiverWithoutReporter checks that the closed stop channel and the
// wake-up from stopReceiver alone stop the receive goroutine.
func TestStopReceiverWithoutReporter(t *testing.T) {
	dataMock := NewMock().closeLikeKernel()
	ms, stop, _ := startReceiver(t, &libaudit.AuditClient{Netlink: dataMock}, multicastConfig())
	require.Eventually(t, func() bool { return dataMock.blocked.Load() == 1 },
		5*time.Second, time.Millisecond, "the receive goroutine should block in Receive")

	stopReceiverAndWait(t, ms, stop)

	assert.False(t, dataMock.closedUnderReceive.Load(),
		"the data client was closed while the receive goroutine was blocked in Receive")
	assertClosed(t, dataMock, true, "data client")
}

// A request sent on the data socket must make a reader blocked in recvfrom
// return, which is what stopReceiver relies on. This needs no privileges: the
// kernel refuses the requests, and its refusal is delivered to the socket.
//
// The mocks take that wake-up for granted, so this is the test of it and it
// should run wherever it can. initClient asks the kernel to enable auditing,
// though, so without -audit the test runs only if the kernel refuses requests
// from this process and it cannot change the audit configuration.
func TestStopReceiverWakesBlockedReader(t *testing.T) {
	client, err := libaudit.NewAuditClient(nil)
	if !*audit {
		if err != nil {
			t.Skipf("-audit was not specified and there is no audit netlink socket: %v", err)
		}
		if !auditRequestsRefused(t) {
			client.Close()
			t.Skip("-audit was not specified and this process can change the audit configuration")
		}
	}
	require.NoError(t, err, "audit netlink socket")
	if *audit {
		restoreAuditEnabled(t)
	}

	// The socket is not subscribed to anything, so only a reply wakes it.
	ms, stop, _ := startReceiver(t, client, multicastConfig())
	time.Sleep(200 * time.Millisecond) // let the goroutine block in recvfrom
	select {
	case <-ms.receiverDone:
		t.Fatal("the receive goroutine returned before it was stopped")
	default:
	}

	stopReceiverAndWait(t, ms, stop)
}

// maintain delivers the events it evicts to the same channel as the receive
// goroutine. It can be in the middle of that when the metricset is stopped,
// typically blocked because the output is stalled, and it must be able to
// finish. A send on a channel that the receive goroutine closed meanwhile
// panics, which takes the whole process down and this test binary with it. So
// the receive goroutine must leave the channel open, which is what is checked.
func TestStopReceiverWhileMaintainDelivers(t *testing.T) {
	// Events that stay incomplete, so that only maintain delivers them.
	const events = 20
	dataMock := NewMock().closeLikeKernel()
	for i := range events {
		dataMock.returnMessage(fmt.Sprintf("type=SYSCALL msg=audit(1492752522.985:%d): "+
			"arch=c000003e syscall=59 success=yes exit=0 items=2 pid=10043 comm=\"uname\"", 1001+i))
	}
	config := multicastConfig()
	config.StreamBufferQueueSize = 0 // no room, as when the output is stalled
	config.ReassemblerTimeout = 10 * time.Millisecond
	ms, stop, out := startReceiver(t, &libaudit.AuditClient{Netlink: dataMock}, config)

	// Take one event. maintain is then blocked delivering the next one.
	select {
	case <-out:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for maintain to deliver an evicted event")
	}

	stopReceiverAndWait(t, ms, stop)

	// The receive goroutine has returned. An event may still arrive from
	// maintain, but the channel must not be closed.
	select {
	case _, open := <-out:
		assert.True(t, open, "the events channel was closed while maintain can still send on it")
	case <-time.After(100 * time.Millisecond):
	}
}

const restartMarker = "auditd-restart-test"

// markedReporter counts the events that carry restartMarker.
type markedReporter struct {
	done   chan struct{}
	marked atomic.Int64
}

func (r *markedReporter) Done() <-chan struct{} { return r.done }
func (r *markedReporter) Error(error) bool      { return true }
func (r *markedReporter) Event(e mb.Event) bool {
	if strings.Contains(fmt.Sprint(e), restartMarker) {
		r.marked.Add(1)
	}
	return true
}

// A multicast metricset that is stopped and started again in the same process,
// as a module reload or a restart of the Beat receiver does, must leave no
// reader behind. A reader left behind takes records from the new instance.
// This needs root.
func TestMulticastRestart(t *testing.T) {
	if !*audit {
		t.Skip("-audit was not specified")
	}
	if !hasMulticastSupport() {
		t.Skip("no multicast support")
	}

	control, err := libaudit.NewAuditClient(nil)
	require.NoError(t, err, "audit control client")
	status, err := control.GetStatus()
	require.NoError(t, err, "audit status")
	t.Cleanup(func() {
		if status.Enabled == 0 {
			_ = control.SetEnabled(false, libaudit.NoWait)
		}
		control.Close()
	})

	start := func() (*MetricSet, *markedReporter, func()) {
		c := map[string]any{
			"module":              "auditd",
			"socket_type":         "multicast",
			"include_raw_message": true,
		}
		ms, ok := mbtest.NewPushMetricSetV2WithRegistry(t, c, ab.Registry).(*MetricSet)
		require.True(t, ok, "expected an auditd MetricSet")
		r := &markedReporter{done: make(chan struct{})}
		returned := runInBackground(ms, r)
		return ms, r, func() {
			close(r.done)
			waitFor(t, returned, "Run to return")
		}
	}

	first, _, stopFirst := start()
	time.Sleep(300 * time.Millisecond) // let the receive goroutine block in recvfrom
	stopFirst()
	assertReceiverReturned(t, first, "Run")

	_, r, stopSecond := start()
	defer stopSecond()
	// The second instance has enabled auditing by now. The kernel logs a
	// record for that request, which wakes a reader left by the first one.
	time.Sleep(time.Second)

	// User-space records, one event each.
	const total = 200
	nl, err := libaudit.NewNetlinkClient(syscall.NETLINK_AUDIT, 0, nil, nil)
	require.NoError(t, err, "netlink client")
	defer nl.Close()
	for i := range total {
		_, err := nl.Send(syscall.NetlinkMessage{
			Header: syscall.NlMsghdr{Type: uint16(auparse.AUDIT_TRUSTED_APP), Flags: syscall.NLM_F_REQUEST},
			Data:   []byte(fmt.Sprintf("op=%s seq=%d\x00", restartMarker, i)),
		})
		require.NoError(t, err, "sending user record %d", i)
		time.Sleep(2 * time.Millisecond)
	}

	// A user-space record is a complete event on its own. The reassembler
	// holds it back only while an older event is incomplete, which ends
	// when the reassembler timeout expires at the latest.
	assert.Eventually(t, func() bool { return r.marked.Load() == total },
		10*time.Second, 100*time.Millisecond, "the second instance should report every record")
	assert.EqualValues(t, total, r.marked.Load(), "records reported by the second instance")
}

// runInBackground calls ms.Run in a goroutine and returns a channel that is
// closed when it returns.
func runInBackground(ms *MetricSet, r mb.PushReporterV2) <-chan struct{} {
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		ms.Run(r)
	}()
	return returned
}

// multicastConfig returns the default configuration with a multicast socket,
// for which initClient sends one request and waits for nothing.
func multicastConfig() Config {
	config := defaultConfig
	config.SocketType = multicast
	return config
}

// startReceiver starts the receive goroutine of a metricset that has nothing
// but a data client. It returns the metricset, the channel that stops the
// goroutine, and the channel that events are delivered to.
func startReceiver(t *testing.T, client *libaudit.AuditClient, config Config) (*MetricSet, chan struct{}, <-chan []*auparse.AuditMessage) {
	t.Helper()
	ms := &MetricSet{
		log:    logptest.NewTestingLogger(t, ""),
		client: client,
		config: config,
	}
	stop := make(chan struct{})
	out, err := ms.receiveEvents(stop)
	require.NoError(t, err, "receiveEvents")
	return ms, stop, out
}

// stopReceiverAndWait calls stopReceiver and fails the test unless it returns
// within a second with the receive goroutine gone. That is well under
// receiverStopTimeout, so it passes only if the reader was woken.
func stopReceiverAndWait(t *testing.T, ms *MetricSet, stop chan struct{}) {
	t.Helper()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		close(stop)
		ms.stopReceiver()
	}()
	waitFor(t, stopped, "stopReceiver to return")
	assertReceiverReturned(t, ms, "stopReceiver")
}

// assertReceiverReturned fails the test if the receive goroutine was never
// started or is still running. caller names what has just returned.
func assertReceiverReturned(t *testing.T, ms *MetricSet, caller string) {
	t.Helper()
	require.NotNil(t, ms.receiverDone, "the receive goroutine should have been started")
	select {
	case <-ms.receiverDone:
	default:
		t.Errorf("%s returned while the receive goroutine was still running", caller)
	}
}

// restoreAuditEnabled restores the audit_enabled setting when the test ends.
// It does nothing if the status cannot be read.
func restoreAuditEnabled(t *testing.T) {
	t.Helper()
	control, err := libaudit.NewAuditClient(nil)
	require.NoError(t, err, "audit control client")
	status, err := control.GetStatus()
	if err != nil {
		control.Close()
		return
	}
	t.Cleanup(func() {
		if status.Enabled == 0 {
			_ = control.SetEnabled(false, libaudit.NoWait)
		}
		control.Close()
	})
}

// auditRequestsRefused reports whether the kernel refuses audit requests from
// this process, as it does without CAP_AUDIT_CONTROL and outside the initial
// user and PID namespaces. Reading the status and changing the configuration
// are subject to the same check.
func auditRequestsRefused(t *testing.T) bool {
	t.Helper()
	probe, err := libaudit.NewAuditClient(nil)
	require.NoError(t, err, "audit netlink socket")
	defer probe.Close()
	_, err = probe.GetStatus()
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ECONNREFUSED)
}
