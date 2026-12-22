// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awss3

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/libbeat/outputs"
	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/pipeline"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/x-pack/libbeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// These tests run the aws-s3 V2 SQS input as bounded jobs with
// jobruntime.Run, against an in-memory queue and bucket and a libbeat
// publisher pipeline, as a Beat would supply it.

const (
	testQueueURL = "https://sqs.us-east-1.amazonaws.com/123456789012/test-queue"
	sqsJobID     = "aws-s3-sqs-test"
)

// memoryQueue is an SQS queue. A received message is in flight until it is
// deleted, or made visible again by a visibility change to zero.
type memoryQueue struct {
	mu         sync.Mutex
	visible    []types.Message
	inFlight   map[string]types.Message
	deleted    []string
	receives   int
	receiveErr error
	deleteErr  error
	// onReceive, if set, runs before each receive returns.
	onReceive func()
	// onDelete, if set, runs before each delete returns.
	onDelete func()
}

var _ sqsAPI = (*memoryQueue)(nil)

func newMemoryQueue(msgs ...types.Message) *memoryQueue {
	return &memoryQueue{visible: msgs, inFlight: map[string]types.Message{}}
}

func (q *memoryQueue) ReceiveMessage(_ context.Context, maxMessages int) ([]types.Message, error) {
	if q.onReceive != nil {
		q.onReceive()
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.receives++
	if q.receiveErr != nil {
		return nil, q.receiveErr
	}
	n := min(maxMessages, len(q.visible))
	msgs := slices.Clone(q.visible[:n])
	q.visible = q.visible[n:]
	for _, m := range msgs {
		q.inFlight[*m.MessageId] = m
	}
	return msgs, nil
}

func (q *memoryQueue) DeleteMessage(_ context.Context, msg *types.Message) error {
	if q.onDelete != nil {
		q.onDelete()
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.deleteErr != nil {
		return q.deleteErr
	}
	delete(q.inFlight, *msg.MessageId)
	q.deleted = append(q.deleted, *msg.MessageId)
	return nil
}

func (q *memoryQueue) ChangeMessageVisibility(_ context.Context, msg *types.Message, timeout time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if m, ok := q.inFlight[*msg.MessageId]; ok && timeout == 0 {
		delete(q.inFlight, *msg.MessageId)
		q.visible = append(q.visible, m)
	}
	return nil
}

func (q *memoryQueue) GetQueueAttributes(context.Context, []types.QueueAttributeName) (map[string]string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return map[string]string{string(sqsApproximateNumberOfMessages): strconv.Itoa(len(q.visible))}, nil
}

func (q *memoryQueue) deletedCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.deleted)
}

// memoryBucket is an S3 bucket of text objects, by key.
type memoryBucket map[string]string

var _ s3API = memoryBucket(nil)

func (b memoryBucket) GetObject(_ context.Context, _, _, key string) (*s3.GetObjectOutput, error) {
	body, ok := b[key]
	if !ok {
		return nil, fmt.Errorf("no object %q", key)
	}
	return newS3GetObjectResponse(key, []byte(body), "text/plain"), nil
}

func (memoryBucket) CopyObject(context.Context, string, string, string, string, string) (*s3.CopyObjectOutput, error) {
	return nil, nil
}

func (memoryBucket) DeleteObject(context.Context, string, string, string) (*s3.DeleteObjectOutput, error) {
	return nil, nil
}

func (memoryBucket) ListObjectsPaginator(string, string, string) s3Pager { return nil }

// testObjects returns n objects of two lines each, and an SQS message
// notifying each.
func testObjects(t *testing.T, n int) (memoryBucket, []types.Message) {
	t.Helper()
	bucket := memoryBucket{}
	msgs := make([]types.Message, n)
	for i := range n {
		key := fmt.Sprintf("object-%d.log", i)
		bucket[key] = fmt.Sprintf("%s line 1\n%s line 2\n", key, key)
		msg, err := newSQSMessage(newS3Event(key))
		require.NoError(t, err)
		msgs[i] = msg
	}
	return bucket, msgs
}

// recordingOutput acknowledges every batch and records its events.
type recordingOutput struct {
	mu     sync.Mutex
	events []beat.Event
}

func (o *recordingOutput) Publish(_ context.Context, b publisher.Batch) error {
	o.mu.Lock()
	for _, e := range b.Events() {
		o.events = append(o.events, e.Content)
	}
	o.mu.Unlock()
	b.ACK()
	return nil
}

func (o *recordingOutput) Close() error   { return nil }
func (o *recordingOutput) String() string { return "recording" }

// failingPipeline is a pipeline that refuses every client, as a pipeline
// with a bad processors config does.
type failingPipeline struct{}

func (failingPipeline) Connect() (beat.Client, error) {
	return failingPipeline{}.ConnectWith(beat.ClientConfig{})
}

func (failingPipeline) ConnectWith(beat.ClientConfig) (beat.Client, error) {
	return nil, errors.New("bad processors")
}

func (failingPipeline) Disconnect(context.Context) error { return nil }

// recordingStatusReporter keeps the last status reported to it.
type recordingStatusReporter struct {
	mu     sync.Mutex
	status status.Status
}

func (r *recordingStatusReporter) UpdateStatus(s status.Status, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status = s
}

func (r *recordingStatusReporter) last() status.Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// unackedOutput accepts every batch and acknowledges none.
type unackedOutput struct{}

func (unackedOutput) Publish(context.Context, publisher.Batch) error { return nil }
func (unackedOutput) Close() error                                   { return nil }
func (unackedOutput) String() string                                 { return "unacked" }

// messages returns the message field of every event received, sorted.
func (o *recordingOutput) messages() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]string, 0, len(o.events))
	for _, e := range o.events {
		msg, _ := e.Fields.GetValue("message")
		s, _ := msg.(string)
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func (o *recordingOutput) fields() []mapstr.M {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]mapstr.M, 0, len(o.events))
	for _, e := range o.events {
		out = append(out, e.Fields)
	}
	slices.SortFunc(out, func(a, b mapstr.M) int { return strings.Compare(a.String(), b.String()) })
	return out
}

func newHostPipeline(t *testing.T, out outputs.Client) beat.PipelineConnector {
	t.Helper()
	queue := conf.Namespace{}
	require.NoError(t, queue.Unpack(conf.MustNewConfigFrom(map[string]any{
		"mem": map[string]any{"events": 64, "flush.min_events": 1, "flush.timeout": 0},
	})))
	p, err := pipeline.New(
		beat.Info{Logger: logp.NewNopLogger()},
		pipeline.Monitors{},
		queue,
		outputs.Group{Clients: []outputs.Client{out}, BatchSize: 10},
		pipeline.Settings{},
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Disconnect(ctx)
	})
	return p
}

func testSQSConfig() config {
	cfg := defaultConfig()
	cfg.QueueURL = testQueueURL
	cfg.NumberOfWorkers = 2
	return cfg
}

// sqsJob runs the aws-s3 V2 SQS input as a job: built with the job's logger
// and scheduler, reporting its status to the job and publishing through the
// job's pipeline. This is what a Filebeat adapter does for any input, short of
// building the AWS clients from the input's config.
func sqsJob(queue sqsAPI, bucket s3API) jobruntime.Input {
	return func(ctx context.Context, env jobruntime.Env) error {
		return runSQSTestInput(ctx, env.ID, env.Logger, env.Scheduler, env.Status, env.Pipeline, queue, bucket)
	}
}

func runSQSTestInput(ctx context.Context, id string, log *logp.Logger, scheduler schedule.Scheduler, reporter status.StatusReporter, pipeline beat.PipelineConnector, queue sqsAPI, bucket s3API) error {
	in, err := newInputV2(testSQSConfig(), nil, nil, scheduler, log)
	if err != nil {
		return err
	}
	inputCtx := v2.Context{
		Logger:          log,
		ID:              id,
		Cancelation:     ctx,
		MetricsRegistry: monitoring.NewRegistry(),
	}.WithStatusReporter(reporter)
	health := newSQSHealth(inputCtx, log.Named("health"))
	return in.runSQSWithClients(ctx, log, health, queue, bucket, pipeline, inputCtx)
}

func linesOf(bucket memoryBucket) []string {
	var lines []string
	for _, body := range bucket {
		lines = append(lines, strings.Split(strings.TrimSuffix(body, "\n"), "\n")...)
	}
	slices.Sort(lines)
	return lines
}

func TestInputV2SQSAsJob(t *testing.T) {
	t.Run("a job drains the queue and ends exhausted", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		bucket, msgs := testObjects(t, 5)
		queue := newMemoryQueue(msgs...)
		out := &recordingOutput{}

		rep := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: newHostPipeline(t, out), Budget: time.Minute}, sqsJob(queue, bucket))

		require.NoError(t, rep.Err)
		assert.Equal(t, jobruntime.Succeeded, rep.Result)
		assert.Equal(t, schedule.Exhausted, rep.Outcome)
		assert.EqualValues(t, 10, rep.Published)
		assert.EqualValues(t, 10, rep.Acked)
		assert.Equal(t, linesOf(bucket), out.messages(), "every line of every object, once")
		assert.Equal(t, status.Running, rep.Health.Status)
		assert.Equal(t, 5, queue.deletedCount(), "the job returns once every message is deleted")
	})

	t.Run("a job waits for its messages to be deleted", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		bucket, msgs := testObjects(t, 3)
		queue := newMemoryQueue(msgs...)
		// A message is deleted after its events are acknowledged, on the
		// input's ACK handler: slow the deletes down so a job that did not
		// wait for them would return first.
		queue.onDelete = func() { time.Sleep(100 * time.Millisecond) }
		out := &recordingOutput{}

		rep := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: newHostPipeline(t, out), Budget: time.Minute}, sqsJob(queue, bucket))

		require.NoError(t, rep.Err)
		assert.Equal(t, jobruntime.Succeeded, rep.Result)
		assert.Equal(t, 3, queue.deletedCount())
	})

	t.Run("a failed delete degrades the job's health", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		bucket, msgs := testObjects(t, 2)
		queue := newMemoryQueue(msgs...)
		queue.deleteErr = errors.New("access denied")
		out := &recordingOutput{}

		rep := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: newHostPipeline(t, out), Budget: time.Minute}, sqsJob(queue, bucket))

		// Every event was published and acknowledged, so the job is
		// complete; the input says through its health that its messages
		// will be delivered again.
		require.NoError(t, rep.Err)
		assert.Equal(t, jobruntime.Succeeded, rep.Result)
		assert.Equal(t, status.Degraded, rep.Health.Status)
		assert.Contains(t, rep.Health.Message, "could not delete it from the queue")
	})

	t.Run("a cancellation while the job deletes its messages cancels it", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		bucket, msgs := testObjects(t, 2)
		queue := newMemoryQueue(msgs...)
		ctx, cancel := context.WithCancel(t.Context())
		queue.onDelete = cancel
		out := &recordingOutput{}

		rep := jobruntime.Run(ctx, jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: newHostPipeline(t, out), Budget: time.Minute}, sqsJob(queue, bucket))

		require.ErrorIs(t, rep.Err, context.Canceled)
		assert.Equal(t, jobruntime.Cancelled, rep.Result)
	})

	t.Run("a pipeline that cannot connect fails the job at once", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		bucket, msgs := testObjects(t, 2)
		queue := newMemoryQueue(msgs...)

		rep := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: failingPipeline{}, Budget: time.Minute}, sqsJob(queue, bucket))

		require.EqualError(t, rep.Err, "failed to create pipeline client: bad processors")
		assert.Equal(t, jobruntime.Failed, rep.Result)
		assert.Equal(t, status.Degraded, rep.Health.Status)
		assert.Contains(t, rep.Health.Message, "bad processors")
		assert.Zero(t, queue.receives)
	})

	t.Run("under Periodic a pipeline that cannot connect waits until stopped", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		bucket, msgs := testObjects(t, 2)
		reporter := &recordingStatusReporter{}
		ctx, cancel := context.WithCancel(t.Context())
		returned := make(chan error, 1)
		go func() {
			returned <- runSQSTestInput(ctx, sqsJobID, log, schedule.Periodic, reporter, failingPipeline{}, newMemoryQueue(msgs...), bucket)
		}()

		select {
		case err := <-returned:
			t.Fatalf("the input returned before it was stopped: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		assert.Equal(t, status.Degraded, reporter.last())
		cancel()
		assert.NoError(t, <-returned, "stopping is not an error")
	})

	t.Run("the wait for deletes ends with the job's shutdown timeout", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		bucket, msgs := testObjects(t, 2)
		queue := newMemoryQueue(msgs...)
		const budget, shutdownTimeout = 200 * time.Millisecond, 200 * time.Millisecond
		start := time.Now()

		rep := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: newHostPipeline(t, unackedOutput{}), Budget: budget, ShutdownTimeout: shutdownTimeout}, sqsJob(queue, bucket))

		// Nothing is acknowledged, so nothing is deleted. The input waits
		// for its deletes as long as its budget allows and is then
		// cancelled, so the job ends at budget plus shutdown timeout.
		require.ErrorContains(t, rep.Err, "drain timed out with 4 of 4 published events not acknowledged")
		assert.Equal(t, jobruntime.TimedOut, rep.Result)
		assert.Equal(t, schedule.Exhausted, rep.Outcome, "the cycle finished")
		assert.Zero(t, queue.deletedCount())
		assert.Less(t, time.Since(start), budget+shutdownTimeout+time.Second)
	})

	t.Run("a spent budget ends the job with more and the next job carries on", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		bucket, msgs := testObjects(t, 6)
		queue := newMemoryQueue(msgs...)
		const budget = 50 * time.Millisecond
		// The first receive outlasts the budget, so the job stops after
		// handing on its messages.
		var once sync.Once
		queue.onReceive = func() { once.Do(func() { time.Sleep(2 * budget) }) }
		out := &recordingOutput{}
		host := newHostPipeline(t, out)

		first := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: host, Budget: budget}, sqsJob(queue, bucket))
		require.NoError(t, first.Err)
		assert.Equal(t, jobruntime.Succeeded, first.Result)
		assert.Equal(t, schedule.More, first.Outcome)
		assert.EqualValues(t, 4, first.Published, "one receive of number_of_workers messages")

		second := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: host, Budget: time.Minute}, sqsJob(queue, bucket))
		require.NoError(t, second.Err)
		assert.Equal(t, jobruntime.Succeeded, second.Result)
		assert.Equal(t, schedule.Exhausted, second.Outcome)
		assert.EqualValues(t, 8, second.Published)

		assert.Equal(t, linesOf(bucket), out.messages(), "every line of every object, once, across the two jobs")
	})

	t.Run("a failed receive fails the job", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		queue := newMemoryQueue()
		queue.receiveErr = errors.New("connection reset")
		out := &recordingOutput{}

		rep := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: newHostPipeline(t, out), Budget: time.Minute}, sqsJob(queue, memoryBucket{}))

		require.ErrorContains(t, rep.Err, "connection reset")
		assert.Equal(t, jobruntime.Failed, rep.Result)
		assert.Zero(t, rep.Outcome)
		assert.Equal(t, 1, queue.receives, "the job does not retry: the host schedules the next job")
		// A Beat's input degrades after three consecutive failed receives,
		// as it retries. A job's input ends after its failed receive, so
		// that failure is how it ended.
		assert.Equal(t, status.Degraded, rep.Health.Status)
		assert.Contains(t, rep.Health.Message, "cannot reach SQS")
	})

	t.Run("a job publishes the same events as Filebeat's loop", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "")
		bucket, msgs := testObjects(t, 3)

		jobOut := &recordingOutput{}
		jobQueue := newMemoryQueue(msgs...)
		rep := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: newHostPipeline(t, jobOut), Budget: time.Minute}, sqsJob(jobQueue, bucket))
		require.NoError(t, rep.Err)
		assert.Equal(t, jobruntime.Succeeded, rep.Result)

		loopOut := &recordingOutput{}
		loopQueue := newMemoryQueue(msgs...)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- runSQSTestInput(ctx, sqsJobID, log, schedule.Periodic, nil, newHostPipeline(t, loopOut), loopQueue, bucket)
		}()
		require.Eventually(t, func() bool { return loopQueue.deletedCount() == 3 }, 5*time.Second, 10*time.Millisecond)
		cancel()
		require.NoError(t, <-done)

		require.Len(t, jobOut.fields(), 6)
		assert.Equal(t, loopOut.fields(), jobOut.fields())
	})
}
