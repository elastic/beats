// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// See integration_helpers_test.go and _meta/terraform/README.md for how
// these tests run.

//go:build integration

package awss3

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

// TestV2InputRunSQSOnEmulator reads S3 objects through their SQS
// notifications with the V2 input.
func TestV2InputRunSQSOnEmulator(t *testing.T) {
	e := emulatorForTest(t)
	src := e.newSource(t, "v2-sqs")
	uploadS3TestFiles(t, emulatorRegion, src.Bucket, e.S3, emulatorTestObjects...)

	in := createV2Input(t, e.inputConfig(map[string]any{
		"queue_url":          src.QueueURL,
		"number_of_workers":  1,
		"visibility_timeout": "30s",
		"file_selectors":     emulatorTestFileSelectors,
	}))
	pipeline := &countingPipeline{}
	reg := monitoring.NewRegistry()
	err := runUntil(t,
		func(ctx context.Context) error { return in.Run(inputContext(t, ctx, reg), pipeline) },
		// The 7 object notifications that can be read and the s3:TestEvent
		// message are deleted. The message for invalid.json waits for its
		// visibility timeout.
		func() bool { return uintMetric(t, reg, "sqs_messages_deleted_total") == 8 },
		func() string {
			return fmt.Sprintf("published %v, deleted %d messages", pipeline.eventsByObject(), uintMetric(t, reg, "sqs_messages_deleted_total"))
		},
	)
	require.NoError(t, err, "V2 SQS input run")
	assert.Equal(t, emulatorTestEvents, pipeline.eventsByObject(), "events published for each object")
	assert.EqualValues(t, 9, uintMetric(t, reg, "sqs_messages_received_total"), "8 object notifications and the s3:TestEvent message")
	assert.Equal(t, 1, src.queueDepth(t), "messages left on the queue")
}

// TestV2InputStopSQSOnEmulator stops the V2 SQS input while it is reading
// an object and checks what SQS sees: the message is not deleted, and it is
// visible again at once rather than after its visibility timeout.
func TestV2InputStopSQSOnEmulator(t *testing.T) {
	e := emulatorForTest(t)
	src := e.newSource(t, "v2-stop")

	// An NDJSON object of many lines: the reader checks for a stop before
	// each one, so the stop lands mid-object.
	const lines = 1000
	key := "stop.ndjson"
	_, err := e.S3.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket:      awssdk.String(src.Bucket),
		Key:         awssdk.String(key),
		Body:        strings.NewReader(strings.Repeat(`{"message":"line"}`+"\n", lines)),
		ContentType: awssdk.String(contentTypeNDJSON),
	})
	require.NoError(t, err, "upload %s", key)

	// A visibility timeout far longer than the test waits below: a message
	// that comes back in time was returned by the input.
	const visibilityTimeout = 5 * time.Minute
	in := createV2Input(t, e.inputConfig(map[string]any{
		"queue_url":          src.QueueURL,
		"number_of_workers":  1,
		"visibility_timeout": visibilityTimeout.String(),
	}))

	inputCtx, cancel := newV2ContextWithRegistry(t)
	t.Cleanup(cancel)
	// The input stops as soon as the object's first event is published.
	pipeline := &countingPipeline{onFirstPublish: cancel}
	noEvents := time.AfterFunc(time.Minute, cancel)
	defer noEvents.Stop()
	require.NoError(t, in.Run(inputCtx, pipeline), "V2 SQS input run")

	published := pipeline.events.Load()
	t.Logf("V2 SQS input published %d of %d events before it stopped", published, lines)
	require.Positive(t, published, "the input never read the object")
	require.Less(t, published, int64(lines), "the input read the whole object; the stop did not land mid-object")

	var found bool
	for deadline := time.Now().Add(15 * time.Second); !found && time.Now().Before(deadline); {
		out, err := e.SQS.ReceiveMessage(t.Context(), &sqs.ReceiveMessageInput{
			QueueUrl:                    &src.QueueURL,
			MaxNumberOfMessages:         10,
			WaitTimeSeconds:             1,
			MessageSystemAttributeNames: []sqstypes.MessageSystemAttributeName{sqstypes.MessageSystemAttributeNameApproximateReceiveCount},
		})
		require.NoError(t, err)
		for _, msg := range out.Messages {
			if !strings.Contains(awssdk.ToString(msg.Body), key) {
				continue
			}
			found = true
			// The input received it before, so this is the same message
			// again, not a new one.
			n, err := strconv.Atoi(msg.Attributes[sqsApproximateReceiveCountAttribute])
			require.NoError(t, err)
			assert.GreaterOrEqual(t, n, 2, "receive count of the stopped message")
		}
	}
	require.True(t, found, "the message for %s was not visible again after the stop: the input deleted it, or left it hidden for its %v visibility timeout", key, visibilityTimeout)
}

// TestV2InputRunS3PollingOnEmulator reads S3 objects by listing their bucket
// with the V2 input.
func TestV2InputRunS3PollingOnEmulator(t *testing.T) {
	e := emulatorForTest(t)
	src := e.newSource(t, "v2-poll")
	uploadS3TestFiles(t, emulatorRegion, src.Bucket, e.S3, emulatorTestObjects...)

	in := createV2Input(t, e.inputConfig(map[string]any{
		"non_aws_bucket_name":  src.Bucket,
		"number_of_workers":    1,
		"bucket_list_interval": "2s",
		"file_selectors":       emulatorTestFileSelectors,
	}))
	pipeline := &countingPipeline{}
	// Once every event is published, run two more listings, so that an
	// object read twice shows in the count.
	var want int64
	for _, n := range emulatorTestEvents {
		want += int64(n)
	}
	var allPublished time.Time
	err := runUntil(t,
		func(ctx context.Context) error {
			return in.Run(inputContext(t, ctx, monitoring.NewRegistry()), pipeline)
		},
		func() bool {
			if allPublished.IsZero() && pipeline.events.Load() >= want {
				allPublished = time.Now()
			}
			return !allPublished.IsZero() && time.Since(allPublished) > 5*time.Second
		},
		func() string {
			return fmt.Sprintf("published %d of %d events (%v)", pipeline.events.Load(), want, pipeline.eventsByObject())
		},
	)
	require.NoError(t, err, "V2 polling input run")
	assert.Equal(t, emulatorTestEvents, pipeline.eventsByObject(), "events published for each object")
}

// TestV2InputRunSQS verifies V2 SQS input against real AWS (requires terraform setup).
func TestV2InputRunSQS(t *testing.T) {
	logp.TestingSetup()

	tfConfig := getTerraformOutputs(t)
	awsCfg := makeAWSConfig(t, tfConfig.AWSRegion)

	drainSQS(t, tfConfig.AWSRegion, tfConfig.QueueURL, awsCfg)

	s3Client := s3.NewFromConfig(awsCfg)
	uploadS3TestFiles(t, tfConfig.AWSRegion, tfConfig.BucketName, s3Client,
		"testdata/events-array.json",
		"testdata/invalid.json",
		"testdata/log.json",
		"testdata/log.ndjson",
		"testdata/multiline.json",
		"testdata/multiline.json.gz",
		"testdata/multiline.txt",
		"testdata/log.txt",
	)

	sqsCfg := makeTestConfigSQS(tfConfig.QueueURL)
	v2in := createV2Input(t, sqsCfg)

	inputCtx, cancel := newV2ContextWithRegistry(t)
	t.Cleanup(cancel)
	time.AfterFunc(20*time.Second, cancel)

	pipeline := &countingPipeline{}

	var eg errgroup.Group
	eg.Go(func() error {
		return v2in.Run(inputCtx, pipeline)
	})

	require.NoError(t, eg.Wait(), "V2 SQS input run")

	eventCount := pipeline.events.Load()
	assert.Positive(t, eventCount, "expected events to be published")
	t.Logf("V2 SQS input published %d events", eventCount)
}

// TestV2InputRunS3 verifies V2 S3 polling against real AWS (requires terraform setup).
func TestV2InputRunS3(t *testing.T) {
	logp.TestingSetup()

	tfConfig := getTerraformOutputs(t)
	awsCfg := makeAWSConfig(t, tfConfig.AWSRegion)

	s3Client := s3.NewFromConfig(awsCfg)
	uploadS3TestFiles(t, tfConfig.AWSRegion, tfConfig.BucketName, s3Client,
		"testdata/events-array.json",
		"testdata/invalid.json",
		"testdata/log.json",
		"testdata/log.ndjson",
		"testdata/multiline.json",
		"testdata/multiline.json.gz",
		"testdata/multiline.txt",
		"testdata/log.txt",
	)

	pollingCfg := makeTestConfigS3(tfConfig.BucketName)
	v2in := createV2Input(t, pollingCfg)

	inputCtx, cancel := newV2ContextWithRegistry(t)
	t.Cleanup(cancel)
	time.AfterFunc(20*time.Second, cancel)

	pipeline := &countingPipeline{}

	var eg errgroup.Group
	eg.Go(func() error {
		return v2in.Run(inputCtx, pipeline)
	})

	require.NoError(t, eg.Wait(), "V2 polling input run")

	eventCount := pipeline.events.Load()
	assert.Positive(t, eventCount, "expected events to be published")
	t.Logf("V2 polling input published %d events", eventCount)
}

// TestV2InputRunSNS verifies V2 SQS input with SNS-wrapped notifications
// against real AWS (requires terraform setup).
func TestV2InputRunSNS(t *testing.T) {
	logp.TestingSetup()

	tfConfig := getTerraformOutputs(t)
	awsCfg := makeAWSConfig(t, tfConfig.AWSRegion)

	drainSQS(t, tfConfig.AWSRegion, tfConfig.QueueURLForSNS, awsCfg)

	s3Client := s3.NewFromConfig(awsCfg)
	uploadS3TestFiles(t, tfConfig.AWSRegion, tfConfig.BucketNameForSNS, s3Client,
		"testdata/events-array.json",
		"testdata/invalid.json",
		"testdata/log.json",
		"testdata/log.ndjson",
		"testdata/multiline.json",
		"testdata/multiline.json.gz",
		"testdata/multiline.txt",
		"testdata/log.txt",
	)

	sqsCfg := makeTestConfigSQS(tfConfig.QueueURLForSNS)
	v2in := createV2Input(t, sqsCfg)

	inputCtx, cancel := newV2ContextWithRegistry(t)
	t.Cleanup(cancel)
	time.AfterFunc(20*time.Second, cancel)

	pipeline := &countingPipeline{}

	var eg errgroup.Group
	eg.Go(func() error {
		return v2in.Run(inputCtx, pipeline)
	})

	require.NoError(t, eg.Wait(), "V2 SNS/SQS input run")

	eventCount := pipeline.events.Load()
	assert.Positive(t, eventCount, "expected events to be published")
	t.Logf("V2 SNS/SQS input published %d events", eventCount)
}
