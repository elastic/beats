// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package logstashexporter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestOTelObserver(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	o, err := newOTelObserver(provider.Meter(scopeName))
	require.NoError(t, err, "creating the observer must succeed")

	// One batch of 10 events: 7 acked, 2 retried, 1 dropped.
	o.NewBatch(10)
	o.AckedEvents(7)
	o.RetryableErrors(2)
	o.PermanentErrors(1)
	o.WriteBytes(1000)
	o.WriteBytes(500)
	o.ReadBytes(12)
	o.WriteError(errors.New("broken pipe"))
	o.ReadError(errors.New("connection reset"))
	o.ReportLatency(250 * time.Millisecond)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm), "collecting metrics must succeed")
	require.Len(t, rm.ScopeMetrics, 1, "all metrics must be reported under one scope")
	sm := rm.ScopeMetrics[0]
	assert.Equal(t, scopeName, sm.Scope.Name, "unexpected instrumentation scope")

	assert.Equal(t, map[string]int64{"": 1}, int64Sum(t, sm, metricBatches, ""), "batches")
	assert.Equal(t, map[string]int64{"": 10}, int64Sum(t, sm, metricEventsPublished, ""), "published events")
	assert.Equal(t,
		map[string]int64{outcomeAcked: 7, outcomeRetryableError: 2, outcomePermanentError: 1},
		int64Sum(t, sm, metricEventsProcessed, attrOutcome),
		"processed events by outcome")
	assert.Equal(t, map[string]int64{"": 0}, int64Sum(t, sm, metricEventsActive, ""),
		"active events must return to zero once every event of the batch is processed")
	assert.Equal(t,
		map[string]int64{"transmit": 1500, "receive": 12},
		int64Sum(t, sm, metricNetworkIO, attrNetworkIODirection),
		"network bytes by direction")
	assert.Equal(t,
		map[string]int64{"transmit": 1, "receive": 1},
		int64Sum(t, sm, metricNetworkErrors, attrNetworkIODirection),
		"network errors by direction")

	duration := findMetric(t, sm, metricRequestDuration)
	assert.Equal(t, "s", duration.Unit, "request duration must be reported in seconds")
	hist, ok := duration.Data.(metricdata.Histogram[float64])
	require.True(t, ok, "request duration must be a float64 histogram, got %T", duration.Data)
	require.Len(t, hist.DataPoints, 1, "request duration must have a single data point")
	assert.Equal(t, uint64(1), hist.DataPoints[0].Count, "one latency must be recorded")
	assert.InDelta(t, 0.25, hist.DataPoints[0].Sum, 1e-9, "latency must be recorded in seconds")
}

func TestOTelObserverActiveEvents(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	o, err := newOTelObserver(provider.Meter(scopeName))
	require.NoError(t, err, "creating the observer must succeed")

	o.NewBatch(5)
	o.NewBatch(3)
	o.AckedEvents(4)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm), "collecting metrics must succeed")
	require.Len(t, rm.ScopeMetrics, 1, "all metrics must be reported under one scope")

	active := findMetric(t, rm.ScopeMetrics[0], metricEventsActive)
	sum, ok := active.Data.(metricdata.Sum[int64])
	require.True(t, ok, "active events must be an int64 sum, got %T", active.Data)
	assert.False(t, sum.IsMonotonic, "active events must be an UpDownCounter")
	assert.Equal(t, map[string]int64{"": 4}, int64Sum(t, rm.ScopeMetrics[0], metricEventsActive, ""),
		"4 of 8 published events are still in flight")
}

func findMetric(t *testing.T, sm metricdata.ScopeMetrics, name string) metricdata.Metrics {
	t.Helper()
	for _, m := range sm.Metrics {
		if m.Name == name {
			return m
		}
	}
	require.FailNow(t, "metric not found", "metric %q was not reported", name)
	return metricdata.Metrics{}
}

// int64Sum returns the values of an int64 sum metric keyed by the value of
// attrKey, or by "" when attrKey is empty.
func int64Sum(t *testing.T, sm metricdata.ScopeMetrics, name, attrKey string) map[string]int64 {
	t.Helper()
	m := findMetric(t, sm, name)
	sum, ok := m.Data.(metricdata.Sum[int64])
	require.True(t, ok, "metric %q must be an int64 sum, got %T", name, m.Data)

	values := map[string]int64{}
	for _, dp := range sum.DataPoints {
		key := ""
		if attrKey != "" {
			v, found := dp.Attributes.Value(attribute.Key(attrKey))
			require.True(t, found, "data point of %q is missing attribute %q", name, attrKey)
			key = v.AsString()
		}
		values[key] = dp.Value
	}
	return values
}
