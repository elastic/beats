// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awss3

import (
	"context"
	"fmt"
	"sync"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/libbeat/statestore"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/paths"
	awscommon "github.com/elastic/beats/v7/x-pack/libbeat/common/aws"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
	"github.com/elastic/beats/v7/x-pack/libbeat/statusreporterhelper"
)

// inputV2 is the V2 implementation of the aws-s3 input, gated behind
// the features.AwsS3V2 flag. It is a drop-in replacement for the legacy
// SQS reader and S3 poller inputs.
type inputV2 struct {
	config    config
	store     statestore.States
	path      *paths.Path
	scheduler schedule.Scheduler
	log       *logp.Logger
}

func newInputV2(cfg config, store statestore.States, path *paths.Path, scheduler schedule.Scheduler, log *logp.Logger) (*inputV2, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid aws-s3 v2 config: %w", err)
	}
	return &inputV2{
		config:    cfg,
		store:     store,
		path:      path,
		scheduler: scheduler,
		log:       log,
	}, nil
}

func (*inputV2) Name() string { return inputName }

func (*inputV2) Test(v2.TestContext) error { return nil }

func (in *inputV2) Run(inputCtx v2.Context, pipeline beat.Pipeline) error {
	st := statusreporterhelper.New(inputCtx, inputCtx.Logger, "aws-s3 V2")
	st.UpdateStatus(status.Starting, "Input starting")

	log := inputCtx.Logger.With("queue_url", in.config.QueueURL, "bucket_arn", in.config.getBucketARN())
	log.Info("aws-s3 V2 input starting")

	awsCfg, err := awscommon.InitializeAWSConfig(in.config.AWSConfig, log)
	if err != nil {
		st.UpdateStatus(status.Failed, fmt.Sprintf("AWS config init failed: %s", err))
		return fmt.Errorf("initializing AWS config: %w", err)
	}

	ctx := inputCtx.Cancelation

	if in.config.QueueURL != "" {
		err = in.runSQS(ctx, log, awsCfg, pipeline, inputCtx)
	} else {
		st.UpdateStatus(status.Starting, "Input starting")
		err = in.runPolling(ctx, log, st, awsCfg, pipeline, inputCtx)
		if err == nil {
			st.UpdateStatus(status.Stopped, "Input execution ended")
		}
	}

	log.Info("aws-s3 V2 input stopping")
	return err
}

func (in *inputV2) runSQS(ctx context.Context, log *logp.Logger, awsCfg awssdk.Config, pipeline beat.Pipeline, inputCtx v2.Context) error {
	health := newSQSHealth(inputCtx, log.Named("health"))
	health.UpdateStatus(status.Starting, "Input starting")

	region := in.resolveSQSRegion(awsCfg)
	if region == "" {
		health.UpdateStatus(status.Failed, "Cannot determine SQS region")
		return fmt.Errorf("region not specified and failed to get AWS region from queue_url: %w", errBadQueueURL)
	}
	awsCfg.Region = region

	sqsAPI := &awsSQSAPI{
		client:            sqs.NewFromConfig(awsCfg, in.config.sqsConfigModifier),
		queueURL:          in.config.QueueURL,
		apiTimeout:        in.config.APITimeout,
		visibilityTimeout: in.config.VisibilityTimeout,
		longPollWaitTime:  in.config.SQSWaitTime,
	}
	s3API := newAWSs3API(s3.NewFromConfig(awsCfg, in.config.s3ConfigModifier), log)

	return in.runSQSWithClients(ctx, log, health, sqsAPI, s3API, pipeline, inputCtx)
}

// runSQSWithClients runs the SQS input against the given SQS and S3 clients.
func (in *inputV2) runSQSWithClients(ctx context.Context, log *logp.Logger, health *sqsHealth, sqsAPI sqsAPI, s3API s3API, pipeline beat.Pipeline, inputCtx v2.Context) error {
	// Validate the pipeline (including processors) before starting the
	// receive loop so config errors are reported without needing an SQS
	// round-trip. On failure, block until cancelled so the DEGRADED status
	// remains visible to the management framework (which overwrites status
	// when Run returns).
	probeACK := newAWSACKHandler()
	probeClient, err := createPipelineClient(pipeline, probeACK)
	if err != nil {
		health.SetWorkerError(err)
		<-ctx.Done()
		return nil
	}
	probeACK.Close()
	probeClient.Close()

	metrics := newInputMetrics(inputCtx.MetricsRegistry, in.config.NumberOfWorkers, logp.NewNopLogger())
	defer metrics.Close()

	processor := newObjectProcessorV2(s3API, metrics, in.config.getFileSelectors(), in.config.BackupConfig)

	script, err := newScriptFromConfig(log.Named("sqs_script"), in.config.SQSScript, in.path)
	if err != nil {
		health.UpdateStatus(status.Failed, fmt.Sprintf("Script init failed: %s", err))
		return fmt.Errorf("failed to initialize SQS script: %w", err)
	}

	disc := newSQSDiscoveryV2(sqsDiscoveryV2Config{
		SQS:               sqsAPI,
		S3Move:            s3API,
		QueueURL:          in.config.QueueURL,
		VisibilityTimeout: in.config.VisibilityTimeout,
		MaxReceiveCount:   in.config.SQSMaxReceiveCount,
		Script:            script,
		Processor:         processor,
		Metrics:           metrics,
		Log:               log.Named("sqs"),
		Health:            health,
	})

	co := newConcurrencyObserver(concurrencyObserverConfig{
		MaxWorkers:     in.config.NumberOfWorkers,
		AdjustCooldown: 5 * time.Second,
		Log:            log.Named("flow"),
		Registry:       inputCtx.MetricsRegistry,
	})

	// Start queue depth monitor. It lives as long as this call, not ctx: a
	// scheduler can end the schedule while ctx is still live, and the
	// monitor must stop before the metrics it writes are closed.
	monitorCtx, stopMonitor := context.WithCancel(ctx)
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		messageCountMonitor{sqs: sqsAPI, metrics: metrics}.run(monitorCtx)
	}()
	defer func() {
		stopMonitor()
		<-monitorDone
	}()

	health.UpdateStatus(status.Running, "Input is running")

	// Worker pool bounded by number_of_workers. The adaptive controller
	// observes per-publish latency and records effective concurrency; actual
	// throttling happens at the publish layer via publishWithBackpressure.
	sem := make(chan struct{}, in.config.NumberOfWorkers)
	var wg sync.WaitGroup

	// The scheduler decides when the input receives. Each cycle receives
	// until the queue looks idle, its budget is spent or a receive fails;
	// sqsRetryDelay is the input's wait between the end of one cycle and the
	// start of the next. Messages being processed carry on after their cycle
	// ended; only receiving stops. The cycle's context bounds receiving;
	// waiting for a worker and processing use the input's ctx, so only
	// stopping the input abandons a message already received.
	err = in.scheduler.Run(ctx, sqsRetryDelay, func(cycleCtx context.Context, budget schedule.Budget) (schedule.Outcome, error) {
		return disc.ReceiveUntilIdle(cycleCtx, budget, in.config.NumberOfWorkers, func(msg types.Message) {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			wg.Add(1)
			go func() {
				defer func() { <-sem; wg.Done() }()
				in.processSQSMessage(ctx, disc, co, msg, pipeline, metrics)
			}()
		})
	})

	wg.Wait()
	// A schedule that ends while ctx is live, as a job's does, ended the
	// input's work: wait until every message is done, deleted or returned
	// with its events acknowledged, so that the input returns with its work
	// finished and its failures reported. A stop does not wait: ctx bounds
	// the wait, and a Beat's schedule ends only when ctx does.
	if ctx.Err() == nil && disc.WaitDone(ctx) == nil {
		health.Ended()
	}
	health.UpdateStatus(status.Stopped, "Input execution ended")
	if ctx.Err() != nil {
		// Stopping is not an error, as before.
		return nil
	}
	return err
}

func (in *inputV2) processSQSMessage(ctx context.Context, disc *sqsDiscoveryV2, co *concurrencyObserver, msg types.Message, pipeline beat.Pipeline, metrics *inputMetrics) {
	id := metrics.beginSQSWorker()
	defer metrics.endSQSWorker(id)

	acks := newAWSACKHandler()
	client, err := createPipelineClient(pipeline, acks)
	if err != nil {
		disc.log.Errorf("failed to create pipeline client: %v", err)
		return
	}
	defer func() {
		acks.Close()
		client.Close()
	}()

	publishCount := 0
	result := disc.ProcessMessage(ctx, &msg, func(e beat.Event) {
		publishWithBackpressure(co, 50*time.Millisecond, func() {
			client.Publish(e)
		})
		metrics.s3EventsCreatedTotal.Inc()
		publishCount++
	})

	switch {
	case result.stopped:
		// The message is not deleted, so there is nothing to wait for: return
		// it to the queue now. Its events are still counted, so the ACK
		// handler keeps reading their ACKs after the deferred acks.Close.
		// Otherwise those ACKs would fill its channel and block the queue's
		// ACK loop for every input.
		acks.Add(publishCount, nil)
		result.Done()
	case publishCount == 0:
		result.Done()
	default:
		acks.Add(publishCount, result.Done)
	}
}

func (in *inputV2) runPolling(ctx context.Context, log *logp.Logger, st status.StatusReporter, awsCfg awssdk.Config, pipeline beat.Pipeline, inputCtx v2.Context) error {
	// Validate the pipeline (including processors) early. Block on failure
	// so the DEGRADED status stays visible (the compat runner overwrites
	// status when Run returns).
	probeACK := newAWSACKHandler()
	probeClient, err := createPipelineClient(pipeline, probeACK)
	if err != nil {
		st.UpdateStatus(status.Degraded, fmt.Sprintf("Pipeline connection failed: %s", err))
		<-ctx.Done()
		return nil
	}
	probeACK.Close()
	probeClient.Close()

	if in.config.RegionName != "" {
		awsCfg.Region = in.config.RegionName
	}

	s3Client := s3.NewFromConfig(awsCfg, in.config.s3ConfigModifier)

	// Detect bucket region for AWS buckets.
	if in.config.NonAWSBucketName == "" {
		regionName, err := getRegionForBucket(ctx, s3Client, in.config.getBucketName())
		if err != nil {
			st.UpdateStatus(status.Failed, fmt.Sprintf("Failed to get bucket region: %s", err))
			return fmt.Errorf("failed to get AWS region for bucket: %w", err)
		}
		if regionName != awsCfg.Region {
			awsCfg.Region = regionName
			s3Client = s3.NewFromConfig(awsCfg, in.config.s3ConfigModifier)
		}
	}

	s3API := newAWSs3API(s3Client, log)

	metrics := newInputMetrics(inputCtx.MetricsRegistry, in.config.NumberOfWorkers, logp.NewNopLogger())
	defer metrics.Close()

	processor := newObjectProcessorV2(s3API, metrics, in.config.getFileSelectors(), in.config.BackupConfig)

	capacity := 0
	if in.config.LexicographicalOrdering {
		capacity = in.config.LexicographicalLookbackKeys
	}
	registry, err := newStateRegistryV2(stateRegistryV2Config{
		Log:       log,
		Store:     in.store,
		Bucket:    getBucketNameFromARN(in.config.getBucketARN()),
		KeyPrefix: in.config.BucketListPrefix,
		Capacity:  capacity,
	})
	if err != nil {
		st.UpdateStatus(status.Failed, fmt.Sprintf("State registry init failed: %s", err))
		return fmt.Errorf("creating state registry: %w", err)
	}
	defer registry.Close()

	poller := newPollingDiscoveryV2(pollingDiscoveryV2Config{
		S3:              s3API,
		Processor:       processor,
		Registry:        registry,
		Metrics:         metrics,
		Log:             log.Named("s3"),
		Status:          st,
		BucketARN:       in.config.getBucketARN(),
		ListPrefix:      in.config.BucketListPrefix,
		ExcludePrefix:   in.config.backupPrefixToExclude(),
		ListInterval:    in.config.BucketListInterval,
		NumWorkers:      in.config.NumberOfWorkers,
		Region:          awsCfg.Region,
		Provider:        in.config.ProviderOverride,
		Lexicographical: in.config.LexicographicalOrdering,
		FilterProvider:  newFilterProvider(&in.config),
	})

	st.UpdateStatus(status.Running, "Input is running")
	poller.Run(ctx, pipeline)
	return nil
}

func (in *inputV2) resolveSQSRegion(awsCfg awssdk.Config) string {
	if in.config.RegionName != "" {
		return in.config.RegionName
	}
	if r := getRegionFromQueueURL(in.config.QueueURL); r != "" {
		return r
	}
	if awsCfg.Region != "" {
		return awsCfg.Region
	}
	if in.config.AWSConfig.DefaultRegion != "" {
		return in.config.AWSConfig.DefaultRegion
	}
	return ""
}
