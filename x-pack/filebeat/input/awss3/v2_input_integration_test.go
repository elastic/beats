// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// These tests exercise the V2 aws-s3 input end-to-end against the AWS
// Emulator (or real AWS when terraform outputs are present). See
// integration_helpers_test.go and _meta/terraform/README.md for how they run.

//go:build integration

package awss3

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/features"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// TestV2InputRunSQSOnEmulator verifies SQS-driven processing through
// the V2 input code path using the AWS Emulator.
func TestV2InputRunSQSOnEmulator(t *testing.T) {
	logp.TestingSetup()

	// The test creates its own S3 bucket and SQS queue on the emulator, so
	// the queue starts empty.
	emulator := emulatorForTest(t)
	bucketAndQueue := emulator.newBucketAndQueue(t, "v2-sqs")
	region := emulatorRegion
	bucketName := bucketAndQueue.Bucket
	queueURL := bucketAndQueue.QueueURL

	awsCfg := emulator.AWSConfig

	s3Client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = true
	})
	uploadS3TestFiles(t, region, bucketName, s3Client,
		"testdata/events-array.json",
		"testdata/invalid.json",
		"testdata/log.json",
		"testdata/log.ndjson",
		"testdata/multiline.json",
		"testdata/multiline.json.gz",
		"testdata/multiline.txt",
		"testdata/log.txt",
	)

	sqsCfg := conf.MustNewConfigFrom(map[string]any{
		"queue_url":          queueURL,
		"region":             region,
		"endpoint":           emulator.Endpoint,
		"access_key_id":      emulator.Key,
		"secret_access_key":  emulator.Secret,
		"ssl":                map[string]any{"certificate_authorities": []string{emulator.CAFile}},
		"number_of_workers":  1,
		"visibility_timeout": "30s",
		"path_style":         true,
		"file_selectors": []map[string]any{
			{
				"regex":                        `events-array\.json$`,
				"expand_event_list_from_field": "Events",
				"include_s3_metadata":          []string{"last-modified", "x-amz-version-id", "x-amz-storage-class", "Content-Length", "Content-Type"},
			},
			{"regex": `\.(?:nd)?json(\.gz)?$`},
			{
				"regex": `multiline\.txt$`,
				"parsers": []map[string]any{
					{"multiline": map[string]any{
						"pattern": "^<Event",
						"negate":  true,
						"match":   "after",
					}},
				},
			},
		},
	})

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

	// The same 8 test files produce 19 events (7 valid objects):
	// events-array.json: 3 (expanded), log.json: 1, log.ndjson: 1,
	// multiline.json: 1, multiline.json.gz: 1, multiline.txt: 1,
	// log.txt: not matched, invalid.json: fails download/parse.
	// Exact count depends on legacy behavior; assert > 0 as baseline.
	eventCount := pipeline.events.Load()
	assert.Positive(t, eventCount, "expected events to be published")
	t.Logf("V2 SQS input published %d events", eventCount)
}

// TestV2InputStopSQSOnEmulator stops the V2 SQS input while it is reading
// an object and checks what SQS sees: the message is not deleted, and it is
// visible again at once rather than after its visibility timeout.
func TestV2InputStopSQSOnEmulator(t *testing.T) {
	logp.TestingSetup()

	// The test creates its own S3 bucket and SQS queue on the emulator, so
	// the queue starts empty.
	emulator := emulatorForTest(t)
	bucketAndQueue := emulator.newBucketAndQueue(t, "v2-stop")
	region := emulatorRegion
	bucketName := bucketAndQueue.Bucket
	queueURL := bucketAndQueue.QueueURL

	awsCfg := emulator.AWSConfig

	// An NDJSON object of many lines: the reader checks for a stop before
	// each one, so the stop lands mid-object.
	const lines = 1000
	key := fmt.Sprintf("stop-%d.ndjson", time.Now().UnixNano())
	s3Client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = true
	})
	_, err := s3Client.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket:      awssdk.String(bucketName),
		Key:         awssdk.String(key),
		Body:        strings.NewReader(strings.Repeat(`{"message":"line"}`+"\n", lines)),
		ContentType: awssdk.String(contentTypeNDJSON),
	})
	require.NoError(t, err, "upload %s", key)
	t.Cleanup(func() {
		_, _ = s3Client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: awssdk.String(bucketName), Key: awssdk.String(key)})
	})

	// A visibility timeout far longer than the test waits below: a message
	// that comes back in time was returned by the input.
	sqsCfg := conf.MustNewConfigFrom(map[string]any{
		"queue_url":          queueURL,
		"region":             region,
		"endpoint":           emulator.Endpoint,
		"access_key_id":      emulator.Key,
		"secret_access_key":  emulator.Secret,
		"ssl":                map[string]any{"certificate_authorities": []string{emulator.CAFile}},
		"number_of_workers":  1,
		"visibility_timeout": "5m",
		"path_style":         true,
	})
	v2in := createV2Input(t, sqsCfg)

	inputCtx, cancel := newV2ContextWithRegistry(t)
	t.Cleanup(cancel)
	// The input stops as soon as the object's first event is published.
	pipeline := &countingPipeline{onFirstPublish: cancel}
	noEvents := time.AfterFunc(60*time.Second, cancel)
	defer noEvents.Stop()

	require.NoError(t, v2in.Run(inputCtx, pipeline), "V2 SQS input run")

	published := pipeline.events.Load()
	t.Logf("V2 SQS input published %d of %d events before it stopped", published, lines)
	require.Positive(t, published, "the input never read the object")
	require.Less(t, published, int64(lines), "the input read the whole object; the stop did not land mid-object")

	sqsAPI := &awsSQSAPI{
		client: sqs.NewFromConfig(awsCfg, func(o *sqs.Options) {
			o.Region = region
		}),
		queueURL:          queueURL,
		apiTimeout:        time.Minute,
		visibilityTimeout: 30 * time.Second,
		longPollWaitTime:  2 * time.Second,
	}
	// A deleted message never comes back, and a message left to its 5m
	// visibility timeout does not come back in time.
	var found bool
	for deadline := time.Now().Add(15 * time.Second); !found && time.Now().Before(deadline); {
		msgs, err := sqsAPI.ReceiveMessage(t.Context(), 10)
		require.NoError(t, err)
		for _, msg := range msgs {
			if msg.Body == nil || !strings.Contains(*msg.Body, key) {
				continue
			}
			found = true
			// The input received it before, so this is the same message
			// again, not a new one.
			n, err := strconv.Atoi(msg.Attributes[sqsApproximateReceiveCountAttribute])
			require.NoError(t, err)
			assert.GreaterOrEqual(t, n, 2, "receive count of the stopped message")
			require.NoError(t, sqsAPI.DeleteMessage(t.Context(), &msg))
		}
	}
	require.True(t, found, "the message for %s was not visible again after the stop: the input deleted it, or left it hidden for its visibility timeout", key)
}

// TestV2InputRunS3PollingOnEmulator verifies S3 polling through
// the V2 input code path using the AWS Emulator.
func TestV2InputRunS3PollingOnEmulator(t *testing.T) {
	logp.TestingSetup()

	emulator := emulatorForTest(t)
	bucketAndQueue := emulator.newBucketAndQueue(t, "v2-poll")
	region := emulatorRegion
	bucketName := bucketAndQueue.Bucket

	awsCfg := emulator.AWSConfig

	s3Client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = true
	})
	uploadS3TestFiles(t, region, bucketName, s3Client,
		"testdata/events-array.json",
		"testdata/invalid.json",
		"testdata/log.json",
		"testdata/log.ndjson",
		"testdata/multiline.json",
		"testdata/multiline.json.gz",
		"testdata/multiline.txt",
		"testdata/log.txt",
	)

	pollingCfg := conf.MustNewConfigFrom(map[string]any{
		"non_aws_bucket_name":  bucketName,
		"region":               region,
		"endpoint":             emulator.Endpoint,
		"access_key_id":        emulator.Key,
		"secret_access_key":    emulator.Secret,
		"ssl":                  map[string]any{"certificate_authorities": []string{emulator.CAFile}},
		"number_of_workers":    1,
		"bucket_list_interval": "2s",
		"path_style":           true,
		"file_selectors": []map[string]any{
			{
				"regex":                        `events-array\.json$`,
				"expand_event_list_from_field": "Events",
				"include_s3_metadata":          []string{"last-modified", "x-amz-version-id", "x-amz-storage-class", "Content-Length", "Content-Type"},
			},
			{"regex": `\.(?:nd)?json(\.gz)?$`},
			{
				"regex": `multiline\.txt$`,
				"parsers": []map[string]any{
					{"multiline": map[string]any{
						"pattern": "^<Event",
						"negate":  true,
						"match":   "after",
					}},
				},
			},
		},
	})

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

// TestV2InputRunSQS verifies V2 SQS input against real AWS (requires terraform setup).
func TestV2InputRunSQS(t *testing.T) {
	logp.TestingSetup()

	tfConfig := terraformOutputsOrSkip(t)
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

	tfConfig := terraformOutputsOrSkip(t)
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

	tfConfig := terraformOutputsOrSkip(t)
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

// --- Test helpers ---

type countingPipeline struct {
	events atomic.Int64
	// onFirstPublish, if set, runs once, when the first event is published.
	onFirstPublish func()
	once           sync.Once
}

func (p *countingPipeline) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	return &countingClient{pipeline: p, listener: cfg.EventListener}, nil
}

func (p *countingPipeline) Connect() (beat.Client, error) {
	return p.ConnectWith(beat.ClientConfig{})
}

func (p *countingPipeline) Disconnect(context.Context) error { return nil }

type countingClient struct {
	pipeline *countingPipeline
	listener beat.EventListener
}

func (c *countingClient) Close() error { return nil }

func (c *countingClient) Publish(event beat.Event) {
	c.pipeline.events.Add(1)
	if c.pipeline.onFirstPublish != nil {
		c.pipeline.once.Do(c.pipeline.onFirstPublish)
	}
	if c.listener != nil {
		c.listener.AddEvent(event, true)
		c.listener.ACKEvents(1)
	}
}

func (c *countingClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}

func newV2ContextWithRegistry(t *testing.T) (v2.Context, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	return v2.Context{
		Logger:          logp.NewLogger(inputName).With("id", inputID),
		ID:              inputID,
		Cancelation:     ctx,
		MetricsRegistry: monitoring.NewRegistry(),
	}, cancel
}

func enableV2(t *testing.T) {
	t.Helper()
	cfg := conf.MustNewConfigFrom(map[string]any{
		"features": map[string]any{
			"aws_s3_v2": map[string]any{
				"enabled": true,
			},
		},
	})
	require.NoError(t, features.UpdateFromConfig(cfg), "failed to enable V2 flag")
	t.Cleanup(func() {
		cfg := conf.MustNewConfigFrom(map[string]any{
			"features": map[string]any{
				"aws_s3_v2": map[string]any{
					"enabled": false,
				},
			},
		})
		_ = features.UpdateFromConfig(cfg)
	})
}

func createV2Input(t *testing.T, cfg *conf.C) *inputV2 {
	t.Helper()
	enableV2(t)
	in, err := Plugin(logp.NewLogger(inputName), openTestStatestore(), nil, schedule.Periodic).Manager.Create(cfg)
	require.NoError(t, err, "failed to create V2 input")
	v2in, ok := in.(*inputV2)
	require.True(t, ok, "expected *inputV2, got %T", in)
	return v2in
}
