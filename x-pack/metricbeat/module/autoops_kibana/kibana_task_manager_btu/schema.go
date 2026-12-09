// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_task_manager_btu

import (
	"time"

	s "github.com/elastic/beats/v7/libbeat/common/schema"
	c "github.com/elastic/beats/v7/libbeat/common/schema/mapstriface"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

// The metrics of the metricset. Kibana has no instrument for either of them; the
// first takes the example name of its instrumentation guide.
var (
	workerUtilization = &metricset.PointSpec{Name: "autoops.kibana.task_manager.worker.utilization", Unit: "1", Kind: metricset.Gauge, Double: true}
	// The update time is a value and not an attribute, so that it adds no series.
	// Monitoring reads it to count a snapshot that did not change only once.
	workerUpdateTime = &metricset.PointSpec{Name: "autoops.kibana.task_manager.worker.utilization.update_time", Unit: "s", Kind: metricset.Gauge, Double: true}
)

// row is one point: its metric and the conversion of its value. The key of the
// conversion is the key of the value in the result of the schema.
type row struct {
	spec *metricset.PointSpec
	conv s.Conv
}

// rows are the points of the metricset in the order they are emitted. Every key
// is core: a Kibana that has no snapshot yet answers without them.
var rows = []row{
	{workerUtilization, percent("stats.value.load")},
	{workerUpdateTime, epochSeconds("last_update")},
}

// percent converts the percentage at key to a ratio.
func percent(key string) s.Conv {
	conv := c.Float(key, s.Required)
	toFloat := conv.Func
	conv.Func = func(key string, data map[string]any) (any, error) {
		load, err := toFloat(key, data)
		if err != nil {
			return nil, err
		}
		value, _ := load.(float64)
		return value / 100, nil
	}
	return conv
}

// epochSeconds converts the RFC 3339 time at key to seconds since the epoch,
// with the milliseconds in the fraction. A time that is not valid is an error.
func epochSeconds(key string) s.Conv {
	conv := c.Str(key, s.Required)
	toStr := conv.Func
	conv.Func = func(key string, data map[string]any) (any, error) {
		str, err := toStr(key, data)
		if err != nil {
			return nil, err
		}
		text, _ := str.(string)
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return nil, s.NewWrongFormatError(key, err.Error())
		}
		return float64(at.UnixMilli()) / 1000, nil
	}
	return conv
}
