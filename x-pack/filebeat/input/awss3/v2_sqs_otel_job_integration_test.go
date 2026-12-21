// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build integration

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

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/pdata/plog"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/version"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	fbjobruntime "github.com/elastic/beats/v7/x-pack/filebeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// TestV2InputSQSJobsThroughOTelOnEmulator runs the aws-s3 V2 SQS input as
// bounded jobs the way an OpenTelemetry collector runs them: built from its
// stream config by Filebeat's job adapter, publishing through an
// OTelPipeline into a consumer.Logs, against the AWS Emulator.
func TestV2InputSQSJobsThroughOTelOnEmulator(t *testing.T) {
	emulator := emulatorForTest(t)
	enableV2(t)

	t.Run("every line reaches the consumer once, processed as Filebeat processes it", func(t *testing.T) {
		bq, want := newOTelJobQueue(t, emulator, "otel-job")
		job := otelJobInput(t, emulator, bq, 5*time.Minute)
		sink := &otelSink{}

		first, err := runOTelJob(t, sink, job, time.Millisecond)
		require.NoError(t, err, "nothing is abandoned")
		require.NoError(t, first.Err, "the first job succeeds")
		assert.Equal(t, schedule.More, first.Outcome, "the budget was spent with messages left")
		assert.Equal(t, first.Published, first.Acked, "the first job's events are all accepted")

		second, err := runOTelJob(t, sink, job, time.Minute)
		require.NoError(t, err, "nothing is abandoned")
		require.NoError(t, second.Err, "the second job succeeds")
		assert.Equal(t, schedule.Exhausted, second.Outcome, "the second job drained the queue")
		assert.Equal(t, second.Published, second.Acked, "the second job's events are all accepted")

		assert.Equal(t, want, sink.messages(), "every line of every object, once, across the two jobs")
		assert.Zero(t, queueDepth(t, emulator, bq.QueueURL), "every message, the s3:TestEvent included, was deleted")

		for _, r := range sink.received() {
			assert.Equal(t, "aws-s3", dig(r.body, "input", "type"), "input.type comes from the input's type")
			assert.Equal(t, "agentless-policy-1", dig(r.body, "agent", "name"), "the stream's agent.name is kept")
			assert.Equal(t, "filebeat", dig(r.body, "agent", "type"), "the Beat's builtin agent fields are added")
			assert.NotContains(t, r.body, "host", "publisher_pipeline.disable_host drops host.name")
			assert.Contains(t, r.body["tags"], "forwarded", "the stream's tags are added")
			assert.Equal(t, bq.Bucket, dig(r.body, "aws", "s3", "bucket", "name"), "the input's own fields are kept")
			assert.Equal(t, "aws.s3", r.attributes["data_stream.dataset"], "the data stream routes the record")
			assert.Equal(t, "logs-aws.s3-pipeline", r.attributes["elasticsearch.ingest_pipeline"], "the stream's ingest pipeline is set")
		}
	})

	t.Run("a destination that stays down loses nothing", func(t *testing.T) {
		bq, want := newOTelJobQueue(t, emulator, "otel-job-down")
		// A job that ends with its events not accepted leaves its messages
		// in flight, to come back when their visibility timeout ends: keep
		// it short.
		const visibilityTimeout = 5 * time.Second
		job := otelJobInput(t, emulator, bq, visibilityTimeout)

		down := &otelSink{answer: func(context.Context) error { return errors.New("connection refused") }}
		const budget, shutdownTimeout = time.Second, 2 * time.Second
		start := time.Now()
		failed, err := runOTelJob(t, down, job, budget)
		assert.Less(t, time.Since(start), budget+shutdownTimeout+10*time.Second, "the job does not wait for the destination")
		require.Error(t, failed.Err, "a job whose events were never accepted fails")
		assert.False(t, failed.Drained, "nothing was accepted")
		assert.Zero(t, failed.Acked, "nothing is acknowledged")
		assert.Positive(t, failed.Published, "the job published before it gave up")
		assert.ErrorContains(t, err, "abandoned", "disconnecting abandons what was not accepted")
		assert.Empty(t, down.received(), "the destination accepted nothing")

		// The messages the failed job received were not deleted. Once they
		// are visible again, the next job, with the destination back,
		// delivers every line.
		require.Eventually(t, func() bool {
			return visibleMessages(t, emulator, bq.QueueURL) == otelJobObjects
		}, visibilityTimeout+30*time.Second, 100*time.Millisecond, "the failed job's messages did not come back to the queue")
		up := &otelSink{}
		recovered, err := runOTelJob(t, up, job, time.Minute)
		require.NoError(t, err, "nothing is abandoned")
		require.NoError(t, recovered.Err, "the job succeeds once the destination is back")
		assert.Equal(t, schedule.Exhausted, recovered.Outcome, "the job drained the queue")
		assert.Equal(t, want, up.messages(), "every line of every object, once")
		assert.Zero(t, queueDepth(t, emulator, bq.QueueURL), "every message was deleted")
	})

	t.Run("events the destination refuses for good are not sent again", func(t *testing.T) {
		bq, _ := newOTelJobQueue(t, emulator, "otel-job-refused")
		job := otelJobInput(t, emulator, bq, 5*time.Minute)

		refusing := &otelSink{answer: func(context.Context) error {
			return consumererror.NewPermanent(errors.New("mapper_parsing_exception"))
		}}
		var dropped int64
		rep, err := runOTelJob(t, refusing, job, time.Minute, func(p *jobruntime.OTelPipeline) { dropped = p.PermanentlyDropped() })
		require.NoError(t, err, "nothing is abandoned")
		require.NoError(t, rep.Err, "the job succeeds, as Filebeat goes on past events its output refuses for good")
		assert.Equal(t, schedule.Exhausted, rep.Outcome, "the job drained the queue")
		assert.Equal(t, rep.Published, rep.Acked, "refused events are acknowledged")
		assert.Equal(t, rep.Published, dropped, "every event was dropped")
		assert.Zero(t, queueDepth(t, emulator, bq.QueueURL), "the messages were deleted, so they are not sent again")
	})
}

const (
	otelJobObjects        = 6
	otelJobLinesPerObject = 5
)

// newOTelJobQueue creates a bucket and queue, puts objects of lines in the
// bucket, and waits until the queue holds their notifications. It returns the
// lines, sorted.
func newOTelJobQueue(t *testing.T, emulator *awsEmulator, name string) (*emulatorBucketAndQueue, []string) {
	t.Helper()
	bq := emulator.newBucketAndQueue(t, name)
	var want []string
	for i := range otelJobObjects {
		var body strings.Builder
		for j := range otelJobLinesPerObject {
			line := fmt.Sprintf("%s object %d line %d", name, i, j)
			want = append(want, line)
			fmt.Fprintln(&body, line)
		}
		_, err := emulator.S3.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket:      awssdk.String(bq.Bucket),
			Key:         awssdk.String(fmt.Sprintf("job-%d.log", i)),
			Body:        strings.NewReader(body.String()),
			ContentType: awssdk.String("text/plain"),
		})
		require.NoError(t, err, "put object %d", i)
	}
	slices.Sort(want)
	// Every object's notification, plus the s3:TestEvent.
	require.Eventually(t, func() bool {
		return queueDepth(t, emulator, bq.QueueURL) >= otelJobObjects+1
	}, 30*time.Second, 100*time.Millisecond, "the object-created notifications did not reach the queue")
	return bq, want
}

// queueDepth is the number of messages in the queue, in flight or not.
func queueDepth(t *testing.T, emulator *awsEmulator, queueURL string) int {
	t.Helper()
	attrs := []sqstypes.QueueAttributeName{
		sqstypes.QueueAttributeNameApproximateNumberOfMessages,
		sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible,
	}
	out, err := emulator.SQS.GetQueueAttributes(t.Context(), &sqs.GetQueueAttributesInput{
		QueueUrl:       &queueURL,
		AttributeNames: attrs,
	})
	require.NoError(t, err, "get the attributes of %s", queueURL)
	var n int
	for _, attr := range attrs {
		v, err := strconv.Atoi(out.Attributes[string(attr)])
		require.NoError(t, err, "attribute %s", attr)
		n += v
	}
	return n
}

// visibleMessages is the number of messages in the queue that a receive can
// get now.
func visibleMessages(t *testing.T, emulator *awsEmulator, queueURL string) int {
	t.Helper()
	out, err := emulator.SQS.GetQueueAttributes(t.Context(), &sqs.GetQueueAttributesInput{
		QueueUrl:       &queueURL,
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameApproximateNumberOfMessages},
	})
	require.NoError(t, err, "get the attributes of %s", queueURL)
	n, err := strconv.Atoi(out.Attributes[string(sqstypes.QueueAttributeNameApproximateNumberOfMessages)])
	require.NoError(t, err, "parse the number of messages")
	return n
}

// otelJobInput is the job input for an aws-s3 SQS stream as Fleet compiles
// it for managed integrations: the input's settings, plus processors, tags and
// an ingest pipeline.
func otelJobInput(t *testing.T, emulator *awsEmulator, bq *emulatorBucketAndQueue, visibilityTimeout time.Duration) jobruntime.Input {
	t.Helper()
	cfg := conf.MustNewConfigFrom(map[string]any{
		"type":               inputName,
		"queue_url":          bq.QueueURL,
		"region":             emulatorRegion,
		"endpoint":           emulator.Endpoint,
		"access_key_id":      emulator.Key,
		"secret_access_key":  emulator.Secret,
		"ssl":                map[string]any{"certificate_authorities": []string{emulator.CAFile}},
		"number_of_workers":  2,
		"visibility_timeout": visibilityTimeout.String(),
		"path_style":         true,
		// The receive that finds the queue empty ends a job: keep its long
		// poll short.
		"sqs.wait_time":                   "1s",
		"tags":                            []string{"forwarded"},
		"pipeline":                        "logs-aws.s3-pipeline",
		"publisher_pipeline.disable_host": true,
		"processors": []any{
			map[string]any{"add_fields": map[string]any{
				"target": "data_stream",
				"fields": map[string]any{"type": "logs", "dataset": "aws.s3", "namespace": "default"},
			}},
			map[string]any{"add_fields": map[string]any{
				"target": "agent",
				"fields": map[string]any{"name": "agentless-policy-1"},
			}},
		},
	})
	job, err := fbjobruntime.NewInput(beat.Info{Beat: "filebeat", Version: version.GetDefaultVersion()}, emulatorPlugin(), cfg)
	require.NoError(t, err, "build the job input")
	return job
}

// runOTelJob runs one job through a new OTelPipeline into sink, and
// disconnects the pipeline after it, as a collector host does. It returns the
// job's report and Disconnect's error. inspect, if given, sees the pipeline
// before it is disconnected.
func runOTelJob(t *testing.T, sink *otelSink, job jobruntime.Input, budget time.Duration, inspect ...func(*jobruntime.OTelPipeline)) (jobruntime.Report, error) {
	t.Helper()
	log := logptest.NewTestingLogger(t, "")
	p, err := jobruntime.NewOTelPipeline(jobruntime.OTelSettings{
		Info:      beat.Info{Beat: "filebeat", Version: version.GetDefaultVersion(), Logger: log},
		Consumer:  sink.consumer(t),
		RetryInit: 10 * time.Millisecond,
		RetryMax:  100 * time.Millisecond,
	})
	require.NoError(t, err, "build the OTel pipeline")
	rep := jobruntime.Run(t.Context(), jobruntime.Job{
		ID:              sqsJobID,
		InputType:       inputName,
		Logger:          log,
		Pipeline:        p,
		Budget:          budget,
		ShutdownTimeout: 2 * time.Second,
	}, job)
	t.Logf("job: outcome %v, published %d, acked %d, drained %v, err %v", rep.Outcome, rep.Published, rep.Acked, rep.Drained, rep.Err)
	for _, f := range inspect {
		f(p)
	}
	// The job is over: give up at once on what was not accepted.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return rep, p.Disconnect(ctx)
}

// otelSink is a consumer.Logs that records what it accepts, and answers every
// call with answer, if set.
type otelSink struct {
	answer func(context.Context) error

	mu      sync.Mutex
	records []otelRecord
}

type otelRecord struct {
	body       map[string]any
	attributes map[string]any
}

func (s *otelSink) consumer(t *testing.T) consumer.Logs {
	t.Helper()
	c, err := consumer.NewLogs(func(ctx context.Context, ld plog.Logs) error {
		if s.answer != nil {
			if err := s.answer(ctx); err != nil {
				return err
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, rl := range ld.ResourceLogs().All() {
			for _, sl := range rl.ScopeLogs().All() {
				for _, lr := range sl.LogRecords().All() {
					s.records = append(s.records, otelRecord{body: lr.Body().Map().AsRaw(), attributes: lr.Attributes().AsRaw()})
				}
			}
		}
		return nil
	})
	require.NoError(t, err, "build the consumer")
	return c
}

func (s *otelSink) received() []otelRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.records)
}

// messages returns the message of every record, sorted.
func (s *otelSink) messages() []string {
	var out []string
	for _, r := range s.received() {
		msg, _ := r.body["message"].(string)
		out = append(out, msg)
	}
	slices.Sort(out)
	return out
}

// dig returns the value at path in a body map, or nil.
func dig(m map[string]any, path ...string) any {
	var v any = m
	for _, k := range path {
		mm, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = mm[k]
	}
	return v
}
