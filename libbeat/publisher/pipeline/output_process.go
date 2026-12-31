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
	"sync"
	"time"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/reload"
	"github.com/elastic/beats/v7/libbeat/outputs"
	"github.com/elastic/beats/v7/libbeat/publisher"
	"github.com/elastic/beats/v7/libbeat/publisher/queue"
	"github.com/elastic/beats/v7/libbeat/publisher/queue/memqueue"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

// closedChan is a pre-closed channel returned by producers that have no events
// to wait for, so a caller selecting on ACKWaitChan never blocks.
var closedChan = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

var _ outputController = (*processOutputController)(nil)

// processOutputController implements outputController
// processOutputController manages the pipelines output capabilities, like:
// - start
// - stop
// - reload
type processOutputController struct {
	beat     beat.Info
	logger   *logp.Logger
	monitors Monitors

	// The queue is not created until the outputController is assigned a
	// nonempty outputs.Group, in case the output group requests a proxy
	// queue. At that time, any prior calls to outputController.queueProducer
	// from incoming pipeline connections will be unblocked, and future
	// requests will be handled synchronously.
	queue           queue.Queue[publisher.Event]
	queueLock       sync.Mutex
	pendingRequests []producerRequest

	// closing is set once closeQueue runs. After that queueProducer vends no
	// more producers (it returns nil), so none is created on the closed queue.
	// Guarded by queueLock.
	closing bool

	// This factory will be used to create the queue when needed, unless
	// it is overridden by output configuration when outputController.Set
	// is called.
	queueFactory queue.QueueFactory[publisher.Event]

	// consumer is a helper goroutine that reads event batches from the queue
	// and sends them to workerChan for an output worker to process.
	consumer *eventConsumer

	// Each worker is a goroutine that will read batches from workerChan and
	// send them to the output.
	workers    []outputWorker
	workerChan chan publisher.Batch

	// The InputQueueSize can be set when the Beat is started, in
	// libbeat/cmd/instance/Settings we need to preserve that
	// value and pass it into the queue factory.  The queue
	// factory could be made from elastic-agent output
	// configuration reloading which doesn't have access to this
	// setting.
	inputQueueSize int

	// forceCloseGracePeriod is how long closeQueue waits for the queue to
	// finish after force-closing it. Tests set it lower so they run faster.
	forceCloseGracePeriod time.Duration
}

type producerRequest struct {
	config       queue.ProducerConfig
	responseChan chan queue.Producer[publisher.Event]
}

// outputWorker instances pass events from the shared workQueue to the outputs.Client
// instances.
type outputWorker interface {
	Close() error
}

func newProcessOutputController(
	beat beat.Info,
	monitors Monitors,
	retryObserver retryObserver,
	queueFactory queue.QueueFactory[publisher.Event],
	inputQueueSize int,
) (*processOutputController, error) {
	controller := &processOutputController{
		beat:           beat,
		logger:         beat.Logger.Named("processOutputController"),
		monitors:       monitors,
		queueFactory:   queueFactory,
		workerChan:     make(chan publisher.Batch),
		consumer:       newEventConsumer(monitors.Logger, retryObserver),
		inputQueueSize: inputQueueSize,

		forceCloseGracePeriod: defaultForceCloseGracePeriod,
	}

	return controller, nil
}

func (c *processOutputController) waitClose(ctx context.Context, force bool) error {
	// First: signal the queue that we're shutting down, and allow it to drain
	// and process ACKs until the given context terminates.
	c.closeQueue(ctx, force)

	// We've drained the queue as much as we can, signal eventConsumer to
	// close, and wait for it to finish. After consumer.close returns,
	// there will be no more writes to c.workerChan, so it is safe to close.
	c.consumer.close()
	close(c.workerChan)

	// Signal the output workers to close.
	for _, out := range c.workers {
		out.Close()
	}

	return nil
}

func (c *processOutputController) Set(outGrp outputs.Group) {
	c.createQueueIfNeeded(outGrp)

	// Set consumer to empty target to pause it while we reload
	c.consumer.setTarget(consumerTarget{})

	// Close old outputWorkers, so they send their remaining events
	// back to eventConsumer's retry channel
	for _, w := range c.workers {
		w.Close()
	}

	// create new output group with the shared work queue
	clients := outGrp.Clients
	c.workers = make([]outputWorker, len(clients))
	logger := c.beat.Logger.Named("publisher_pipeline_output")
	for i, client := range clients {
		c.workers[i] = makeClientWorker(c.workerChan, client, logger, c.monitors.Tracer)
	}

	targetChan := c.workerChan
	if len(clients) == 0 {
		// If there are no output clients, we are probably still waiting
		// for our output config from Agent via BeatV2Manager.reloadOutput.
		// In this case outGrp.BatchSize is probably 0, allowing arbitrarily
		// large batches. Set the work channel to nil so eventConsumer
		// doesn't prime the pipeline with such batches until we get the
		// requested batch size for the real output.
		targetChan = nil
	}

	// Resume consumer targeting the new work queue
	c.consumer.setTarget(
		consumerTarget{
			queue:      c.queue,
			ch:         targetChan,
			batchSize:  outGrp.BatchSize,
			timeToLive: outGrp.Retry + 1,
		})
}

// Reload the output
func (c *processOutputController) Reload(
	cfg *reload.ConfigWithMeta,
	outFactory func(outputs.Observer, conf.Namespace) (outputs.Group, error),
) error {
	outCfg := conf.Namespace{}
	if cfg != nil {
		if err := cfg.Config.Unpack(&outCfg); err != nil {
			return err
		}
	}

	output, err := loadOutput(c.monitors, func(stats outputs.Observer) (string, outputs.Group, error) {
		name := outCfg.Name()
		out, err := outFactory(stats, outCfg)
		return name, out, err
	})
	if err != nil {
		return err
	}

	c.Set(output)

	return nil
}

// Close the queue and output, waiting for pending events until all are
// acknowledged or the provided context expires.
func (c *processOutputController) closeQueue(ctx context.Context, force bool) {
	c.queueLock.Lock()
	defer c.queueLock.Unlock()
	c.closing = true
	if c.queue != nil {
		c.logger.Infof("Output shutdown started. Waiting for enqueued events to be published.")
		c.queue.Close(false)
		select {
		case <-c.queue.Done():
			c.logger.Infof("Continue shutdown: All enqueued events have been published.")
		case <-ctx.Done():
			c.logger.Infof("Continue shutdown: Time out waiting for events to be published.")
			if force {
				c.queue.Close(force)
				waitForForceClosedQueue(c.logger, c.queue.Done(), c.forceCloseGracePeriod)
			}
		}
	}
	for _, req := range c.pendingRequests {
		// We can only end up here if there was an attempt to connect to the
		// pipeline but it was shut down before any output was set.
		// In this case, return nil and Pipeline.ConnectWith will pass on a
		// real error to the caller.
		req.responseChan <- nil
	}
	c.pendingRequests = nil
}

// queueProducer creates a queue producer with the given config, blocking
// until the queue is created if it does not yet exist.
func (c *processOutputController) queueProducer(config queue.ProducerConfig) queue.Producer[publisher.Event] {
	if publishDisabled {
		// If publishDisabled is set ("-N" command line flag), then no output
		// will ever be set, and no queue will ever be created. In this case,
		// return a no-op producer, so attempts to connect to the pipeline
		// don't deadlock the shutdown process because the Beater is blocked
		// on a (*Pipeline).Connect call that will never return.
		return emptyProducer{}
	}
	c.queueLock.Lock()
	if c.closing {
		// The pipeline is shutting down.
		c.queueLock.Unlock()
		return nil
	}
	if c.queue != nil {
		// We defer the unlock only after the nil check because if the
		// queue doesn't exist we'll need to block until it does, and
		// in that case we need to manually unlock before we start waiting.
		defer c.queueLock.Unlock()
		return c.queue.Producer(config)
	}
	// If there's no queue yet, create a producer request, release the
	// queue lock, and wait to receive our producer.
	request := producerRequest{
		config:       config,
		responseChan: make(chan queue.Producer[publisher.Event]),
	}
	c.pendingRequests = append(c.pendingRequests, request)
	c.queueLock.Unlock()
	return <-request.responseChan
}

func (c *processOutputController) createQueueIfNeeded(outGrp outputs.Group) {
	logger := c.monitors.Logger
	if len(outGrp.Clients) == 0 {
		// If the output group is empty, there's nothing to do
		return
	}
	c.queueLock.Lock()
	defer c.queueLock.Unlock()

	if c.queue != nil {
		// Some day we might support hot-swapping of output configurations,
		// but for now we can only accept a nonempty output group once, and
		// after that we log it as an error.
		logger.Errorf("outputController received new output configuration when queue is already active")
		return
	}

	// Queue settings from the output take precedence, otherwise fall back
	// on what we were given during initialization.
	factory := outGrp.QueueFactory
	if factory == nil {
		factory = c.queueFactory
	}
	// Queue metrics are reported under the pipeline namespace
	var pipelineMetrics *monitoring.Registry
	if c.monitors.Metrics != nil {
		pipelineMetrics = c.monitors.Metrics.GetOrCreateRegistry("pipeline")
	}
	queueObserver := queue.NewQueueObserver(pipelineMetrics)

	queue, err := factory(logger, queueObserver, c.inputQueueSize, outGrp.EncoderFactory)
	if err != nil {
		logger.Errorf("queue creation failed, falling back to default memory queue, check your queue configuration")
		s, _ := memqueue.SettingsForUserConfig(nil)
		queue = memqueue.NewQueue(logger, queueObserver, s, c.inputQueueSize, outGrp.EncoderFactory)
	}
	c.queue = queue

	if c.monitors.Telemetry != nil {
		queueReg := c.monitors.Telemetry.GetOrCreateRegistry("queue")
		monitoring.NewString(queueReg, "name").Set(c.queue.QueueType())
	}

	// Now that we've created a queue, go through and unblock any callers
	// that are waiting for a producer.
	for _, req := range c.pendingRequests {
		req.responseChan <- c.queue.Producer(req.config)
	}
	c.pendingRequests = nil
}

// emptyProducer is a placeholder queue producer that is used only when
// publishDisabled is set, so beats don't block forever waiting for
// a producer for a nonexistent queue.
type emptyProducer struct{}

func (emptyProducer) Publish(_ publisher.Event) (queue.EntryID, bool) {
	return 0, false
}

func (emptyProducer) PublishContext(context.Context, publisher.Event) (queue.EntryID, error) {
	return 0, queue.ErrRejected
}

func (emptyProducer) TryPublish(_ publisher.Event) (queue.EntryID, bool) {
	return 0, false
}

func (emptyProducer) Close() {
}

func (emptyProducer) ACKWaitChan() <-chan struct{} {
	return closedChan
}
