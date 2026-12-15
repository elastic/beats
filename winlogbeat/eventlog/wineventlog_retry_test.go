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

//go:build windows

package eventlog

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func TestRenderNoEventRetryCounter(t *testing.T) {
	l := &winEventLog{}

	assert.Equal(t, 1, l.incrementRenderNoEventRetry("bookmark-1"))
	assert.Equal(t, 2, l.incrementRenderNoEventRetry("bookmark-1"))
	assert.Equal(t, 1, l.incrementRenderNoEventRetry("bookmark-2"))
	assert.Equal(t, 2, l.incrementRenderNoEventRetry("bookmark-2"))

	l.resetRenderNoEventRetry()
	assert.Equal(t, 1, l.incrementRenderNoEventRetry("bookmark-2"))
}

func TestRenderNoEventRetryCounterEmptyBookmark(t *testing.T) {
	l := &winEventLog{}

	assert.Equal(t, 1, l.incrementRenderNoEventRetry(""))
	assert.Equal(t, 2, l.incrementRenderNoEventRetry(""))
}

func TestGapRetryCounter(t *testing.T) {
	l := &winEventLog{}

	assert.Equal(t, 1, l.incrementGapRetry("Application:100:102"))
	assert.Equal(t, 2, l.incrementGapRetry("Application:100:102"))
	assert.Equal(t, 1, l.incrementGapRetry("Application:102:110"))
	assert.Equal(t, 2, l.incrementGapRetry("Application:102:110"))

	l.resetGapRetry()
	assert.Equal(t, 1, l.incrementGapRetry("Application:102:110"))
}

func TestRenderNoEventRetryKey(t *testing.T) {
	t.Run("uses bookmark when present", func(t *testing.T) {
		err := &renderNoEventError{bookmark: "bookmark-1"}
		assert.Equal(t, "bookmark-1", err.RetryKey())
	})

	t.Run("falls back when bookmark missing", func(t *testing.T) {
		err := &renderNoEventError{cause: assert.AnError}
		assert.Contains(t, err.RetryKey(), "no-bookmark:")
	})
}

func TestShouldDetectGap(t *testing.T) {
	prevRecordID := uint64(100)
	currentRecordID := uint64(105)

	t.Run("no previous record", func(t *testing.T) {
		l := &winEventLog{config: config{Name: "Security"}}
		assert.False(t, l.shouldDetectGap(0, currentRecordID))
	})

	t.Run("no gap", func(t *testing.T) {
		l := &winEventLog{config: config{Name: "Security"}}
		assert.False(t, l.shouldDetectGap(prevRecordID, prevRecordID+1))
	})

	t.Run("regular channel detects gap", func(t *testing.T) {
		l := &winEventLog{config: config{Name: "Security"}}
		assert.True(t, l.shouldDetectGap(prevRecordID, currentRecordID))
	})

	t.Run("file input skips gap detection", func(t *testing.T) {
		l := &winEventLog{file: true, config: config{Name: "Security"}}
		assert.False(t, l.shouldDetectGap(prevRecordID, currentRecordID))
	})

	t.Run("archive file skips gap detection", func(t *testing.T) {
		l := &winEventLog{config: config{Name: "Security"}, archive: &archiveRead{path: `C:\Archive-Security.evtx`}}
		assert.False(t, l.shouldDetectGap(prevRecordID, currentRecordID), "a retry cannot fill a gap in an archive file")
	})

	t.Run("forwarded channel skips gap detection", func(t *testing.T) {
		l := &winEventLog{config: config{Name: "ForwardedEvents"}}
		assert.False(t, l.shouldDetectGap(prevRecordID, currentRecordID))
	})

	t.Run("forwarded flag skips gap detection", func(t *testing.T) {
		forwarded := true
		l := &winEventLog{config: config{Name: "Security", Forwarded: &forwarded}}
		assert.False(t, l.shouldDetectGap(prevRecordID, currentRecordID))
	})

	t.Run("custom xml_query skips gap detection", func(t *testing.T) {
		l := &winEventLog{config: config{Name: "Application", XMLQuery: "<QueryList></QueryList>"}}
		assert.False(t, l.shouldDetectGap(prevRecordID, currentRecordID), "filtered XML queries may omit record IDs; gaps are expected")
	})
}

// TestDropPoisonEventWithoutBookmark checks that the record number is cleared
// when an event is dropped and its bookmark is not known. With the old
// number, the next record is reported as a gap and the reader is opened again
// before the dropped event, without end.
func TestDropPoisonEventWithoutBookmark(t *testing.T) {
	l := &winEventLog{log: logptest.NewTestingLogger(t, ""), config: config{Name: "Security"}}
	l.lastRead.RecordNumber = 100
	l.lastRead.Bookmark = "bookmark-100"
	poison := &renderNoEventError{cause: assert.AnError}

	for i := range renderNoEventRetryLimit {
		require.ErrorIs(t, l.handleProcessError(poison), errRenderNoEvent, "attempt %d must be retried", i+1)
		assert.Equal(t, uint64(100), l.lastRead.RecordNumber, "a retry must not change the position")
	}
	require.NoError(t, l.handleProcessError(poison), "the event must be dropped after the retries")
	assert.Zero(t, l.lastRead.RecordNumber, "the record number must be cleared")
	assert.Equal(t, "bookmark-100", l.lastRead.Bookmark, "the bookmark of the last good event must be kept")
	assert.False(t, l.shouldDetectGap(l.lastRead.RecordNumber, 102), "the record after the dropped event must not be reported as a gap")
}
