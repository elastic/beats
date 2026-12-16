// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awss3

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

func newCycleTestDiscovery(t *testing.T, sqsAPI sqsAPI) *sqsDiscoveryV2 {
	log := logptest.NewTestingLogger(t, t.Name())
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

type spentBudget struct{}

func (spentBudget) Spent() bool              { return true }
func (spentBudget) Remaining() time.Duration { return 0 }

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
		res, err := d.ReceiveUntilIdle(t.Context(), v2.Unlimited, 2, func(_ context.Context, msg types.Message) {
			handled = append(handled, *msg.MessageId)
		})
		require.NoError(t, err)
		assert.Equal(t, v2.RunResult{Outcome: v2.OutcomeExhausted, Reason: "queue empty"}, res)
		assert.Equal(t, []string{"a", "b", "c"}, handled)
		assert.EqualValues(t, 3, d.metrics.sqsMessagesReceivedTotal.Get())
	})

	t.Run("hands out a whole batch before stopping on a spent budget", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).Return(sqsMessages("a", "b"), nil).Times(1)
		d := newCycleTestDiscovery(t, mockSQS)

		var handled []string
		res, err := d.ReceiveUntilIdle(t.Context(), spentBudget{}, 2, func(_ context.Context, msg types.Message) {
			handled = append(handled, *msg.MessageId)
		})
		require.NoError(t, err)
		assert.Equal(t, v2.RunResult{Outcome: v2.OutcomeMore, Reason: "budget spent"}, res)
		assert.Equal(t, []string{"a", "b"}, handled, "every message received is handled")
	})

	t.Run("an empty receive ends a cycle with a spent budget as exhausted", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 1).Return(nil, nil).Times(1)
		d := newCycleTestDiscovery(t, mockSQS)

		res, err := d.ReceiveUntilIdle(t.Context(), spentBudget{}, 1, func(context.Context, types.Message) {
			t.Fatal("no message to handle")
		})
		require.NoError(t, err)
		assert.Equal(t, v2.OutcomeExhausted, res.Outcome)
	})

	t.Run("a failed receive ends the cycle with the error in its result", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		errReceive := errors.New("fake connectivity issue")
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 1).Return(nil, errReceive).Times(1)
		d := newCycleTestDiscovery(t, mockSQS)

		res, err := d.ReceiveUntilIdle(t.Context(), v2.Unlimited, 1, func(context.Context, types.Message) {
			t.Fatal("no message to handle")
		})
		require.NoError(t, err, "a failed receive does not stop the input")
		assert.Equal(t, v2.OutcomeMore, res.Outcome)
		assert.ErrorIs(t, res.Err, errReceive)
	})

	t.Run("returns the context's error when cancelled", func(t *testing.T) {
		mockSQS := NewMockSQSAPI(gomock.NewController(t))
		ctx, cancel := context.WithCancel(t.Context())
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 2).DoAndReturn(func(context.Context, int) ([]types.Message, error) {
			cancel()
			return sqsMessages("a", "b"), nil
		})
		d := newCycleTestDiscovery(t, mockSQS)

		_, err := d.ReceiveUntilIdle(ctx, v2.Unlimited, 2, func(context.Context, types.Message) {
			t.Fatal("a message received after the cancellation is not handled")
		})
		require.ErrorIs(t, err, context.Canceled)
	})
}

// Under v2.Once the receive loop runs a single cycle and records its result,
// which is what a runtime that schedules the input reads.
func TestSQSDiscoveryV2_ReceiveUntilIdleOnce(t *testing.T) {
	mockSQS := NewMockSQSAPI(gomock.NewController(t))
	gomock.InOrder(
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 1).Return(sqsMessages("a"), nil),
		mockSQS.EXPECT().ReceiveMessage(gomock.Any(), 1).Return(nil, nil),
	)
	d := newCycleTestDiscovery(t, mockSQS)

	once := v2.NewOnce(time.Time{})
	var handled int
	err := v2.Context{Scheduler: once}.SchedulePeriodic(t.Context(), sqsPace, func(ctx context.Context, budget v2.Budget) (v2.RunResult, error) {
		return d.ReceiveUntilIdle(ctx, budget, 1, func(context.Context, types.Message) { handled++ })
	})
	require.NoError(t, err)
	assert.Equal(t, 1, handled)
	res, ran := once.Result()
	require.True(t, ran)
	assert.Equal(t, v2.RunResult{Outcome: v2.OutcomeExhausted, Reason: "queue empty"}, res)
}
