// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_testing

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"

	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

// ownPrefix starts the name of every metric that Kibana has no instrument for.
const ownPrefix = "autoops."

// shape is what a consumer of a metric has to know to read its points.
type shape struct {
	unit        string
	typ         pmetric.MetricType
	monotonic   bool                           // of a sum
	temporality pmetric.AggregationTemporality // of a sum or a histogram
}

func shapeOf(m pmetric.Metric) shape {
	s := shape{unit: m.Unit(), typ: m.Type()}
	switch s.typ {
	case pmetric.MetricTypeSum:
		s.monotonic, s.temporality = m.Sum().IsMonotonic(), m.Sum().AggregationTemporality()
	case pmetric.MetricTypeHistogram:
		s.temporality = m.Histogram().AggregationTemporality()
	}
	return s
}

func (s shape) String() string {
	out := fmt.Sprintf("unit %q, %s", s.unit, strings.ToLower(s.typ.String()))
	switch s.typ {
	case pmetric.MetricTypeSum:
		out += ", " + strings.ToLower(s.temporality.String())
		if !s.monotonic {
			out += ", not monotonic"
		}
	case pmetric.MetricTypeHistogram:
		out += ", " + strings.ToLower(s.temporality.String())
	}
	return out
}

// attributeKeys returns the keys of the attributes of the points of the metric, which
// are not the same for every point.
func attributeKeys(m pmetric.Metric) map[string]struct{} {
	keys := make(map[string]struct{})
	record := func(attrs pcommon.Map) {
		for key := range attrs.All() {
			keys[key] = struct{}{}
		}
	}
	switch m.Type() {
	case pmetric.MetricTypeGauge:
		for _, dp := range m.Gauge().DataPoints().All() {
			record(dp.Attributes())
		}
	case pmetric.MetricTypeSum:
		for _, dp := range m.Sum().DataPoints().All() {
			record(dp.Attributes())
		}
	case pmetric.MetricTypeHistogram:
		for _, dp := range m.Histogram().DataPoints().All() {
			record(dp.Attributes())
		}
	}
	return keys
}

// nativeMetric is what the fixture holds of one Kibana instrument.
type nativeMetric struct {
	shape shape
	keys  map[string]struct{}
}

// Native is the metrics that a Kibana sent in the fixture, by name.
type Native struct {
	file    string
	metrics map[string]nativeMetric
}

// add records the metrics of an export. The attribute keys of a metric are those of
// all its points in all exports.
func (n *Native) add(md pmetric.Metrics) {
	for _, rm := range md.ResourceMetrics().All() {
		for _, sm := range rm.ScopeMetrics().All() {
			for _, m := range sm.Metrics().All() {
				known, ok := n.metrics[m.Name()]
				if !ok {
					known = nativeMetric{shape: shapeOf(m), keys: make(map[string]struct{})}
				}
				maps.Copy(known.keys, attributeKeys(m))
				n.metrics[m.Name()] = known
			}
		}
	}
}

// LoadNative returns the metrics in the one fixture of the metrics that Kibana exports
// natively, native/kibana-<sha12>.otlp.json, where sha12 is the Kibana commit that sent
// them. The file has one OTLP JSON export on each line.
func LoadNative(t *testing.T) *Native {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(Fixtures, "native", "kibana-*.otlp.json"))
	require.NoError(t, err)
	require.Len(t, files, 1, "there is one fixture of the native metrics, pinned to one Kibana commit")

	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	native := &Native{file: filepath.Base(files[0]), metrics: make(map[string]nativeMetric)}
	var unmarshaler pmetric.JSONUnmarshaler
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		md, err := unmarshaler.UnmarshalMetrics(line)
		require.NoError(t, err, "a line of %s", native.file)
		native.add(md)
	}
	return native
}

// Problems returns how the spec differs from the native metric of its name: the unit,
// the type and the temporality, and the attribute keys that Kibana does not set. The
// module keeps a subset of the attribute keys of the native metric.
func (n *Native) Problems(spec *metricset.PointSpec) []string {
	native, ok := n.metrics[spec.Name]
	if !ok {
		return []string{fmt.Sprintf("%s is not in %s: Kibana has no such metric, or capture_native.sh does not keep it (see _meta/test/README.md)", spec.Name, n.file)}
	}

	var problems []string
	if got := moduleShape(spec); got != native.shape {
		problems = append(problems, fmt.Sprintf("%s: the module sends %s, Kibana sends %s (%s)", spec.Name, got, native.shape, n.file))
	}
	var unknown []string
	for _, key := range spec.AttrKeys {
		if _, ok := native.keys[key]; !ok {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		problems = append(problems, fmt.Sprintf("%s: Kibana sets no attribute %s, only %s (%s)",
			spec.Name, strings.Join(unknown, ", "), strings.Join(slices.Sorted(maps.Keys(native.keys)), ", "), n.file))
	}
	return problems
}

// moduleShape is the shape of the metric that the module builds for the spec.
func moduleShape(spec *metricset.PointSpec) shape {
	point := metricset.Point{Spec: spec, Attrs: make([]string, len(spec.AttrKeys)), Counts: []uint64{0}}
	payload, err := metricset.Build(metricset.Resource{}, "contract", time.Time{}, time.Time{}, []metricset.Point{point})
	if err != nil {
		panic(err)
	}
	req := pmetricotlp.NewExportRequest()
	if err := req.UnmarshalProto(payload); err != nil {
		panic(err)
	}
	return shapeOf(req.Metrics().ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0))
}

// NativeContract checks that every spec named after a Kibana instrument has the unit, type
// and temporality of that instrument, and a subset of its attribute keys. The specs whose
// name starts with autoops. have no instrument and are not checked.
func NativeContract(t *testing.T, specs ...*metricset.PointSpec) {
	t.Helper()
	native := LoadNative(t)
	for _, spec := range specs {
		if strings.HasPrefix(spec.Name, ownPrefix) {
			continue
		}
		for _, problem := range native.Problems(spec) {
			t.Error(problem)
		}
	}
}
