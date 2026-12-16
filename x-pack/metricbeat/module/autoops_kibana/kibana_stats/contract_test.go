// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package kibana_stats

import (
	"testing"

	kt "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_testing"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

// TestNativeContract checks that the metrics named after a Kibana instrument match it.
func TestNativeContract(t *testing.T) {
	specs := make([]*metricset.PointSpec, len(rows))
	for i, row := range rows {
		specs[i] = row.Spec
	}
	kt.NativeContract(t, specs...)
}
