// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_task_manager_metrics

import (
	"context"

	"github.com/elastic/beats/v7/pkg/version"

	// The module factory, which the metricset needs.
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const metricsPath = "/api/task_manager/metrics"

func init() {
	metricset.Register(metricset.Spec{
		Name:        "kibana_task_manager_metrics",
		Floor:       version.MustNew("8.10.0"),
		TaskManager: true,
		Window:      true,
		Fetch:       fetch,
	})
}

// fetch makes one poll. reset=true makes Kibana count again from zero after it
// answers, so each poll holds what happened since the one before, and the
// module adds the polls of a window up.
func fetch(ctx context.Context, m *metricset.MetricSet, _ metricset.InstanceInfo) ([]metricset.Point, metricset.Disposition, metricset.Reason) {
	data, d, r := m.GetJSON(ctx, metricsPath, "reset=true")
	if r != "" {
		return nil, d, r
	}
	return points(m, data)
}
