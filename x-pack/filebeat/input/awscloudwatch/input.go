// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// This file was contributed to by generative AI

package awscloudwatch

import (
	"context"
	"fmt"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/cfgwarn"
	"github.com/elastic/beats/v7/libbeat/feature"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/libbeat/statestore"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	awscommon "github.com/elastic/beats/v7/x-pack/libbeat/common/aws"
	"github.com/elastic/beats/v7/x-pack/libbeat/statusreporterhelper"
)

const (
	inputName = "aws-cloudwatch"
)

func Plugin(logger *logp.Logger, store statestore.States) v2.Plugin {
	return v2.Plugin{
		Name:       inputName,
		Stability:  feature.Stable,
		Deprecated: false,
		Info:       "Collect logs from cloudwatch",
		Manager:    &cloudwatchInputManager{store: store, logger: logger},
	}
}

type cloudwatchInputManager struct {
	store  statestore.States
	logger *logp.Logger
}

func (im *cloudwatchInputManager) Close() {}

func (im *cloudwatchInputManager) Create(cfg *conf.C) (v2.Input, error) {
	config := defaultConfig()
	if err := cfg.Unpack(&config); err != nil {
		return nil, err
	}

	return newInput(config, im.store, im.logger)
}

// cloudwatchInput is an input for reading logs from CloudWatch periodically.
type cloudwatchInput struct {
	config    config
	awsConfig awssdk.Config
	store     statestore.States
	metrics   *inputMetrics
	status    status.StatusReporter
}

func newInput(config config, store statestore.States, logger *logp.Logger) (*cloudwatchInput, error) {
	logger.Warn(cfgwarn.Beta("aws-cloudwatch input type is used"))

	// perform AWS configuration validation
	awsConfig, err := awscommon.InitializeAWSConfig(config.AWSConfig, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize AWS credentials: %w", err)
	}

	return &cloudwatchInput{
		config:    config,
		store:     store,
		awsConfig: awsConfig,
	}, nil
}

func (in *cloudwatchInput) Name() string { return inputName }

func (in *cloudwatchInput) Test(ctx v2.TestContext) error {
	return nil
}

func (in *cloudwatchInput) Run(inputContext v2.Context, pipeline beat.Pipeline) error {
	ctx := inputContext.Cancelation
	log := inputContext.Logger

	// setup status reporter
	in.status = statusreporterhelper.New(inputContext, log, "CloudWatch")
	in.status.UpdateStatus(status.Starting, "Input starting")

	handler, err := newStateHandler(log, in.config, in.store, inputContext.ID)
	if err != nil {
		in.status.UpdateStatus(status.Failed, fmt.Sprintf("State registry creation failure: %s", err.Error()))
		return fmt.Errorf("failed to create state handler: %w", err)
	}
	defer handler.Close()

	in.status.UpdateStatus(status.Configuring, "Configuring input")
	var logGroupIDs []string
	logGroupIDs, region, err := fromConfig(in.config, in.awsConfig)
	if err != nil {
		in.status.UpdateStatus(status.Failed, fmt.Sprintf("Configuration loading error: %s", err.Error()))
		return fmt.Errorf("error processing configurations: %w", err)
	}

	in.awsConfig.Region = region
	svc := cloudwatchlogs.NewFromConfig(in.awsConfig, func(o *cloudwatchlogs.Options) {
		if in.config.AWSConfig.FIPSEnabled {
			o.EndpointOptions.UseFIPSEndpoint = awssdk.FIPSEndpointStateEnabled
		}
	})

	if len(logGroupIDs) == 0 {
		// We haven't extracted group identifiers directly from the input configurations,
		// now fallback to provided LogGroupNamePrefix and use derived service client to derive logGroupIDs
		logGroupIDs, err = getLogGroupNames(ctx, svc, in.config.LogGroupNamePrefix, in.config.IncludeLinkedAccountsForPrefixMode, in.config.APITimeout)
		if err != nil {
			in.status.UpdateStatus(status.Failed, fmt.Sprintf("Configuration loading error: %s", err.Error()))
			return fmt.Errorf("failed to get log group names from LogGroupNamePrefix: %w", err)
		}
	}

	in.metrics = newInputMetrics(inputContext.MetricsRegistry)
	cwPoller := newCloudwatchPoller(
		log.Named("cloudwatch_poller"),
		in.metrics,
		region,
		in.config,
		handler,
		in.status)

	in.status.UpdateStatus(status.Running, "Input is running")

	cwPoller.metrics.logGroupsTotal.Add(uint64(len(logGroupIDs)))
	err = cwPoller.startWorkers(ctx, svc, pipeline)
	if err != nil {
		in.status.UpdateStatus(status.Failed, fmt.Sprintf("Error starting input processors: %s", err.Error()))
		return err
	}

	log.Debugf("Config latency = %s", cwPoller.config.Latency)
	log.Debugf("Config scan_frequency = %s", cwPoller.config.ScanFrequency)
	log.Debugf("Config api_sleep = %s", cwPoller.config.APISleep)
	cwPoller.receive(ctx, logGroupIDs, time.Now)
	in.status.UpdateStatus(status.Stopped, "Input execution ended")

	return nil
}

// fromConfig is a helper to parse input configurations and derive logGroupIDs & aws region
// Returned logGroupIDs could be empty, which require other fallback mechanisms to derive them.
// See getLogGroupNames for example.
func fromConfig(cfg config, awsCfg awssdk.Config) (logGroupIDs []string, region string, err error) {
	// LogGroupARN has precedence over LogGroupName & RegionName
	if cfg.LogGroupARN != "" {
		parsedArn, err := arn.Parse(cfg.LogGroupARN)
		if err != nil {
			return nil, "", fmt.Errorf("failed to parse log group ARN: %w", err)
		}

		if parsedArn.Region == "" {
			return nil, "", fmt.Errorf("failed to parse log group ARN: missing region")
		}

		// refine to match AWS API parameter regex of logGroupIdentifier
		groupId := strings.TrimSuffix(cfg.LogGroupARN, ":*")
		logGroupIDs = append(logGroupIDs, groupId)

		return logGroupIDs, parsedArn.Region, nil
	}

	// then fallback to LogrGroupName
	if cfg.LogGroupName != "" {
		logGroupIDs = append(logGroupIDs, cfg.LogGroupName)
	}

	// finally derive region
	if cfg.RegionName != "" {
		region = cfg.RegionName
	} else {
		region = awsCfg.Region
	}

	return logGroupIDs, region, nil
}

// getLogGroupNames uses DescribeLogGroups API to retrieve LogGroupArn entries that matches the provided logGroupNamePrefix
func getLogGroupNames(ctx context.Context, svc *cloudwatchlogs.Client, logGroupNamePrefix string, withLinkedAccount bool, apiTimeout time.Duration) ([]string, error) {
	// construct DescribeLogGroupsInput
	describeLogGroupsInput := &cloudwatchlogs.DescribeLogGroupsInput{
		LogGroupNamePrefix:    awssdk.String(logGroupNamePrefix),
		IncludeLinkedAccounts: awssdk.Bool(withLinkedAccount),
	}

	// make API request
	var logGroupIDs []string
	paginator := cloudwatchlogs.NewDescribeLogGroupsPaginator(svc, describeLogGroupsInput)
	for paginator.HasMorePages() && ctx.Err() == nil {
		pageCtx := ctx
		var cancel context.CancelFunc
		if apiTimeout > 0 {
			pageCtx, cancel = context.WithTimeout(ctx, apiTimeout)
		}
		page, err := paginator.NextPage(pageCtx)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			return nil, fmt.Errorf("error DescribeLogGroups with Paginator: %w", err)
		}

		for _, lg := range page.LogGroups {
			logGroupIDs = append(logGroupIDs, *lg.LogGroupArn)
		}
	}
	return logGroupIDs, nil
}
