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

package eventlog

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/winlogbeat/checkpoint"
)

var errRepeatedRecordIDGap = errors.New("repeated record ID gap")

func TestRunReopensFromLatestCheckpointAfterRecoverableGap(t *testing.T) {
	const (
		originalCheckpoint = 3599
		lastBeforeGap      = 3600
		firstAfterGap      = 3636
		gapRetryLimit      = 3
	)

	restore := stubRecoverableForTest(errRepeatedRecordIDGap)
	defer restore()

	api := &replayingGapEventLog{
		t:                  t,
		lastBeforeGap:      lastBeforeGap,
		firstAfterGap:      firstAfterGap,
		gapRetryLimit:      gapRetryLimit,
		maxOpenInvocations: gapRetryLimit + 2,
	}

	err := Run(
		noOpStatusReporter{},
		context.Background(),
		monitoring.NewRegistry(),
		api,
		checkpoint.EventLogState{Name: "System", RecordNumber: originalCheckpoint},
		noOpPublisher{},
		logp.NewLogger("eventlog_runner_test"),
	)
	require.NoError(t, err)

	require.Equal(t,
		[]uint64{originalCheckpoint, lastBeforeGap, lastBeforeGap, lastBeforeGap},
		api.openedFromRecordNumbers,
		"recoverable gap retries must reopen from the latest in-memory checkpoint, not the original checkpoint")
	require.True(t, api.gapAccepted, "gap should be accepted after repeated retries")
	require.Equal(t, uint64(firstAfterGap), api.Checkpoint().RecordNumber)
}

func stubRecoverableForTest(recoverableErr error) func() {
	originalIsRecoverable := isRecoverable
	originalOpenDelay := openRetryInitialDelay
	originalReadDelay := readRetryInitialDelay
	originalMaxDelay := retryMaxDelay

	isRecoverable = func(err error, _ bool) bool {
		return errors.Is(err, recoverableErr)
	}
	openRetryInitialDelay = time.Nanosecond
	readRetryInitialDelay = time.Nanosecond
	retryMaxDelay = time.Nanosecond

	return func() {
		isRecoverable = originalIsRecoverable
		openRetryInitialDelay = originalOpenDelay
		readRetryInitialDelay = originalReadDelay
		retryMaxDelay = originalMaxDelay
	}
}

type replayingGapEventLog struct {
	t *testing.T

	checkpoint              checkpoint.EventLogState
	openedFromRecordNumbers []uint64

	lastBeforeGap uint64
	firstAfterGap uint64

	gapRetryCount      int
	gapRetryLimit      int
	gapAccepted        bool
	maxOpenInvocations int
}

func (l *replayingGapEventLog) Open(state checkpoint.EventLogState, _ *monitoring.Registry) error {
	l.openedFromRecordNumbers = append(l.openedFromRecordNumbers, state.RecordNumber)
	require.LessOrEqual(l.t, len(l.openedFromRecordNumbers), l.maxOpenInvocations,
		"gap retry loop reopened too many times without accepting the gap")

	l.checkpoint = state
	return nil
}

func (l *replayingGapEventLog) Checkpoint() checkpoint.EventLogState {
	return l.checkpoint
}

func (l *replayingGapEventLog) Read() ([]Record, error) {
	if l.gapAccepted {
		return nil, io.EOF
	}

	if l.checkpoint.RecordNumber < l.lastBeforeGap {
		// Simulate replaying a successfully processed or filtered event before
		// hitting the same gap again. winEventLog resets the gap retry counter
		// after each successful event.
		l.gapRetryCount = 0
		l.checkpoint.RecordNumber = l.lastBeforeGap
	}

	l.gapRetryCount++
	if l.gapRetryCount <= l.gapRetryLimit {
		return nil, errRepeatedRecordIDGap
	}

	l.checkpoint.RecordNumber = l.firstAfterGap
	l.gapAccepted = true
	return nil, io.EOF
}

func (l *replayingGapEventLog) Reset() error {
	return nil
}

func (l *replayingGapEventLog) Close() error {
	return nil
}

func (l *replayingGapEventLog) Name() string {
	return "System"
}

func (l *replayingGapEventLog) Channel() string {
	return "System"
}

func (l *replayingGapEventLog) IsFile() bool {
	return false
}

func (l *replayingGapEventLog) IgnoreMissingChannel() bool {
	return false
}

// TestRunResetsReadBackoffAfterReadWithRecords verifies that a read that
// returns records resets the read backoff. A later read error must wait for
// the initial delay, not for the delay that earlier errors built up. An empty
// read must not reset the backoff.
func TestRunResetsReadBackoffAfterReadWithRecords(t *testing.T) {
	errRead := errors.New("recoverable read error")

	restore := stubRecoverableForTest(errRead)
	defer restore()
	// Use the production delays. No time is spent because the wait function
	// below returns at once.
	readRetryInitialDelay = 5 * time.Second
	retryMaxDelay = time.Minute

	var delays []time.Duration
	after := func(d time.Duration) <-chan time.Time {
		delays = append(delays, d)
		fired := make(chan time.Time, 1)
		fired <- time.Time{}
		return fired
	}

	api := &scriptedReadEventLog{
		reads: []scriptedRead{
			{err: errRead},
			{}, // An empty read. It waits one second and must not reset the backoff.
			{err: errRead},
			{err: errRead},
			{records: []Record{{}}},
			{err: errRead},
			{err: io.EOF},
		},
	}

	err := run(
		noOpStatusReporter{},
		context.Background(),
		monitoring.NewRegistry(),
		api,
		checkpoint.EventLogState{Name: "System"},
		noOpPublisher{},
		after,
		logptest.NewTestingLogger(t, "eventlog_runner_test"),
	)
	require.NoError(t, err, "run must end cleanly at io.EOF")

	// The one-second entry is the wait after the empty read. The other
	// entries are backoff delays.
	require.Equal(t,
		[]time.Duration{5 * time.Second, time.Second, 10 * time.Second, 20 * time.Second, 5 * time.Second},
		delays,
		"the backoff must double on repeated read errors, also across an empty read, and start again at the initial delay after a read that returns records")
}

type scriptedRead struct {
	records []Record
	err     error
}

// scriptedReadEventLog returns a fixed sequence of Read results.
type scriptedReadEventLog struct {
	reads []scriptedRead
	next  int
}

func (l *scriptedReadEventLog) Open(_ checkpoint.EventLogState, _ *monitoring.Registry) error {
	return nil
}

func (l *scriptedReadEventLog) Checkpoint() checkpoint.EventLogState {
	return checkpoint.EventLogState{Name: "System"}
}

func (l *scriptedReadEventLog) Read() ([]Record, error) {
	if l.next >= len(l.reads) {
		return nil, io.EOF
	}
	r := l.reads[l.next]
	l.next++
	return r.records, r.err
}

func (l *scriptedReadEventLog) Reset() error               { return nil }
func (l *scriptedReadEventLog) Close() error               { return nil }
func (l *scriptedReadEventLog) Name() string               { return "System" }
func (l *scriptedReadEventLog) Channel() string            { return "System" }
func (l *scriptedReadEventLog) IsFile() bool               { return false }
func (l *scriptedReadEventLog) IgnoreMissingChannel() bool { return false }

// TestRunClosesEventLogWithoutRacingRead verifies that when the runner's
// context is cancelled while a Read is in progress, the event log is not
// closed until that Read has returned. Closing the event log frees native
// Windows Event Log handles; doing so concurrently with an in-flight
// Read/render previously caused an access violation crash during shutdown.
func TestRunClosesEventLogWithoutRacingRead(t *testing.T) {
	api := &concurrencyProbeEventLog{readStarted: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- Run(
			noOpStatusReporter{},
			ctx,
			monitoring.NewRegistry(),
			api,
			checkpoint.EventLogState{Name: "System"},
			noOpPublisher{},
			logp.NewLogger("eventlog_runner_test"),
		)
	}()

	// Cancel only once a Read is actively in progress so that a close racing
	// the read would be observable.
	<-api.readStarted
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}

	require.False(t, api.observedOverlap(), "Close must not run while a Read is in progress")
	require.True(t, api.wasClosed(), "event log must be closed when the runner returns")
}

// concurrencyProbeEventLog records whether Read and Close ever overlap.
type concurrencyProbeEventLog struct {
	mu          sync.Mutex
	reading     bool
	overlap     bool
	closed      bool
	readStarted chan struct{}
	signalOnce  sync.Once
}

func (l *concurrencyProbeEventLog) Open(_ checkpoint.EventLogState, _ *monitoring.Registry) error {
	return nil
}

func (l *concurrencyProbeEventLog) Checkpoint() checkpoint.EventLogState {
	return checkpoint.EventLogState{Name: "System"}
}

func (l *concurrencyProbeEventLog) Read() ([]Record, error) {
	l.mu.Lock()
	if l.closed {
		l.overlap = true
	}
	l.reading = true
	l.mu.Unlock()

	l.signalOnce.Do(func() { close(l.readStarted) })

	// Keep the read in progress long enough to expose a racing close.
	time.Sleep(50 * time.Millisecond)

	l.mu.Lock()
	l.reading = false
	l.mu.Unlock()
	return nil, nil
}

func (l *concurrencyProbeEventLog) Reset() error { return nil }

func (l *concurrencyProbeEventLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reading {
		l.overlap = true
	}
	l.closed = true
	return nil
}

func (l *concurrencyProbeEventLog) observedOverlap() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.overlap
}

func (l *concurrencyProbeEventLog) wasClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func (l *concurrencyProbeEventLog) Name() string               { return "System" }
func (l *concurrencyProbeEventLog) Channel() string            { return "System" }
func (l *concurrencyProbeEventLog) IsFile() bool               { return false }
func (l *concurrencyProbeEventLog) IgnoreMissingChannel() bool { return false }

type noOpPublisher struct{}

func (noOpPublisher) Publish([]Record) error {
	return nil
}

type noOpStatusReporter struct{}

func (noOpStatusReporter) UpdateStatus(status.Status, string) {}

type cancelingPublisher struct {
	cancel context.CancelFunc
	ctx    context.Context
	err    error
}

func (p cancelingPublisher) Publish(_ []Record) error {
	p.cancel()
	if p.err != nil {
		return p.err
	}
	return p.ctx.Err()
}

type statusRecorder struct {
	statuses []status.Status
}

func (r *statusRecorder) UpdateStatus(s status.Status, _ string) {
	r.statuses = append(r.statuses, s)
}

func TestRunPublishErrorOnStop(t *testing.T) {
	tests := []struct {
		name       string
		err        error // nil means return ctx.Err()
		wantFailed bool
	}{
		{name: "context canceled during stop is not a failure"},
		{name: "other publish error during stop is a failure", err: errors.New("publish failed"), wantFailed: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			api := &scriptedReadEventLog{reads: []scriptedRead{{records: []Record{{}}}, {records: []Record{{}}}}}
			rec := &statusRecorder{}

			err := Run(rec, ctx, monitoring.NewRegistry(), api,
				checkpoint.EventLogState{Name: "System"},
				cancelingPublisher{cancel: cancel, ctx: ctx, err: tc.err},
				logp.NewLogger("eventlog_runner_test"))

			require.NotEmpty(t, rec.statuses, "statuses must be reported")
			last := rec.statuses[len(rec.statuses)-1]
			if tc.wantFailed {
				require.Error(t, err, "a real publish error must be returned")
				require.Equal(t, status.Failed, last, "a real publish error must report Failed")
				return
			}
			require.NoError(t, err, "a stop during publish must not return an error")
			require.NotEqual(t, status.Failed, last, "a stop during publish must not report Failed")
		})
	}
}
