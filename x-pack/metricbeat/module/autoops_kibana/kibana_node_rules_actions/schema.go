// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_node_rules_actions

import (
	s "github.com/elastic/beats/v7/libbeat/common/schema"
	c "github.com/elastic/beats/v7/libbeat/common/schema/mapstriface"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

func spec(name string, attrKeys ...string) *metricset.PointSpec {
	return &metricset.PointSpec{Name: name, Unit: "{run}", Kind: metricset.CumulativeSum, AttrKeys: attrKeys}
}

// The metrics of the metricset. Kibana has no instrument for any of them.
var (
	ruleRuns       = spec("autoops.kibana.alerting.rule_run.count", "kibana.alerting.rule_run.status")
	ruleTimeouts   = spec("autoops.kibana.alerting.rule_run.timeout.count")
	actionRuns     = spec("autoops.kibana.actions.action_run.count", "kibana.actions.action_run.status")
	actionTimeouts = spec("autoops.kibana.actions.action_run.timeout.count")
)

// rows are the points of the metricset in the order they are emitted. Every key
// is core: Kibana sends all of them.
var rows = []metricset.Row{
	{Spec: ruleRuns, Attrs: []string{"success"}, Conv: successes("node_rules")},
	{Spec: ruleRuns, Attrs: []string{"error"}, Conv: c.Float("node_rules.failures", s.Required)},
	{Spec: ruleTimeouts, Conv: c.Float("node_rules.timeouts", s.Required)},
	{Spec: actionRuns, Attrs: []string{"success"}, Conv: successes("node_actions")},
	{Spec: actionRuns, Attrs: []string{"error"}, Conv: c.Float("node_actions.failures", s.Required)},
	{Spec: actionTimeouts, Conv: c.Float("node_actions.timeouts", s.Required)},
}

// successes converts the executions and the failures under key to the runs that
// did not fail.
func successes(key string) s.Conv {
	conv := c.Float(key+".executions", s.Required)
	toFloat := conv.Func
	conv.Func = func(executionsKey string, data map[string]any) (any, error) {
		executions, err := toFloat(executionsKey, data)
		if err != nil {
			return nil, err
		}
		failures, err := toFloat(key+".failures", data)
		if err != nil {
			return nil, err
		}
		total, _ := executions.(float64)
		failed, _ := failures.(float64)
		return total - failed, nil
	}
	return conv
}
