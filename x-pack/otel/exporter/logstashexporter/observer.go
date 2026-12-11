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
	metricBatches          = "otelcol.logstash.batches"
	metricEventsProcessed  = "otelcol.logstash.events.processed"
	metricEventsAcked      = "otelcol.logstash.events.acked"
	metricEventsFailed     = "otelcol.logstash.events.failed"
	metricEventsDropped    = "otelcol.logstash.events.dropped"
	metricEventsDuplicates = "otelcol.logstash.events.duplicates"
	metricEventsDeadLetter = "otelcol.logstash.events.dead_letter"
	metricEventsActive     = "otelcol.logstash.events.active"
	metricNetworkIO        = "otelcol.logstash.network.io"
	metricNetworkErrors    = "otelcol.logstash.network.errors"
	metricRequestDuration  = "otelcol.logstash.request.duration"

	attrNetworkIODirection = "network.io.direction"
)

// otelObserver implements outputs.Observer by recording the Logstash client's
// metrics on OTel instruments, so they are reported through the collector's
// internal telemetry.
type otelObserver struct {
	batches          metric.Int64Counter
	eventsProcessed  metric.Int64Counter
	eventsAcked      metric.Int64Counter
	eventsFailed     metric.Int64Counter
	eventsDropped    metric.Int64Counter
	eventsDuplicates metric.Int64Counter
	eventsDeadLetter metric.Int64Counter
	eventsActive     metric.Int64UpDownCounter
	networkIO        metric.Int64Counter
	networkErrors    metric.Int64Counter
	requestDuration  metric.Float64Histogram

	transmit, receive metric.AddOption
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
		batches:          int64Counter(metricBatches, "{batch}", "Number of batches handed to the Logstash clients."),
		eventsProcessed:  int64Counter(metricEventsProcessed, "{event}", "Number of events handed to the Logstash clients, including retries."),
		eventsAcked:      int64Counter(metricEventsAcked, "{event}", "Number of events acknowledged by Logstash."),
		eventsFailed:     int64Counter(metricEventsFailed, "{event}", "Number of events that failed with a retryable error."),
		eventsDropped:    int64Counter(metricEventsDropped, "{event}", "Number of events dropped after a non-retryable error."),
		eventsDuplicates: int64Counter(metricEventsDuplicates, "{event}", "Number of events rejected as duplicates."),
		eventsDeadLetter: int64Counter(metricEventsDeadLetter, "{event}", "Number of events sent to the dead letter index."),
		networkIO:        int64Counter(metricNetworkIO, "By", "Number of bytes transmitted to and received from Logstash."),
		networkErrors:    int64Counter(metricNetworkErrors, "{error}", "Number of I/O errors while talking to Logstash."),

		transmit: metric.WithAttributeSet(attribute.NewSet(attribute.String(attrNetworkIODirection, "transmit"))),
		receive:  metric.WithAttributeSet(attribute.NewSet(attribute.String(attrNetworkIODirection, "receive"))),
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

func (o *otelObserver) NewBatch(n int) {
	ctx := context.Background()
	o.batches.Add(ctx, 1)
	o.eventsProcessed.Add(ctx, int64(n))
	o.eventsActive.Add(ctx, int64(n))
}

func (o *otelObserver) AckedEvents(n int)      { o.completed(o.eventsAcked, n) }
func (o *otelObserver) RetryableErrors(n int)  { o.completed(o.eventsFailed, n) }
func (o *otelObserver) PermanentErrors(n int)  { o.completed(o.eventsDropped, n) }
func (o *otelObserver) DuplicateEvents(n int)  { o.completed(o.eventsDuplicates, n) }
func (o *otelObserver) DeadLetterEvents(n int) { o.completed(o.eventsDeadLetter, n) }

// completed records n events leaving the active set on the counter of their
// outcome.
func (o *otelObserver) completed(outcome metric.Int64Counter, n int) {
	ctx := context.Background()
	outcome.Add(ctx, int64(n))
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
