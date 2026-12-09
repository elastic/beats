// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_alerting_health

import (
	"context"

	"github.com/elastic/beats/v7/pkg/version"

	// The module factory, which the metricset needs.
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const healthPath = "/api/alerting/_health"

func init() {
	metricset.Register(metricset.Spec{Name: "kibana_alerting_health", Floor: version.MustNew("8.0.0"), Fetch: fetch})
}

func fetch(ctx context.Context, m *metricset.MetricSet, _ metricset.InstanceInfo) ([]metricset.Point, metricset.Disposition, metricset.Reason) {
	data, d, r := m.GetJSON(ctx, healthPath, "")
	if r != "" {
		return nil, d, r
	}

	return metricset.Points(data, rows)
}
