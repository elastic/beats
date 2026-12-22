// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/collector/consumer"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/publisher/pipeline"
	"github.com/elastic/beats/v7/libbeat/publisher/processing"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

const (
	// defaultQueueEvents is the default queue.mem.events of a Beat.
	defaultQueueEvents = 3200
	// defaultFlushMinEvents is the default queue.mem.flush.min_events of a
	// Beat, which must be less than queue.mem.events.
	defaultFlushMinEvents = 1600
)

// OTelSettings configures an OTelPipeline.
type OTelSettings struct {
	// Info is the Beat the events are published as. It gives the builtin
	// fields (host.name, agent.*, ecs.version) and the Beat metadata on each
	// ConsumeLogs context. Info.Logger is required. Info.LogConsumer is
	// replaced by Consumer.
	Info beat.Info
	// Consumer receives the events. It must return only once the events are
	// accepted, such as an Elasticsearch exporter with
	// sending_queue.wait_for_result: true: a nil return is the ACK.
	Consumer consumer.Logs
	// QueueEvents is how many events the job's queue holds before Publish
	// blocks, as a Beat's queue.mem.events. Zero means 3200, the default.
	QueueEvents int
}

// OTelPipeline is the publisher pipeline of a Beat receiver, made for one
// job: it sends the job's events to an OpenTelemetry consumer.Logs, for an
// input that runs as a job in a collector. Make one per job and Disconnect
// it after Run.
//
// Events are processed, converted, batched, sent, retried and acknowledged
// exactly as a Beat receiver does it (pipeline.NewForReceiver), with the
// builtin fields and each client's ClientConfig.Processing. Batches from
// one client are sent concurrently and acknowledged in order, so a single
// input is not limited to one export in flight. A batch the consumer refuses
// with a permanent error is dropped and acknowledged, so that the input
// moves past it; any other failure is retried with back-off until the batch
// is accepted or the pipeline is disconnected.
//
// Clients that do not choose a PublishMode get beat.GuaranteedSend, as
// Filebeat gives its inputs': their events are retried until accepted
// rather than dropped after a failed attempt.
//
// The job's queue joins the process-wide pool of the Beat receivers'
// queues, and a client with an EventListener can cancel a publish waiting
// for room in it, so a job that ends releases an input blocked publishing.
type OTelPipeline struct {
	*pipeline.Pipeline
	support processing.Supporter
	// metrics is the job's own registry: the output's counters are read
	// from it, and a job's pipeline cannot collide with another's.
	metrics *monitoring.Registry
}

var _ beat.Pipeline = (*OTelPipeline)(nil)

// NewOTelPipeline returns a pipeline that sends to s.Consumer.
func NewOTelPipeline(s OTelSettings) (*OTelPipeline, error) {
	if s.Consumer == nil {
		return nil, errors.New("jobruntime: an OTel pipeline needs a consumer")
	}
	if s.Info.Logger == nil {
		return nil, errors.New("jobruntime: an OTel pipeline needs a logger")
	}
	events := s.QueueEvents
	if events <= 0 {
		events = defaultQueueEvents
	}
	info := s.Info
	info.LogConsumer = s.Consumer
	log := info.Logger.Named("otel_pipeline")
	support, err := processing.MakeDefaultBeatSupport(true)(info, log, conf.NewConfig())
	if err != nil {
		return nil, fmt.Errorf("jobruntime: event processing: %w", err)
	}
	var queue conf.Namespace
	if err := queue.Unpack(conf.MustNewConfigFrom(map[string]any{
		"mem": map[string]any{"events": events, "flush.min_events": min(defaultFlushMinEvents, events/2)},
	})); err != nil {
		_ = support.Close()
		return nil, fmt.Errorf("jobruntime: queue: %w", err)
	}
	metrics := monitoring.NewRegistry()
	p, err := pipeline.NewForReceiver(info,
		pipeline.Monitors{Logger: log, Metrics: metrics},
		queue,
		pipeline.Settings{Processors: support, WaitCloseMode: pipeline.WaitOnPipelineCloseThenForce},
	)
	if err != nil {
		_ = support.Close()
		return nil, fmt.Errorf("jobruntime: pipeline: %w", err)
	}
	return &OTelPipeline{Pipeline: p, support: support, metrics: metrics}, nil
}

// Connect connects a client with the default configuration.
func (p *OTelPipeline) Connect() (beat.Client, error) {
	return p.ConnectWith(beat.ClientConfig{})
}

// ConnectWith connects a client. A client that does not choose a
// PublishMode gets beat.GuaranteedSend.
func (p *OTelPipeline) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	if cfg.PublishMode == beat.DefaultGuarantees {
		cfg.PublishMode = beat.GuaranteedSend
	}
	return p.Pipeline.ConnectWith(cfg)
}

// Disconnect closes the pipeline. It waits for the events it holds to be
// accepted until ctx ends, then cancels the ConsumeLogs calls and retries in
// progress and abandons the events not yet accepted, which are never
// acknowledged. A cancelled ctx gives up at once. It returns an error if
// events were abandoned.
func (p *OTelPipeline) Disconnect(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		// The publisher pipeline waits only on a ctx with a deadline.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Now().Add(24*time.Hour))
		defer cancel()
	}
	// Read before Disconnect, which removes the pipeline's metrics.
	queued := p.count("pipeline.events.published")
	err := p.Pipeline.Disconnect(ctx)
	if n := queued - p.count("output.events.acked") - p.count("output.events.dropped"); n > 0 {
		err = errors.Join(err, fmt.Errorf("%d events were abandoned before they were accepted", n))
	}
	if cerr := p.support.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("close event processing: %w", cerr))
	}
	return err
}

// PermanentlyDropped is how many events the consumer refused with a
// permanent error. They were acknowledged to the input.
func (p *OTelPipeline) PermanentlyDropped() int64 {
	return p.count("output.events.dropped")
}

// count reads a counter of the job's pipeline or output, or 0 if it is not
// registered.
func (p *OTelPipeline) count(name string) int64 {
	v, ok := p.metrics.Get(name).(*monitoring.Uint)
	if !ok {
		return 0
	}
	return int64(v.Get()) //nolint:gosec // an event count
}
