// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awscloudwatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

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

type noopStatusReporter struct{}

func (noopStatusReporter) UpdateStatus(_ status.Status, _ string) {}

type testAckPipeline struct {
	mu     sync.Mutex
	events []beat.Event
}

func (p *testAckPipeline) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	return &testAckClient{pipeline: p, listener: cfg.EventListener}, nil
}

func (p *testAckPipeline) Connect() (beat.Client, error) {
	return p.ConnectWith(beat.ClientConfig{})
}

func (*testAckPipeline) Disconnect(context.Context) error { return nil }

func (p *testAckPipeline) Events() []beat.Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]beat.Event(nil), p.events...)
}

type testAckClient struct {
	pipeline *testAckPipeline
	listener beat.EventListener
}

func (c *testAckClient) Publish(e beat.Event) {
	c.pipeline.mu.Lock()
	c.pipeline.events = append(c.pipeline.events, e)
	c.pipeline.mu.Unlock()
	if c.listener != nil {
		c.listener.AddEvent(e, true)
		c.listener.ACKEvents(1)
	}
}

func (c *testAckClient) PublishAll(es []beat.Event) {
	for _, e := range es {
		c.Publish(e)
	}
}

func (*testAckClient) Close() error { return nil }

func TestCWWorkerFailedWindowNotMarkedComplete(t *testing.T) {
	t.Run("partial pages published before error are acked and state does not advance", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{
					"events": [
						{"eventId": "1", "logStreamName": "stream-1", "ingestionTime": 1000, "message": "first", "timestamp": 1000},
						{"eventId": "2", "logStreamName": "stream-1", "ingestionTime": 2000, "message": "second", "timestamp": 2000}
					],
					"nextToken": "page-2"
				}`))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"__type":"ServiceUnavailableException","message":"boom"}`))
		}))
		defer srv.Close()

		svc := cloudwatchlogs.New(cloudwatchlogs.Options{
			Region:       "us-east-1",
			BaseEndpoint: awssdk.String(srv.URL),
			Credentials:  credentials.NewStaticCredentialsProvider("ak", "sk", ""),
			RetryMaxAttempts: 1,
		})

		logger := logp.NewLogger("test")
		cfg := defaultConfig()
		cfg.APISleep = 0
		cfg.LogGroupARN = "arn:aws:logs:us-east-1:123456789012:log-group:test"

		st, err := newStateHandler(logger, cfg, createTestInputStore(), "test-id")
		require.NoError(t, err)
		defer st.Close()

		pipe := &testAckPipeline{}
		worker, err := newCWWorker(cfg, "us-east-1", newInputMetrics(monitoring.NewRegistry()), noopStatusReporter{}, svc, pipe, logger)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		workReq := make(chan struct{})
		workRsp := make(chan workResponse, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker.Start(ctx, workReq, workRsp, st)
		}()

		endTime := time.UnixMilli(5000)
		st.WorkRegister(endTime.UnixMilli(), 1)
		<-workReq
		workRsp <- workResponse{
			logGroupId: "test",
			startTime:  time.UnixMilli(0),
			endTime:    endTime,
		}

		// Wait until worker finishes the failed window and requests the next unit of work.
		select {
		case <-workReq:
			cancel()
			workRsp <- workResponse{}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for worker to finish failed window")
		}
		<-done

		// Give backgroundRunner a chance to process any unexpected WorkComplete call.
		time.Sleep(50 * time.Millisecond)

		state, err := st.GetState()
		require.NoError(t, err)
		assert.Equal(t, int64(0), state.LastSyncEpoch, "failed window must not advance saved LastSyncEpoch")

		// Both events from page 1 must have been published and acknowledged.
		assert.Equal(t, 2, len(pipe.Events()))
	})

	t.Run("successful window marks work complete and advances state", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"events": [
					{"eventId": "1", "logStreamName": "stream-1", "ingestionTime": 1000, "message": "ok", "timestamp": 1000}
				]
			}`))
		}))
		defer srv.Close()

		svc := cloudwatchlogs.New(cloudwatchlogs.Options{
			Region:           "us-east-1",
			BaseEndpoint:     awssdk.String(srv.URL),
			Credentials:      credentials.NewStaticCredentialsProvider("ak", "sk", ""),
			RetryMaxAttempts: 1,
		})

		logger := logp.NewLogger("test")
		cfg := defaultConfig()
		cfg.APISleep = 0
		cfg.LogGroupARN = "arn:aws:logs:us-east-1:123456789012:log-group:test"

		st, err := newStateHandler(logger, cfg, createTestInputStore(), "test-id")
		require.NoError(t, err)
		defer st.Close()

		pipe := &testAckPipeline{}
		worker, err := newCWWorker(cfg, "us-east-1", newInputMetrics(monitoring.NewRegistry()), noopStatusReporter{}, svc, pipe, logger)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		workReq := make(chan struct{})
		workRsp := make(chan workResponse, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker.Start(ctx, workReq, workRsp, st)
		}()

		endTime := time.UnixMilli(5000)
		st.WorkRegister(endTime.UnixMilli(), 1)
		<-workReq
		workRsp <- workResponse{
			logGroupId: "test",
			startTime:  time.UnixMilli(0),
			endTime:    endTime,
		}

		select {
		case <-workReq:
			cancel()
			workRsp <- workResponse{}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for worker to finish successful window")
		}
		<-done

		require.Eventually(t, func() bool {
			state, err := st.GetState()
			return err == nil && state.LastSyncEpoch == endTime.UnixMilli()
		}, 2*time.Second, 10*time.Millisecond)
	})
}
