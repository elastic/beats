// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awss3

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

func newCycleTestDiscovery(t *testing.T, sqsAPI sqsAPI) *sqsDiscoveryV2 {
	return newCycleTestDiscoveryWithLogger(t, sqsAPI, logptest.NewTestingLogger(t, t.Name()))
}

func newCycleTestDiscoveryWithLogger(t *testing.T, sqsAPI sqsAPI, log *logp.Logger) *sqsDiscoveryV2 {
	t.Helper()
	return newSQSDiscoveryV2(sqsDiscoveryV2Config{
		SQS:      sqsAPI,
		QueueURL: "https://sqs.us-east-1.amazonaws.com/123456789012/test-queue",
		Metrics:  newInputMetrics(monitoring.NewRegistry(), 1, logp.NewNopLogger()),
		Log:      log,
		Health:   newSQSHealth(&statusReporterHelperMock{}, log),
	})
}

func sqsMessages(ids ...string) []types.Message {
	msgs := make([]types.Message, len(ids))
	for i, id := range ids {
		msgs[i] = types.Message{MessageId: aws.String(id)}
	}
	return msgs
}

func TestSQSDiscoveryV2_ReceiveUntilIdle(t *testing.T) {
	t.Run("receives until a receive is empty", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		gomock.InOrder(
			mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).Return(sqsMessages("a", "b"), nil),
			mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).Return(sqsMessages("c"), nil),
			mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).Return(nil, nil),
		)
		d := newCycleTestDiscovery(t, mockSQS)

		var handled []string
		d.ReceiveUntilIdle(t.Context(), 2, func(_ context.Context, msg types.Message) {
			handled = append(handled, *msg.MessageId)
		})
		assert.Equal(t, []string{"a", "b", "c"}, handled)
		assert.EqualValues(t, 3, d.metrics.sqsMessagesReceivedTotal.Get())
	})

	t.Run("a failed receive is logged and ends the cycle", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 1).Return(nil, errors.New("fake connectivity issue")).Times(1)
		log := logptest.NewFileLogger(t, "")
		d := newCycleTestDiscoveryWithLogger(t, mockSQS, log.Logger)

		d.ReceiveUntilIdle(t.Context(), 1, func(context.Context, types.Message) {
			t.Fatal("no message to handle")
		})
		log.LogContains(t, "fake connectivity issue")
	})

	t.Run("returns when cancelled", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		ctx, cancel := context.WithCancel(t.Context())
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).DoAndReturn(func(context.Context, int) ([]types.Message, error) {
			cancel()
			return sqsMessages("a", "b"), nil
		})
		d := newCycleTestDiscovery(t, mockSQS)

		d.ReceiveUntilIdle(ctx, 2, func(context.Context, types.Message) {
			t.Fatal("a message received after the cancellation is not handled")
		})
	})
}
