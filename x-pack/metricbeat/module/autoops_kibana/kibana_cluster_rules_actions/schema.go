// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_cluster_rules_actions

import (
	s "github.com/elastic/beats/v7/libbeat/common/schema"
	c "github.com/elastic/beats/v7/libbeat/common/schema/mapstriface"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

func spec(name, unit string, double bool) *metricset.PointSpec {
	return &metricset.PointSpec{Name: name, Unit: unit, Kind: metricset.Gauge, Double: double, AttrKeys: []string{"kibana.task.type_group"}}
}

// The metrics of the metricset. They are named after the overdue instruments of
// Kibana's Task Manager, which have no attribute for the type of the tasks.
var (
	overdueCount = spec("autoops.kibana.task.overdue.count", "{task}", false)
	delayP50     = spec("autoops.kibana.task.overdue.delay.p50", "s", true)
	delayP99     = spec("autoops.kibana.task.overdue.delay.p99", "s", true)
)

// row is one point: its metric, the values of the attributes of the metric, and
// the conversion of the value. The key of the conversion is the key of the value
// in the result of the schema.
type row struct {
	spec  *metricset.PointSpec
	attrs []string
	conv  s.Conv
}

// rows are the points of the metricset in the order they are emitted. Every key
// is core: Kibana sends all of them.
var rows = []row{
	{overdueCount, []string{"alerting"}, c.Float("cluster_rules.overdue.count", s.Required)},
	{overdueCount, []string{"actions"}, c.Float("cluster_actions.overdue.count", s.Required)},
	{delayP50, []string{"alerting"}, seconds("cluster_rules.overdue.delay.p50")},
	{delayP50, []string{"actions"}, seconds("cluster_actions.overdue.delay.p50")},
	{delayP99, []string{"alerting"}, seconds("cluster_rules.overdue.delay.p99")},
	{delayP99, []string{"actions"}, seconds("cluster_actions.overdue.delay.p99")},
}

// seconds converts the milliseconds at key to seconds.
func seconds(key string) s.Conv {
	conv := c.Float(key, s.Required)
	toFloat := conv.Func
	conv.Func = func(key string, data map[string]any) (any, error) {
		ms, err := toFloat(key, data)
		if err != nil {
			return nil, err
		}
		value, _ := ms.(float64)
		return value / 1000, nil
	}
	return conv
}
