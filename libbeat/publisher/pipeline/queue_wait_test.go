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

package pipeline

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func TestWaitForForceClosedQueue(t *testing.T) {
	t.Run("returns as soon as the queue is done", func(t *testing.T) {
		logger, observedLogs := logptest.NewTestingLoggerWithObserver(t, "")
		queueDone := make(chan struct{})
		close(queueDone)

		// The grace period is far longer than the test's time limit, so the
		// call can only return in time if it noticed queueDone.
		returned := make(chan struct{})
		go func() {
			waitForForceClosedQueue(logger, queueDone, time.Hour)
			close(returned)
		}()

		select {
		case <-returned:
		case <-time.After(10 * time.Second):
			t.Fatal("waitForForceClosedQueue did not return after the queue was done")
		}
		assert.Zero(t, observedLogs.Len(), "no warning when the queue finishes in time")
	})

	t.Run("gives up and warns when the queue is stuck", func(t *testing.T) {
		logger, observedLogs := logptest.NewTestingLoggerWithObserver(t, "")
		// queueDone is never closed, as when an ACK callback never returns.
		queueDone := make(chan struct{})

		waitForForceClosedQueue(logger, queueDone, 10*time.Millisecond)

		assert.Equal(t, 1, observedLogs.FilterMessageSnippet("still running an ACK callback").Len(),
			"a stuck queue must be reported")
	})
}

// stuckACKCallback is a producer ACK callback that does not return until the
// test ends. It stands in for an input whose callback hangs, for example
// while writing to a store that has already stopped.
type stuckACKCallback struct {
	started     chan struct{}
	startedOnce sync.Once
	release     chan struct{}
}

func newStuckACKCallback(t *testing.T) *stuckACKCallback {
	callback := &stuckACKCallback{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	// Let the callback return when the test ends, so its goroutine exits.
	t.Cleanup(func() { close(callback.release) })
	return callback
}

func (callback *stuckACKCallback) ack(int) {
	callback.startedOnce.Do(func() { close(callback.started) })
	<-callback.release
}

func (callback *stuckACKCallback) waitUntilRunning(t *testing.T) {
	t.Helper()
	select {
	case <-callback.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the ACK callback was never called")
	}
}

// testForceCloseGracePeriod replaces the default grace period in tests, so
// tests that wait for it to run out finish quickly.
const testForceCloseGracePeriod = 100 * time.Millisecond

// requireFinishesAfterGracePeriod runs shutdown and checks that it returns,
// and that it waited the full grace period for the stuck callback first.
func requireFinishesAfterGracePeriod(t *testing.T, gracePeriod time.Duration, shutdown func()) {
	t.Helper()
	finished := make(chan struct{})
	start := time.Now()
	go func() {
		shutdown()
		close(finished)
	}()

	select {
	case <-finished:
	case <-time.After(gracePeriod + 10*time.Second):
		t.Fatal("shutdown hung on a stuck ACK callback")
	}
	assert.GreaterOrEqual(t, time.Since(start), gracePeriod,
		"shutdown should wait the grace period for the callback before giving up")
}
