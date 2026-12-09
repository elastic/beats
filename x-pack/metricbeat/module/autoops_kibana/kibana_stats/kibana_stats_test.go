// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package kibana_stats

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
	"github.com/elastic/beats/v7/pkg/version"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/auto_ops_testing"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const (
	fixtures    = "../_meta/test/"
	statusPoint = "autoops.kibana.collection.status"
)

type response struct {
	status int
	body   []byte
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(fixtures, name))
	require.NoError(t, err)
	return body
}

// with returns the JSON object with the values set at the dotted keys, or with
// the keys removed when the value is nil.
func with(t *testing.T, body []byte, values map[string]any) []byte {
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

// fetchEvent fetches once from a server that answers the paths of routes and
// fails the test on a request to any other path.
func fetchEvent(t *testing.T, routes map[string]response) mb.Event {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, ok := routes[r.URL.Path]
		if !ok {
			t.Errorf("unexpected request %s", r.URL)
			http.Error(w, "unexpected path", http.StatusInternalServerError)
			return
		}
		if r.URL.Path == statsPath {
			assert.Equal(t, statsQuery, r.URL.RawQuery)
		}
		w.WriteHeader(resp.status)
		_, _ = w.Write(resp.body)
	}))
	t.Cleanup(srv.Close)

	ms := mbtest.NewMetricSet(t, map[string]any{"module": "autoops_kibana", "metricsets": []string{"kibana_stats"}, "hosts": []string{srv.URL}})
	t.Cleanup(func() { _ = ms.(mb.Closer).Close() })
	events, errs := mbtest.ReportingFetchV2WithContext(ms.(mb.ReportingMetricSetV2WithContext))
	require.Empty(t, errs)
	require.Len(t, events, 1)
	return events[0]
}

type point struct {
	metric, unit string
	attrs        map[string]any
	value        any
	ts           pcommon.Timestamp
}

// decode returns the points of the payload of the event, in order.
func decode(t *testing.T, e mb.Event) []point {
	t.Helper()
	payload, err := base64.StdEncoding.DecodeString(e.ModuleFields["otlp"].(string))
	require.NoError(t, err)
	req := pmetricotlp.NewExportRequest()
	require.NoError(t, req.UnmarshalProto(payload))

	var out []point
	metrics := req.Metrics().ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics()
	for i := range metrics.Len() {
		m := metrics.At(i)
		var dps pmetric.NumberDataPointSlice
		if m.Type() == pmetric.MetricTypeSum {
			dps = m.Sum().DataPoints()
		} else {
			dps = m.Gauge().DataPoints()
		}
		for j := range dps.Len() {
			dp := dps.At(j)
			p := point{metric: m.Name(), unit: m.Unit(), attrs: dp.Attributes().AsRaw(), ts: dp.Timestamp(), value: dp.DoubleValue()}
			if dp.ValueType() == pmetric.NumberDataPointValueTypeInt {
				p.value = dp.IntValue()
			}
			out = append(out, p)
		}
	}
	return out
}

func requireStatus(t *testing.T, e mb.Event, d metricset.Disposition, r metricset.Reason) {
	t.Helper()
	points := decode(t, e)
	require.Len(t, points, 1)
	assert.Equal(t, statusPoint, points[0].metric)
	assert.Equal(t, map[string]any{
		"autoops.kibana.collection.metricset":   "kibana_stats",
		"autoops.kibana.collection.disposition": string(d),
		"autoops.kibana.collection.reason":      string(r),
	}, points[0].attrs)
}

// TestHealthyFixtures is AC-1 for every stats fixture: what is emitted is what
// the specs of the version say, and the module adds nothing else.
func TestHealthyFixtures(t *testing.T) {
	// the number of points of each version, and whether it has the queue and the event loop utilization
	type expected struct {
		points             int
		queue, utilization bool
	}
	wanted := map[string]expected{
		"8.0.1": {16, false, false},
		"8.7.1": {17, true, false},
		"8.8.2": {18, true, true},
		"9.6.0": {18, true, true},
	}

	auto_ops_testing.RunTestsForGlobFiles(t, fixtures+"stats.healthy.*.json", func(t *testing.T, _ string, v string, stats []byte) {
		want, ok := wanted[v]
		require.True(t, ok, "add the expectations of %s", v)

		e := fetchEvent(t, map[string]response{
			"/api/status": {200, fixture(t, "status.healthy."+v+".json")},
			"/api/stats":  {200, stats},
		})

		assert.Equal(t, mapstr.M{"event": mapstr.M{"kind": "metric"}}, e.RootFields)
		assert.Equal(t, []string{"otlp"}, slices.Collect(maps.Keys(e.ModuleFields)))
		assert.Empty(t, e.MetricSetFields)
		assert.NoError(t, e.Error)
		assert.Equal(t, e.Timestamp.Truncate(30*time.Second), e.Timestamp, "the timestamp is a boundary")

		points := decode(t, e)
		assert.Len(t, points, want.points)
		var got, expectedSpecs []metricset.PointSpec
		for _, p := range points {
			assert.Equal(t, pcommon.NewTimestampFromTime(e.Timestamp), p.ts)
			if len(got) == 0 || got[len(got)-1].Name != p.metric {
				got = append(got, metricset.PointSpec{Name: p.metric, Unit: p.unit, AttrKeys: slices.Sorted(maps.Keys(p.attrs))})
			}
		}
		for _, r := range active(version.MustNew(v)) {
			if len(expectedSpecs) == 0 || expectedSpecs[len(expectedSpecs)-1].Name != r.spec.Name {
				expectedSpecs = append(expectedSpecs, metricset.PointSpec{Name: r.spec.Name, Unit: r.spec.Unit, AttrKeys: r.spec.AttrKeys})
			}
		}
		assert.Equal(t, expectedSpecs, got)
		assert.Equal(t, want.queue, slices.ContainsFunc(got, func(s metricset.PointSpec) bool { return s.Name == queued.Name }))
		assert.Equal(t, want.utilization, slices.ContainsFunc(got, func(s metricset.PointSpec) bool { return s.Name == utilization.Name }))
	})
}

func TestPointValues(t *testing.T) {
	stats := with(t, fixture(t, "stats.healthy.8.8.2.json"), map[string]any{
		"concurrent_connections":                     3.0,
		"process.event_loop_utilization.utilization": 0.25,
		"process.event_loop_delay_histogram.mean":    13.5,
		"process.event_loop_delay_histogram.max":     40.5,
		"process.memory.heap.used_bytes":             1000.0,
		"process.memory.heap.total_bytes":            2000.0,
		"process.memory.heap.size_limit":             4000.0,
		"process.uptime_ms":                          90500.0,
		"os.load.1m":                                 0.5,
		"os.load.5m":                                 0.25,
		"os.load.15m":                                0.125,
		"elasticsearch_client.total_queued_requests": 4.0,
		"requests.total":                             11.0,
		"requests.disconnects":                       12.0,
		"response_times.avg_ms":                      1500.0,
		"response_times.max_ms":                      2500.0,
	})
	status := []byte(`{"name":"kb","uuid":"u1","version":{"number":"8.8.2"},` +
		`"status":{"overall":{"level":"degraded"},"core":{"elasticsearch":{"level":"critical"}}}}`)

	e := fetchEvent(t, map[string]response{"/api/status": {200, status}, "/api/stats": {200, stats}})

	var got []any
	for _, p := range decode(t, e) {
		got = append(got, []any{p.metric, p.attrs, p.value})
	}
	attr := func(k, v string) map[string]any { return map[string]any{k: v} }
	load := func(w string) map[string]any { return attr("system.cpu.load.window", w) }
	svc := func(s string) map[string]any { return attr("kibana.status.service", s) }
	none := map[string]any{}
	assert.Equal(t, []any{
		[]any{"kibana.status.severity", svc("overall"), int64(1)},
		[]any{"kibana.status.severity", svc("elasticsearch"), int64(3)},
		[]any{"http.server.connections.usage", none, int64(3)},
		[]any{"nodejs.eventloop.utilization", none, 0.25},
		[]any{"nodejs.eventloop.delay.mean", none, 13.5},
		[]any{"nodejs.eventloop.delay.max", none, 40.5},
		[]any{"process.memory.heap.used", none, int64(1000)},
		[]any{"process.memory.heap.allocated", none, int64(2000)},
		[]any{"process.memory.heap.limit", none, int64(4000)},
		[]any{"process.uptime", none, 90.5},
		[]any{"system.cpu.load", load("1m"), 0.5},
		[]any{"system.cpu.load", load("5m"), 0.25},
		[]any{"system.cpu.load", load("15m"), 0.125},
		[]any{"elasticsearch.client.requests.queued", none, int64(4)},
		[]any{"autoops.kibana.http.server.request.served", none, int64(11)},
		[]any{"autoops.kibana.http.server.request.aborted", none, int64(12)},
		[]any{"autoops.kibana.http.server.request.duration.mean", none, 1.5},
		[]any{"autoops.kibana.http.server.request.duration.max", none, 2.5},
	}, got)
}

func TestUnauthorizedFixtures(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, fixtures+"stats.unauthorized.*.json", func(t *testing.T, _ string, v string, stats []byte) {
		e := fetchEvent(t, map[string]response{
			"/api/status": {200, fixture(t, "status.healthy."+v+".json")},
			"/api/stats":  {401, stats},
		})

		requireStatus(t, e, metricset.DispositionUnauthorized, metricset.ReasonHTTP401)
	})
}

// TestFaultsGiveOneStatusPoint also checks that the endpoint is not requested
// when an earlier step fails: fetchEvent fails the test on a path that is not in routes.
func TestFaultsGiveOneStatusPoint(t *testing.T) {
	stats := fixture(t, "stats.healthy.8.8.2.json")
	status := fixture(t, "status.healthy.8.8.2.json")
	withoutLevel := func(path string) []byte { return with(t, status, map[string]any{path: nil}) }

	for _, tc := range []struct {
		name        string
		routes      map[string]response
		disposition metricset.Disposition
		reason      metricset.Reason
	}{
		{"below the floor", map[string]response{
			"/api/status": {200, []byte(`{"name":"kb","uuid":"u1","version":{"number":"7.17.29"}}`)},
		}, metricset.DispositionUnsupportedVersion, metricset.ReasonVersionBelowFloor},
		{"redacted identity", map[string]response{
			"/api/status": {200, fixture(t, "status.redacted.9.6.0.json")},
		}, metricset.DispositionUnauthorized, metricset.ReasonRedactedResponse},
		{"degraded Kibana without identity", map[string]response{
			"/api/status": {503, fixture(t, "status.degraded.8.7.1.json")},
		}, metricset.DispositionObservationUnavailable, metricset.ReasonHTTP5xx},
		{"stats that is not JSON", map[string]response{
			"/api/status": {200, status}, "/api/stats": {200, []byte("<html>")},
		}, metricset.DispositionObservationUnavailable, metricset.ReasonDecodeError},
		{"stats that fails", map[string]response{
			"/api/status": {200, status}, "/api/stats": {500, []byte("{}")},
		}, metricset.DispositionObservationUnavailable, metricset.ReasonHTTP5xx},
		{"no overall level", map[string]response{
			"/api/status": {200, withoutLevel("status.overall.level")}, "/api/stats": {200, stats},
		}, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey},
		{"no Elasticsearch level", map[string]response{
			"/api/status": {200, withoutLevel("status.core.elasticsearch.level")}, "/api/stats": {200, stats},
		}, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey},
		{"unknown level", map[string]response{
			"/api/status": {200, with(t, status, map[string]any{"status.overall.level": "fine"})}, "/api/stats": {200, stats},
		}, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireStatus(t, fetchEvent(t, tc.routes), tc.disposition, tc.reason)
		})
	}

	for _, key := range []string{
		"process.memory.heap.used_bytes",
		"process.memory.heap.size_limit",
		"process.event_loop_delay_histogram.mean",
		"process.event_loop_utilization.utilization",
	} {
		t.Run("missing core key "+key, func(t *testing.T) {
			e := fetchEvent(t, map[string]response{"/api/status": {200, status}, "/api/stats": {200, with(t, stats, map[string]any{key: nil})}})

			requireStatus(t, e, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey)
		})
	}
}

// TestKeysThatAreNotCoreAreZero checks that a key which is not core does not fail
// the payload, and that the event loop utilization is not core before 8.8.
func TestKeysThatAreNotCoreAreZero(t *testing.T) {
	stats := with(t, fixture(t, "stats.healthy.8.7.1.json"), map[string]any{"os.load": nil, "requests": nil})

	e := fetchEvent(t, map[string]response{"/api/status": {200, fixture(t, "status.healthy.8.7.1.json")}, "/api/stats": {200, stats}})

	points := decode(t, e)
	assert.Len(t, points, 17)
	for _, p := range points {
		if p.metric == "system.cpu.load" || p.metric == served.Name {
			assert.Zero(t, p.value, p.metric)
		}
	}
}
