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
	"fmt"
	"io"
	"math"
	"runtime"
	"time"

	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/winlogbeat/checkpoint"
)

var (
	isRecoverable         = IsRecoverable
	openRetryInitialDelay = 5 * time.Second
	readRetryInitialDelay = 5 * time.Second
	retryMaxDelay         = time.Minute
)

type Publisher interface {
	Publish(records []Record) error
}

func Run(
	reporter status.StatusReporter,
	ctx context.Context,
	metricsRegistry *monitoring.Registry,
	api EventLog,
	evtCheckpoint checkpoint.EventLogState,
	publisher Publisher,
	log *logp.Logger,
) error {
	return run(reporter, ctx, metricsRegistry, api, evtCheckpoint, publisher, time.After, log)
}

// run is Run with the wait function as a parameter. Tests give a function
// that records the delays and does not wait.
func run(
	reporter status.StatusReporter,
	ctx context.Context,
	metricsRegistry *monitoring.Registry,
	api EventLog,
	evtCheckpoint checkpoint.EventLogState,
	publisher Publisher,
	after func(d time.Duration) <-chan time.Time,
	log *logp.Logger,
) error {
	// Pin the runner goroutine so Win32 Event Log calls execute on one OS thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	reporter.UpdateStatus(status.Starting, fmt.Sprintf("Starting to read from %s", api.Channel()))

	cancelCtx, cancelFn := context.WithCancel(ctx)
	defer cancelFn()

	// Close the event log on this same goroutine once the read loop has
	// returned, rather than asynchronously from a context-cancellation
	// callback. Closing frees native Windows Event Log handles (subscription,
	// render contexts and publisher metadata). If that happens on another
	// goroutine while a Read is rendering an event, the in-flight
	// EvtRender/EvtFormatMessage calls operate on freed handles and the
	// process crashes with an access violation (0xc0000005) during shutdown.
	// Reads are non-blocking (EvtNext uses a zero timeout) and the loop below
	// exits promptly when cancelCtx is cancelled, so closing here keeps
	// shutdown responsive without racing an active render.
	defer func() {
		if err := api.Close(); err != nil {
			log.Errorw("error while closing Windows Event Log access", "error", err)
		}
	}()

	openChannelNotFoundErrDetected := false
	logChannelNotFoundOpenRetry := func(err error) {
		if !openChannelNotFoundErrDetected {
			log.Warnw("encountered channel not found error when opening Windows Event Log, retrying", "error", err)
		} else {
			log.Debugw("encountered channel not found error when opening Windows Event Log, retrying", "error", err)
		}
		openChannelNotFoundErrDetected = true
	}

	openErrHandler := newExponentialLimitedBackoff(log, openRetryInitialDelay, retryMaxDelay, after, func(err error) bool {
		if mustIgnoreError(err, api) {
			if isChannelNotFound(err) {
				logChannelNotFoundOpenRetry(err)
			} else {
				log.Warnw("ignoring open error", "error", err, "channel", api.Channel())
			}
			return true
		}
		if !isRecoverable(err, api.IsFile()) {
			return false
		}
		reporter.UpdateStatus(status.Degraded, fmt.Sprintf("Retrying to open %s: %v", api.Channel(), err))
		if isChannelNotFound(err) {
			logChannelNotFoundOpenRetry(err)
		} else {
			log.Errorw("encountered recoverable error when opening Windows Event Log", "error", err)
		}
		return true
	})

	readErrHandler := newExponentialLimitedBackoff(log, readRetryInitialDelay, retryMaxDelay, after, func(err error) bool {
		if mustIgnoreError(err, api) {
			log.Warnw("ignoring read error", "error", err, "channel", api.Channel())
			if resetErr := api.Reset(); resetErr != nil {
				log.Errorw("error resetting Windows Event Log handle", "error", resetErr)
			}
			return true
		}
		if !isRecoverable(err, api.IsFile()) {
			return false
		}
		reporter.UpdateStatus(status.Degraded, fmt.Sprintf("Retrying to read from %s: %v", api.Channel(), err))
		log.Errorw("encountered recoverable error when reading from Windows Event Log", "error", err)
		if resetErr := api.Reset(); resetErr != nil {
			log.Errorw("error resetting Windows Event Log handle", "error", resetErr)
		}
		return true
	})

	currentCheckpoint := evtCheckpoint
runLoop:
	for cancelCtx.Err() == nil {
		openErr := api.Open(currentCheckpoint, metricsRegistry)
		if openErr != nil {
			if openErrHandler.backoff(cancelCtx, openErr) {
				continue runLoop
			}
			if cancelCtx.Err() != nil {
				break runLoop
			}
			reporter.UpdateStatus(status.Failed, fmt.Sprintf("Failed to open %s: %v", api.Channel(), openErr))
			return fmt.Errorf("failed to open Windows Event Log channel %q: %w", api.Channel(), openErr)
		}

		log.Debug("windows event log opened successfully")
		openChannelNotFoundErrDetected = false

		// read loop
		for cancelCtx.Err() == nil {
			reporter.UpdateStatus(status.Running, fmt.Sprintf("Reading from %s", api.Channel()))
			records, readErr := api.Read()

			if len(records) > 0 {
				if err := publisher.Publish(records); err != nil {
					// A stop during a publish is not a publisher failure.
					if cancelCtx.Err() != nil && errors.Is(err, context.Canceled) {
						break runLoop
					}
					reporter.UpdateStatus(status.Failed, fmt.Sprintf("Publisher error: %v", err))
					return err
				}
			}
			currentCheckpoint = api.Checkpoint()

			if readErr != nil {
				// io.EOF signals a clean end of stream (e.g. no_more_events: stop).
				if errors.Is(readErr, io.EOF) {
					log.Debugw("end of Winlog event stream reached", "error", readErr)
					break runLoop
				}

				if cancelCtx.Err() != nil {
					break runLoop
				}

				if readErrHandler.backoff(cancelCtx, readErr) {
					continue runLoop
				}

				reporter.UpdateStatus(status.Failed, fmt.Sprintf("Failed to read from %s: %v", api.Channel(), readErr))
				log.Errorw("error occurred while reading from Windows Event Log", "error", readErr)

				return readErr
			}

			if len(records) == 0 {
				select {
				case <-cancelCtx.Done():
				case <-after(time.Second):
				}
				continue
			}

			// A read that returns records shows that the reader has recovered.
			// Start the next backoff at the initial delay. Without this, each
			// later error on a long-running reader stops reading for
			// retryMaxDelay. An empty read does not reset the delay: it can
			// come between two retries of a record ID gap or a render error,
			// and those retries rely on the growing delay.
			readErrHandler.reset()
		}
	}
	reporter.UpdateStatus(status.Stopped, "")
	return nil
}

type exponentialLimitedBackoff struct {
	log              *logp.Logger
	initialDelay     time.Duration
	maxDelay         time.Duration
	currentDelay     time.Duration
	wait             func(d time.Duration) <-chan time.Time
	backoffCondition func(error) bool
}

func newExponentialLimitedBackoff(log *logp.Logger, initialDelay, maxDelay time.Duration, wait func(d time.Duration) <-chan time.Time, errCondition func(error) bool) *exponentialLimitedBackoff {
	b := &exponentialLimitedBackoff{
		log:              log,
		initialDelay:     initialDelay,
		maxDelay:         maxDelay,
		wait:             wait,
		backoffCondition: errCondition,
	}
	b.reset()
	return b
}

func (b *exponentialLimitedBackoff) backoff(ctx context.Context, err error) bool {
	if !b.backoffCondition(err) {
		b.reset()
		return false
	}
	b.log.Debugf("backing off, waiting for %v", b.currentDelay)
	select {
	case <-ctx.Done():
		return false
	case <-b.wait(b.currentDelay):
		// Calculate the next delay, doubling it but not exceeding maxDelay
		b.currentDelay = time.Duration(math.Min(float64(b.maxDelay), float64(b.currentDelay*2)))
		return true
	}
}

func (b *exponentialLimitedBackoff) reset() {
	b.currentDelay = b.initialDelay
}
