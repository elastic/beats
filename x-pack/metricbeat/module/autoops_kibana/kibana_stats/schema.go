// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_stats

import (
	s "github.com/elastic/beats/v7/libbeat/common/schema"
	c "github.com/elastic/beats/v7/libbeat/common/schema/mapstriface"
	"github.com/elastic/beats/v7/pkg/version"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

func spec(name, unit string, kind metricset.Kind, double bool, attrKeys ...string) *metricset.PointSpec {
	return &metricset.PointSpec{Name: name, Unit: unit, Kind: kind, Double: double, AttrKeys: attrKeys}
}

// The metrics of the metricset. The names without `autoops.` are the ones the
// Kibana instruments of the same name use.
var (
	severity      = spec("kibana.status.severity", "1", metricset.Gauge, false, "kibana.status.service")
	connections   = spec("http.server.connections.usage", "1", metricset.UpDownSum, false)
	utilization   = spec("nodejs.eventloop.utilization", "1", metricset.Gauge, true)
	delayMean     = spec("nodejs.eventloop.delay.mean", "ms", metricset.Gauge, true)
	delayMax      = spec("nodejs.eventloop.delay.max", "ms", metricset.Gauge, true)
	heapUsed      = spec("process.memory.heap.used", "By", metricset.UpDownSum, false)
	heapAllocated = spec("process.memory.heap.allocated", "By", metricset.UpDownSum, false)
	heapLimit     = spec("process.memory.heap.limit", "By", metricset.UpDownSum, false)
	uptime        = spec("process.uptime", "s", metricset.Gauge, true)
	cpuLoad       = spec("system.cpu.load", "1", metricset.Gauge, true, "system.cpu.load.window")
	queued        = spec("elasticsearch.client.requests.queued", "1", metricset.UpDownSum, false)
	served        = spec("autoops.kibana.http.server.request.served", "1", metricset.Gauge, false)
	aborted       = spec("autoops.kibana.http.server.request.aborted", "1", metricset.Gauge, false)
	durationMean  = spec("autoops.kibana.http.server.request.duration.mean", "s", metricset.Gauge, true)
	durationMax   = spec("autoops.kibana.http.server.request.duration.max", "s", metricset.Gauge, true)
)

var (
	v8_7 = version.MustNew("8.7.0") // first with the queue of the Elasticsearch client
	v8_8 = version.MustNew("8.8.0") // first with the event loop utilization
)

// rows are the points of the metricset in the order they are emitted. A key
// that is not Required is zero when Kibana does not send it.
var rows = []metricset.Row{
	{Spec: severity, Attrs: []string{"overall"}, Conv: severityOf("status.overall")},
	{Spec: severity, Attrs: []string{"elasticsearch"}, Conv: severityOf("status.elasticsearch")},
	{Spec: connections, Conv: c.Float("concurrent_connections")},
	{Spec: utilization, Conv: c.Float("process.event_loop_utilization.utilization", s.Required)},
	{Spec: delayMean, Conv: c.Float("process.event_loop_delay_histogram.mean", s.Required)},
	{Spec: delayMax, Conv: c.Float("process.event_loop_delay_histogram.max")},
	{Spec: heapUsed, Conv: c.Float("process.memory.heap.used_bytes", s.Required)},
	{Spec: heapAllocated, Conv: c.Float("process.memory.heap.total_bytes")},
	{Spec: heapLimit, Conv: c.Float("process.memory.heap.size_limit", s.Required)},
	{Spec: uptime, Conv: seconds("process.uptime_ms")},
	{Spec: cpuLoad, Attrs: []string{"1m"}, Conv: c.Float("os.load.1m")},
	{Spec: cpuLoad, Attrs: []string{"5m"}, Conv: c.Float("os.load.5m")},
	{Spec: cpuLoad, Attrs: []string{"15m"}, Conv: c.Float("os.load.15m")},
	{Spec: queued, Conv: c.Float("elasticsearch_client.total_queued_requests")},
	{Spec: served, Conv: c.Float("requests.total")},
	{Spec: aborted, Conv: c.Float("requests.disconnects")},
	{Spec: durationMean, Conv: seconds("response_times.avg_ms")},
	{Spec: durationMax, Conv: seconds("response_times.max_ms")},
}

// since is the first version that reports a metric. The version of the others
// is not checked.
var since = map[*metricset.PointSpec]*version.V{queued: v8_7, utilization: v8_8}

// active returns the rows that Kibana of the version reports.
func active(v *version.V) []metricset.Row {
	out := make([]metricset.Row, 0, len(rows))
	for _, r := range rows {
		if first, ok := since[r.Spec]; !ok || !v.LessThanMajorMinor(first) {
			out = append(out, r)
		}
	}
	return out
}

// seconds converts the milliseconds at key to seconds.
func seconds(key string) s.Conv {
	conv := c.Float(key)
	toFloat := conv.Func
	conv.Func = func(key string, data map[string]any) (any, error) {
		ms, err := toFloat(key, data)
		value, _ := ms.(float64)
		return value / 1000, err
	}
	return conv
}

// severities are the values of Kibana's ServiceStatusLevels, which its instrument
// kibana.status.severity reports.
// Mirrored: elastic/kibana@f034acec558a src/core/packages/status/common/src/service_status.ts:62-103
// (valueOf of each level), as read by
// src/core/packages/status/server-internal/src/register_status_otel_metrics.ts:69-80.
var severities = map[string]float64{"available": 0, "degraded": 1, "unavailable": 2, "critical": 3}

// severityOf converts the level name at key to its severity. A level that is
// missing (the identity request gives it as an empty name) is a missing key, and
// one that is unknown is a value that cannot be read, so that neither reads as
// available.
func severityOf(key string) s.Conv {
	conv := c.Str(key, s.Required)
	toStr := conv.Func
	conv.Func = func(key string, data map[string]any) (any, error) {
		level, err := toStr(key, data)
		if err != nil {
			return nil, err
		}
		name, _ := level.(string)
		if name == "" {
			return nil, s.NewKeyNotFoundError(key)
		}
		value, ok := severities[name]
		if !ok {
			return nil, s.NewWrongFormatError(key, "unknown status level "+name)
		}
		return value, nil
	}
	return conv
}
