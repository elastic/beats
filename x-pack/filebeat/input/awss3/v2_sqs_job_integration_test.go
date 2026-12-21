// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build integration

package awss3

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/management/status"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/x-pack/libbeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// TestV2InputSQSJobsOnEmulator runs the aws-s3 V2 SQS input as bounded jobs
// against the AWS Emulator. Each job builds the input from its config with
// the job's scheduler, as Filebeat builds it with its own, so the input runs
// its AWS SDK clients against a real S3 bucket and SQS queue.
func TestV2InputSQSJobsOnEmulator(t *testing.T) {
	log := logptest.NewTestingLogger(t, "")
	emulator := emulatorForTest(t)
	bq := emulator.newBucketAndQueue(t, "v2-job")

	const objects, linesPerObject = 6, 5
	var want []string
	for i := range objects {
		var body strings.Builder
		for j := range linesPerObject {
			line := fmt.Sprintf("object %d line %d", i, j)
			want = append(want, line)
			body.WriteString(line + "\n")
		}
		_, err := emulator.S3.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket:      awssdk.String(bq.Bucket),
			Key:         awssdk.String(fmt.Sprintf("job-%d.log", i)),
			Body:        strings.NewReader(body.String()),
			ContentType: awssdk.String("text/plain"),
		})
		require.NoError(t, err)
	}
	slices.Sort(want)

	// The first job's budget is spent at its first safe point, so it must
	// find messages to receive: wait until every object's notification is
	// in the queue.
	queueDepth := func(attrs ...sqstypes.QueueAttributeName) int {
		out, err := emulator.SQS.GetQueueAttributes(t.Context(), &sqs.GetQueueAttributesInput{
			QueueUrl:       &bq.QueueURL,
			AttributeNames: attrs,
		})
		require.NoError(t, err)
		var n int
		for _, attr := range attrs {
			v, err := strconv.Atoi(out.Attributes[string(attr)])
			require.NoError(t, err)
			n += v
		}
		return n
	}
	require.Eventually(t, func() bool {
		return queueDepth(sqstypes.QueueAttributeNameApproximateNumberOfMessages) >= objects
	}, 30*time.Second, 100*time.Millisecond, "the object-created notifications did not reach the queue")

	enableV2(t)
	cfg := conf.MustNewConfigFrom(map[string]any{
		"queue_url":          bq.QueueURL,
		"region":             emulatorRegion,
		"endpoint":           emulator.Endpoint,
		"access_key_id":      emulator.Key,
		"secret_access_key":  emulator.Secret,
		"ssl":                map[string]any{"certificate_authorities": []string{emulator.CAFile}},
		"number_of_workers":  2,
		"visibility_timeout": "5m",
		"path_style":         true,
		// The receive that finds the queue empty ends a job: keep its long
		// poll short.
		"sqs.wait_time": "1s",
	})
	job := func(ctx context.Context, env jobruntime.Env) error {
		in, err := Plugin(log, openTestStatestore(), nil, env.Scheduler).Manager.Create(cfg)
		if err != nil {
			return err
		}
		inputCtx := v2.Context{
			Logger:          log,
			ID:              "aws-s3-job",
			Cancelation:     ctx,
			MetricsRegistry: monitoring.NewRegistry(),
		}.WithStatusReporter(env.Status)
		return in.Run(inputCtx, env.Pipeline)
	}

	out := &recordingOutput{}
	host := newHostPipeline(t, out)

	first := jobruntime.Run(t.Context(), jobruntime.Job{Pipeline: host, Budget: time.Millisecond}, job)
	require.NoError(t, first.Err)
	assert.True(t, first.Complete())
	assert.Equal(t, schedule.More, first.Outcome, "the budget was spent with messages left")
	assert.Less(t, first.Published, int64(len(want)), "one receive of number_of_workers messages")
	assert.Equal(t, first.Published, first.Acked)
	assert.Equal(t, status.Running, first.Health.Status)

	second := jobruntime.Run(t.Context(), jobruntime.Job{Pipeline: host, Budget: time.Minute}, job)
	require.NoError(t, second.Err)
	assert.True(t, second.Complete())
	assert.Equal(t, schedule.Exhausted, second.Outcome, "the job drained the queue")
	assert.Equal(t, second.Published, second.Acked)
	assert.Equal(t, status.Running, second.Health.Status)

	t.Logf("the first job published %d events, the second %d", first.Published, second.Published)
	assert.EqualValues(t, len(want), first.Published+second.Published)
	assert.Equal(t, want, out.messages(), "every line of every object, once, across the two jobs")

	// A message is deleted once its events are acknowledged, on a goroutine
	// of the input's own, so a job can end before its deletes. The Filebeat
	// adapter is to wait for them (elastic/ingest-dev#11027, B4). With a 5m
	// visibility timeout, a message left undeleted stays in the queue.
	assert.Eventually(t, func() bool {
		return queueDepth(
			sqstypes.QueueAttributeNameApproximateNumberOfMessages,
			sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible,
		) == 0
	}, 30*time.Second, 100*time.Millisecond, "every message, the s3:TestEvent included, was deleted")
}
