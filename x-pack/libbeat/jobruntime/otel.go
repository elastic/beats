// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/exporter/exporterhelper"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/backoff"
	"github.com/elastic/beats/v7/libbeat/otel/otelconsumer"
	"github.com/elastic/beats/v7/libbeat/otel/otelctx"
	"github.com/elastic/beats/v7/libbeat/processors"
	"github.com/elastic/beats/v7/libbeat/publisher/processing"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

const (
	defaultMaxBatch  = 1600
	defaultRetryInit = time.Second
	defaultRetryMax  = 60 * time.Second
)

// OTelSettings configures an OTelPipeline.
type OTelSettings struct {
	// Info is the Beat the events are published as. It gives the builtin
	// fields (host.name, agent.*, ecs.version) and the Beat metadata on each
	// ConsumeLogs context. Info.Logger is required.
	Info beat.Info
	// Consumer receives the events. It must return only once the events are
	// accepted, such as an Elasticsearch exporter with
	// sending_queue.wait_for_result: true: a nil return is the ACK.
	Consumer consumer.Logs
	// Decorate, if set, adds to the context of every ConsumeLogs call, after
	// the Beat metadata, for example the job's destination for routing.
	Decorate func(context.Context) context.Context
	// MaxBatch is the most events one ConsumeLogs call carries. Zero means
	// 1600, the Elasticsearch output's default bulk_max_size.
	MaxBatch int
	// MaxQueued is how many events a client holds before Publish blocks.
	// Zero means twice MaxBatch.
	MaxQueued int
	// RetryInit and RetryMax bound the back-off between attempts of a batch
	// that failed with a retryable error. Zero means 1s and 60s, as the Beats
	// receivers use.
	RetryInit, RetryMax time.Duration
}

// OTelPipeline is a beat.Pipeline that sends events to an OpenTelemetry
// consumer.Logs, in place of the publisher pipeline, for an input that runs
// as a job in a collector. Make one per job and Disconnect it after Run.
//
// Clients process events as a Beat's pipeline clients do, with the builtin
// fields and each client's ClientConfig.Processing, and convert them as the
// Beats receivers do. Each client sends its events in order, one batch at a
// time, and acknowledges a batch through its EventListener once ConsumeLogs
// returns nil. A batch that fails with a permanent error is dropped and
// acknowledged, so that the input moves past it. A batch that fails otherwise
// is retried with back-off until it succeeds or the pipeline is disconnected.
// The Beats receivers handle errors the same way.
type OTelPipeline struct {
	info      beat.Info
	log       *logp.Logger
	consumer  consumer.Logs
	decorate  func(context.Context) context.Context
	support   processing.Supporter
	maxBatch  int
	maxQueued int
	retryInit time.Duration
	retryMax  time.Duration

	// sendCtx bounds every ConsumeLogs call and retry. Disconnect cancels it.
	sendCtx    context.Context
	cancelSend context.CancelFunc

	mu           sync.Mutex
	clients      map[*otelClient]struct{}
	disconnected bool
	sending      sync.WaitGroup // the clients' send loops

	permanentDrops atomic.Int64
	abandoned      atomic.Int64
}

var (
	_ beat.Pipeline         = (*OTelPipeline)(nil)
	_ beat.ContextPublisher = (*otelClient)(nil)
)

// NewOTelPipeline returns a pipeline that sends to s.Consumer.
func NewOTelPipeline(s OTelSettings) (*OTelPipeline, error) {
	if s.Consumer == nil {
		return nil, errors.New("jobruntime: an OTel pipeline needs a consumer")
	}
	if s.Info.Logger == nil {
		return nil, errors.New("jobruntime: an OTel pipeline needs a logger")
	}
	log := s.Info.Logger.Named("otel_pipeline")
	support, err := processing.MakeDefaultBeatSupport(true)(s.Info, log, conf.NewConfig())
	if err != nil {
		return nil, fmt.Errorf("jobruntime: event processing: %w", err)
	}
	p := &OTelPipeline{
		info:      s.Info,
		log:       log,
		consumer:  s.Consumer,
		decorate:  s.Decorate,
		support:   support,
		maxBatch:  s.MaxBatch,
		maxQueued: s.MaxQueued,
		retryInit: s.RetryInit,
		retryMax:  s.RetryMax,
		clients:   map[*otelClient]struct{}{},
	}
	if p.maxBatch <= 0 {
		p.maxBatch = defaultMaxBatch
	}
	if p.maxQueued <= 0 {
		p.maxQueued = 2 * p.maxBatch
	}
	if p.retryInit <= 0 {
		p.retryInit = defaultRetryInit
	}
	if p.retryMax <= 0 {
		p.retryMax = defaultRetryMax
	}
	p.sendCtx, p.cancelSend = context.WithCancel(context.Background())
	return p, nil
}

// Connect connects a client with the default configuration.
func (p *OTelPipeline) Connect() (beat.Client, error) {
	return p.ConnectWith(beat.ClientConfig{})
}

// ConnectWith connects a client. PublishMode is ignored: Publish always
// waits for room.
func (p *OTelPipeline) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	proc, err := p.support.Create(cfg.Processing, false)
	if err != nil {
		return nil, fmt.Errorf("create processors: %w", err)
	}
	c := &otelClient{
		p:              p,
		processors:     proc,
		listener:       cfg.EventListener,
		clientListener: cfg.ClientListener,
	}
	c.cond = sync.NewCond(&c.mu)

	p.mu.Lock()
	if p.disconnected {
		p.mu.Unlock()
		_ = processors.Close(proc)
		return nil, errors.New("jobruntime: the OTel pipeline is disconnected")
	}
	p.clients[c] = struct{}{}
	p.sending.Add(1)
	p.mu.Unlock()

	go c.sendLoop()
	return c, nil
}

// Disconnect closes every client and waits until each has sent what it
// holds, or ctx ends. When ctx ends first, it cancels the ConsumeLogs calls
// and retries in progress and abandons the events not yet sent, which are
// never acknowledged. It returns an error if events were abandoned.
func (p *OTelPipeline) Disconnect(ctx context.Context) error {
	p.mu.Lock()
	p.disconnected = true
	clients := make([]*otelClient, 0, len(p.clients))
	for c := range p.clients {
		clients = append(clients, c)
	}
	p.mu.Unlock()
	for _, c := range clients {
		_ = c.Close()
	}

	sent := make(chan struct{})
	go func() {
		p.sending.Wait()
		close(sent)
	}()
	select {
	case <-sent:
	case <-ctx.Done():
	}
	p.cancelSend()
	<-sent

	var errs []error
	if n := p.abandoned.Load(); n > 0 {
		errs = append(errs, fmt.Errorf("%d events were abandoned before they were accepted", n))
	}
	if err := p.support.Close(); err != nil {
		errs = append(errs, fmt.Errorf("close event processing: %w", err))
	}
	return errors.Join(errs...)
}

// PermanentlyDropped is how many events the consumer refused with a
// permanent error. They were acknowledged to the input.
func (p *OTelPipeline) PermanentlyDropped() int64 {
	return p.permanentDrops.Load()
}

func (p *OTelPipeline) forget(c *otelClient) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.clients, c)
}

// otelClient queues the events an input publishes and sends them from its own
// goroutine, in order. Inputs such as aws-s3 open one per message.
type otelClient struct {
	p              *OTelPipeline
	processors     beat.Processor
	listener       beat.EventListener
	clientListener beat.ClientListener

	// publishMu serializes publishing, so events are queued, and reported to
	// the listener, in the order the processors produce them.
	publishMu sync.Mutex

	mu     sync.Mutex
	cond   *sync.Cond // signalled when the queue or closed changes
	queue  []beat.Event
	closed bool // accepts no more events; what is queued is still sent

	closeOnce sync.Once
}

func (c *otelClient) Publish(e beat.Event) {
	_ = c.PublishContext(context.Background(), e)
}

func (c *otelClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}

// PublishContext implements beat.ContextPublisher. It waits for room in the
// client's queue until ctx ends or the client is closed. The listener sees an
// event only once it is queued, so a publish that gives up leaves nothing
// waiting for an ACK.
func (c *otelClient) PublishContext(ctx context.Context, e beat.Event) error {
	c.publishMu.Lock()
	defer c.publishMu.Unlock()

	if c.clientListener != nil {
		c.clientListener.NewEvent()
	}
	if c.isClosed() {
		c.droppedOnPublish(e)
		return beat.ErrClientClosed
	}
	if c.processors != nil {
		out, err := c.processors.Run(&e)
		if err != nil {
			c.p.log.Errorf("Failed to publish event: %v", err)
		}
		if out == nil {
			if c.listener != nil {
				c.listener.AddEvent(e, false)
			}
			if c.clientListener != nil {
				c.clientListener.Filtered()
			}
			return nil
		}
		e = *out
	}

	c.mu.Lock()
	if len(c.queue) >= c.p.maxQueued && !c.closed {
		stop := context.AfterFunc(ctx, func() {
			c.mu.Lock()
			c.cond.Broadcast()
			c.mu.Unlock()
		})
		for len(c.queue) >= c.p.maxQueued && !c.closed && ctx.Err() == nil {
			c.cond.Wait()
		}
		stop()
	}
	var err error
	switch {
	case c.closed:
		err = beat.ErrClientClosed
	case len(c.queue) >= c.p.maxQueued:
		err = ctx.Err()
	}
	if err != nil {
		c.mu.Unlock()
		c.droppedOnPublish(e)
		return err
	}
	c.queue = append(c.queue, e)
	// Under mu, so the send loop cannot ACK the event before the listener
	// has seen it.
	if c.listener != nil {
		c.listener.AddEvent(e, true)
	}
	c.cond.Broadcast()
	c.mu.Unlock()

	if c.clientListener != nil {
		c.clientListener.Published()
	}
	return nil
}

// Close stops the client accepting events and releases a Publish waiting for
// room. Events already queued are still sent and acknowledged.
func (c *otelClient) Close() error {
	c.mu.Lock()
	c.closed = true
	c.cond.Broadcast()
	c.mu.Unlock()

	var err error
	c.closeOnce.Do(func() {
		if c.clientListener != nil {
			c.clientListener.Closing()
		}
		// Wait for a Publish still running the processors before closing
		// them.
		c.publishMu.Lock()
		defer c.publishMu.Unlock()
		err = processors.Close(c.processors)
	})
	return err
}

func (c *otelClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *otelClient) droppedOnPublish(e beat.Event) {
	if c.clientListener != nil {
		c.clientListener.DroppedOnPublish(e)
	}
}

// sendLoop sends the queue in batches until the client is closed and its
// queue is empty, or the pipeline is disconnected.
func (c *otelClient) sendLoop() {
	defer c.p.sending.Done()
	defer c.p.forget(c)
	defer func() {
		if c.listener != nil {
			c.listener.ClientClosed()
		}
		if c.clientListener != nil {
			c.clientListener.Closed()
		}
	}()

	bo := backoff.NewEqualJitterBackoff(c.p.retryInit, c.p.retryMax)
	for {
		c.mu.Lock()
		for len(c.queue) == 0 && !c.closed {
			c.cond.Wait()
		}
		if len(c.queue) == 0 {
			c.mu.Unlock()
			return
		}
		n := min(len(c.queue), c.p.maxBatch)
		batch := c.queue[:n:n]
		c.mu.Unlock()

		if !c.deliver(batch, bo) {
			c.abandon()
			return
		}

		c.mu.Lock()
		clear(c.queue[:n]) // release the events
		c.queue = c.queue[n:]
		c.cond.Broadcast()
		c.mu.Unlock()

		if c.listener != nil {
			c.listener.ACKEvents(n)
		}
	}
}

// deliver sends batch until the consumer accepts it or refuses it for good.
// It returns false if the pipeline was disconnected first.
func (c *otelClient) deliver(batch []beat.Event, bo backoff.Backoff) bool {
	ctx := c.p.sendCtx
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return false
		}
		sendCtx := otelctx.NewConsumerContext(ctx, c.p.info)
		if c.p.decorate != nil {
			sendCtx = c.p.decorate(sendCtx)
		}
		// Convert for every attempt: a consumer may modify what it is given.
		err := c.p.consumer.ConsumeLogs(sendCtx, otelconsumer.EventsToLogs(batch, c.p.info, c.p.log))
		switch {
		case err == nil:
			bo.Reset()
			return true
		case consumererror.IsPermanent(err):
			// Retrying cannot help: the data cannot be serialized, or the
			// destination cannot decode it.
			c.p.log.Errorf("Dropping %d events the consumer refused with a permanent error: %v", len(batch), err)
			c.p.permanentDrops.Add(int64(len(batch)))
			bo.Reset()
			return true
		case ctx.Err() != nil:
			return false
		}
		// A full queue is expected backpressure; log only the first failure of
		// a batch otherwise.
		if attempt == 1 && !errors.Is(err, exporterhelper.ErrQueueIsFull) {
			c.p.log.Errorf("Failed to send %d events, retrying: %v", len(batch), err)
		}
		if !bo.Wait(ctx) {
			return false
		}
	}
}

// abandon drops the queued events, which will never be acknowledged, and
// closes the client.
func (c *otelClient) abandon() {
	c.mu.Lock()
	n := len(c.queue)
	c.queue = nil
	c.closed = true
	c.cond.Broadcast()
	c.mu.Unlock()
	c.p.abandoned.Add(int64(n))
	c.p.log.Warnf("Abandoned %d events that were not accepted before the pipeline was disconnected.", n)
}
