// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"encoding/base64"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/utils"
)

const serviceName = "kibana"

// Kind is the OTLP data model of a metric.
type Kind uint8

const (
	// Gauge is a value sampled at the time of the point.
	Gauge Kind = iota
	// DeltaSum is a monotonic sum of what happened between start and the point.
	DeltaSum
	// CumulativeSum is a monotonic sum of what happened since start.
	CumulativeSum
	// UpDownSum is the current value of something that rises and falls.
	UpDownSum
	// DeltaHistogram is a histogram of what was observed between start and the point.
	DeltaHistogram
)

// PointSpec describes one metric. A metricset declares its specs as a table, in
// the order its points are emitted.
type PointSpec struct {
	Name     string
	Unit     string
	Kind     Kind
	Double   bool // the value is a double, otherwise an integer
	AttrKeys []string
}

// Point is one data point of the metric Spec describes. The points of one spec
// are consecutive in the slice given to Build and make one metric.
type Point struct {
	Spec *PointSpec
	// Attrs are the values of Spec.AttrKeys, in the same order. An attribute with
	// an empty value is not emitted, for a metric whose attribute is not set on
	// every point.
	Attrs []string
	// Value is the value of every kind but DeltaHistogram. An integer metric truncates it.
	Value float64
	// Counts and Bounds are the buckets of a DeltaHistogram: one count for each
	// bucket, which is one more than there are bounds.
	Counts []uint64
	Bounds []float64
}

// Resource identifies the Kibana process a payload describes. An empty field is not emitted.
type Resource struct {
	InstanceID string // service.instance.id
	Version    string // service.version
	Name       string // kibana.name
	NodeRoles  string // service.node.roles
}

// Build marshals the points, in the order given, as an OTLP metrics export
// request. ts is the timestamp of every point, and start the start of every
// point that is not a gauge. scope is the name of the metricset.
func Build(r Resource, scope string, ts, start time.Time, pts []Point) ([]byte, error) {
	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	attrs := rm.Resource().Attributes()
	attrs.PutStr("service.name", serviceName)
	for _, a := range [...]struct{ key, value string }{
		{"service.instance.id", r.InstanceID},
		{"service.version", r.Version},
		{"kibana.name", r.Name},
		{"service.node.roles", r.NodeRoles},
	} {
		if a.value != "" {
			attrs.PutStr(a.key, a.value)
		}
	}
	sm := rm.ScopeMetrics().AppendEmpty()
	sm.Scope().SetName(scope)

	var (
		end, begin = pcommon.NewTimestampFromTime(ts), pcommon.NewTimestampFromTime(start)
		metric     pmetric.Metric
		spec       *PointSpec
	)
	for i := range pts {
		p := &pts[i]
		if p.Spec != spec {
			spec = p.Spec
			metric = newMetric(sm.Metrics(), spec)
		}
		dpAttrs := appendPoint(metric, p, begin, end)
		dpAttrs.EnsureCapacity(len(spec.AttrKeys))
		for j, key := range spec.AttrKeys {
			if p.Attrs[j] != "" {
				dpAttrs.PutStr(key, p.Attrs[j])
			}
		}
	}
	return pmetricotlp.NewExportRequestFromMetrics(md).MarshalProto()
}

func newMetric(ms pmetric.MetricSlice, s *PointSpec) pmetric.Metric {
	m := ms.AppendEmpty()
	m.SetName(s.Name)
	m.SetUnit(s.Unit)
	switch s.Kind {
	case Gauge:
		m.SetEmptyGauge()
	case DeltaSum, CumulativeSum, UpDownSum:
		sum := m.SetEmptySum()
		sum.SetIsMonotonic(s.Kind != UpDownSum)
		sum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
		if s.Kind == DeltaSum {
			sum.SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
		}
	case DeltaHistogram:
		m.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	}
	return m
}

// appendPoint adds a data point of p to the metric and returns its attributes.
func appendPoint(m pmetric.Metric, p *Point, begin, end pcommon.Timestamp) pcommon.Map {
	if p.Spec.Kind == DeltaHistogram {
		dp := m.Histogram().DataPoints().AppendEmpty()
		dp.SetStartTimestamp(begin)
		dp.SetTimestamp(end)
		var count uint64
		for _, c := range p.Counts {
			count += c
		}
		dp.SetCount(count)
		dp.BucketCounts().FromRaw(p.Counts)
		dp.ExplicitBounds().FromRaw(p.Bounds)
		return dp.Attributes()
	}

	var dp pmetric.NumberDataPoint
	if p.Spec.Kind == Gauge {
		dp = m.Gauge().DataPoints().AppendEmpty()
	} else {
		dp = m.Sum().DataPoints().AppendEmpty()
		dp.SetStartTimestamp(begin)
	}
	dp.SetTimestamp(end)
	if p.Spec.Double {
		dp.SetDoubleValue(p.Value)
	} else {
		dp.SetIntValue(int64(p.Value))
	}
	return dp.Attributes()
}

// NewEvent wraps a payload of Build in the event the module reports. The
// payload is base64 encoded with the standard alphabet, which is how the
// Indexer decodes it. The event carries the resource ID that autoops_es of the
// same process has. When that has none, the field is left out, so that one that
// the entry of the module sets applies.
func NewEvent(ts time.Time, payload []byte) mb.Event {
	root := mapstr.M{"event": mapstr.M{"kind": "metric"}}
	if id := utils.GetResourceID(); id != "" {
		root["orchestrator"] = mapstr.M{"resource": mapstr.M{"id": id}}
	}
	return mb.Event{
		Timestamp:    ts,
		RootFields:   root,
		ModuleFields: mapstr.M{"otlp": base64.StdEncoding.EncodeToString(payload)},
	}
}
