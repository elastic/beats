// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package kibana_testing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

// native returns what a Kibana that sends a delta counter of executions with two
// attributes, and a gauge with none, has told.
func native() *Native {
	md := pmetric.NewMetrics()
	metrics := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()

	sum := metrics.AppendEmpty()
	sum.SetName("kibana.task.execution.count")
	sum.SetUnit("{execution}")
	sum.SetEmptySum().SetIsMonotonic(true)
	sum.Sum().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	for _, key := range []string{"kibana.task.type", "kibana.task.status"} {
		sum.Sum().DataPoints().AppendEmpty().Attributes().PutStr(key, "x")
	}

	gauge := metrics.AppendEmpty()
	gauge.SetName("process.uptime")
	gauge.SetUnit("s")
	gauge.SetEmptyGauge().DataPoints().AppendEmpty()

	n := &Native{file: "kibana-test.otlp.json", metrics: make(map[string]nativeMetric)}
	n.add(md)
	return n
}

func TestProblems(t *testing.T) {
	execution := metricset.PointSpec{
		Name: "kibana.task.execution.count", Unit: "{execution}", Kind: metricset.DeltaSum,
		AttrKeys: []string{"kibana.task.type"},
	}
	uptime := metricset.PointSpec{Name: "process.uptime", Unit: "s", Kind: metricset.Gauge, Double: true}

	tests := map[string]struct {
		spec   metricset.PointSpec
		change func(*metricset.PointSpec)
		want   string // what the one problem says, or empty when the spec matches
	}{
		"a subset of the attribute keys":  {spec: execution},
		"no attribute key":                {spec: uptime},
		"a gauge has no temporality":      {spec: uptime},
		"missing in the fixture":          {spec: uptime, change: func(s *metricset.PointSpec) { s.Name = "process.up" }, want: "process.up is not in kibana-test.otlp.json"},
		"another unit":                    {spec: uptime, change: func(s *metricset.PointSpec) { s.Unit = "ms" }, want: `the module sends unit "ms", gauge, Kibana sends unit "s", gauge`},
		"another type":                    {spec: uptime, change: func(s *metricset.PointSpec) { s.Kind = metricset.CumulativeSum }, want: `unit "s", sum, cumulative`},
		"another temporality":             {spec: execution, change: func(s *metricset.PointSpec) { s.Kind = metricset.CumulativeSum }, want: "the module sends unit \"{execution}\", sum, cumulative, Kibana sends unit \"{execution}\", sum, delta"},
		"a sum that goes down":            {spec: execution, change: func(s *metricset.PointSpec) { s.Kind = metricset.UpDownSum }, want: "sum, cumulative, not monotonic, Kibana sends"},
		"an attribute key Kibana has not": {spec: execution, change: func(s *metricset.PointSpec) { s.AttrKeys = []string{"kibana.task.type", "error.type"} }, want: "Kibana sets no attribute error.type, only kibana.task.status, kibana.task.type"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if tt.change != nil {
				tt.change(&tt.spec)
			}
			problems := native().Problems(&tt.spec)
			if tt.want == "" {
				assert.Empty(t, problems)
				return
			}
			if assert.Len(t, problems, 1) {
				assert.Contains(t, problems[0], tt.want)
			}
		})
	}
}
