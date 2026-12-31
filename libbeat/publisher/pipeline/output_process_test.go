// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package pipeline

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/quick"
	"time"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/internal/testutil"
	"github.com/elastic/beats/v7/libbeat/outputs"
	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/memqueue"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"

	//"github.com/elastic/beats/v7/libbeat/tests/resources"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOutputReload(t *testing.T) {
	tests := map[string]func(mockPublishFn) outputs.Client{
		"client":         newMockClient,
		"network_client": newMockNetworkClient,
	}

	for name, ctor := range tests {
		t.Run(name, func(t *testing.T) {
			testutil.SeedPRNG(t)

			// Flaky check: https://github.com/elastic/beats/issues/21656
			//goroutines := resources.NewGoroutinesChecker()
			//defer goroutines.Check(t)

			err := quick.Check(func(q uint) bool {
				numEventsToPublish := 15000 + (q % 5000) // 15000 to 19999
				numOutputReloads := 350 + (q % 150)      // 350 to 499

				var publishedCount atomic.Uint64
				countingPublishFn := func(batch publisher.Batch) error {
					publishedCount.Add(uint64(len(batch.Events())))
					return nil
				}

				logger := logptest.NewTestingLogger(t, "")

				// The default 10s flush timeout would stall each iteration's last batch.
				queueFactory, _, err := queueFactoryForUserConfig(
					"mem",
					conf.MustNewConfigFrom(fmt.Sprintf("events: %v\nflush.timeout: 10ms", numEventsToPublish)),
					nil)
				require.NoError(t, err)
				outputController, err := newProcessOutputController(
					beat.Info{Logger: logger},
					Monitors{Logger: logger},
					&emptyObserver{},
					queueFactory,
					0,
				)
				require.NoError(t, err)
				var wg sync.WaitGroup
				wg.Go(func() {
					// Our initial controller has no outputs set, so we need
					// to create the client in a goroutine since any
					// queueProducer calls will block until the pipeline has an
					// output.
					queueProducer := outputController.queueProducer(queue.ProducerConfig{})
					defer queueProducer.Close()
					for range numEventsToPublish {
						queueProducer.Publish(publisher.Event{})
					}
				})

				for range numOutputReloads {
					outputClient := ctor(countingPublishFn)
					out := outputs.Group{
						Clients: []outputs.Client{outputClient},
					}
					outputController.Set(out)
				}

				wg.Wait()

				timeout := 20 * time.Second
				return waitUntilTrue(timeout, func() bool {
					return uint64(numEventsToPublish) == publishedCount.Load()
				})
			}, &quick.Config{MaxCount: 25})

			if err != nil {
				t.Error(err)
			}
		})
	}
}

func TestSetEmptyOutputsSendsNilChannel(t *testing.T) {
	// Just fill out enough to confirm what's sent to the event consumer,
	// we don't want to start up real helper routines.
	controller := processOutputController{
		beat: beat.Info{
			Logger: logptest.NewTestingLogger(t, ""),
		},
		consumer: &eventConsumer{
			targetChan: make(chan consumerTarget, 2),
		},
	}
	controller.Set(outputs.Group{})

	// Two messages should be sent to eventConsumer's targetChan:
	// one to clear the old target while the state is updating,
	// and one with the new metadata after the state update is
	// complete. Since we're setting an empty output group, both
	// of these calls should have a nil target channel.
	target := <-controller.consumer.targetChan
	assert.Nil(t, target.ch, "consumerTarget should receive a nil channel to block batch assembly")
	target = <-controller.consumer.targetChan
	assert.Nil(t, target.ch, "consumerTarget should receive a nil channel to block batch assembly")
}

func TestQueueCreatedOnlyAfterOutputExists(t *testing.T) {
	logger := logptest.NewTestingLogger(t, "")
	controller := processOutputController{
		// Set event limit to 1 so we can easily tell if our settings
		// were used to create the queue.
		queueFactory: memqueue.FactoryForSettings[publisher.Event](
			memqueue.Settings{Events: 1},
		),
		consumer: &eventConsumer{
			// We aren't testing the values sent to eventConsumer, we
			// just need a placeholder here so outputController can
			// send configuration updates without blocking.
			targetChan:    make(chan consumerTarget, 4),
			retryObserver: nilObserver,
		},
		beat: beat.Info{
			Logger: logger,
		},
	}
	// Set to an empty output group. This should not create a queue.
	controller.Set(outputs.Group{})
	require.Nil(t, controller.queue, "Queue should be nil after setting empty output")

	controller.Set(outputs.Group{
		Clients: []outputs.Client{newMockClient(nil)},
	})
	require.NotNil(t, controller.queue, "Queue should be created after setting nonempty output")
	assert.Equal(t, 1, controller.queue.BufferConfig().MaxEvents, "Queue should be created using provided settings")
}

func TestOutputQueueFactoryTakesPrecedence(t *testing.T) {
	logger := logptest.NewTestingLogger(t, "")
	// If there are queue settings provided by both the pipeline and
	// the output, the output settings should be used.
	controller := processOutputController{
		queueFactory: memqueue.FactoryForSettings[publisher.Event](
			memqueue.Settings{Events: 1},
		),
		consumer: &eventConsumer{
			targetChan:    make(chan consumerTarget, 4),
			retryObserver: nilObserver,
		},
		beat: beat.Info{
			Logger: logger,
		},
	}
	controller.Set(outputs.Group{
		Clients:      []outputs.Client{newMockClient(nil)},
		QueueFactory: memqueue.FactoryForSettings[publisher.Event](memqueue.Settings{Events: 2}),
	})

	// The pipeline queue settings has max events 1, the output has
	// max events 2, the result should be a queue with max events 2.
	assert.Equal(t, 2, controller.queue.BufferConfig().MaxEvents, "Queue should be created using settings from the output")
}

func TestFailedQueueFactoryRevertsToDefault(t *testing.T) {
	defaultSettings, _ := memqueue.SettingsForUserConfig(nil)
	failedFactory := func(_ *logp.Logger, _ queue.Observer, _ int, _ queue.EncoderFactory[publisher.Event]) (queue.Queue[publisher.Event], error) {
		return nil, fmt.Errorf("This queue creation intentionally failed")
	}
	logger := logptest.NewTestingLogger(t, "")
	controller := processOutputController{
		queueFactory: failedFactory,
		consumer: &eventConsumer{
			targetChan:    make(chan consumerTarget, 4),
			retryObserver: nilObserver,
		},
		monitors: Monitors{
			Logger: logger.Named("tests"),
		},
		beat: beat.Info{
			Logger: logger,
		},
	}
	controller.Set(outputs.Group{
		Clients: []outputs.Client{newMockClient(nil)},
	})

	assert.Equal(t, defaultSettings.Events, controller.queue.BufferConfig().MaxEvents, "Queue should fall back on default settings when input is invalid")
}

func TestQueueProducerBlocksUntilOutputIsSet(t *testing.T) {
	logger := logptest.NewTestingLogger(t, "")
	controller := processOutputController{
		queueFactory: memqueue.FactoryForSettings[publisher.Event](memqueue.Settings{Events: 1}),
		consumer: &eventConsumer{
			targetChan:    make(chan consumerTarget, 4),
			retryObserver: nilObserver,
		},
		beat: beat.Info{
			Logger: logger,
		},
	}
	// Send producer requests from different goroutines. They should all
	// block, because there is no queue, but they should become unblocked
	// once we set a nonempty output.
	const producerCount = 10
	var remaining atomic.Int64
	remaining.Store(producerCount)
	for range producerCount {
		go func() {
			controller.queueProducer(queue.ProducerConfig{})
			remaining.Add(-1)
		}()
	}
	allStarted := waitUntilTrue(time.Second, func() bool {
		controller.queueLock.Lock()
		defer controller.queueLock.Unlock()
		return len(controller.pendingRequests) == producerCount
	})
	assert.True(t, allStarted, "All queueProducer requests should be saved as pending requests by outputController")
	assert.Equal(t, int64(producerCount), remaining.Load(), "No queueProducer request should return before an output is set")

	// Set the output, then ensure that it unblocks all the waiting goroutines.
	controller.Set(outputs.Group{
		Clients: []outputs.Client{newMockClient(nil)},
	})
	allFinished := waitUntilTrue(time.Second, func() bool {
		return remaining.Load() == 0
	})
	assert.True(t, allFinished, "All queueProducer requests should be unblocked once an output is set")
}

func TestQueueMetrics(t *testing.T) {
	// More thorough testing of queue metrics are in the queue package,
	// here we just want to make sure that they appear under the right
	// monitoring namespace.
	reg := monitoring.NewRegistry()
	logger := logptest.NewTestingLogger(t, "")
	controller := processOutputController{
		queueFactory: memqueue.FactoryForSettings[publisher.Event](memqueue.Settings{Events: 1000}),
		consumer: &eventConsumer{
			targetChan:    make(chan consumerTarget, 4),
			retryObserver: nilObserver,
		},
		monitors: Monitors{Metrics: reg},
		beat: beat.Info{
			Logger: logger,
		},
	}
	controller.Set(outputs.Group{
		Clients: []outputs.Client{newMockClient(nil)},
	})
	entry := reg.Get("pipeline.queue.max_events")
	require.NotNil(t, entry, "pipeline.queue.max_events must exist")
	value, ok := entry.(*monitoring.Uint)
	require.True(t, ok, "pipeline.queue.max_events must be a *monitoring.Uint")
	assert.Equal(t, uint64(1000), value.Get(), "pipeline.queue.max_events should match the events configuration key")
}

// TestCloseQueueGivesUpOnStuckACKCallback checks that a force-close does not
// hang shutdown when an ACK callback never returns.
func TestCloseQueueGivesUpOnStuckACKCallback(t *testing.T) {
	t.Parallel()
	logger := logptest.NewTestingLogger(t, "")

	// Set up a queue with one producer whose ACK callback hangs.
	memQueue := memqueue.NewQueue[publisher.Event](logger, nil, memqueue.Settings{Events: 10}, 0, nil)
	callback := newStuckACKCallback(t)
	producer := memQueue.Producer(queue.ProducerConfig{ACK: callback.ack})

	// Publish an event and acknowledge it, so the queue starts the callback.
	_, published := producer.Publish(publisher.Event{})
	require.True(t, published, "publishing to an open queue should succeed")
	batch, err := memQueue.Get(1)
	require.NoError(t, err, "getting the published event should succeed")
	batch.Done()
	callback.waitUntilRunning(t)

	// Shut down with an expired context, so closeQueue force-closes the queue.
	controller := &processOutputController{
		logger:                logger,
		queue:                 memQueue,
		forceCloseGracePeriod: testForceCloseGracePeriod,
	}
	expiredContext, cancel := context.WithCancel(context.Background())
	cancel()

	requireFinishesAfterGracePeriod(t, testForceCloseGracePeriod, func() { controller.closeQueue(expiredContext, true) })
}
