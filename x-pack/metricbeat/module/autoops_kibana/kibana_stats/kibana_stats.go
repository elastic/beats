// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_stats

import (
	"context"

	s "github.com/elastic/beats/v7/libbeat/common/schema"
	"github.com/elastic/beats/v7/pkg/version"

	// The module factory, which the metricset needs.
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const (
	statsPath  = "/api/stats"
	statsQuery = "extended=true&exclude_usage=true"
)

func init() {
	metricset.Register(metricset.Spec{Name: "kibana_stats", Floor: version.MustNew("8.0.0"), Fetch: fetch})
}

func fetch(ctx context.Context, m *metricset.MetricSet, info metricset.InstanceInfo) ([]metricset.Point, metricset.Disposition, metricset.Reason) {
	data, d, r := m.GetJSON(ctx, statsPath, statsQuery)
	if r != "" {
		return nil, d, r
	}
	// The status levels come from the identity request. Adding them to the body
	// lets the one schema decide what is missing.
	data["status"] = map[string]any{"overall": info.OverallLevel, "elasticsearch": info.ElasticsearchLevel}

	rows := active(info.Version)
	sch := make(s.Schema, len(rows))
	for _, row := range rows {
		sch[row.conv.Key] = row.conv
	}
	values, err := sch.Apply(data, s.FailOnRequired)
	if err != nil {
		return nil, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey
	}

	pts := make([]metricset.Point, len(rows))
	for i, row := range rows {
		// A key that is not core and is missing is reported as zero.
		value, _ := values[row.conv.Key].(float64)
		pts[i] = metricset.Point{Spec: row.spec, Attrs: row.attrs, Value: value}
	}
	return pts, "", ""
}
