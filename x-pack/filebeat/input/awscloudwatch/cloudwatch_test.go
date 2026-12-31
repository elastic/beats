// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awscloudwatch

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

type clock struct {
	time time.Time
}

func (c *clock) now() time.Time {
	return c.time
}

type receiveTestStep struct {
	expected []workResponse
	nextTime time.Time
}

type receiveTestCase struct {
	name            string
	logGroupIDs     []string
	configOverrides func(*config)
	startTime       time.Time
	steps           []receiveTestStep
}

func TestReceive(t *testing.T) {
	// We use a mocked clock so scan frequency can be any positive value.
	const defaultScanFrequency = time.Microsecond
	t0 := time.Unix(0, 0)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Hour)
	testCases := []receiveTestCase{
		{
			name:        "Default config with one log group",
			logGroupIDs: []string{"a"},
			startTime:   t1,
			steps: []receiveTestStep{
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t0, endTime: t1},
					},
					nextTime: t2,
				},
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t1, endTime: t2},
					},
					nextTime: t3,
				},
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t2, endTime: t3},
					},
				},
			},
		},
		{
			name:        "Default config with two log groups",
			logGroupIDs: []string{"a", "b"},
			startTime:   t1,
			steps: []receiveTestStep{
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t0, endTime: t1},
					},
					nextTime: t2,
				},
				{
					expected: []workResponse{
						// start/end times for the second log group should be the same
						// even though the clock has changed.
						{logGroupId: "b", startTime: t0, endTime: t1},
					},
				},
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t1, endTime: t2},
						{logGroupId: "b", startTime: t1, endTime: t2},
					},
					nextTime: t3,
				},
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t2, endTime: t3},
						{logGroupId: "b", startTime: t2, endTime: t3},
					},
				},
			},
		},
		{
			name:        "One log group with start_position: end",
			logGroupIDs: []string{"a"},
			startTime:   t1,
			configOverrides: func(c *config) {
				c.StartPosition = end
			},
			steps: []receiveTestStep{
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t1.Add(-defaultScanFrequency), endTime: t1},
					},
					nextTime: t2,
				},
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t1, endTime: t2},
					},
				},
			},
		},
		{
			name:        "Two log group with start_position: end and latency",
			logGroupIDs: []string{"a", "b"},
			startTime:   t1,
			configOverrides: func(c *config) {
				c.StartPosition = end
				c.Latency = time.Second
			},
			steps: []receiveTestStep{
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t1.Add(-defaultScanFrequency - time.Second), endTime: t1.Add(-time.Second)},
						{logGroupId: "b", startTime: t1.Add(-defaultScanFrequency - time.Second), endTime: t1.Add(-time.Second)},
					},
					nextTime: t2,
				},
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t1.Add(-time.Second), endTime: t2.Add(-time.Second)},
						{logGroupId: "b", startTime: t1.Add(-time.Second), endTime: t2.Add(-time.Second)},
					},
				},
			},
		},
		{
			name:        "Timestamp with latency for two log groups",
			logGroupIDs: []string{"a", "b"},
			startTime:   t1,
			configOverrides: func(c *config) {
				c.StartPosition = "1970-01-01T01:10:00.123456+01:00"
				c.Latency = time.Second
			},
			steps: []receiveTestStep{
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t0.UTC().Add(10*time.Minute + 124*time.Millisecond), endTime: t1.Add(-time.Second)},
						{logGroupId: "b", startTime: t0.UTC().Add(10*time.Minute + 124*time.Millisecond), endTime: t1.Add(-time.Second)},
					},
					nextTime: t2,
				},
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t1.Add(-time.Second), endTime: t2.Add(-time.Second)},
						{logGroupId: "b", startTime: t1.Add(-time.Second), endTime: t2.Add(-time.Second)},
					},
				},
			},
		},
		{
			name:        "Three log groups with latency",
			logGroupIDs: []string{"a", "b", "c"},
			startTime:   t1,
			configOverrides: func(c *config) {
				c.Latency = time.Second
			},
			steps: []receiveTestStep{
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t0, endTime: t1.Add(-time.Second)},
						{logGroupId: "b", startTime: t0, endTime: t1.Add(-time.Second)},
						{logGroupId: "c", startTime: t0, endTime: t1.Add(-time.Second)},
					},
					nextTime: t2,
				},
				{
					expected: []workResponse{
						{logGroupId: "a", startTime: t1.Add(-time.Second), endTime: t2.Add(-time.Second)},
						{logGroupId: "b", startTime: t1.Add(-time.Second), endTime: t2.Add(-time.Second)},
						{logGroupId: "c", startTime: t1.Add(-time.Second), endTime: t2.Add(-time.Second)},
					},
				},
			},
		},
	}
	for stepIndex, test := range testCases {
		clock := &clock{}
		ctx, cancel := context.WithCancel(context.Background())

		cfg := defaultConfig()
		cfg.LogGroupName = "LogGroup"

		handler, err := newStateHandler(nil, cfg, createTestInputStore(), "test-id")
		assert.Nil(t, err)

		p := &cloudwatchPoller{
			workRequestChan: make(chan struct{}),
			// Unlike the live cwPoller, we make workResponseChan unbuffered,
			// so we can guarantee that clock updates happen when cwPoller has already
			// decided on its output
			workResponseChan: make(chan workResponse),
			log:              logp.NewLogger("test"),
			stateHandler:     handler,
		}

		p.config = cfg
		p.config.ScanFrequency = defaultScanFrequency
		if test.configOverrides != nil {
			test.configOverrides(&p.config)
		}
		clock.time = test.startTime
		go p.receive(ctx, test.logGroupIDs, clock.now)
		for _, step := range test.steps {
			for i, expected := range step.expected {
				p.workRequestChan <- struct{}{}
				if i+1 == len(step.expected) && !step.nextTime.Equal(time.Time{}) {
					// On the last request of the step, we advance the clock if a
					// time is set
					clock.time = step.nextTime
				}
				response := <-p.workResponseChan
				assert.Equalf(t, expected, response, "%v: step %v response %v doesn't match", test.name, stepIndex, i)
			}
		}
		cancel()
	}
}

func TestStartPositionConfig(t *testing.T) {
	for _, tt := range []struct {
		position string
		wantErr  string
	}{
		{position: beginning},
		{position: end},
		{position: lastSync},
		{position: "2026-01-15T18:55:00Z"},
		{position: "2026-01-15T18:55:00", wantErr: "RFC 3339 timestamp"},
		{position: "1969-12-31T23:59:59.999999Z", wantErr: "at or after the Unix epoch"},
	} {
		t.Run(tt.position, func(t *testing.T) {
			raw, err := conf.NewConfigWithYAML([]byte("log_group_name: test\nregion_name: us-east-1\nstart_position: \""+tt.position+"\""), "test")
			require.NoError(t, err, "build the YAML test configuration")

			cfg := defaultConfig()
			err = raw.Unpack(&cfg)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr, "unpacking should reject an invalid start position")
				return
			}
			require.NoError(t, err, "unpacking should accept the start position")
			assert.Equal(t, tt.position, cfg.StartPosition, "unpacking should preserve the configured value")
		})
	}
}

func TestStartPositionFromFleetYAML(t *testing.T) {
	const position = "2026-01-15T18:55:00Z"
	raw, err := conf.NewConfigWithYAML([]byte("log_group_name: test\nregion_name: us-east-1\nstart_position: "+position), "test")
	require.NoError(t, err, "build a config with an unquoted timestamp as rendered by Fleet")

	cfg := defaultConfig()
	require.NoError(t, raw.Unpack(&cfg), "unpacking should accept an unquoted timestamp")
	assert.Equal(t, position, cfg.StartPosition, "unpacking should preserve the Fleet-rendered timestamp")
}

func TestReceiveWaitsForConfiguredTimestamp(t *testing.T) {
	const group = "test"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := time.Date(2026, 1, 15, 18, 55, 0, 0, time.UTC)
	cfg := defaultConfig()
	cfg.LogGroupName = group
	cfg.StartPosition = start.Format(time.RFC3339)
	cfg.ScanFrequency = time.Millisecond
	cfg.Latency = time.Minute
	log := logptest.NewTestingLogger(t, inputName)
	handler, err := newStateHandler(log, cfg, createTestInputStore(), "test-id")
	require.NoError(t, err, "create the state handler")
	defer handler.Close()
	p := newCloudwatchPoller(log, nil, "us-east-1", cfg, handler, nil)

	// On the first two clock reads, the configured start is past the
	// latency-adjusted end, including when wall time reaches the start.
	now := start.Add(-time.Minute)
	clock := func() time.Time {
		current := now
		now = now.Add(time.Minute)
		return current
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.receive(ctx, []string{group}, clock)
	}()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case p.workRequestChan <- struct{}{}:
	case <-ctx.Done():
		t.Fatal("the poller should dispatch once the adjusted end reaches the configured timestamp")
	}
	select {
	case work := <-p.workResponseChan:
		assert.Equal(t, workResponse{logGroupId: group, startTime: start, endTime: start}, work,
			"the first dispatched window should start at the configured timestamp and have valid, inclusive bounds")
	case <-ctx.Done():
		t.Fatal("the poller should send the first eligible window")
	}
}
