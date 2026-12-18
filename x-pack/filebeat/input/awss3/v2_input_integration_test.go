// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// These tests run the V2 aws-s3 input against real AWS resources created
// with Terraform. See _meta/terraform/README.md. The same input runs against
// the AWS Emulator, with no AWS account, in emulator_integration_test.go.

//go:build integration && aws

package awss3

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/elastic/beats/v7/pkg/logp"
)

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
