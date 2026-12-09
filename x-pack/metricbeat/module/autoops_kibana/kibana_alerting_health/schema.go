// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_alerting_health

import (
	s "github.com/elastic/beats/v7/libbeat/common/schema"
	c "github.com/elastic/beats/v7/libbeat/common/schema/mapstriface"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

func spec(name, unit string, kind metricset.Kind, attrKeys ...string) *metricset.PointSpec {
	return &metricset.PointSpec{Name: name, Unit: unit, Kind: kind, AttrKeys: attrKeys}
}

// The metrics of the metricset. Kibana has no instrument for any of them.
var (
	sufficientlySecure = spec("autoops.kibana.alerting.sufficiently_secure", "1", metricset.Gauge)
	permanentKey       = spec("autoops.kibana.alerting.encryption_key.permanent", "1", metricset.Gauge)
	healthSeverity     = spec("autoops.kibana.alerting.health.severity", "1", metricset.Gauge, "kibana.alerting.health.component")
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
	{sufficientlySecure, nil, flag("is_sufficiently_secure")},
	{permanentKey, nil, flag("has_permanent_encryption_key")},
	{healthSeverity, []string{"decryption"}, severityOf("alerting_framework_health.decryption_health.status")},
	{healthSeverity, []string{"execution"}, severityOf("alerting_framework_health.execution_health.status")},
	{healthSeverity, []string{"read"}, severityOf("alerting_framework_health.read_health.status")},
}

// flag converts the boolean at key to 1 or 0.
func flag(key string) s.Conv {
	conv := c.Bool(key, s.Required)
	toBool := conv.Func
	conv.Func = func(key string, data map[string]any) (any, error) {
		on, err := toBool(key, data)
		if err != nil {
			return nil, err
		}
		if set, _ := on.(bool); set {
			return 1.0, nil
		}
		return 0.0, nil
	}
	return conv
}

// severities are the values of Kibana's HealthStatus.
var severities = map[string]float64{"ok": 0, "warn": 1, "error": 2}

// severityOf converts the status name at key to its severity. A status that is
// missing or unknown is an error, so that it does not read as ok.
func severityOf(key string) s.Conv {
	conv := c.Str(key, s.Required)
	toStr := conv.Func
	conv.Func = func(key string, data map[string]any) (any, error) {
		status, err := toStr(key, data)
		if err != nil {
			return nil, err
		}
		name, _ := status.(string)
		value, ok := severities[name]
		if !ok {
			return nil, s.NewWrongFormatError(key, "unknown alerting health status "+name)
		}
		return value, nil
	}
	return conv
}
