// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_cluster_rules_actions

import (
	"context"
	"maps"

	s "github.com/elastic/beats/v7/libbeat/common/schema"
	"github.com/elastic/beats/v7/pkg/version"

	// The module factory, which the metricset needs.
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const (
	rulesPath   = "/api/monitoring_collection/cluster_rules"
	actionsPath = "/api/monitoring_collection/cluster_actions"
)

func init() {
	metricset.Register(metricset.Spec{Name: "kibana_cluster_rules_actions", Floor: version.MustNew("8.3.0"), Fetch: fetch})
}

// fetch requests the rules and then the actions. It reports both or, when either
// request or either answer fails, neither.
func fetch(ctx context.Context, m *metricset.MetricSet, _ metricset.InstanceInfo) ([]metricset.Point, metricset.Disposition, metricset.Reason) {
	// Each answer holds its metric under the type in its path, so one map serves the schema.
	data := make(map[string]any)
	for _, path := range []string{rulesPath, actionsPath} {
		answer, d, r := m.GetJSON(ctx, path, "")
		if r != "" {
			return nil, d, r
		}
		maps.Copy(data, answer)
	}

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
		value, _ := values[row.conv.Key].(float64)
		pts[i] = metricset.Point{Spec: row.spec, Attrs: row.attrs, Value: value}
	}
	return pts, "", ""
}
