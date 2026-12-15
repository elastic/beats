// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build integration && !aix

package azureeventhub

import (
	"context"
	"os"
	"testing"
	"time"
	"uuid"

	"github.com/Azure/azure-sdk-for-go/sdk/messaging/azeventhubs/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSDKProcessorPrefersCheckpointWithBeatsOptions(t *testing.T) {
	connectionString := os.Getenv("BEATS_TEST_EVENTHUB_CONNECTION_STRING")
	if connectionString == "" {
		t.Skip("set BEATS_TEST_EVENTHUB_CONNECTION_STRING to an EntityPath connection string with Send and Listen access for a dedicated test event hub")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	consumerGroup := os.Getenv("BEATS_TEST_EVENTHUB_CONSUMER_GROUP")
	if consumerGroup == "" {
		consumerGroup = azeventhubs.DefaultConsumerGroup
	}
	consumer, err := azeventhubs.NewConsumerClientFromConnectionString(connectionString, "", consumerGroup, nil)
	require.NoError(t, err, "create the test consumer")
	defer consumer.Close(ctx)
	producer, err := azeventhubs.NewProducerClientFromConnectionString(connectionString, "", nil)
	require.NoError(t, err, "create the test producer")
	defer producer.Close(ctx)

	hub, err := consumer.GetEventHubProperties(ctx, nil)
	require.NoError(t, err, "get the test hub partitions")
	require.NotEmpty(t, hub.PartitionIDs, "the test hub must have a partition")
	partitionID := hub.PartitionIDs[0]
	partition, err := consumer.GetPartitionProperties(ctx, partitionID, nil)
	require.NoError(t, err, "get the partition position before publishing test events")

	batch, err := producer.NewEventDataBatch(ctx, &azeventhubs.EventDataBatchOptions{PartitionID: &partitionID})
	require.NoError(t, err, "create a batch for the test partition")
	id := uuid.NewV4().String()
	checkpointBody := []byte(id + "-checkpoint")
	nextBody := []byte(id + "-next")
	require.NoError(t, batch.AddEventData(&azeventhubs.EventData{Body: checkpointBody}, nil), "add the event to checkpoint")
	require.NoError(t, batch.AddEventData(&azeventhubs.EventData{Body: nextBody}, nil), "add the event to resume from")
	require.NoError(t, producer.SendEventDataBatch(ctx, batch, nil), "publish both events to the same partition")

	start := azeventhubs.StartPosition{SequenceNumber: &partition.LastEnqueuedSequenceNumber}
	if partition.IsEmpty {
		start = azeventhubs.StartPosition{Earliest: new(true)}
	}
	reader, err := consumer.NewPartitionClient(partitionID, &azeventhubs.PartitionClientOptions{StartPosition: start})
	require.NoError(t, err, "open a reader for the checkpoint event")
	events, err := reader.ReceiveEvents(ctx, 1, nil)
	closeErr := reader.Close(ctx)
	require.NoError(t, err, "receive the event to checkpoint")
	require.NoError(t, closeErr, "close the reader before starting the processor")
	require.Len(t, events, 1, "the test requires a checkpoint event")
	require.Equal(t, checkpointBody, events[0].Body, "the first event should be the one to checkpoint")

	cfg := defaultConfig()
	// A timestamp after both events makes it observable if the processor uses
	// the configured position instead of the seeded checkpoint.
	cfg.ProcessorStartPosition = time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	options, err := createProcessorOptions(cfg)
	require.NoError(t, err, "create the Beats processor options")
	store := &startPositionCheckpointStore{checkpoint: azeventhubs.Checkpoint{
		ConsumerGroup: consumerGroup,
		EventHubName:  hub.Name,
		PartitionID:   partitionID,
		Offset:        &events[0].Offset,
	}}
	for _, otherPartition := range hub.PartitionIDs[1:] {
		store.ownership = append(store.ownership, azeventhubs.Ownership{
			ConsumerGroup:    consumerGroup,
			EventHubName:     hub.Name,
			PartitionID:      otherPartition,
			OwnerID:          "test-owner-" + otherPartition,
			LastModifiedTime: time.Now(),
		})
	}
	processor, err := azeventhubs.NewProcessor(consumer, store, options)
	require.NoError(t, err, "create the SDK processor with the seeded checkpoint")

	processorCtx, stopProcessor := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- processor.Run(processorCtx) }()
	defer func() {
		stopProcessor()
		assert.NoError(t, <-done, "stop the SDK processor")
	}()

	processorReader := processor.NextPartitionClient(ctx)
	require.NotNil(t, processorReader, "the processor should claim the checkpointed partition")
	defer processorReader.Close(ctx)
	events, err = processorReader.ReceiveEvents(ctx, 1, nil)
	require.NoError(t, err, "the saved checkpoint should take precedence over the future timestamp")
	require.Len(t, events, 1, "the processor should read the first event after the checkpoint")
	require.Equal(t, nextBody, events[0].Body, "the processor should resume after the checkpointed event")
}

// startPositionCheckpointStore holds a fixed checkpoint and only grants ownership
// of the test partition. The SDK still selects the position used on the receive link.
type startPositionCheckpointStore struct {
	checkpoint azeventhubs.Checkpoint
	ownership  []azeventhubs.Ownership
	claimed    *azeventhubs.Ownership
}

func (s *startPositionCheckpointStore) ClaimOwnership(_ context.Context, requested []azeventhubs.Ownership, _ *azeventhubs.ClaimOwnershipOptions) ([]azeventhubs.Ownership, error) {
	for _, ownership := range requested {
		if ownership.PartitionID == s.checkpoint.PartitionID {
			ownership.LastModifiedTime = time.Now()
			s.claimed = &ownership
			return []azeventhubs.Ownership{ownership}, nil
		}
	}
	return nil, nil
}

func (s *startPositionCheckpointStore) ListCheckpoints(_ context.Context, namespace, _, _ string, _ *azeventhubs.ListCheckpointsOptions) ([]azeventhubs.Checkpoint, error) {
	checkpoint := s.checkpoint
	checkpoint.FullyQualifiedNamespace = namespace
	return []azeventhubs.Checkpoint{checkpoint}, nil
}

func (s *startPositionCheckpointStore) ListOwnership(context.Context, string, string, string, *azeventhubs.ListOwnershipOptions) ([]azeventhubs.Ownership, error) {
	if s.claimed != nil {
		return append(s.ownership, *s.claimed), nil
	}
	return s.ownership, nil
}

func (*startPositionCheckpointStore) SetCheckpoint(context.Context, azeventhubs.Checkpoint, *azeventhubs.SetCheckpointOptions) error {
	return nil
}
