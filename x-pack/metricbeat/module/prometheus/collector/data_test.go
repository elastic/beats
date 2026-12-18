// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package collector

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"

	p "github.com/elastic/beats/v7/metricbeat/helper/prometheus"
	"github.com/elastic/beats/v7/metricbeat/module/prometheus/collector"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

func TestTypedGeneratorSummaryWithoutSum(t *testing.T) {
	tests := []struct {
		name     string
		summary  *p.Summary
		expected []collector.PromEvent
	}{
		{
			name: "count and quantiles",
			summary: &p.Summary{
				SampleCount: proto.Float64(100),
				Quantile:    []*p.Quantile{{Quantile: new(0.5), Value: proto.Float64(2)}},
			},
			expected: []collector.PromEvent{
				{
					Data:   mapstr.M{"rpc_duration_seconds_count": mapstr.M{"counter": uint64(100)}},
					Labels: mapstr.M{},
				},
				{
					Data:   mapstr.M{"rpc_duration_seconds": mapstr.M{"value": float64(2)}},
					Labels: mapstr.M{"quantile": "0.5"},
				},
			},
		},
		{
			name: "quantiles only",
			summary: &p.Summary{
				Quantile: []*p.Quantile{{Quantile: new(0.5), Value: proto.Float64(2)}},
			},
			expected: []collector.PromEvent{
				{
					Data:   mapstr.M{"rpc_duration_seconds": mapstr.M{"value": float64(2)}},
					Labels: mapstr.M{"quantile": "0.5"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := typedGenerator{counterCache: NewCounterCache(time.Minute)}
			family := &p.MetricFamily{
				Name:   new("rpc_duration_seconds"),
				Metric: []*p.OpenMetric{{Summary: tt.summary}},
			}

			events := g.GeneratePromEvents(family)
			assert.Equal(t, tt.expected, events, "only the _sum and _count present in the exposition must be reported")
		})
	}
}
