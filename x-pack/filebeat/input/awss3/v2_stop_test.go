// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awss3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

// These tests cover what happens to the work in progress when the input
// stops: a stop says nothing about the message or object being processed, so
// it must be neither deleted nor recorded, and it must be picked up again at
// once by whoever runs next.

func TestV2Processor_ObjectReadAfterCancelIsCancelled(t *testing.T) {
	log := logptest.NewTestingLogger(t, t.Name())
	metrics := newInputMetrics(monitoring.NewRegistry(), 1, log)
	defer metrics.Close()
	proc := newObjectProcessorV2(&fakeS3GetterV2{body: "line1\nline2\n", contentType: "text/plain"}, metrics, nil, backupConfig{})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// The input stops after the first event. A closing pipeline client
	// drops events silently, so reading the object to its end proves
	// nothing about what was published.
	n, err := proc.ProcessObject(ctx, log, newS3Event("key"), func(beat.Event) { cancel() })
	assert.Equal(t, 2, n, "the object is read to its end")
	assert.ErrorIs(t, err, context.Canceled, "an object finished after the input stopped is cancelled, not processed")
}

func TestSQSResultV2_Done(t *testing.T) {
	const maxReceiveCount = 5
	processingErr := errors.New("processing failed")

	tests := []struct {
		name    string
		err     error
		expects func(*MockSQSAPIMockRecorder, *types.Message)
	}{
		{
			// At max_receive_count, a stop would otherwise delete the
			// message as a poison pill.
			name: "stopped at max_receive_count: made visible, not deleted",
			err:  fmt.Errorf("failed processing S3 object: %w", context.Canceled),
			expects: func(m *MockSQSAPIMockRecorder, msg *types.Message) {
				m.ChangeMessageVisibility(gomock.Any(), gomock.Eq(msg), gomock.Eq(time.Duration(0))).Times(1).Return(nil)
			},
		},
		{
			name: "stopped with another record failing: made visible, not deleted",
			err:  errors.Join(&nonRetryableError{Err: processingErr}, fmt.Errorf("record 2: %w", context.Canceled)),
			expects: func(m *MockSQSAPIMockRecorder, msg *types.Message) {
				m.ChangeMessageVisibility(gomock.Any(), gomock.Eq(msg), gomock.Eq(time.Duration(0))).Times(1).Return(nil)
			},
		},
		{
			name: "failed at max_receive_count: deleted as before",
			err:  processingErr,
			expects: func(m *MockSQSAPIMockRecorder, msg *types.Message) {
				m.DeleteMessage(gomock.Any(), gomock.Eq(msg)).Times(1).Return(nil)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			sqsAPI := NewMockSQSAPI(ctrl)
			msg := &types.Message{}
			tc.expects(sqsAPI.EXPECT(), msg)

			log := logptest.NewTestingLogger(t, t.Name())
			metrics := newInputMetrics(monitoring.NewRegistry(), 1, log)
			defer metrics.Close()
			disc := newSQSDiscoveryV2(sqsDiscoveryV2Config{
				SQS:             sqsAPI,
				MaxReceiveCount: maxReceiveCount,
				Metrics:         metrics,
				Log:             log,
				Health:          newSQSHealth(&noopStatusReporter{}, log),
			})

			sqsResultV2{
				disc:         disc,
				msg:          msg,
				receiveCount: maxReceiveCount,
				cancelKeep:   func() {},
				waitKeep:     func() {},
				err:          tc.err,
			}.Done()
		})
	}
}

func TestInputV2_processSQSMessage_StopReturnsMessageWithoutACKs(t *testing.T) {
	log := logptest.NewTestingLogger(t, t.Name())
	metrics := newInputMetrics(monitoring.NewRegistry(), 1, log)
	defer metrics.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	msg, err := newSQSMessage(newS3Event("key"))
	require.NoError(t, err)
	msg.Attributes = map[string]string{sqsApproximateReceiveCountAttribute: "1"}

	ctrl := gomock.NewController(t)
	sqsAPI := NewMockSQSAPI(ctrl)
	returned := make(chan struct{})
	sqsAPI.EXPECT().
		ChangeMessageVisibility(gomock.Any(), gomock.Any(), gomock.Eq(time.Duration(0))).
		Times(1).
		DoAndReturn(func(context.Context, *types.Message, time.Duration) error {
			close(returned)
			return nil
		})

	// The input stops while the object is being read, after its first
	// event was published.
	getter := &fakeS3GetterV2{body: "line1\nline2\n", contentType: "text/plain"}
	disc := newSQSDiscoveryV2(sqsDiscoveryV2Config{
		SQS:               sqsAPI,
		VisibilityTimeout: time.Hour,
		Processor:         newObjectProcessorV2(getter, metrics, nil, backupConfig{}),
		Metrics:           metrics,
		Log:               log,
		Health:            newSQSHealth(&noopStatusReporter{}, log),
	})
	co := newConcurrencyObserver(concurrencyObserverConfig{MaxWorkers: 1, Log: log, Registry: monitoring.NewRegistry()})

	// A closing client accepts events and never ACKs them.
	pipeline := &stoppingPipeline{onPublish: cancel}
	in := &inputV2{}
	in.processSQSMessage(ctx, disc, co, msg, pipeline, metrics)

	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("a message stopped mid-object must be returned at once, without waiting for ACKs that never come")
	}
}

func TestPollingDiscoveryV2_worker_StopDoesNotRecordObject(t *testing.T) {
	log := logptest.NewTestingLogger(t, t.Name())
	reg, err := newStateRegistryV2(stateRegistryV2Config{
		Log:   log,
		Store: openTestStatestore(),
	})
	require.NoError(t, err)
	defer reg.Close()

	metrics := newInputMetrics(monitoring.NewRegistry(), 0, log)
	defer metrics.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	p := newPollingDiscoveryV2(pollingDiscoveryV2Config{
		S3:             &fakeS3API{},
		Processor:      newObjectProcessorV2(&cancellingS3GetterV2{cancel: cancel, body: "line1\nline2\n"}, metrics, nil, backupConfig{}),
		Registry:       reg,
		Metrics:        metrics,
		Log:            log,
		Status:         &noopStatusReporter{},
		BucketARN:      "arn:aws:s3:::test-bucket",
		NumWorkers:     1,
		Region:         "us-east-1",
		FilterProvider: newFilterProvider(&config{}),
	})

	st := newState("test-bucket", "key1", "etag1", time.Now())
	work := make(chan state, 1)
	work <- st
	close(work)

	// The fake pipeline ACKs every event, so a state recorded for the
	// object would be saved.
	p.worker(ctx, newFakePipeline(), work, cancel)

	assert.Never(t, func() bool { return reg.IsProcessed(st.ID()) }, 500*time.Millisecond, 10*time.Millisecond,
		"an object being read when the input stopped must not be recorded, so the next poll reads it again")
}

// cancellingS3GetterV2 returns an object and stops the input as it does, as
// if the stop arrived while the object was being read.
type cancellingS3GetterV2 struct {
	cancel context.CancelFunc
	body   string
}

func (g *cancellingS3GetterV2) GetObject(_ context.Context, _, _, _ string) (*s3.GetObjectOutput, error) {
	g.cancel()
	contentType := "text/plain"
	out := &s3.GetObjectOutput{
		Body:        io.NopCloser(strings.NewReader(g.body)),
		ContentType: &contentType,
	}
	out.ResultMetadata = middleware.Metadata{}
	return out, nil
}

// stoppingPipeline hands out clients that accept events without ever ACKing
// them, as a client closing after a stop does. onPublish runs once, on the
// first event.
type stoppingPipeline struct {
	onPublish func()
	once      sync.Once
}

func (p *stoppingPipeline) ConnectWith(beat.ClientConfig) (beat.Client, error) {
	return &stoppingClient{p: p}, nil
}

func (p *stoppingPipeline) Connect() (beat.Client, error) { return p.ConnectWith(beat.ClientConfig{}) }

func (p *stoppingPipeline) Disconnect(context.Context) error { return nil }

type stoppingClient struct{ p *stoppingPipeline }

func (c *stoppingClient) Publish(beat.Event) { c.p.once.Do(c.p.onPublish) }

func (c *stoppingClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}

func (c *stoppingClient) Close() error { return nil }
