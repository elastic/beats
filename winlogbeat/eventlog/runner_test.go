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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/winlogbeat/checkpoint"
)

// TestRunResetsReadBackoffAfterReadWithRecords verifies that a read that
// returns records resets the read backoff. A later read error must wait for
// the initial delay, not for the delay that earlier errors built up. An empty
// read must not reset the backoff.
func TestRunResetsReadBackoffAfterReadWithRecords(t *testing.T) {
	errRead := errors.New("recoverable read error")

	originalIsRecoverable := isRecoverable
	isRecoverable = func(err error, _ bool) bool {
		return errors.Is(err, errRead)
	}
	defer func() { isRecoverable = originalIsRecoverable }()

	// No time is spent because the wait function returns at once.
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

type noOpPublisher struct{}

func (noOpPublisher) Publish([]Record) error {
	return nil
}

type noOpStatusReporter struct{}

func (noOpStatusReporter) UpdateStatus(status.Status, string) {}
