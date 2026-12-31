// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package kibana_task_manager_metrics

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/elastic/beats/v7/metricbeat/mb"
	mbtest "github.com/elastic/beats/v7/metricbeat/mb/testing"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/auto_ops_testing"
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_alerting_health"
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_cluster_rules_actions"
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_node_rules_actions"
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_stats"
	_ "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_task_manager_btu"
	kt "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_testing"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const name = "kibana_task_manager_metrics"

var (
	next   = kt.Boundary.Add(kt.Interval) // the boundary at which the first window is reported
	status = "autoops.kibana.collection.status"
)

func ok(body []byte) kt.Response { return kt.Response{Status: 200, Body: body} }

// serve returns the routes of a Kibana of the version, which answers the requests for its metrics in turn.
func serve(version string, answers ...kt.Response) map[string]kt.Response {
	return map[string]kt.Response{
		"/api/status": kt.Identity(version),
		metricsPath:   {Query: "reset=true", Sequence: answers},
	}
}

// polls makes the metricset poll at the three ticks of the boundary, ten seconds apart.
func polls(t *testing.T, ms *metricset.MetricSet, boundary time.Time) []mb.Event {
	t.Helper()
	var events []mb.Event
	for _, s := range []time.Duration{1, 11, 21} {
		events = append(events, kt.FetchAt(t, ms, boundary.Add(s*time.Second))...)
	}
	return events
}

// report makes the metricset poll through the first boundary and returns the one event of the second, which
// reports the window of the first.
func report(t *testing.T, ms *metricset.MetricSet) mb.Event {
	t.Helper()
	require.Empty(t, polls(t, ms, kt.Boundary))
	events := kt.FetchAt(t, ms, next.Add(time.Second))
	require.Len(t, events, 1)
	assert.Equal(t, next, events[0].Timestamp)
	return events[0]
}

func reportOf(t *testing.T, routes map[string]kt.Response, cfg ...map[string]any) mb.Event {
	t.Helper()
	return report(t, kt.NewMetricSet(t, name, routes, cfg...))
}

// specs are the metrics of the metricset in the order they are reported.
var specs = []*metricset.PointSpec{
	claimCount, claimDuration, overdueCount, overdueMaxDelay, execution, executionTimeout, executionRescheduled,
}

// requireSpecs checks that the module adds only what the specs say, in the order of the specs. A point leaves
// out the attributes that do not apply to it, the group of the task type and the error type, and has all
// the others.
func requireSpecs(t *testing.T, e mb.Event) {
	t.Helper()
	kt.RequireEnvelope(t, e)

	var order []string
	for _, p := range kt.Decode(t, e) {
		i := slices.IndexFunc(specs, func(s *metricset.PointSpec) bool { return s.Name == p.Spec.Name })
		require.GreaterOrEqual(t, i, 0, p.Spec.Name)
		want := specs[i]
		assert.Equal(t, []any{want.Unit, want.Kind, want.Double}, []any{p.Spec.Unit, p.Spec.Kind, p.Spec.Double}, p.Spec.Name)
		required := slices.DeleteFunc(slices.Clone(want.AttrKeys), func(key string) bool {
			return key == "kibana.task.type_group" || key == "error.type"
		})
		assert.Subset(t, p.Spec.AttrKeys, required, p.Spec.Name)
		assert.Subset(t, want.AttrKeys, p.Spec.AttrKeys, p.Spec.Name)
		assert.Equal(t, pcommon.NewTimestampFromTime(e.Timestamp), p.Time)
		if want.Kind != metricset.Gauge {
			assert.Equal(t, pcommon.NewTimestampFromTime(e.Timestamp.Add(-kt.Interval)), p.Start, "delta points start with the window")
		}
		if !slices.Contains(order, p.Spec.Name) {
			order = append(order, p.Spec.Name)
		}
	}

	var wantOrder []string
	for _, spec := range specs {
		wantOrder = append(wantOrder, spec.Name)
	}
	assert.Equal(t, wantOrder, order)
}

// requireData checks that the event holds the metrics of the metricset and not a status point.
func requireData(t *testing.T, e mb.Event) {
	t.Helper()
	assert.Equal(t, claimCount.Name, kt.Decode(t, e)[0].Spec.Name)
}

// TestFixtures checks every answer of a process that runs tasks, on the Kibana versions that send
// the key the metricset cannot do without.
func TestFixtures(t *testing.T) {
	for _, glob := range []string{"healthy.8.19.*", "healthy.9.*", "background_tasks.9.*"} {
		auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"task_manager_metrics."+glob+".json", func(t *testing.T, _ string, v string, body []byte) {
			requireSpecs(t, reportOf(t, serve(v, ok(body))))
		})
	}
}

// TestErrorsBefore815 checks the answers of 8.10, which count no errors: those of the claims and of the runs
// of each task type are what did not succeed, and the runs have no error.type.
func TestErrorsBefore815(t *testing.T) {
	for _, glob := range []string{"healthy.8.10.*", "background_tasks.8.10.*"} {
		auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"task_manager_metrics."+glob+".json", func(t *testing.T, _ string, v string, body []byte) {
			// No capture has an error. The type of which every run failed has the not_timed_out that Kibana
			// sends from 8.11, so that its errors are all that says it ran.
			failed := kt.With(t, body, map[string]any{
				"metrics.task_claim.value.total":                     11,
				"metrics.task_run.value.by_type.reports:monitor":     map[string]any{"total": 7, "success": 4},
				"metrics.task_run.value.by_type.dashboard_telemetry": map[string]any{"total": 2, "success": 0, "not_timed_out": 2},
			})

			e := reportOf(t, serve(v, ok(failed)))

			requireSpecs(t, e)
			points := kt.Decode(t, e)
			assert.Equal(t, map[string]any{"success": int64(8), "error": int64(3)}, values(points, "kibana.task_manager.claim.count"))
			runs := values(points, "kibana.task.execution.count")
			assert.Equal(t, int64(4), runs["reports:monitor/success"])
			assert.Equal(t, int64(3), runs["reports:monitor/error"])
			assert.Equal(t, int64(0), runs["dashboard_telemetry/success"])
			assert.Equal(t, int64(2), runs["dashboard_telemetry/error"])
			assert.Equal(t, int64(0), runs["apm-source-map-migration-task/error"], "a type with no failed run")
			for _, p := range points {
				assert.NotContains(t, p.Attrs, "error.type", p.Attrs)
			}
		})
	}
}

// TestUIIsIncomplete shows what the metricset reports for the answers of a ui process, which has no snapshot:
// an incomplete payload.
func TestUIIsIncomplete(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"task_manager_metrics.ui.*.json", func(t *testing.T, _ string, v string, body []byte) {
		var requests atomic.Int32
		routes := serve(v, kt.Response{Status: 200, Body: body})
		metrics := routes[metricsPath]
		metrics.Requests = &requests
		routes[metricsPath] = metrics

		e := reportOf(t, routes)

		kt.RequireStatus(t, e, name, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey)
		assert.EqualValues(t, 4, requests.Load(), "the endpoint is requested at every tick: three of the first boundary and one of the next")
	})
}

func TestUnauthorizedFixtures(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"task_manager_metrics.unauthorized.*.json", func(t *testing.T, _ string, v string, body []byte) {
		e := reportOf(t, serve(v, kt.Response{Status: 401, Body: body}))

		kt.RequireStatus(t, e, name, metricset.DispositionUnauthorized, metricset.ReasonHTTP401)
	})
}

// TestRedactedFixture: a caller without the privilege gets the overall counters and no task types, which
// is not a payload of the metricset.
func TestRedactedFixture(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"task_manager_metrics.redacted.*.json", func(t *testing.T, _ string, v string, body []byte) {
		e := reportOf(t, serve(v, ok(body)))

		kt.RequireStatus(t, e, name, metricset.DispositionUnauthorized, metricset.ReasonRedactedResponse)
	})
}

// healthy returns the healthy 9.6.0 answer with the values set at the keys.
func healthy(t *testing.T, values map[string]any) []byte {
	t.Helper()
	return kt.With(t, kt.Fixture(t, "task_manager_metrics.healthy.9.6.0.json"), values)
}

// counters is the answer of Kibana for a task type that ran: what each argument counts.
func counters(total, success, notTimedOut, user, framework, rescheduled int) map[string]any {
	return map[string]any{
		"total": total, "success": success, "not_timed_out": notTimedOut, "total_errors": total - success,
		"user_errors": user, "framework_errors": framework, "rescheduled_failures": rescheduled,
	}
}

// stamped returns the answer with the claim and run snapshots of the time, and by_type as given.
func stamped(t *testing.T, stamp string, claim map[string]any, byType map[string]any) []byte {
	t.Helper()
	values := map[string]any{
		"metrics.task_claim.timestamp": stamp, "metrics.task_run.timestamp": stamp,
		"metrics.task_run.value.by_type": byType,
	}
	for key, value := range claim {
		values["metrics.task_claim.value."+key] = value
	}
	return healthy(t, values)
}

func claim(success, errors int, counts, bounds []any) map[string]any {
	return map[string]any{"success": success, "total_errors": errors, "duration": map[string]any{"counts": counts, "values": bounds}}
}

func values(points []kt.Point, name string) map[string]any {
	out := make(map[string]any)
	for _, p := range points {
		if p.Spec.Name == name {
			out[attrs(p)] = p.Value
		}
	}
	return out
}

// attrs names a point by the values of its attributes, the ones it has, in a fixed order.
func attrs(p kt.Point) string {
	var out []string
	for _, key := range []string{"kibana.task_manager.claim.status", "kibana.task.type", "kibana.task.type_group", "kibana.task.status", "error.type"} {
		if value, ok := p.Attrs[key]; ok {
			out = append(out, value.(string))
		}
	}
	return strings.Join(out, "/")
}

// TestPointValues checks, for one poll, the values and the attributes of what the metricset reports.
func TestPointValues(t *testing.T) {
	byType := map[string]any{
		"alerting":            counters(12, 10, 11, 1, 1, 1), // the rollups of Kibana are not reported
		"actions":             counters(2, 2, 2, 0, 0, 0),
		"alerting:__es-query": counters(10, 8, 9, 1, 1, 1),
		"actions:__index":     counters(2, 2, 2, 0, 0, 0),
		"fleet:setup":         counters(0, 0, 0, 0, 0, 0), // a type that did not run is not reported
		"reports:monitor":     counters(1, 1, 1, 0, 0, 0),
	}
	e := reportOf(t, serve("9.6.0", ok(stamped(t, "2026-12-09T10:00:05.000Z",
		claim(19, 3, []any{17, 2, 0, 1}, []any{100, 200, 300, 400}), byType))))

	points := kt.Decode(t, e)

	assert.Equal(t, map[string]any{"success": int64(19), "error": int64(3)}, values(points, "kibana.task_manager.claim.count"))
	var histogram kt.Buckets
	for _, p := range points {
		if p.Spec.Name == "kibana.task_manager.claim.duration" {
			histogram = p.Value.(kt.Buckets)
		}
	}
	assert.Equal(t, kt.Buckets{Counts: []uint64{17, 2, 0, 1, 0}, Bounds: []float64{0.1, 0.2, 0.3, 0.4}}, histogram)
	assert.Equal(t, map[string]any{"": int64(2)}, values(points, "kibana.task.overdue.count"))
	assert.Equal(t, map[string]any{"": int64(10)}, values(points, "kibana.task.overdue.max_delay"))
	assert.Equal(t, map[string]any{
		"actions:.index/actions/success":              int64(2),
		"actions:.index/actions/error/user":           int64(0),
		"actions:.index/actions/error/framework":      int64(0),
		"alerting:.es-query/alerting/success":         int64(8),
		"alerting:.es-query/alerting/error/user":      int64(1),
		"alerting:.es-query/alerting/error/framework": int64(1),
		"reports:monitor/success":                     int64(1),
		"reports:monitor/error/user":                  int64(0),
		"reports:monitor/error/framework":             int64(0),
	}, values(points, "kibana.task.execution.count"))
	assert.Equal(t, map[string]any{"actions:.index/actions": int64(0), "alerting:.es-query/alerting": int64(1), "reports:monitor": int64(0)},
		values(points, "kibana.task.execution.timeout.count"), "the runs less the ones that did not time out")
	assert.Equal(t, map[string]any{"actions:.index/actions": int64(0), "alerting:.es-query/alerting": int64(1), "reports:monitor": int64(0)},
		values(points, "kibana.task.execution.rescheduled_failure.count"))
}

// TestSumsOfThePollsOfAWindow: the counters of the three polls add up, the overdue gauges are those of the
// last poll, and the points are stamped with the boundary that reports them and start at the window.
func TestSumsOfThePollsOfAWindow(t *testing.T) {
	overdue := func(counts, bounds []any) map[string]any {
		return map[string]any{"metrics.task_overdue.value.overall.overdue_by": map[string]any{"counts": counts, "values": bounds}}
	}
	poll := func(stamp string, claim map[string]any, byType map[string]any, overdueBy map[string]any) kt.Response {
		answer := stamped(t, stamp, claim, byType)
		return ok(kt.With(t, answer, overdueBy))
	}
	ms := kt.NewMetricSet(t, name, serve("9.6.0",
		poll("2026-12-09T10:00:05.000Z", claim(2, 0, []any{2}, []any{100}),
			map[string]any{"fleet:setup": counters(3, 3, 3, 0, 0, 0)}, overdue([]any{4}, []any{10})),
		poll("2026-12-09T10:00:15.000Z", claim(3, 1, []any{1, 0, 3}, []any{100, 200, 300}),
			map[string]any{"fleet:setup": counters(2, 1, 2, 1, 0, 0), "reports:monitor": counters(1, 1, 0, 0, 0, 1)}, overdue([]any{1, 2}, []any{10, 20})),
		poll("2026-12-09T10:00:25.000Z", claim(1, 0, []any{1}, []any{100}),
			map[string]any{"fleet:setup": counters(1, 1, 1, 0, 0, 0)}, overdue([]any{}, []any{})),
	))

	e := report(t, ms)

	points := kt.Decode(t, e)
	assert.Equal(t, map[string]any{"success": int64(6), "error": int64(1)}, values(points, "kibana.task_manager.claim.count"))
	for _, p := range points {
		if p.Spec.Name == "kibana.task_manager.claim.duration" {
			assert.Equal(t, kt.Buckets{Counts: []uint64{4, 0, 3, 0}, Bounds: []float64{0.1, 0.2, 0.3}}, p.Value)
		}
	}
	assert.Equal(t, map[string]any{"": int64(0)}, values(points, "kibana.task.overdue.count"), "the overdue gauges of the last poll")
	assert.Equal(t, map[string]any{"": int64(0)}, values(points, "kibana.task.overdue.max_delay"))
	assert.Equal(t, map[string]any{"fleet:setup/success": int64(5), "fleet:setup/error/user": int64(1), "fleet:setup/error/framework": int64(0),
		"reports:monitor/success": int64(1), "reports:monitor/error/user": int64(0), "reports:monitor/error/framework": int64(0)},
		values(points, "kibana.task.execution.count"))
	assert.Equal(t, map[string]any{"fleet:setup": int64(0), "reports:monitor": int64(1)}, values(points, "kibana.task.execution.timeout.count"))
	assert.Equal(t, map[string]any{"fleet:setup": int64(0), "reports:monitor": int64(1)}, values(points, "kibana.task.execution.rescheduled_failure.count"))
	requireSpecs(t, e)

	// The poll of the tick that reported the window opens the next one.
	next := kt.FetchAt(t, ms, next.Add(11*time.Second))
	assert.Empty(t, next)
}

// TestSnapshotOfAGroupThatDidNotChangeIsAddedOnce: Kibana serves the last snapshot of a group until the next
// task event replaces it, so a poll with the same timestamp adds nothing.
func TestSnapshotOfAGroupThatDidNotChangeIsAddedOnce(t *testing.T) {
	byType := map[string]any{"fleet:setup": counters(3, 3, 3, 0, 0, 0)}
	first := ok(stamped(t, "2026-12-09T10:00:05.000Z", claim(5, 0, []any{5}, []any{100}), byType))
	// Only the run snapshot is replaced: the claim one has the timestamp of the first.
	second := ok(kt.With(t, stamped(t, "2026-12-09T10:00:15.000Z", claim(9, 0, []any{9}, []any{100}),
		map[string]any{"fleet:setup": counters(2, 2, 2, 0, 0, 0)}), map[string]any{"metrics.task_claim.timestamp": "2026-12-09T10:00:05.000Z"}))

	e := report(t, kt.NewMetricSet(t, name, serve("9.6.0", first, first, second)))

	points := kt.Decode(t, e)
	assert.Equal(t, map[string]any{"success": int64(5), "error": int64(0)}, values(points, "kibana.task_manager.claim.count"))
	assert.Equal(t, int64(5), values(points, "kibana.task.execution.count")["fleet:setup/success"])
}

// TestPollsThatFailAreReported: the sums go out with an observation_unavailable point when some polls
// failed, and the status point alone when all did or one was redacted.
func TestPollsThatFailAreReported(t *testing.T) {
	good := func(stamp string) kt.Response {
		return ok(stamped(t, stamp, claim(1, 0, []any{1}, []any{100}), map[string]any{"fleet:setup": counters(1, 1, 1, 0, 0, 0)}))
	}
	unavailable := kt.Response{Status: 503, Body: []byte("{}")}
	redacted := ok(kt.Fixture(t, "task_manager_metrics.redacted.9.6.0.json"))

	t.Run("some failed", func(t *testing.T) {
		e := report(t, kt.NewMetricSet(t, name, serve("9.6.0", good("2026-12-09T10:00:05.000Z"), unavailable, good("2026-12-09T10:00:25.000Z"))))

		points := kt.Decode(t, e)
		assert.Equal(t, map[string]any{"success": int64(2), "error": int64(0)}, values(points, "kibana.task_manager.claim.count"))
		last := points[len(points)-1]
		assert.Equal(t, status, last.Spec.Name)
		assert.Equal(t, map[string]any{
			"autoops.kibana.collection.metricset":   name,
			"autoops.kibana.collection.disposition": string(metricset.DispositionObservationUnavailable),
			"autoops.kibana.collection.reason":      string(metricset.ReasonHTTP5xx),
		}, last.Attrs)
	})
	t.Run("all failed", func(t *testing.T) {
		e := report(t, kt.NewMetricSet(t, name, serve("9.6.0", unavailable)))

		kt.RequireStatus(t, e, name, metricset.DispositionObservationUnavailable, metricset.ReasonHTTP5xx)
	})
	t.Run("one was redacted", func(t *testing.T) {
		e := report(t, kt.NewMetricSet(t, name, serve("9.6.0", good("2026-12-09T10:00:05.000Z"), redacted, good("2026-12-09T10:00:25.000Z"))))

		kt.RequireStatus(t, e, name, metricset.DispositionUnauthorized, metricset.ReasonRedactedResponse)
	})
}

// TestTwoReportsHaveTheSameSeries checks that, when the values differ and the types that ran are
// the same, the metrics and their attribute keys are the same, zeros included.
func TestTwoReportsHaveTheSameSeries(t *testing.T) {
	series := func(counts []int) map[string][]string {
		byType := map[string]any{"alerting:__es-query": counters(counts[0], counts[1], counts[2], 0, counts[3], 0), "fleet:setup": counters(1, 1, 1, 0, 0, 0)}
		e := reportOf(t, serve("9.6.0", ok(stamped(t, "2026-12-09T10:00:05.000Z", claim(counts[1], 0, []any{counts[1]}, []any{100}), byType))))
		out := make(map[string][]string)
		for _, p := range kt.Decode(t, e) {
			out[p.Spec.Name+attrs(p)] = p.Spec.AttrKeys
		}
		return out
	}

	assert.Equal(t, series([]int{10, 7, 9, 3}), series([]int{4, 4, 4, 0}))
}

// TestEveryRequestResets checks that every request to the path has reset=true, which the test server asserts,
// across ticks, after a 503 and after the metricset is created again, and that no other metricset requests it.
func TestEveryRequestResets(t *testing.T) {
	answer := ok(kt.Fixture(t, "task_manager_metrics.healthy.9.6.0.json"))
	for range 2 { // the second metricset is the first one created again
		ms := kt.NewMetricSet(t, name, serve("9.6.0", kt.Response{Status: 503, Body: []byte("{}")}, answer))
		assert.Empty(t, polls(t, ms, kt.Boundary))
		assert.Len(t, kt.FetchAt(t, ms, next.Add(time.Second)), 1)
	}

	var (
		mu      sync.Mutex
		queries = make(map[string][]string) // by path
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries[r.URL.Path] = append(queries[r.URL.Path], r.URL.RawQuery)
		mu.Unlock()
		if r.URL.Path == "/api/status" {
			_, _ = w.Write(kt.Identity("9.6.0").Body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	// With no metricsets listed, the module runs all of its metricsets.
	for _, ms := range mbtest.NewMetricSets(t, map[string]any{"module": metricset.ModuleName, "hosts": []string{srv.URL}}) {
		ms := ms.(*metricset.MetricSet)
		t.Cleanup(func() { _ = ms.Close() })
		kt.FetchAt(t, ms, kt.Boundary)
	}

	assert.Equal(t, []string{"reset=true"}, queries[metricsPath], "one request, from this metricset")
}

// reportsOf makes the metricset poll through the boundaries from the first one and returns what it reports:
// the window of a boundary is reported at the first tick of the next.
func reportsOf(t *testing.T, ms *metricset.MetricSet, boundaries int) []mb.Event {
	t.Helper()
	var events []mb.Event
	for i := range boundaries {
		events = append(events, polls(t, ms, kt.Boundary.Add(time.Duration(i)*kt.Interval))...)
	}
	return events
}

// TestFloor: the endpoint is requested from 8.10 and not before, and the status is reported at every boundary.
func TestFloor(t *testing.T) {
	for _, tc := range []struct {
		version   string
		supported bool
	}{
		{"8.9.2", false},
		{"8.10.0", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			routes := map[string]kt.Response{"/api/status": kt.Identity(tc.version)}
			if tc.supported {
				routes = serve(tc.version, ok(kt.Fixture(t, "task_manager_metrics.healthy.9.6.0.json")))
			}

			events := reportsOf(t, kt.NewMetricSet(t, name, routes), 3)

			require.Len(t, events, 2)
			for i, e := range events {
				assert.Equal(t, next.Add(time.Duration(i)*kt.Interval), e.Timestamp)
				if tc.supported {
					requireData(t, e)
				} else {
					kt.RequireStatus(t, e, name, metricset.DispositionUnsupportedVersion, metricset.ReasonVersionBelowFloor)
				}
			}
		})
	}
}

// TestRole checks that a process whose role is known to be ui, by the setting or by ece.component, is not
// requested and is reported as not applicable at every boundary. Any other is polled, one of unknown role
// included.
func TestRole(t *testing.T) {
	healthy := kt.Fixture(t, "task_manager_metrics.healthy.9.6.0.json")
	component := func(c string) map[string]any { return map[string]any{"fields": map[string]any{"ece.component": c}} }

	for _, tc := range []struct {
		name   string
		cfg    map[string]any
		source metricset.Reason // of the status point of a ui process, none for the others
	}{
		{"ui by the setting", map[string]any{"role": "ui"}, metricset.ReasonRoleSetting},
		{"ui by the component", component("kibana-ui"), metricset.ReasonECEComponent},
		{"background tasks by the setting", map[string]any{"role": "background_tasks"}, ""},
		{"background tasks by the component", component("kibana-background-tasks"), ""},
		{"single by the setting", map[string]any{"role": "single"}, ""},
		{"single by the component", component("kibana"), ""},
		{"neither", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			routes := serve("9.6.0", ok(healthy))
			metrics := routes[metricsPath]
			metrics.Requests = &requests
			routes[metricsPath] = metrics
			if tc.source != "" {
				// The server fails the test on any other path, the identity included.
				routes = map[string]kt.Response{metricsPath: routes[metricsPath]}
			}

			events := reportsOf(t, kt.NewMetricSet(t, name, routes, tc.cfg), 3)

			require.Len(t, events, 2)
			for i, e := range events {
				assert.Equal(t, next.Add(time.Duration(i)*kt.Interval), e.Timestamp)
				if tc.source != "" {
					kt.RequireStatus(t, e, name, metricset.DispositionRoleNotApplicable, tc.source)
				} else {
					requireData(t, e)
				}
			}
			if tc.source != "" {
				assert.Zero(t, requests.Load())
			} else {
				assert.EqualValues(t, 9, requests.Load(), "a request at each of the nine ticks")
			}
		})
	}
}

func TestFaults(t *testing.T) {
	healthy := kt.Fixture(t, "task_manager_metrics.healthy.9.6.0.json")

	for _, tc := range []struct {
		name        string
		answer      kt.Response
		disposition metricset.Disposition
		reason      metricset.Reason
	}{
		{"not JSON", ok([]byte("<html>")), metricset.DispositionObservationUnavailable, metricset.ReasonDecodeError},
		{"server error", kt.Response{Status: 500, Body: []byte("{}")}, metricset.DispositionObservationUnavailable, metricset.ReasonHTTP5xx},
		{"no access", kt.Response{Status: 403, Body: []byte("{}")}, metricset.DispositionUnauthorized, metricset.ReasonHTTP403},
		{"not found", kt.Response{Status: 404, Body: []byte("{}")}, metricset.DispositionObservationUnavailable, metricset.ReasonHTTP404},
		{"no snapshot yet", ok(kt.With(t, healthy, map[string]any{"metrics": map[string]any{}})), metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kt.RequireStatus(t, reportOf(t, serve("9.6.0", tc.answer)), name, tc.disposition, tc.reason)
		})
	}

	for _, key := range []string{
		"metrics.task_claim.timestamp", "metrics.task_claim.value.success", "metrics.task_claim.value.total_errors",
		"metrics.task_claim.value.duration.counts", "metrics.task_claim.value.duration.values",
		"metrics.task_run.timestamp", "metrics.task_run.value.overall.total", "metrics.task_run.value.by_type",
	} {
		t.Run("missing core key "+key, func(t *testing.T) {
			e := reportOf(t, serve("9.6.0", ok(kt.With(t, healthy, map[string]any{key: nil}))))

			kt.RequireStatus(t, e, name, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey)
		})
	}

	t.Run("missing overdue group is zero", func(t *testing.T) {
		e := reportOf(t, serve("9.6.0", ok(kt.With(t, healthy, map[string]any{"metrics.task_overdue": nil}))))

		points := kt.Decode(t, e)
		assert.Equal(t, map[string]any{"": int64(0)}, values(points, "kibana.task.overdue.count"))
		assert.Equal(t, map[string]any{"": int64(0)}, values(points, "kibana.task.overdue.max_delay"))
	})
}
