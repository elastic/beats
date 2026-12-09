// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kibana_task_manager_metrics

import (
	"maps"
	"slices"
	"strings"

	s "github.com/elastic/beats/v7/libbeat/common/schema"
	c "github.com/elastic/beats/v7/libbeat/common/schema/mapstriface"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

// The metrics of the metricset carry the names, types and attribute keys of the
// instruments Kibana's Task Manager has itself (elastic/kibana#301369).
var (
	claimCount = &metricset.PointSpec{
		Name: "kibana.task_manager.claim.count", Unit: "{claim}", Kind: metricset.DeltaSum,
		AttrKeys: []string{"kibana.task_manager.claim.status"},
	}
	claimDuration   = &metricset.PointSpec{Name: "kibana.task_manager.claim.duration", Unit: "s", Kind: metricset.DeltaHistogram}
	overdueCount    = &metricset.PointSpec{Name: "kibana.task.overdue.count", Unit: "{task}", Kind: metricset.Gauge}
	overdueMaxDelay = &metricset.PointSpec{Name: "kibana.task.overdue.max_delay", Unit: "s", Kind: metricset.Gauge}

	// The group of a task type is set for the alerting and actions types only,
	// and error.type for a failed execution only: a point leaves an attribute
	// that does not apply to it empty, which Build does not emit.
	execution = &metricset.PointSpec{
		Name: "kibana.task.execution.count", Unit: "{execution}", Kind: metricset.DeltaSum,
		AttrKeys: []string{"kibana.task.type", "kibana.task.type_group", "kibana.task.status", "error.type"},
	}
	executionTimeout = &metricset.PointSpec{
		Name: "kibana.task.execution.timeout.count", Unit: "{execution}", Kind: metricset.DeltaSum,
		AttrKeys: []string{"kibana.task.type", "kibana.task.type_group"},
	}
	executionRescheduled = &metricset.PointSpec{
		Name: "kibana.task.execution.rescheduled_failure.count", Unit: "{execution}", Kind: metricset.DeltaSum,
		AttrKeys: []string{"kibana.task.type", "kibana.task.type_group"},
	}
)

// body holds what the metricset reads of the answer at the level of the process.
// The keys that are Required are core: an answer without them, such as that of
// a ui process, which runs no tasks, or of a Kibana before 8.15, which does not
// count the claim errors, is incomplete. The group task_overdue is not core,
// because Kibana sends it from 8.11 only. The counters of a task type are read one
// by one, and a missing one is zero.
var body = s.Schema{
	"claimStamp":    c.Str("metrics.task_claim.timestamp", s.Required),
	"claimSuccess":  c.Float("metrics.task_claim.value.success", s.Required),
	"claimErrors":   c.Float("metrics.task_claim.value.total_errors", s.Required),
	"claimCounts":   c.Ifc("metrics.task_claim.value.duration.counts", s.Required),
	"claimBounds":   c.Ifc("metrics.task_claim.value.duration.values", s.Required),
	"runStamp":      c.Str("metrics.task_run.timestamp", s.Required),
	"runTotal":      c.Float("metrics.task_run.value.overall.total", s.Required),
	"byType":        c.Ifc("metrics.task_run.value.by_type", s.Required),
	"overdueCounts": c.Ifc("metrics.task_overdue.value.overall.overdue_by.counts"),
	"overdueBounds": c.Ifc("metrics.task_overdue.value.overall.overdue_by.values"),
}

// points returns the points of one poll: the claim and overdue points at the
// level of the process, and the five points of each task type that ran. A group
// of the answer that has not changed since the last poll, because no task event
// has replaced the snapshot Kibana serves, adds no counts: it would count the
// same ones twice.
func points(m *metricset.MetricSet, data map[string]any) ([]metricset.Point, metricset.Disposition, metricset.Reason) {
	v, err := body.Apply(data, s.FailOnRequired)
	if err != nil {
		return nil, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey
	}
	// An answer without the per-task-type data of a caller that may not see it.
	byType, _ := v["byType"].(map[string]any)
	if total, _ := v["runTotal"].(float64); len(byType) == 0 && total > 0 {
		return nil, metricset.DispositionUnauthorized, metricset.ReasonRedactedResponse
	}

	var claimed, claimErrors float64
	bounds := []float64{}
	counts := []uint64{0}
	if stamp, _ := v["claimStamp"].(string); m.Changed("task_claim", stamp) {
		claimed, _ = v["claimSuccess"].(float64)
		claimErrors, _ = v["claimErrors"].(float64)
		bounds, counts = buckets(v["claimCounts"], v["claimBounds"])
	}
	overdue, maxDelay := overdue(v["overdueCounts"], v["overdueBounds"])
	pts := []metricset.Point{
		{Spec: claimCount, Attrs: []string{"success"}, Value: claimed},
		{Spec: claimCount, Attrs: []string{"error"}, Value: claimErrors},
		{Spec: claimDuration, Counts: counts, Bounds: bounds},
		{Spec: overdueCount, Value: overdue},
		{Spec: overdueMaxDelay, Value: maxDelay},
	}

	if stamp, _ := v["runStamp"].(string); m.Changed("task_run", stamp) {
		for _, key := range slices.Sorted(maps.Keys(byType)) {
			pts = append(pts, taskPoints(key, byType[key])...)
		}
	}
	return pts, "", ""
}

// taskPoints returns the five points of a task type, or none when it did not run.
// Kibana adds the rollups of the alerting and actions types to the types, which
// the sum of the types makes redundant, and writes a `.` of a task type as `__`.
func taskPoints(key string, counters any) []metricset.Point {
	if key == "alerting" || key == "actions" {
		return nil
	}
	count := func(name string) float64 {
		n, _ := counters.(map[string]any)[name].(float64)
		return n
	}
	success, user, framework := count("success"), count("user_errors"), count("framework_errors")
	timedOut, rescheduled := count("total")-count("not_timed_out"), count("rescheduled_failures")
	if success+user+framework+timedOut+rescheduled == 0 {
		return nil
	}

	taskType := strings.ReplaceAll(key, "__", ".")
	var group string
	if prefix, _, _ := strings.Cut(taskType, ":"); prefix == "alerting" || prefix == "actions" {
		group = prefix
	}
	return []metricset.Point{
		{Spec: execution, Attrs: []string{taskType, group, "success", ""}, Value: success},
		{Spec: execution, Attrs: []string{taskType, group, "error", "user"}, Value: user},
		{Spec: execution, Attrs: []string{taskType, group, "error", "framework"}, Value: framework},
		{Spec: executionTimeout, Attrs: []string{taskType, group}, Value: timedOut},
		{Spec: executionRescheduled, Attrs: []string{taskType, group}, Value: rescheduled},
	}
}

// buckets returns the bounds, in seconds, and the counts of the histogram of the
// claim durations. Kibana sends the upper bound, in milliseconds, of each bucket
// up to the last that has a count; a duration beyond its largest bucket is not
// recorded, so the overflow bucket that a histogram has one more of holds none.
func buckets(counts, bounds any) ([]float64, []uint64) {
	seconds := numbers(bounds)
	for i := range seconds {
		seconds[i] /= 1000
	}
	merged := make([]uint64, len(seconds)+1)
	for i, n := range numbers(counts) {
		merged[i] = uint64(n)
	}
	return seconds, merged
}

// overdue returns the number of tasks that are overdue, which is the sum of the
// counts of the histogram, and the bound in seconds of its highest bucket that
// has a count.
func overdue(counts, bounds any) (count, maxDelay float64) {
	delays := numbers(bounds)
	for i, n := range numbers(counts) {
		count += n
		if n > 0 {
			maxDelay = delays[i]
		}
	}
	return count, maxDelay
}

// numbers converts a JSON array of numbers, which is empty when value is not one.
func numbers(value any) []float64 {
	list, _ := value.([]any)
	out := make([]float64, len(list))
	for i, element := range list {
		out[i], _ = element.(float64)
	}
	return out
}
