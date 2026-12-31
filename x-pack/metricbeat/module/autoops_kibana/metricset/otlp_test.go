// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/utils"
)

var (
	testTime   = time.Date(2026, 12, 9, 10, 0, 30, 0, time.UTC)
	testStart  = testTime.Add(-bucketInterval)
	tsNanos    = pcommon.NewTimestampFromTime(testTime)
	startNanos = pcommon.NewTimestampFromTime(testStart)
)

// histogramValue is what a delta histogram point decodes to.
type histogramValue struct {
	Count  uint64
	Counts []uint64
	Bounds []float64
}

type decodedPoint struct {
	Start, Time pcommon.Timestamp
	Attrs       map[string]any
	Value       any // int64, float64 or histogramValue
}

type decodedMetric struct {
	Name, Unit  string
	Type        pmetric.MetricType
	Temporality pmetric.AggregationTemporality
	Monotonic   bool
	Points      []decodedPoint
}

// roundTrip unmarshals what Build marshalled, as the Indexer does, and returns
// the one scope it holds.
func roundTrip(t *testing.T, payload []byte) (pmetric.ResourceMetrics, pmetric.ScopeMetrics) {
	t.Helper()
	req := pmetricotlp.NewExportRequest()
	require.NoError(t, req.UnmarshalProto(payload))
	require.Equal(t, 1, req.Metrics().ResourceMetrics().Len())
	rm := req.Metrics().ResourceMetrics().At(0)
	require.Equal(t, 1, rm.ScopeMetrics().Len())
	return rm, rm.ScopeMetrics().At(0)
}

func decodeMetrics(sm pmetric.ScopeMetrics) []decodedMetric {
	var out []decodedMetric
	for i := range sm.Metrics().Len() {
		m := sm.Metrics().At(i)
		d := decodedMetric{Name: m.Name(), Unit: m.Unit(), Type: m.Type()}
		switch m.Type() {
		case pmetric.MetricTypeGauge:
			d.Points = decodeNumbers(m.Gauge().DataPoints())
		case pmetric.MetricTypeSum:
			d.Temporality, d.Monotonic = m.Sum().AggregationTemporality(), m.Sum().IsMonotonic()
			d.Points = decodeNumbers(m.Sum().DataPoints())
		case pmetric.MetricTypeHistogram:
			d.Temporality = m.Histogram().AggregationTemporality()
			dps := m.Histogram().DataPoints()
			for j := range dps.Len() {
				dp := dps.At(j)
				d.Points = append(d.Points, decodedPoint{
					Start: dp.StartTimestamp(), Time: dp.Timestamp(), Attrs: dp.Attributes().AsRaw(),
					Value: histogramValue{dp.Count(), dp.BucketCounts().AsRaw(), dp.ExplicitBounds().AsRaw()},
				})
			}
		}
		out = append(out, d)
	}
	return out
}

func decodeNumbers(dps pmetric.NumberDataPointSlice) []decodedPoint {
	var out []decodedPoint
	for i := range dps.Len() {
		dp := dps.At(i)
		d := decodedPoint{Start: dp.StartTimestamp(), Time: dp.Timestamp(), Attrs: dp.Attributes().AsRaw()}
		if dp.ValueType() == pmetric.NumberDataPointValueTypeInt {
			d.Value = dp.IntValue()
		} else {
			d.Value = dp.DoubleValue()
		}
		out = append(out, d)
	}
	return out
}

func TestBuildKinds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spec  PointSpec
		point Point
		want  decodedMetric
	}{
		{
			name:  "gauge",
			spec:  PointSpec{Name: "g", Unit: "1", Kind: Gauge, AttrKeys: []string{"k"}},
			point: Point{Attrs: []string{"v"}, Value: 7},
			want: decodedMetric{Name: "g", Unit: "1", Type: pmetric.MetricTypeGauge, Points: []decodedPoint{
				{Time: tsNanos, Attrs: map[string]any{"k": "v"}, Value: int64(7)},
			}},
		},
		{
			name:  "gauge with an attribute that is not set",
			spec:  PointSpec{Name: "g", Unit: "1", Kind: Gauge, AttrKeys: []string{"a", "b"}},
			point: Point{Attrs: []string{"x", ""}, Value: 1},
			want: decodedMetric{Name: "g", Unit: "1", Type: pmetric.MetricTypeGauge, Points: []decodedPoint{
				{Time: tsNanos, Attrs: map[string]any{"a": "x"}, Value: int64(1)},
			}},
		},
		{
			name:  "gauge of doubles",
			spec:  PointSpec{Name: "g", Unit: "s", Kind: Gauge, Double: true},
			point: Point{Value: 0.25},
			want: decodedMetric{Name: "g", Unit: "s", Type: pmetric.MetricTypeGauge, Points: []decodedPoint{
				{Time: tsNanos, Attrs: map[string]any{}, Value: 0.25},
			}},
		},
		{
			name:  "delta sum",
			spec:  PointSpec{Name: "d", Unit: "{execution}", Kind: DeltaSum, AttrKeys: []string{"a", "b"}},
			point: Point{Attrs: []string{"x", "y"}, Value: 12},
			want: decodedMetric{
				Name: "d", Unit: "{execution}", Type: pmetric.MetricTypeSum,
				Temporality: pmetric.AggregationTemporalityDelta, Monotonic: true,
				Points: []decodedPoint{{Start: startNanos, Time: tsNanos, Attrs: map[string]any{"a": "x", "b": "y"}, Value: int64(12)}},
			},
		},
		{
			name:  "cumulative sum",
			spec:  PointSpec{Name: "c", Unit: "{run}", Kind: CumulativeSum},
			point: Point{Value: 5},
			want: decodedMetric{
				Name: "c", Unit: "{run}", Type: pmetric.MetricTypeSum,
				Temporality: pmetric.AggregationTemporalityCumulative, Monotonic: true,
				Points: []decodedPoint{{Start: startNanos, Time: tsNanos, Attrs: map[string]any{}, Value: int64(5)}},
			},
		},
		{
			name:  "up-down sum",
			spec:  PointSpec{Name: "u", Unit: "By", Kind: UpDownSum},
			point: Point{Value: 1 << 30},
			want: decodedMetric{
				Name: "u", Unit: "By", Type: pmetric.MetricTypeSum,
				Temporality: pmetric.AggregationTemporalityCumulative, Monotonic: false,
				Points: []decodedPoint{{Start: startNanos, Time: tsNanos, Attrs: map[string]any{}, Value: int64(1 << 30)}},
			},
		},
		{
			name:  "delta histogram",
			spec:  PointSpec{Name: "h", Unit: "s", Kind: DeltaHistogram, AttrKeys: []string{"k"}},
			point: Point{Attrs: []string{"v"}, Counts: []uint64{1, 2, 3}, Bounds: []float64{0.1, 1}},
			want: decodedMetric{
				Name: "h", Unit: "s", Type: pmetric.MetricTypeHistogram, Temporality: pmetric.AggregationTemporalityDelta,
				Points: []decodedPoint{{
					Start: startNanos, Time: tsNanos, Attrs: map[string]any{"k": "v"},
					Value: histogramValue{Count: 6, Counts: []uint64{1, 2, 3}, Bounds: []float64{0.1, 1}},
				}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.point.Spec = &tc.spec
			payload, err := Build(Resource{InstanceID: "id"}, "scope", testTime, testStart, []Point{tc.point})
			require.NoError(t, err)

			_, sm := roundTrip(t, payload)
			assert.Equal(t, []decodedMetric{tc.want}, decodeMetrics(sm))
		})
	}
}

func TestBuildKeepsSpecOrderAndGroupsPointsOfASpec(t *testing.T) {
	a := PointSpec{Name: "a", Unit: "1", Kind: Gauge, AttrKeys: []string{"k"}}
	b := PointSpec{Name: "b", Unit: "s", Kind: CumulativeSum, Double: true}
	c := PointSpec{Name: "c", Unit: "1", Kind: Gauge}

	payload, err := Build(Resource{InstanceID: "id"}, "scope", testTime, testStart, []Point{
		{Spec: &b, Value: 3},
		{Spec: &a, Attrs: []string{"x"}, Value: 1},
		{Spec: &a, Attrs: []string{"y"}, Value: 2},
		{Spec: &c, Value: 4},
	})
	require.NoError(t, err)

	_, sm := roundTrip(t, payload)
	got := decodeMetrics(sm)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"b", "a", "c"}, []string{got[0].Name, got[1].Name, got[2].Name})
	require.Len(t, got[1].Points, 2)
	assert.Equal(t, map[string]any{"k": "x"}, got[1].Points[0].Attrs)
	assert.Equal(t, map[string]any{"k": "y"}, got[1].Points[1].Attrs)
}

func TestBuildResourceAndScope(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resource Resource
		want     map[string]any
	}{
		{
			name:     "known identity",
			resource: Resource{InstanceID: "uuid", Version: "9.6.0", Name: "kb-1", NodeRoles: "background_tasks,ui"},
			want: map[string]any{
				"service.name": "kibana", "service.instance.id": "uuid", "service.version": "9.6.0",
				"kibana.name": "kb-1", "service.node.roles": "background_tasks,ui",
			},
		},
		{
			name:     "identity never known",
			resource: Resource{InstanceID: "kibana.example:5601", NodeRoles: "ui"},
			want: map[string]any{
				"service.name": "kibana", "service.instance.id": "kibana.example:5601", "service.node.roles": "ui",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := Build(tc.resource, "kibana_stats", testTime, testStart, nil)
			require.NoError(t, err)

			rm, sm := roundTrip(t, payload)
			assert.Equal(t, tc.want, rm.Resource().Attributes().AsRaw())
			assert.Equal(t, "kibana_stats", sm.Scope().Name())
			assert.Zero(t, sm.Metrics().Len())
		})
	}
}

func TestNewEvent(t *testing.T) {
	// The bytes encode to "+//+" in the standard alphabet and "-__-" in the URL one.
	payload := []byte{0xfb, 0xff, 0xfe}
	e := NewEvent(testTime, payload)

	assert.Equal(t, testTime, e.Timestamp)
	assert.NoError(t, e.Error)
	assert.Equal(t, mapstr.M{"event": mapstr.M{"kind": "metric"}}, e.RootFields)
	assert.Equal(t, mapstr.M{"otlp": "+//+"}, e.ModuleFields)
	decoded, err := base64.StdEncoding.DecodeString(e.ModuleFields["otlp"].(string))
	require.NoError(t, err)
	assert.Equal(t, payload, decoded)

	// What reaches the output: the framework adds its own fields, and the module
	// adds nothing else, in particular no organization or error, and without a
	// resource ID no orchestrator.
	beatEvent := e.BeatEvent("autoops_kibana", "kibana_stats", mb.AddMetricSetInfo)
	assert.Equal(t, testTime, beatEvent.Timestamp)
	assert.Equal(t, mapstr.M{
		"event": mapstr.M{
			"kind": "metric", "dataset": "autoops_kibana.kibana_stats", "module": "autoops_kibana",
		},
		"metricset":      mapstr.M{"name": "kibana_stats"},
		"service":        mapstr.M{"type": "autoops_kibana"},
		"autoops_kibana": mapstr.M{"otlp": "+//+"},
	}, beatEvent.Fields)
}

func TestNewEventResourceID(t *testing.T) {
	event := mapstr.M{"kind": "metric"}
	for _, tc := range []struct {
		name string
		env  string
		want mapstr.M
	}{
		{"set by the environment", "resource-id", mapstr.M{"event": event, "orchestrator": mapstr.M{"resource": mapstr.M{"id": "resource-id"}}}},
		{"none", "", mapstr.M{"event": event}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AUTOOPS_DEPLOYMENT_ID", "")
			t.Setenv("AUTOOPS_PROJECT_ID", "")
			t.Setenv("AUTOOPS_RESOURCE_ID", tc.env)
			utils.ClearResourceID()
			t.Cleanup(utils.ClearResourceID)
			// autoops_es of the same process reads it when it creates its metricsets.
			utils.GetAndSetResourceID()

			e := NewEvent(testTime, nil)

			assert.Equal(t, tc.want, e.RootFields)
		})
	}
}
