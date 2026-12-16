// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awss3

import (
	"fmt"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/feature"
	"github.com/elastic/beats/v7/libbeat/features"
	"github.com/elastic/beats/v7/libbeat/statestore"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/paths"
	awscommon "github.com/elastic/beats/v7/x-pack/libbeat/common/aws"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

const inputName = "aws-s3"

// Plugin returns the aws-s3 input plugin. scheduler runs the collection
// cycles of the V2 implementation (features.aws_s3_v2); Filebeat passes
// schedule.Periodic. The legacy implementation runs its own loop.
func Plugin(logger *logp.Logger, store statestore.States, p *paths.Path, scheduler schedule.Scheduler) v2.Plugin {
	return v2.Plugin{
		Name:       inputName,
		Stability:  feature.Stable,
		Deprecated: false,
		Info:       "Collect logs from s3",
		Manager:    &s3InputManager{store: store, logger: logger, path: p, scheduler: scheduler},
	}
}

type s3InputManager struct {
	store     statestore.States
	logger    *logp.Logger
	path      *paths.Path
	scheduler schedule.Scheduler
}

func (im *s3InputManager) Close() {}

func (im *s3InputManager) Create(cfg *conf.C) (v2.Input, error) {
	config := defaultConfig()
	if err := cfg.Unpack(&config); err != nil {
		return nil, err
	}

	if features.AwsS3V2() {
		return newInputV2(config, im.store, im.path, im.scheduler, im.logger)
	}

	awsConfig, err := awscommon.InitializeAWSConfig(config.AWSConfig, im.logger)
	if err != nil {
		return nil, fmt.Errorf("initializing AWS config: %w", err)
	}

	if config.RegionName != "" {
		// The awsConfig now contains the region from the credential profile or default region
		// if the region is explicitly set in the config, then it wins
		awsConfig.Region = config.RegionName
	}

	if config.QueueURL != "" {
		return newSQSReaderInput(config, awsConfig, im.path), nil
	}

	if config.BucketARN != "" || config.AccessPointARN != "" || config.NonAWSBucketName != "" {
		return newS3PollerInput(config, awsConfig, im.store)
	}

	return nil, fmt.Errorf("configuration has no SQS queue URL and no S3 bucket ARN")
}
