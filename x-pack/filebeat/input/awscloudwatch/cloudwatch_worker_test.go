// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awscloudwatch

import (
	"context"
	"net/http"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/logp"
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

type blockingHTTPClient struct{}

func (blockingHTTPClient) Do(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestCloudWatchAPITimeoutCancelsStalledRequests(t *testing.T) {
	svc := cloudwatchlogs.New(cloudwatchlogs.Options{
		Region:           "us-east-1",
		BaseEndpoint:     awssdk.String("http://cloudwatch.invalid"),
		Credentials:      credentials.NewStaticCredentialsProvider("k", "s", ""),
		HTTPClient:       blockingHTTPClient{},
		RetryMaxAttempts: 1,
	})

	t.Run("FilterLogEvents respects api_timeout", func(t *testing.T) {
		cw := cwWorker{
			config: config{
				APITimeout: 50 * time.Millisecond,
			},
			log: logp.NewLogger("test"),
			svc: svc,
		}
		start := time.Now()
		_, err := cw.getLogEventsFromCloudWatch(context.Background(), "my-log-group", time.Now().Add(-time.Minute), time.Now())
		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 2*time.Second)
	})

	t.Run("DescribeLogGroups respects api_timeout", func(t *testing.T) {
		start := time.Now()
		_, err := getLogGroupNames(context.Background(), svc, "/aws/test", false, 50*time.Millisecond)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 2*time.Second)
	})
}
