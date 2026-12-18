// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package kibana_testing has what the tests of the metricsets of the autoops_kibana module share.
package kibana_testing

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"

	"github.com/elastic/beats/v7/metricbeat/mb"
	mbtest "github.com/elastic/beats/v7/metricbeat/mb/testing"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

// Fixtures is the directory of the fixtures, seen from the package of a metricset.
const Fixtures = "../_meta/test/"

// Interval is the time between the emissions of a metricset.
const Interval = 30 * time.Second

// Boundary is a boundary of Interval, the time of the fetches of FetchEvent.
var Boundary = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

// Response is what a test server answers.
type Response struct {
	Status   int
	Body     []byte
	Requests *atomic.Int32 // counts the requests to the path, when set
}

// Identity is the answer to GET /api/status of a Kibana of the version.
func Identity(version string) Response {
	return Response{Status: http.StatusOK, Body: fmt.Appendf(nil, `{"name":"kb","uuid":"u1","version":{"number":%q}}`, version)}
}

// Fixture returns the body of the fixture.
func Fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(Fixtures, name))
	require.NoError(t, err)
	return body
}

// With returns the JSON object with the values set at the dotted keys, or with
// the keys removed when the value is nil.
func With(t *testing.T, body []byte, values map[string]any) []byte {
	t.Helper()
	var doc mapstr.M
	require.NoError(t, json.Unmarshal(body, &doc))
	for key, value := range values {
		if value == nil {
			require.NoError(t, doc.Delete(key))
		} else {
			_, err := doc.Put(key, value)
			require.NoError(t, err)
		}
	}
	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return out
}

// NewMetricSet returns the metricset of the module that polls a server, which
// answers the paths of routes. The test fails on a request to any other path,
// on a query string, and on a request that starts before the last one ended.
// cfg adds settings to the entry of the module, such as `role` and `fields`.
func NewMetricSet(t *testing.T, name string, routes map[string]Response, cfg ...map[string]any) *metricset.MetricSet {
	t.Helper()
	var inFlight atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if inFlight.Add(1) > 1 {
			t.Errorf("request %s while another one is in flight", r.URL)
		}
		defer inFlight.Add(-1)
		resp, ok := routes[r.URL.Path]
		if !ok {
			t.Errorf("unexpected request %s", r.URL)
			http.Error(w, "unexpected path", http.StatusInternalServerError)
			return
		}
		if resp.Requests != nil {
			resp.Requests.Add(1)
		}
		assert.Empty(t, r.URL.RawQuery)
		w.WriteHeader(resp.Status)
		_, _ = w.Write(resp.Body)
	}))
	t.Cleanup(srv.Close)

	entry := map[string]any{"module": metricset.ModuleName, "metricsets": []string{name}, "hosts": []string{srv.URL}}
	for _, c := range cfg {
		maps.Copy(entry, c)
	}
	ms, ok := mbtest.NewMetricSet(t, entry).(*metricset.MetricSet)
	require.True(t, ok)
	t.Cleanup(func() { _ = ms.Close() })
	return ms
}

// FetchAt makes the metricset fetch at the time and returns the events it reported.
func FetchAt(t *testing.T, ms *metricset.MetricSet, at time.Time) []mb.Event {
	t.Helper()
	ms.SetClock(func() time.Time { return at })
	r := new(mbtest.CapturingReporterV2)
	require.NoError(t, ms.Fetch(t.Context(), r))
	return r.GetEvents()
}

// FetchEvent fetches once, at Boundary, from the routes, and returns the one event.
func FetchEvent(t *testing.T, name string, routes map[string]Response) mb.Event {
	t.Helper()
	events := FetchAt(t, NewMetricSet(t, name, routes), Boundary)
	require.Len(t, events, 1)
	return events[0]
}

// Point is a data point of a decoded payload.
type Point struct {
	Spec  metricset.PointSpec // as the payload says it, with the attribute keys sorted
	Attrs map[string]any
	Value any // int64 or float64
	Time  pcommon.Timestamp
}

// Decode returns the points of the payload of the event, in order.
func Decode(t *testing.T, e mb.Event) []Point {
	t.Helper()
	encoded, ok := e.ModuleFields["otlp"].(string)
	require.True(t, ok)
	payload, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	req := pmetricotlp.NewExportRequest()
	require.NoError(t, req.UnmarshalProto(payload))

	var out []Point
	metrics := req.Metrics().ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics()
	for i := range metrics.Len() {
		m := metrics.At(i)
		var (
			kind metricset.Kind
			dps  pmetric.NumberDataPointSlice
		)
		if m.Type() == pmetric.MetricTypeSum {
			kind, dps = sumKind(m.Sum()), m.Sum().DataPoints()
		} else {
			kind, dps = metricset.Gauge, m.Gauge().DataPoints()
		}
		for j := range dps.Len() {
			dp := dps.At(j)
			p := Point{Attrs: dp.Attributes().AsRaw(), Value: dp.DoubleValue(), Time: dp.Timestamp()}
			isDouble := dp.ValueType() == pmetric.NumberDataPointValueTypeDouble
			if !isDouble {
				p.Value = dp.IntValue()
			}
			p.Spec = metricset.PointSpec{Name: m.Name(), Unit: m.Unit(), Kind: kind, Double: isDouble, AttrKeys: slices.Sorted(maps.Keys(p.Attrs))}
			out = append(out, p)
		}
	}
	return out
}

func sumKind(sum pmetric.Sum) metricset.Kind {
	switch {
	case !sum.IsMonotonic():
		return metricset.UpDownSum
	case sum.AggregationTemporality() == pmetric.AggregationTemporalityDelta:
		return metricset.DeltaSum
	}
	return metricset.CumulativeSum
}

// RequireSpecs checks that the module adds only event.kind and autoops_kibana.otlp,
// every point is stamped with the boundary of the event, and each point has the
// name, unit, type and attribute keys of its spec. specs are the specs of the
// points in order, so a spec repeats for each point of its metric.
func RequireSpecs(t *testing.T, e mb.Event, specs []*metricset.PointSpec) {
	t.Helper()
	assert.Equal(t, mapstr.M{"event": mapstr.M{"kind": "metric"}}, e.RootFields)
	assert.Equal(t, []string{"otlp"}, slices.Collect(maps.Keys(e.ModuleFields)))
	assert.Empty(t, e.MetricSetFields)
	assert.NoError(t, e.Error)
	assert.Equal(t, e.Timestamp.Truncate(Interval), e.Timestamp, "the timestamp is a boundary")

	var want, got []metricset.PointSpec
	for _, spec := range specs {
		want = append(want, metricset.PointSpec{
			Name: spec.Name, Unit: spec.Unit, Kind: spec.Kind, Double: spec.Double, AttrKeys: slices.Sorted(slices.Values(spec.AttrKeys)),
		})
	}
	for _, p := range Decode(t, e) {
		assert.Equal(t, pcommon.NewTimestampFromTime(e.Timestamp), p.Time)
		got = append(got, p.Spec)
	}
	assert.Equal(t, want, got)
}

// RequireStatus checks that the event holds only the status point of the metricset.
func RequireStatus(t *testing.T, e mb.Event, name string, d metricset.Disposition, r metricset.Reason) {
	t.Helper()
	points := Decode(t, e)
	require.Len(t, points, 1)
	assert.Equal(t, "autoops.kibana.collection.status", points[0].Spec.Name)
	assert.Equal(t, map[string]any{
		"autoops.kibana.collection.metricset":   name,
		"autoops.kibana.collection.disposition": string(d),
		"autoops.kibana.collection.reason":      string(r),
	}, points[0].Attrs)
}
