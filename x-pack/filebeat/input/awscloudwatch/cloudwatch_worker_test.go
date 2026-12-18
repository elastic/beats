// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awscloudwatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	publishertest "github.com/elastic/beats/v7/libbeat/publisher/testing"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func TestLastSyncCheckpointAfterPageFailure(t *testing.T) {
	t.Run("retry service unavailable", func(t *testing.T) {
		testLastSyncCheckpointAfterPageFailure(t, true)
	})
	t.Run("stop on access denied", func(t *testing.T) {
		testLastSyncCheckpointAfterPageFailure(t, false)
	})
}

func testLastSyncCheckpointAfterPageFailure(t *testing.T, retryable bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := defaultConfig()
	cfg.StartPosition = lastSync
	cfg.LogGroupName = "test-group"
	cfg.ScanFrequency = time.Millisecond
	cfg.APISleep = 0
	log := logptest.NewTestingLogger(t, "test")
	store := createTestInputStore()
	t.Cleanup(store.Close)
	handler, err := newStateHandler(log, cfg, store, "test-input")
	require.NoError(t, err, "create state handler")
	t.Cleanup(handler.Close)

	previousCheckpoint := time.UnixMilli(1000)
	failedScanEnd := time.UnixMilli(2000)
	require.NoError(t, handler.storeState(storableState{LastSyncEpoch: previousCheckpoint.UnixMilli()}), "seed the last successful scan")

	retryStarted := make(chan struct{})
	resumeRetry := make(chan struct{})
	nextScanStarted := make(chan struct{})
	requests := 0
	svc := cloudwatchlogs.New(cloudwatchlogs.Options{
		Region:      "us-east-1",
		Credentials: awssdk.AnonymousCredentials{},
		Retryer:     awssdk.NopRetryer{},
		HTTPClient: cloudWatchHTTPClientFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			var page struct {
				StartTime int64  `json:"startTime"`
				EndTime   int64  `json:"endTime"`
				NextToken string `json:"nextToken"`
			}
			assert.NoError(t, json.NewDecoder(req.Body).Decode(&page), "decode the CloudWatch request")
			code := http.StatusOK
			var body string
			switch requests {
			case 1, 3:
				assert.Equal(t, previousCheckpoint.UnixMilli(), page.StartTime, "scan must start at the last successful checkpoint")
				assert.Equal(t, failedScanEnd.UnixMilli(), page.EndTime, "retry must use the original scan end")
				assert.Empty(t, page.NextToken, "scan starts from the first page")
				if requests == 3 {
					close(retryStarted)
					select {
					case <-resumeRetry:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				body = `{"nextToken":"second-page","events":[{"eventId":"first-event","timestamp":1500,"ingestionTime":1500,"message":"first page","logStreamName":"test-stream"}]}`
			case 2:
				assert.Equal(t, "second-page", page.NextToken, "fail the second page of the original scan")
				if retryable {
					code = http.StatusServiceUnavailable
					body = `{"__type":"ServiceUnavailableException","message":"test page failure"}`
				} else {
					code = http.StatusForbidden
					body = `{"__type":"AccessDeniedException","message":"test page denied"}`
				}
			case 4:
				assert.Equal(t, "second-page", page.NextToken, "read the missed page on retry")
				body = `{"events":[{"eventId":"second-event","timestamp":1600,"ingestionTime":1600,"message":"second page","logStreamName":"test-stream"}]}`
			default:
				assert.Equal(t, failedScanEnd.UnixMilli(), page.StartTime, "the next scan must follow the recovered window")
				close(nextScanStarted)
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	})
	pipeline := publishertest.FakeConnector{ConnectFunc: func(cfg beat.ClientConfig) (beat.Client, error) {
		return &publishertest.FakeClient{PublishFunc: func(event beat.Event) {
			cfg.EventListener.AddEvent(event, true)
			cfg.EventListener.ACKEvents(1)
		}}, nil
	}}
	poller := newCloudwatchPoller(log, nil, "us-east-1", cfg, handler, v2.Context{})
	done := make(chan struct{})
	var pollErr error
	go func() {
		defer close(done)
		scanEnd := failedScanEnd
		pollErr = poller.run(ctx, svc, pipeline, []string{cfg.LogGroupName}, func() time.Time {
			now := scanEnd
			scanEnd = scanEnd.Add(time.Minute)
			return now
		})
	}()
	defer func() {
		cancel()
		<-done
	}()

	if !retryable {
		select {
		case <-done:
		case <-retryStarted:
			t.Fatal("worker retried after access was denied")
		case <-ctx.Done():
			t.Fatal("poller did not stop after access was denied")
		}
		require.ErrorContains(t, pollErr, "AccessDeniedException", "surface the permanent AWS error")
		assert.Equal(t, 2, requests, "poller must stop after the failed second page")
		assert.Equal(t, uint64(1), poller.metrics.cloudwatchEventsCreatedTotal.Get(), "the first page must have produced an event")
		state, err := handler.GetState()
		require.NoError(t, err, "read the checkpoint after the permanent failure")
		assert.Equal(t, previousCheckpoint.UnixMilli(), state.LastSyncEpoch, "the incomplete scan must not advance the checkpoint")
		return
	}

	select {
	case <-retryStarted:
	case <-ctx.Done():
		t.Fatal("worker did not retry after the page failure")
	}
	require.Equal(t, uint64(1), poller.metrics.cloudwatchEventsCreatedTotal.Get(), "the first page must have produced an event")
	// The state handler must finish any preceding checkpoint update before it can
	// accept another registration.
	handler.WorkRegister(failedScanEnd.Add(time.Hour).UnixMilli(), 1)
	state, err := handler.GetState()
	require.NoError(t, err, "read the persisted checkpoint used by lastSync")
	require.Equal(t, previousCheckpoint.UnixMilli(), state.LastSyncEpoch, "lastSync must not skip the unread pages of a failed scan on restart")

	close(resumeRetry)
	select {
	case <-nextScanStarted:
	case <-ctx.Done():
		t.Fatal("worker did not move on after recovering the failed scan")
	}
	assert.Equal(t, uint64(3), poller.metrics.cloudwatchEventsCreatedTotal.Get(), "retry must publish both the first page and the missed page")
	handler.WorkRegister(failedScanEnd.Add(2*time.Hour).UnixMilli(), 1)
	state, err = handler.GetState()
	require.NoError(t, err, "read the checkpoint after the successful retry")
	assert.Equal(t, failedScanEnd.UnixMilli(), state.LastSyncEpoch, "the recovered scan must advance the checkpoint")
}

type cloudWatchHTTPClientFunc func(*http.Request) (*http.Response, error)

func (f cloudWatchHTTPClientFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAckTracker(t *testing.T) {
	t.Run("Simple run - increase and wait", func(t *testing.T) {
		tracker := newACKTracker()

		tracker.increaseAck(10)

		select {
		case <-time.After(100 * time.Millisecond):
			t.Errorf("timed out waiting for acks")
		case <-tracker.waitFor(10):
			// test completed
		}
	})

	t.Run("Tracker can be reused for zero or more values", func(t *testing.T) {
		tracker := newACKTracker()

		go func() {
			tracker.increaseAck(0)
			tracker.increaseAck(5)
			tracker.increaseAck(0)
		}()

		// validate first with 0 value
		select {
		case <-time.After(100 * time.Millisecond):
			t.Errorf("wait failed, increments did not get acknowledged")
		case <-tracker.waitFor(0):
			// validated
		}

		// validate second 5 ack
		select {
		case <-time.After(100 * time.Millisecond):
			t.Errorf("wait failed, increments did not get acknowledged")
		case <-tracker.waitFor(5):
			// validated
		}

		// validate final 0 value
		select {
		case <-time.After(100 * time.Millisecond):
			t.Errorf("wait failed, increments did not get acknowledged")
		case <-tracker.waitFor(0):
			// validated
		}

	})

	t.Run("increments should not get blocked even if wait is not called", func(t *testing.T) {
		tracker := newACKTracker()
		done := make(chan any)

		go func() {
			tracker.increaseAck(1)
			tracker.increaseAck(1)

			close(done)
		}()

		// delay the wait call
		<-time.After(200 * time.Millisecond)

		// verify increments are shutdown
		select {
		case <-time.After(50 * time.Millisecond):
			t.Errorf("increments have not completed")
		case <-done:
			// increments are complete
		}

		// verify count is tracked
		select {
		case <-time.After(50 * time.Millisecond):
			t.Errorf("wait must be completed, but failed")
		case <-tracker.waitFor(2):
			// wait complete
		}
	})
}

type filterLogEventsTestCase struct {
	name       string
	logGroupId string
	startTime  time.Time
	endTime    time.Time
	expected   *cloudwatchlogs.FilterLogEventsInput
}

func TestFilterLogEventsInput(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2024-07-12T13:00:00+00:00")
	id := "myLogGroup"

	testCases := []filterLogEventsTestCase{
		{
			name:       "StartPosition: beginning, first iteration",
			logGroupId: id,
			// The zero value of type time.Time{} is January 1, year 1, 00:00:00.000000000 UTC
			// Events with a timestamp before the time - January 1, 1970, 00:00:00 UTC are not returned by AWS API
			// make sure zero value of time.Time{} was converted
			startTime: time.Time{},
			endTime:   now,
			expected: &cloudwatchlogs.FilterLogEventsInput{
				LogGroupIdentifier: awssdk.String(id),
				StartTime:          awssdk.Int64(0),
				EndTime:            awssdk.Int64(1720789200000),
			},
		},
	}
	for _, test := range testCases {
		cw := cwWorker{
			log: logp.NewLogger("test"),
		}
		result := cw.constructFilterLogEventsInput(test.startTime, test.endTime, test.logGroupId)
		assert.Equal(t, test.expected, result)
	}

}
