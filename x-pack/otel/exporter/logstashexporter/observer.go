// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package logstashexporter

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/elastic/beats/v7/libbeat/outputs"
)

// scopeName is the instrumentation scope of the metrics recorded by the
// Logstash exporter.
const scopeName = "github.com/elastic/beats/v7/x-pack/otel/exporter/logstashexporter"

const (
	metricBatches         = "otelcol.logstash.batches"
	metricEventsPublished = "otelcol.logstash.events.published"
	metricEventsProcessed = "otelcol.logstash.events.processed"
	metricEventsActive    = "otelcol.logstash.events.active"
	metricNetworkIO       = "otelcol.logstash.network.io"
	metricNetworkErrors   = "otelcol.logstash.network.errors"
	metricRequestDuration = "otelcol.logstash.request.duration"

	attrOutcome            = "outcome"
	attrNetworkIODirection = "network.io.direction"
)

// Values of the outcome attribute on otelcol.logstash.events.processed.
const (
	outcomeAcked          = "acked"
	outcomeRetryableError = "retryable_error"
	outcomePermanentError = "permanent_error"
	outcomeDuplicate      = "duplicate"
	outcomeDeadLetter     = "dead_letter"
)

// otelObserver implements outputs.Observer by recording the Logstash client's
// metrics on OTel instruments, so they are reported through the collector's
// internal telemetry.
type otelObserver struct {
	batches         metric.Int64Counter
	eventsPublished metric.Int64Counter
	eventsProcessed metric.Int64Counter
	eventsActive    metric.Int64UpDownCounter
	networkIO       metric.Int64Counter
	networkErrors   metric.Int64Counter
	requestDuration metric.Float64Histogram

	acked, retryableError, permanentError, duplicate, deadLetter metric.AddOption
	transmit, receive                                            metric.AddOption
}

var _ outputs.Observer = (*otelObserver)(nil)

func newOTelObserver(meter metric.Meter) (*otelObserver, error) {
	var errs []error
	int64Counter := func(name, unit, desc string) metric.Int64Counter {
		c, err := meter.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(desc))
		errs = append(errs, err)
		return c
	}

	o := &otelObserver{
		batches:         int64Counter(metricBatches, "{batch}", "Number of batches handed to the Logstash clients."),
		eventsPublished: int64Counter(metricEventsPublished, "{event}", "Number of events handed to the Logstash clients."),
		eventsProcessed: int64Counter(metricEventsProcessed, "{event}", "Number of events that completed processing, by outcome."),
		networkIO:       int64Counter(metricNetworkIO, "By", "Number of bytes transmitted to and received from Logstash."),
		networkErrors:   int64Counter(metricNetworkErrors, "{error}", "Number of I/O errors while talking to Logstash."),

		acked:          addAttr(attrOutcome, outcomeAcked),
		retryableError: addAttr(attrOutcome, outcomeRetryableError),
		permanentError: addAttr(attrOutcome, outcomePermanentError),
		duplicate:      addAttr(attrOutcome, outcomeDuplicate),
		deadLetter:     addAttr(attrOutcome, outcomeDeadLetter),
		transmit:       addAttr(attrNetworkIODirection, "transmit"),
		receive:        addAttr(attrNetworkIODirection, "receive"),
	}

	var err error
	o.eventsActive, err = meter.Int64UpDownCounter(metricEventsActive,
		metric.WithUnit("{event}"),
		metric.WithDescription("Number of events handed to the Logstash clients that are not yet acknowledged or failed."))
	errs = append(errs, err)

	o.requestDuration, err = meter.Float64Histogram(metricRequestDuration,
		metric.WithUnit("s"),
		metric.WithDescription("Duration of a send to Logstash, until its acknowledgement."),
		// The SDK defaults are suited to milliseconds, not seconds.
		metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10))
	errs = append(errs, err)

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return o, nil
}

func addAttr(key, value string) metric.AddOption {
	return metric.WithAttributeSet(attribute.NewSet(attribute.String(key, value)))
}

func (o *otelObserver) NewBatch(n int) {
	ctx := context.Background()
	o.batches.Add(ctx, 1)
	o.eventsPublished.Add(ctx, int64(n))
	o.eventsActive.Add(ctx, int64(n))
}

func (o *otelObserver) AckedEvents(n int)      { o.processed(n, o.acked) }
func (o *otelObserver) RetryableErrors(n int)  { o.processed(n, o.retryableError) }
func (o *otelObserver) PermanentErrors(n int)  { o.processed(n, o.permanentError) }
func (o *otelObserver) DuplicateEvents(n int)  { o.processed(n, o.duplicate) }
func (o *otelObserver) DeadLetterEvents(n int) { o.processed(n, o.deadLetter) }

// processed records n events leaving the active set with the given outcome.
func (o *otelObserver) processed(n int, outcome metric.AddOption) {
	ctx := context.Background()
	o.eventsProcessed.Add(ctx, int64(n), outcome)
	o.eventsActive.Add(ctx, -int64(n))
}

// ErrTooMany, FailureStoreEvents and BatchSplit are reported by the
// Elasticsearch output only.
func (o *otelObserver) ErrTooMany(int)         {}
func (o *otelObserver) FailureStoreEvents(int) {}
func (o *otelObserver) BatchSplit()            {}

func (o *otelObserver) WriteBytes(n int) {
	o.networkIO.Add(context.Background(), int64(n), o.transmit)
}

func (o *otelObserver) ReadBytes(n int) {
	o.networkIO.Add(context.Background(), int64(n), o.receive)
}

func (o *otelObserver) WriteError(error) {
	o.networkErrors.Add(context.Background(), 1, o.transmit)
}

func (o *otelObserver) ReadError(error) {
	o.networkErrors.Add(context.Background(), 1, o.receive)
}

func (o *otelObserver) ReportLatency(d time.Duration) {
	o.requestDuration.Record(context.Background(), d.Seconds())
}
