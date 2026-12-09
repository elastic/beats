// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_task_manager_btu

import (
	"context"

	s "github.com/elastic/beats/v7/libbeat/common/schema"
	"github.com/elastic/beats/v7/pkg/version"

	// The module factory, which the metricset needs.
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const utilizationPath = "/api/task_manager/_background_task_utilization"

func init() {
	metricset.Register(metricset.Spec{
		Name:        "kibana_task_manager_btu",
		Floor:       version.MustNew("8.9.0"),
		TaskManager: true,
		Fetch:       fetch,
	})
}

func fetch(ctx context.Context, m *metricset.MetricSet, _ metricset.InstanceInfo) ([]metricset.Point, metricset.Disposition, metricset.Reason) {
	data, d, r := m.GetJSON(ctx, utilizationPath, "")
	if r != "" {
		return nil, d, r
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
		pts[i] = metricset.Point{Spec: row.spec, Value: value}
	}
	return pts, "", ""
}
