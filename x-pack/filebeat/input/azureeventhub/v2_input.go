// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// This file was contributed to by generative AI

//go:build !aix

package azureeventhub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/messaging/azeventhubs/v2"
	"github.com/Azure/azure-sdk-for-go/sdk/messaging/azeventhubs/v2/checkpoints"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/acker"
	"github.com/elastic/beats/v7/libbeat/common/backoff"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/transport/httpcommon"
	"github.com/elastic/beats/v7/x-pack/libbeat/statusreporterhelper"
)

const (
	// startPositionEarliest lets the processor start from the earliest
	// available event from the event hub retention period.
	startPositionEarliest = "earliest"
	// startPositionLatest lets the processor start from the latest
	// available event from the event hub retention period.
	startPositionLatest = "latest"
	// processorRestartBackoff is the initial backoff time before
	// restarting the processor.
	processorRestartBackoff = 10 * time.Second
	// processorRestartMaxBackoff is the maximum backoff time before
	// restarting the processor.
	processorRestartMaxBackoff = 120 * time.Second
	// AMQP transport for Event Hub connection.
	transportAmqp = "amqp"
	// WebSocket transport for Event Hub connection.
	transportWebsocket = "websocket"
)

// azureInputConfig the Azure Event Hub input v2,
// that uses the modern Azure Event Hub SDK for Go.
type eventHubInputV2 struct {
	config             azureInputConfig
	log                *logp.Logger
	metrics            *inputMetrics
	checkpointStore    *checkpoints.BlobStore
	consumerClient     *azeventhubs.ConsumerClient
	pipeline           beat.Pipeline
	messageDecoder     messageDecoder
	migrationAssistant *migrationAssistant
	setupFn            func(ctx context.Context) error
	status             status.StatusReporter
}

// checkpointMetadata excludes payloads and AMQP metadata from pending acknowledgments.
type checkpointMetadata struct {
	offset         string
	sequenceNumber int64
}

// newEventHubInputV2 creates a new instance of the Azure Event Hub input v2,
// that uses the modern Azure Event Hub SDK for Go.
func newEventHubInputV2(config azureInputConfig, log *logp.Logger) (v2.Input, error) {
	in := &eventHubInputV2{
		config: config,
		log:    log.Named(inputName),
	}
	in.setupFn = in.setup
	return in, nil
}

func (in *eventHubInputV2) Name() string {
	return inputName
}

func (in *eventHubInputV2) Test(v2.TestContext) error {
	return nil
}

// Run starts the Azure Event Hub input v2.
func (in *eventHubInputV2) Run(
	inputContext v2.Context,
	pipeline beat.Pipeline,
) error {
	var err error

	// Setting up the status reporter helper
	in.status = statusreporterhelper.New(inputContext, in.log, "Azure Event Hub")

	// When the input is initializing before attempting to connect to Azure Event Hub.
	in.status.UpdateStatus(status.Starting, "Input starting")

	ctx := inputContext.Cancelation

	// Setup input metrics
	inputMetrics := newInputMetrics(inputContext.MetricsRegistry, in.log)
	in.metrics = inputMetrics

	// When setting up Azure Event Hub client and validating configuration.
	in.status.UpdateStatus(status.Configuring, "Configuring input")

	// Initialize the components needed to process events.
	err = in.setupFn(ctx)
	if err != nil {
		in.status.UpdateStatus(status.Failed, fmt.Sprintf("Failed to set up input: %s", err.Error()))
		return err
	}
	defer in.teardown(ctx)

	// Store a reference to the pipeline, so we
	// can create a new pipeline client for each
	// partition.
	in.pipeline = pipeline

	// Start the main run loop (blocking call).
	// Update input status to running.
	in.status.UpdateStatus(status.Running, "Input is running")
	err = in.run(ctx)
	if err != nil {
		// for future failures outside of the errored processor state
		in.status.UpdateStatus(status.Failed, fmt.Sprintf("Run failed: %s", err.Error()))
		return err
	}
	// did not error out, but the run loop finished
	in.status.UpdateStatus(status.Stopped, "")
	return nil
}

// setup initializes the components needed to process events.
func (in *eventHubInputV2) setup(ctx context.Context) error {
	sanitizers, err := newSanitizers(in.config.Sanitizers, in.config.LegacySanitizeOptions)
	if err != nil {
		return fmt.Errorf("failed to create sanitizers: %w", err)
	}

	// Decode the messages from event hub into
	// a `[]string`.
	in.messageDecoder = messageDecoder{
		config:     in.config,
		log:        in.log,
		metrics:    in.metrics,
		sanitizers: sanitizers,
	}

	// Create the event hub consumer client
	consumerClient, err := CreateEventHubConsumerClient(&in.config, in.log)
	if err != nil {
		in.status.UpdateStatus(status.Failed, fmt.Sprintf("Setup failed on creating consumer client: %s", err.Error()))
		return fmt.Errorf("failed to create consumer client: %w", err)
	}

	// Create the container client
	containerClient, err := CreateStorageAccountContainerClient(&in.config, in.log)
	if err != nil {
		in.status.UpdateStatus(status.Failed, fmt.Sprintf("Setup failed on creating blob container client: %s", err.Error()))
		return fmt.Errorf("failed to create blob container client: %w", err)
	}

	// The modern event hub SDK does not create the container
	// automatically like the old SDK.
	//
	// The new `BlobStore` explicitly says:
	//   "the container must exist before the checkpoint store can be used."
	//
	// We need to ensure it exists before we can use it.
	err = in.ensureContainerExists(ctx, containerClient)
	if err != nil {
		var respError *azcore.ResponseError
		if errors.As(err, &respError) && respError != nil && respError.StatusCode == 403 {
			in.status.UpdateStatus(status.Failed, fmt.Sprintf("Setup failed due to authentication error: %s", err.Error()))
			return fmt.Errorf("authentication error: %w", err)
		}
		return fmt.Errorf("failed to ensure blob container exists: %w", err)
	}

	// Create the checkpoint store.
	//
	// The processor uses the checkpoint store to persist
	// checkpoint information in the container using blobs (one blob
	// for each event hub partition).
	checkpointStore, err := checkpoints.NewBlobStore(containerClient, nil)
	if err != nil {
		return fmt.Errorf("failed to create checkpoint store: %w", err)
	}
	in.checkpointStore = checkpointStore
	in.consumerClient = consumerClient

	// Manage the migration of the checkpoint information
	// from the old Event Hub SDK to the new Event Hub SDK.
	in.migrationAssistant = newMigrationAssistant(
		in.config,
		in.log,
		consumerClient,
		containerClient,
		checkpointStore,
	)

	return nil
}

// teardown releases the resources used by the input.
func (in *eventHubInputV2) teardown(ctx context.Context) {
	if in.consumerClient == nil {
		return
	}

	err := in.consumerClient.Close(ctx)
	if err != nil {
		in.log.Errorw(
			"error closing consumer client",
			"error", err,
		)
	}
}

// run starts the main loop for processing events.
func (in *eventHubInputV2) run(ctx context.Context) error {
	processorOptions, err := createProcessorOptions(in.config)
	if err != nil {
		in.status.UpdateStatus(status.Failed, err.Error())
		return err
	}

	if in.config.MigrateCheckpoint {
		in.log.Infow("checkpoint migration is enabled")
		// Check if we need to migrate the checkpoint store.
		err := in.migrationAssistant.checkAndMigrate(
			ctx,
			in.config.ConsumerGroup,
		)
		if err != nil {
			return fmt.Errorf("checkpoint migration failed: %w", err)
		}
	}

	// Handle the case when the processor stops due to
	// transient errors (network failures) and we need to
	// restart it.
	processorRunBackoff := backoff.NewEqualJitterBackoff(
		processorRestartBackoff,    // initial backoff
		processorRestartMaxBackoff, // max backoff
	)

	for ctx.Err() == nil {
		// Create a new processor for each run.
		//
		// The docs explicitly say that the processor
		// is not reusable.
		processor, err := azeventhubs.NewProcessor(
			in.consumerClient,
			in.checkpointStore,
			processorOptions,
		)
		if err != nil {
			in.log.Errorw("error creating processor", "error", err)
			in.status.UpdateStatus(status.Failed, fmt.Sprintf("Error creating processor. Error: %s", err))
			return err
		}

		// Launch one goroutines for each partition
		// to process events.
		go in.workersLoop(ctx, processor)

		// Run the processor to start processing events (blocking call).
		//
		// Run handles the load balancing loop, blocking until the passed in context
		// is cancelled or it encounters an unrecoverable error.
		//
		// On cancellation, it will return a nil error.
		if err := processor.Run(ctx); err != nil {
			// The processor encountered an unrecoverable error.
			in.log.Errorw("processor stopped with error; restarting after backoff", "error", err)

			// The underlying error type for authentication is internal so we can't cast to it.
			// Instead, we'll check the error message for the status code.
			if strings.Contains(err.Error(), "status code 401") {
				in.status.UpdateStatus(status.Degraded, fmt.Sprintf("Authentication error: %s", err.Error()))
			} else if strings.Contains(err.Error(), "no such host") {
				in.status.UpdateStatus(status.Degraded, fmt.Sprintf("Event Hub not found, although cause could be network partition: %s", err.Error()))
			} else {
				// Update input status to degraded with a more generic issue
				in.status.UpdateStatus(status.Degraded, fmt.Sprintf("Error in event processing: %s", err))
			}

			in.log.Infow("waiting before retrying starting the processor")

			// `Run()` returns an error when the processor thinks it's
			// unrecoverable.
			//
			// We wait before retrying to start the processor.
			processorRunBackoff.Wait(ctx)

			// Update input metrics.
			in.metrics.processorRestarts.Inc()
		}

		in.log.Infow(
			"run completed; restarting the processor if context error is nil",
			"context_error", ctx.Err(),
		)
	}
	return nil
}

func parseProcessorStartPosition(position, version string) (azeventhubs.StartPosition, error) {
	switch position {
	case startPositionEarliest:
		return azeventhubs.StartPosition{Earliest: new(true)}, nil
	case startPositionLatest:
		return azeventhubs.StartPosition{Latest: new(true)}, nil
	}

	startTime, err := time.Parse(time.RFC3339, position)
	if err != nil {
		return azeventhubs.StartPosition{}, fmt.Errorf("invalid processor_start_position %q: expected %q, %q, or an RFC 3339 timestamp: %w",
			position, startPositionEarliest, startPositionLatest, err)
	}
	if version != processorV2 {
		return azeventhubs.StartPosition{}, fmt.Errorf("a timestamp in processor_start_position requires processor_version %q", processorV2)
	}

	// The SDK truncates the timestamp to milliseconds. Exclude that millisecond
	// if it falls before the configured timestamp.
	return azeventhubs.StartPosition{
		EnqueuedTime: &startTime,
		Inclusive:    startTime.Equal(startTime.Truncate(time.Millisecond)),
	}, nil
}

// createProcessorOptions creates the processor options using the input configuration.
func createProcessorOptions(config azureInputConfig) (*azeventhubs.ProcessorOptions, error) {
	defaultStartPosition, err := parseProcessorStartPosition(config.ProcessorStartPosition, config.ProcessorVersion)
	if err != nil {
		return nil, err
	}

	return &azeventhubs.ProcessorOptions{
		//
		// The `LoadBalancingStrategy` controls how the
		// processor distributes the partitions across the
		// consumers.
		//
		// LoadBalancingStrategy offers multiple options:
		//
		// - Balanced
		// - Greedy
		//
		// As of now, we only support the "balanced" load
		// balancing strategy for retro compatibility with
		// the old SDK.
		//
		LoadBalancingStrategy: azeventhubs.ProcessorStrategyBalanced,
		UpdateInterval:        config.ProcessorUpdateInterval,
		// The SDK applies this default only to partitions without checkpoints.
		StartPositions: azeventhubs.StartPositions{
			Default: defaultStartPosition,
		},
	}, nil
}

// ensureContainerExists ensures the blob container exists.
func (in *eventHubInputV2) ensureContainerExists(ctx context.Context, blobContainerClient *container.Client) error {
	exists, err := in.containerExists(ctx, blobContainerClient)
	if err != nil {
		return fmt.Errorf("failed to check if blob container exists: %w", err)
	}
	if exists {
		return nil
	}

	// Since the container does not exist, we create it.
	r, err := blobContainerClient.Create(ctx, nil)
	if err != nil {
		// If the container already exists, we ignore the error.
		var responseError *azcore.ResponseError
		if !errors.As(err, &responseError) || responseError.ErrorCode != string(bloberror.ContainerAlreadyExists) {
			return fmt.Errorf("failed to create blob container: %w", err)
		}

		// The container already exists, we can ignore the error.
		//
		// This is a possible scenario when another process created
		// the container after we checked if it exists.
		in.log.Debugw(
			"blob container already exists, no need to create a new one",
			"container", in.config.SAContainer,
		)
	}

	in.log.Infow("blob container created successfully", "response", r)

	return nil
}

// containerExists checks if the blob container exists.
func (in *eventHubInputV2) containerExists(ctx context.Context, blobContainerClient *container.Client) (bool, error) {
	// Try to access the container to see if it exists.
	_, err := blobContainerClient.GetProperties(ctx, &container.GetPropertiesOptions{})
	if err == nil {
		in.log.Debugw("blob container already exists, no need to create a new one", "container", in.config.SAContainer)
		return true, nil
	}

	var responseError *azcore.ResponseError
	if errors.As(err, &responseError) && responseError.ErrorCode == string(bloberror.ContainerNotFound) {
		return false, nil
	}

	return false, err
}

// workersLoop starts a goroutine for each partition to process events.
func (in *eventHubInputV2) workersLoop(ctx context.Context, processor *azeventhubs.Processor) {
	for {
		// The call blocks until an owned partition is available or the
		// context is cancelled.
		processorPartitionClient := processor.NextPartitionClient(ctx)
		if processorPartitionClient == nil {
			// We break out from the for loop when `NextPartitionClient`
			// return `nil` (signals the processor has stopped).
			break
		}
		in.status.UpdateStatus(status.Running, "Input is running")

		partitionID := processorPartitionClient.PartitionID()

		// Start a goroutine to process events for the partition.
		go func() {
			in.log.Infow(
				"starting a partition worker",
				"partition_id", partitionID,
			)

			if err := in.processEventsForPartition(ctx, processorPartitionClient); err != nil {
				// It seems we always get an error,
				// even when the processor is stopped.
				in.log.Infow(
					"stopping processing events for partition",
					"reason", err,
					"partition_id", partitionID,
				)
			}

			in.log.Infow(
				"partition worker exited",
				"partition_id", partitionID,
			)
		}()
	}
}

// processEventsForPartition receives events from a partition and processes them.
func (in *eventHubInputV2) processEventsForPartition(ctx context.Context, partitionClient *azeventhubs.ProcessorPartitionClient) error {

	// 1. [BEGIN] Initialize any partition specific resources for your application.
	// 2. [CONTINUOUS] Loop, calling ReceiveEvents() and UpdateCheckpoint().
	// 3. [END] Cleanup any resources.

	partitionID := partitionClient.PartitionID()

	// 1/3 [BEGIN] Initialize any partition specific resources for your application.
	pipelineClient, err := initializePartitionResources(ctx, partitionClient, in.pipeline, in.log)
	if err != nil {
		return err
	}

	defer func() {
		// 3/3 [END] Do cleanup here, like shutting down database clients
		// or other resources used for processing this partition.
		shutdownPartitionResources(ctx, partitionClient, pipelineClient)
		in.log.Debugw(
			"partition resources cleaned up",
			"partition_id", partitionID,
		)
	}()

	// 2/3 [CONTINUOUS] Receive events, checkpointing as needed using UpdateCheckpoint.
	for {
		// Wait up to `in.config.PartitionReceiveTimeout` for `in.config.PartitionReceiveCount` events,
		// otherwise returns whatever we collected during that time.
		receiveCtx, cancelReceive := context.WithTimeout(ctx, in.config.PartitionReceiveTimeout)
		events, err := partitionClient.ReceiveEvents(receiveCtx, in.config.PartitionReceiveCount, nil)
		cancelReceive()

		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			var eventHubError *azeventhubs.Error
			if errors.As(err, &eventHubError) && eventHubError.Code == azeventhubs.ErrorCodeOwnershipLost {
				in.log.Infow(
					"ownership lost for partition, stopping processing",
					"partition_id", partitionID,
				)

				return nil
			}
			return err
		}

		if len(events) == 0 {
			in.log.Debugw(
				"no events received",
				"partition_id", partitionID,
			)
			continue
		}

		err = in.processReceivedEvents(events, partitionID, pipelineClient)
		if err != nil {
			return fmt.Errorf("error processing received events: %w", err)
		}
	}
}

// processReceivedEvents
func (in *eventHubInputV2) processReceivedEvents(receivedEvents []*azeventhubs.ReceivedEventData, partitionID string, pipelineClient beat.Client) error {
	processingStartTime := time.Now()

	for _, receivedEventData := range receivedEvents {
		eventHubMetadata := mapstr.M{
			"partition_id":   partitionID,
			"eventhub":       in.config.EventHubName,
			"consumer_group": in.config.ConsumerGroup,
		}

		// Update input metrics.
		in.metrics.receivedMessages.Inc()
		in.metrics.receivedBytes.Add(uint64(len(receivedEventData.Body)))

		_, _ = eventHubMetadata.Put("offset", receivedEventData.Offset)
		_, _ = eventHubMetadata.Put("sequence_number", receivedEventData.SequenceNumber)
		_, _ = eventHubMetadata.Put("enqueued_time", receivedEventData.EnqueuedTime)

		// The partition key is optional.
		if receivedEventData.PartitionKey != nil {
			_, _ = eventHubMetadata.Put("partition_key", *receivedEventData.PartitionKey)
		}

		// A single event can contain multiple records.
		// We create a new event for each record.
		records := in.messageDecoder.Decode(receivedEventData.Body)

		// Only the last record of a message carries checkpoint metadata.
		// The acker reports completed events in publish order, so this
		// marker is reported only after every record of the message has
		// been acknowledged by the output or filtered by processors. This
		// prevents writing a checkpoint for a partially delivered message,
		// and it limits checkpoint writes to one per message when drop_event
		// discards records (each dropped record is acknowledged immediately).
		//
		// Only checkpoint metadata is retained until acknowledgment, so the
		// message body and AMQP metadata can be collected sooner.
		checkpoint := &checkpointMetadata{
			offset:         receivedEventData.Offset,
			sequenceNumber: receivedEventData.SequenceNumber,
		}

		for i, record := range records {
			var private any
			if i == len(records)-1 {
				private = checkpoint
			}

			event := beat.Event{
				// this is the default value for the @timestamp field; usually the ingest
				// pipeline replaces it with a value in the payload.
				Timestamp: processingStartTime,
				Fields: mapstr.M{
					"message": record,
					// Each event needs its own copy: event normalization is
					// disabled, so published events reference this map directly
					// and outputs may read it on other goroutines.
					"azure": eventHubMetadata.Clone(),
				},
				Private: private,
			}

			// Publish the event to the Beats pipeline.
			pipelineClient.Publish(event)

			// Update input metrics.
			in.metrics.sentEvents.Inc()
		}

		// Update input metrics.
		in.metrics.processedMessages.Inc()
	}

	// Update input metrics.
	in.metrics.processingTime.Update(time.Since(processingStartTime).Nanoseconds())

	return nil
}

// initializePartitionResources initializes any partition specific resources for your application.
//
// Sets up a pipelineClient for publishing events and receive notification of their ACKs.
func initializePartitionResources(ctx context.Context, partitionClient partitionCheckpointer, pipeline beat.Pipeline, log *logp.Logger) (beat.Client, error) {
	writeCheckpoint := newCheckpointWriter(ctx, partitionClient, log)

	return pipeline.ConnectWith(beat.ClientConfig{
		EventListener: acker.EventPrivateReporter(func(acked int, data []any) {
			// The pipeline calls this function with the private data of
			// a contiguous run of completed events, in publish order.
			// Only the last record of each message carries checkpoint
			// metadata, so the newest marker in the run identifies the
			// latest fully completed message.
			var checkpoint *checkpointMetadata
			for _, value := range slices.Backward(data) {
				if value == nil {
					continue
				}
				var ok bool
				checkpoint, ok = value.(*checkpointMetadata)
				if !ok {
					log.Errorw(
						"error updating checkpoint",
						"partition_id", partitionClient.PartitionID(),
						"acked", acked,
						"error", "invalid data type",
						"type", fmt.Sprintf("%T", value),
					)
					return
				}
				break
			}
			if checkpoint == nil {
				// The run ended in the middle of a message.
				return
			}

			writeCheckpoint(acked, checkpoint)
		}),
		Processing: beat.ProcessingConfig{
			// This input only produces events with basic types so normalization
			// is not required.
			EventNormalization: new(false),
		},
	})
}

// newCheckpointWriter serializes writes for one partition client and ignores
// markers at or behind the last successfully persisted message.
func newCheckpointWriter(ctx context.Context, partitionClient partitionCheckpointer, log *logp.Logger) func(int, *checkpointMetadata) {
	// The pipeline runs ACK callbacks on the queue's ACK goroutine, while
	// records dropped by processors are acknowledged synchronously inside
	// Publish when nothing is in flight. The two can overlap, so writes are
	// serialized and a delayed callback must never move the persisted
	// checkpoint backwards.
	var checkpointMu sync.Mutex
	var lastCheckpoint *checkpointMetadata

	return func(acked int, checkpoint *checkpointMetadata) {
		checkpointMu.Lock()
		defer checkpointMu.Unlock()
		if lastCheckpoint != nil && checkpoint.sequenceNumber <= lastCheckpoint.sequenceNumber {
			return
		}

		err := partitionClient.UpdateCheckpoint(ctx, &azeventhubs.ReceivedEventData{
			Offset:         checkpoint.offset,
			SequenceNumber: checkpoint.sequenceNumber,
		}, nil)
		if err != nil {
			log.Errorw(
				"error updating checkpoint",
				"partition_id", partitionClient.PartitionID(),
				"error", err,
			)
			return
		}
		lastCheckpoint = checkpoint

		log.Debugw(
			"checkpoint updated",
			"partition_id", partitionClient.PartitionID(),
			"acked", acked,
			"sequence_number", checkpoint.sequenceNumber,
			"offset", checkpoint.offset,
		)
	}
}

// partitionCheckpointer is the subset of *azeventhubs.ProcessorPartitionClient
// used by the ACK callback, so tests can replace Azure checkpoint writes.
type partitionCheckpointer interface {
	PartitionID() string
	UpdateCheckpoint(context.Context, *azeventhubs.ReceivedEventData, *azeventhubs.UpdateCheckpointOptions) error
}

func shutdownPartitionResources(ctx context.Context, partitionClient *azeventhubs.ProcessorPartitionClient, pipelineClient beat.Client) {
	// Each PartitionClient holds onto an external resource and should be closed if you're
	// not processing them anymore.
	defer partitionClient.Close(ctx)

	// Closing the pipeline since we're done
	// processing events for this partition.
	defer pipelineClient.Close()
}

// newWebSocketDialer returns a WebSocket dialer for AMQP-over-WebSocket transport.
// The returned function captures the given proxy settings so that per-policy
// proxy_url configuration is forwarded to the WebSocket HTTP upgrade request.
// When proxy settings are at their defaults, the dialer inherits proxy
// configuration from environment variables (HTTPS_PROXY, NO_PROXY).
func newWebSocketDialer(proxy httpcommon.HTTPClientProxySettings) func(ctx context.Context, args azeventhubs.WebSocketConnParams) (net.Conn, error) {
	client := proxyHTTPClient(proxy)
	return func(ctx context.Context, args azeventhubs.WebSocketConnParams) (net.Conn, error) {
		opts := &websocket.DialOptions{
			Subprotocols: []string{"amqp"},
			HTTPClient:   client,
		}

		wssConn, _, err := websocket.Dial(ctx, args.Host, opts) //nolint:bodyclose // resp.Body is nil on success; coder/websocket hijacks the conn and nils the body (dial.go:148).
		if err != nil {
			return nil, err
		}

		// NetConn uses its context for all reads and writes. The SDK's dial
		// context can end after the handshake while the connection is in use.
		return websocket.NetConn(context.WithoutCancel(ctx), wssConn, websocket.MessageBinary), nil
	}
}
