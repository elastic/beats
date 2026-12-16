// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package kibana_task_manager_metrics

import (
	"testing"

	kt "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_testing"
)

// TestNativeContract checks that the metrics, which are all named after a Kibana instrument, match it.
func TestNativeContract(t *testing.T) {
	kt.NativeContract(t, claimCount, claimDuration, overdueCount, overdueMaxDelay, execution, executionTimeout, executionRescheduled)
}
