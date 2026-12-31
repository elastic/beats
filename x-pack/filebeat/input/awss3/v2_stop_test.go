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
	"testing/iotest"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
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

	// The input stops after the first event. Reaching the end of the object
	// does not prove every event was published: if the Beat is shutting
	// down, its queue drops events without Publish saying so.
	n, err := proc.ProcessObject(ctx, log, newS3Event("key"), func(beat.Event) { cancel() })
	assert.Equal(t, 2, n, "the object is read to its end")
	assert.ErrorIs(t, err, context.Canceled, "an object finished after the input stopped is cancelled, not processed")
}

func TestSQSResultV2_Done(t *testing.T) {
	// Every case is at max_receive_count, where a failure deletes the
	// message as a poison pill.
	const maxReceiveCount = 5
	processingErr := errors.New("processing failed")

	tests := []struct {
		name    string
		err     error
		stopped bool
		expects func(*MockSQSAPIMockRecorder, *types.Message)
	}{
		{
			name:    "stopped: made visible, not deleted",
			err:     fmt.Errorf("failed processing S3 object: %w", context.Canceled),
			stopped: true,
			expects: func(m *MockSQSAPIMockRecorder, msg *types.Message) {
				m.ChangeMessageVisibility(gomock.Any(), gomock.Eq(msg), gomock.Eq(time.Duration(0))).Times(1).Return(nil)
			},
		},
		{
			name:    "stopped with another record failing: made visible, not deleted",
			err:     errors.Join(&nonRetryableError{Err: processingErr}, fmt.Errorf("record 2: %w", context.Canceled)),
			stopped: true,
			expects: func(m *MockSQSAPIMockRecorder, msg *types.Message) {
				m.ChangeMessageVisibility(gomock.Any(), gomock.Eq(msg), gomock.Eq(time.Duration(0))).Times(1).Return(nil)
			},
		},
		{
			name: "failed: deleted as before",
			err:  processingErr,
			expects: func(m *MockSQSAPIMockRecorder, msg *types.Message) {
				m.DeleteMessage(gomock.Any(), gomock.Eq(msg)).Times(1).Return(nil)
			},
		},
		{
			// net/http timeouts match context.DeadlineExceeded. While the
			// input runs, a timeout is a failed attempt like any other.
			name: "timed out while running: deleted as before",
			err:  fmt.Errorf("failed processing S3 object: %w", context.DeadlineExceeded),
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
				stopped:      tc.stopped,
			}.Done()
		})
	}
}

// A message counts as stopped when its input's context ended, however it
// ended, and not because of what its error matches. A stop is not a
// processing failure for the input's health either.
func TestSQSDiscoveryV2_ProcessMessage_StopFollowsContext(t *testing.T) {
	timeoutErr := fmt.Errorf("net/http: request canceled (Client.Timeout exceeded): %w", context.DeadlineExceeded)

	tests := []struct {
		name        string
		ctx         func(t *testing.T) context.Context
		body        func() io.Reader
		wantStopped bool
	}{
		{
			name: "context ended by deadline: stopped",
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(t.Context(), time.Now())
				t.Cleanup(cancel)
				return ctx
			},
			body:        func() io.Reader { return strings.NewReader("line\n") },
			wantStopped: true,
		},
		{
			name: "read timed out while running: a failure",
			ctx:  func(t *testing.T) context.Context { return t.Context() },
			body: func() io.Reader {
				return io.MultiReader(strings.NewReader("line\n"), iotest.ErrReader(timeoutErr))
			},
			wantStopped: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log := logptest.NewTestingLogger(t, t.Name())
			metrics := newInputMetrics(monitoring.NewRegistry(), 1, log)
			defer metrics.Close()

			msg, err := newSQSMessage(newS3Event("key"))
			require.NoError(t, err)
			msg.Attributes = map[string]string{sqsApproximateReceiveCountAttribute: "1"}

			health := newSQSHealth(&noopStatusReporter{}, log)
			disc := newSQSDiscoveryV2(sqsDiscoveryV2Config{
				VisibilityTimeout: time.Hour,
				Processor:         newObjectProcessorV2(&fakeS3GetterV2{newBody: tc.body, contentType: "text/plain"}, metrics, nil, backupConfig{}),
				Metrics:           metrics,
				Log:               log,
				Health:            health,
			})

			result := disc.ProcessMessage(tc.ctx(t), &msg, func(beat.Event) {})
			result.cancelKeep()
			result.waitKeep()

			require.Error(t, result.err)
			assert.Equal(t, tc.wantStopped, result.stopped)

			wantFails := 1
			if tc.wantStopped {
				wantFails = 0
			}
			health.mu.Lock()
			defer health.mu.Unlock()
			assert.Equal(t, wantFails, health.consecutiveProcFails, "processing failures counted toward the input's health")
		})
	}
}

// The input's stop waits for a stopped message to be made visible again.
// If SQS does not answer, that must not hold the stop for api_timeout: the
// message comes back after the visibility timeout anyway.
func TestSQSResultV2_Done_StopReturnIsBounded(t *testing.T) {
	log := logptest.NewTestingLogger(t, t.Name())
	metrics := newInputMetrics(monitoring.NewRegistry(), 1, log)
	defer metrics.Close()

	ctrl := gomock.NewController(t)
	sqsAPI := NewMockSQSAPI(ctrl)
	msg := &types.Message{}
	// SQS is unreachable: the call returns only when its context ends.
	sqsAPI.EXPECT().
		ChangeMessageVisibility(gomock.Any(), gomock.Eq(msg), gomock.Eq(time.Duration(0))).
		Times(1).
		DoAndReturn(func(ctx context.Context, _ *types.Message, _ time.Duration) error {
			<-ctx.Done()
			return ctx.Err()
		})

	disc := newSQSDiscoveryV2(sqsDiscoveryV2Config{
		SQS:     sqsAPI,
		Metrics: metrics,
		Log:     log,
		Health:  newSQSHealth(&noopStatusReporter{}, log),
	})
	require.Equal(t, sqsStopReturnTimeout, disc.stopReturnTimeout)
	disc.stopReturnTimeout = 10 * time.Millisecond

	done := make(chan struct{})
	go func() {
		defer close(done)
		sqsResultV2{
			disc:       disc,
			msg:        msg,
			cancelKeep: func() {},
			waitKeep:   func() {},
			err:        context.Canceled,
			stopped:    true,
		}.Done()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("returning a stopped message must give up after stopReturnTimeout; the input's stop waits for it")
	}
	assert.EqualValues(t, 1, metrics.sqsMessagesReturnedTotal.Get(), "the message still returns, after the visibility timeout")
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
	// event was published. The object has more events than the ACK
	// handler's channel holds.
	getter := &fakeS3GetterV2{body: manyLines, contentType: "text/plain"}
	disc := newSQSDiscoveryV2(sqsDiscoveryV2Config{
		SQS:               sqsAPI,
		VisibilityTimeout: time.Hour,
		Processor:         newObjectProcessorV2(getter, metrics, nil, backupConfig{}),
		Metrics:           metrics,
		Log:               log,
		Health:            newSQSHealth(&noopStatusReporter{}, log),
	})
	co := newConcurrencyObserver(concurrencyObserverConfig{MaxWorkers: 1, Log: log, Registry: monitoring.NewRegistry()})

	// ACKs are held until processSQSMessage has returned and closed its
	// ACK handler.
	pipeline := &heldACKPipeline{onPublish: cancel}
	in := &inputV2{}
	in.processSQSMessage(ctx, disc, co, msg, pipeline, metrics)

	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("a message stopped mid-object must be returned at once, without waiting for its ACKs")
	}

	// processSQSMessage has returned and closed its ACK handler. The output
	// still ACKs the stopped message's events, one batch each. More events
	// were published than ackChan holds, so if they were left out of the
	// handler's count the ACKs block (see manyLines).
	require.Greater(t, pipeline.held(), ackChanSize)
	select {
	case <-pipeline.releaseACKs():
	case <-time.After(5 * time.Second):
		t.Fatal("ACKs for a stopped message blocked after its ACK handler closed; the queue's ACK loop would stall")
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
		Processor:      newObjectProcessorV2(&fakeS3GetterV2{body: manyLines, contentType: "text/plain", onGet: cancel}, metrics, nil, backupConfig{}),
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

	pipeline := &heldACKPipeline{}
	p.worker(ctx, pipeline, work, cancel)

	// The worker has returned and closed its ACK handler. The output still
	// ACKs the stopped object's events, one batch each. More events were
	// published than ackChan holds, so if they were left out of the handler's
	// count the ACKs block (see manyLines).
	require.Greater(t, pipeline.held(), ackChanSize)
	select {
	case <-pipeline.releaseACKs():
	case <-time.After(5 * time.Second):
		t.Fatal("ACKs for a stopped object blocked after its ACK handler closed; the queue's ACK loop would stall")
	}

	// Those ACKs must not record the object.
	assert.Never(t, func() bool { return reg.IsProcessed(st.ID()) }, 500*time.Millisecond, 10*time.Millisecond,
		"an object being read when the input stopped must not be recorded, so the next poll reads it again")
}

// manyLines is an object with more events than awsACKHandler's ACK channel
// holds, so ACKs that nobody reads would block.
//
// The ACK tests below check one failure. A worker publishes events, then
// leaves them out of its awsACKHandler's count (acks.Add) and returns. Its
// deferred acks.Close ends the handler's run loop once nothing it counts is
// pending, so nothing reads ackChan any more. The output still ACKs the
// events: the first ackChanSize ACKs fill the channel and the next one blocks
// forever. In a Beat that ACK runs on the queue's single ACK loop, so every
// input stalls.
var manyLines = strings.Repeat("line\n", 2*ackChanSize)

// heldACKPipeline hands out clients that accept every event and hold its ACK
// until the test releases it. onPublish, if set, runs once, on the first
// event.
type heldACKPipeline struct {
	onPublish func()
	once      sync.Once

	mu        sync.Mutex
	listeners []beat.EventListener // one entry per event published
}

func (p *heldACKPipeline) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	return &heldACKClient{p: p, listener: cfg.EventListener}, nil
}

func (p *heldACKPipeline) Connect() (beat.Client, error) { return p.ConnectWith(beat.ClientConfig{}) }

func (p *heldACKPipeline) Disconnect(context.Context) error { return nil }

func (p *heldACKPipeline) held() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.listeners)
}

// releaseACKs ACKs every held event in a batch of its own, as an output with
// a bulk_max_size of 1 would, and closes the returned channel once every ACK
// was delivered. The ACKs are sent from a goroutine so a test can detect one
// that blocks: in a Beat they run on the queue's single ACK loop.
func (p *heldACKPipeline) releaseACKs() <-chan struct{} {
	p.mu.Lock()
	listeners := p.listeners
	p.listeners = nil
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, l := range listeners {
			l.ACKEvents(1)
		}
	}()
	return done
}

type heldACKClient struct {
	p        *heldACKPipeline
	listener beat.EventListener
}

func (c *heldACKClient) Publish(e beat.Event) {
	c.listener.AddEvent(e, true)
	c.p.mu.Lock()
	c.p.listeners = append(c.p.listeners, c.listener)
	c.p.mu.Unlock()
	if c.p.onPublish != nil {
		c.p.once.Do(c.p.onPublish)
	}
}

func (c *heldACKClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}

func (c *heldACKClient) Close() error { return nil }

func TestPollingDiscoveryV2_worker_DownloadFailureMidObjectKeepsACKsFlowing(t *testing.T) {
	setErrorBackoff(t, time.Millisecond, time.Millisecond)

	log := logptest.NewTestingLogger(t, t.Name())
	reg, err := newStateRegistryV2(stateRegistryV2Config{
		Log:   log,
		Store: openTestStatestore(),
	})
	require.NoError(t, err)
	defer reg.Close()

	metrics := newInputMetrics(monitoring.NewRegistry(), 0, log)
	defer metrics.Close()

	// The connection ends after the object's events were read.
	getter := &fakeS3GetterV2{contentType: "text/plain", newBody: func() io.Reader {
		return io.MultiReader(strings.NewReader(manyLines), iotest.ErrReader(io.ErrUnexpectedEOF))
	}}
	p := newPollingDiscoveryV2(pollingDiscoveryV2Config{
		S3:             &fakeS3API{},
		Processor:      newObjectProcessorV2(getter, metrics, nil, backupConfig{}),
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

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pipeline := &heldACKPipeline{}
	p.worker(ctx, pipeline, work, cancel)

	// The worker has returned and closed its ACK handler. The output still
	// ACKs the events published before the read failed, one batch each. If
	// they were left out of the handler's count the ACKs block (see
	// manyLines). That only shows up with more events than ackChan holds, so
	// check the reader did publish them before it failed: otherwise this test
	// would pass without testing anything.
	require.Greater(t, pipeline.held(), ackChanSize, "events must be published before the read fails")
	select {
	case <-pipeline.releaseACKs():
	case <-time.After(5 * time.Second):
		t.Fatal("ACKs for an object whose download failed blocked after its ACK handler closed; the queue's ACK loop would stall")
	}
}

func TestSQSDiscoveryV2_FinalizeAfterStopStillBacksUp(t *testing.T) {
	log := logptest.NewTestingLogger(t, t.Name())
	metrics := newInputMetrics(monitoring.NewRegistry(), 1, log)
	defer metrics.Close()

	mover := &ctxRecordingMover{}
	disc := newSQSDiscoveryV2(sqsDiscoveryV2Config{
		S3Move:    mover,
		Processor: newObjectProcessorV2(&fakeS3GetterV2{body: "line1\n", contentType: "text/plain"}, metrics, nil, backupConfig{NonAWSBackupToBucketName: "backup"}),
		Metrics:   metrics,
		Log:       log,
		Health:    newSQSHealth(&noopStatusReporter{}, log),
	})

	msg, err := newSQSMessage(newS3Event("key"))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	finalizers, err := disc.processNotifications(ctx, log, *msg.Body, func(beat.Event) {})
	require.NoError(t, err)
	require.Len(t, finalizers, 1)

	// The events are ACKed and the message deleted after the input stopped.
	cancel()
	require.NoError(t, finalizers[0]())
	require.True(t, mover.copied, "the object must be backed up")
	assert.NoError(t, mover.copyCtxErr, "the backup must not run on the input's cancelled context")
}

// ctxRecordingMover records whether CopyObject ran and the state of its
// context. It always succeeds, so the test checks the context explicitly.
type ctxRecordingMover struct {
	copied     bool
	copyCtxErr error
}

func (m *ctxRecordingMover) CopyObject(ctx context.Context, _, _, _, _, _ string) (*s3.CopyObjectOutput, error) {
	m.copied = true
	m.copyCtxErr = ctx.Err()
	return &s3.CopyObjectOutput{}, nil
}

func (m *ctxRecordingMover) DeleteObject(context.Context, string, string, string) (*s3.DeleteObjectOutput, error) {
	return &s3.DeleteObjectOutput{}, nil
}
