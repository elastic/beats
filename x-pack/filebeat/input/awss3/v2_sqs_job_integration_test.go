// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build integration

package awss3

import (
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
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	fbjobruntime "github.com/elastic/beats/v7/x-pack/filebeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// TestV2InputSQSJobsOnEmulator runs the aws-s3 V2 SQS input as bounded jobs
// against the AWS Emulator. Each job builds the input from its config with
// the job's scheduler through Filebeat's job adapter, as Filebeat builds it
// with its own, so the input runs its AWS SDK clients against a real S3 bucket
// and SQS queue.
func TestV2InputSQSJobsOnEmulator(t *testing.T) {
	log := logptest.NewTestingLogger(t, "")
	emulator := emulatorForTest(t)
	bq := emulator.NewBucketAndQueue(t, "v2-job")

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

	// Wait until every object's notification is in the queue, plus the
	// s3:TestEvent: the first job must find messages, and the second must not
	// find the queue empty before the last notification arrives.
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
		return queueDepth(sqstypes.QueueAttributeNameApproximateNumberOfMessages) >= objects+1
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
	job, err := fbjobruntime.NewInput(beat.Info{Beat: "filebeat"}, emulatorPlugin(), cfg)
	require.NoError(t, err)

	out := &recordingOutput{}
	host := newHostPipeline(t, out)

	first := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: host, Budget: time.Millisecond}, job)
	require.NoError(t, first.Err)
	assert.Equal(t, jobruntime.Succeeded, first.Result)
	assert.Equal(t, schedule.More, first.Outcome, "the budget was spent with messages left")
	assert.Less(t, first.Published, int64(len(want)), "one receive of number_of_workers messages")
	assert.Equal(t, first.Published, first.Acked)
	assert.Equal(t, status.Running, first.Health.Status)
	// A job returns once the messages it received are deleted. With a 5m
	// visibility timeout, one it left undeleted would still be in flight.
	assert.Zero(t, queueDepth(sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible), "the first job's messages were deleted")

	second := jobruntime.Run(t.Context(), jobruntime.Job{ID: sqsJobID, InputType: inputName, Logger: log, Pipeline: host, Budget: time.Minute}, job)
	require.NoError(t, second.Err)
	assert.Equal(t, jobruntime.Succeeded, second.Result)
	assert.Equal(t, schedule.Exhausted, second.Outcome, "the job drained the queue")
	assert.Equal(t, second.Published, second.Acked)
	assert.Equal(t, status.Running, second.Health.Status)

	t.Logf("the first job published %d events, the second %d", first.Published, second.Published)
	assert.EqualValues(t, len(want), first.Published+second.Published)
	assert.Equal(t, want, out.messages(), "every line of every object, once, across the two jobs")
	assert.Zero(t, queueDepth(
		sqstypes.QueueAttributeNameApproximateNumberOfMessages,
		sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible,
	), "every message, the s3:TestEvent included, was deleted")
}

// emulatorPlugin returns the aws-s3 plugin a job runs, over an in-memory
// store: SQS mode keeps no cursor.
func emulatorPlugin() fbjobruntime.PluginFactory {
	return func(log *logp.Logger, scheduler schedule.Scheduler) v2.Plugin {
		return Plugin(log, openTestStatestore(), nil, scheduler)
	}
}
