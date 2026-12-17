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
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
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
		outcome, err := d.ReceiveUntilIdle(t.Context(), noBudget, 2, func(_ context.Context, msg types.Message) {
			handled = append(handled, *msg.MessageId)
		})
		require.NoError(t, err)
		assert.Equal(t, schedule.Exhausted, outcome)
		assert.Equal(t, []string{"a", "b", "c"}, handled)
		assert.EqualValues(t, 3, d.metrics.sqsMessagesReceivedTotal.Get())
	})

	t.Run("a failed receive is logged and ends the cycle with its error", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 1).Return(nil, errors.New("fake connectivity issue")).Times(1)
		log := logptest.NewFileLogger(t, "")
		d := newCycleTestDiscoveryWithLogger(t, mockSQS, log.Logger)

		outcome, err := d.ReceiveUntilIdle(t.Context(), noBudget, 1, func(context.Context, types.Message) {
			t.Fatal("no message to handle")
		})
		require.ErrorContains(t, err, "fake connectivity issue")
		assert.Zero(t, outcome)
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

		outcome, err := d.ReceiveUntilIdle(ctx, noBudget, 2, func(context.Context, types.Message) {
			t.Fatal("a message received after the cancellation is not handled")
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, outcome, "a cancelled cycle has no outcome")
	})

	t.Run("does not receive again once cancelled while handling a batch", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		ctx, cancel := context.WithCancel(t.Context())
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).Return(sqsMessages("a", "b"), nil).Times(1)
		d := newCycleTestDiscovery(t, mockSQS)

		var handled []string
		outcome, err := d.ReceiveUntilIdle(ctx, noBudget, 2, func(_ context.Context, msg types.Message) {
			handled = append(handled, *msg.MessageId)
			if len(handled) == 2 {
				cancel()
			}
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, outcome, "a cancelled cycle has no outcome")
		assert.Equal(t, []string{"a", "b"}, handled)
	})

	t.Run("does not receive when already cancelled", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		d := newCycleTestDiscovery(t, mockSQS)

		outcome, err := d.ReceiveUntilIdle(ctx, noBudget, 2, func(context.Context, types.Message) {
			t.Fatal("no message to handle")
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, outcome)
	})

	t.Run("a receive interrupted by cancellation is not a failed receive", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		ctx, cancel := context.WithCancel(t.Context())
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 1).DoAndReturn(func(ctx context.Context, _ int) ([]types.Message, error) {
			cancel()
			return nil, ctx.Err()
		}).Times(1)
		log := logptest.NewFileLogger(t, "")
		d := newCycleTestDiscoveryWithLogger(t, mockSQS, log.Logger)

		outcome, err := d.ReceiveUntilIdle(ctx, noBudget, 1, func(context.Context, types.Message) {
			t.Fatal("no message to handle")
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, outcome)
		found, err := log.FindInLogs("SQS ReceiveMessage returned an error")
		require.NoError(t, err)
		assert.False(t, found, "a stop is not logged as a failed receive")
	})

	t.Run("returns More after the receive that spent the budget", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		gomock.InOrder(
			mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).Return(sqsMessages("a", "b"), nil),
			mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).Return(sqsMessages("c", "d"), nil),
		)
		d := newCycleTestDiscovery(t, mockSQS)

		// The budget is checked after each non-empty receive and is spent
		// at its second check: the cycle hands on both batches in full and
		// does not receive a third time.
		budget := &countingBudget{spentAfter: 2}
		var handled []string
		outcome, err := d.ReceiveUntilIdle(t.Context(), budget, 2, func(_ context.Context, msg types.Message) {
			handled = append(handled, *msg.MessageId)
		})
		require.NoError(t, err)
		assert.Equal(t, schedule.More, outcome)
		assert.Equal(t, []string{"a", "b", "c", "d"}, handled, "every received message is handed on")
	})

	t.Run("an empty receive is Exhausted even with the budget spent", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).Return(nil, nil).Times(1)
		d := newCycleTestDiscovery(t, mockSQS)

		outcome, err := d.ReceiveUntilIdle(t.Context(), &countingBudget{}, 2, func(context.Context, types.Message) {
			t.Fatal("no message to handle")
		})
		require.NoError(t, err)
		assert.Equal(t, schedule.Exhausted, outcome)
	})
}

// noBudget is a budget that is never spent, as under schedule.Periodic.
var noBudget neverSpent

type neverSpent struct{}

func (neverSpent) Spent() bool { return false }

// countingBudget is spent from its spentAfter-th check on.
type countingBudget struct {
	spentAfter int
	checks     int
}

func (b *countingBudget) Spent() bool {
	b.checks++
	return b.checks >= b.spentAfter
}
