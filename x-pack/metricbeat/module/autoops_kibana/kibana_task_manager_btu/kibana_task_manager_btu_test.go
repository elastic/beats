// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package kibana_task_manager_btu

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/auto_ops_testing"
	kt "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_testing"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const name = "kibana_task_manager_btu"

func ok(body []byte) kt.Response { return kt.Response{Status: 200, Body: body} }

// serve returns the routes of a Kibana of the version that answers the utilization request with utilization.
func serve(version string, utilization kt.Response) map[string]kt.Response {
	return map[string]kt.Response{"/api/status": kt.Identity(version), utilizationPath: utilization}
}

func requireSpecs(t *testing.T, e mb.Event) {
	t.Helper()
	var specs []*metricset.PointSpec
	for _, r := range rows {
		specs = append(specs, r.spec)
	}
	kt.RequireSpecs(t, e, specs)
}

// TestHealthyFixtures is AC-1 for every fixture: what is emitted is what the
// specs say, and the module adds nothing else.
func TestHealthyFixtures(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"task_manager_btu.healthy.*.json", func(t *testing.T, _ string, v string, body []byte) {
		requireSpecs(t, kt.FetchEvent(t, name, serve(v, ok(body))))
	})
}

// TestBackgroundTasksFixtures is AC-1 for the answer of a process that has the
// background_tasks role only.
func TestBackgroundTasksFixtures(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"task_manager_btu.background_tasks.*.json", func(t *testing.T, _ string, v string, body []byte) {
		ms := kt.NewMetricSet(t, name, serve(v, ok(body)), map[string]any{"role": "background_tasks"})

		events := kt.FetchAt(t, ms, kt.Boundary)

		require.Len(t, events, 1)
		requireSpecs(t, events[0])
	})
}

func TestUnauthorizedFixtures(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"task_manager_btu.unauthorized.*.json", func(t *testing.T, _ string, v string, body []byte) {
		e := kt.FetchEvent(t, name, serve(v, kt.Response{Status: 401, Body: body}))

		kt.RequireStatus(t, e, name, metricset.DispositionUnauthorized, metricset.ReasonHTTP401)
	})
}

// TestPointValues checks the load as a ratio and the update time as seconds since the epoch.
func TestPointValues(t *testing.T) {
	healthy := kt.Fixture(t, "task_manager_btu.healthy.9.6.0.json")
	const epoch = 1796810400 // 2026-12-09T10:00:00Z

	for _, tc := range []struct {
		name       string
		load       float64
		lastUpdate string
		ratio      float64
		seconds    float64
	}{
		{"idle", 0, "2026-12-09T10:00:00Z", 0, epoch},
		{"busy, with milliseconds", 45.5, "2026-12-09T10:00:00.250Z", 0.455, epoch + 0.25},
		{"saturated", 100, "2026-12-09T10:00:00.000Z", 1, epoch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := kt.With(t, healthy, map[string]any{"stats.value.load": tc.load, "last_update": tc.lastUpdate})

			e := kt.FetchEvent(t, name, serve("9.6.0", ok(body)))

			points := kt.Decode(t, e)
			require.Len(t, points, 2)
			assert.Equal(t, "autoops.kibana.task_manager.worker.utilization", points[0].Spec.Name)
			assert.Equal(t, "autoops.kibana.task_manager.worker.utilization.update_time", points[1].Spec.Name)
			assert.Equal(t, tc.ratio, points[0].Value)
			assert.Equal(t, tc.seconds, points[1].Value)
		})
	}
}

// TestFloor checks that the endpoint is requested from 8.9 and not before, and
// that the status is reported at every boundary. NewMetricSet fails the test on
// a request to a path that is not in the routes.
func TestFloor(t *testing.T) {
	healthy := kt.Fixture(t, "task_manager_btu.healthy.9.6.0.json")
	for _, tc := range []struct {
		version   string
		supported bool
	}{
		{"8.8.2", false},
		{"8.9.0", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			routes := map[string]kt.Response{"/api/status": kt.Identity(tc.version)}
			if tc.supported {
				routes = serve(tc.version, ok(healthy))
			}
			ms := kt.NewMetricSet(t, name, routes)

			for i := range 2 {
				at := kt.Boundary.Add(time.Duration(i) * kt.Interval)
				events := kt.FetchAt(t, ms, at)

				require.Len(t, events, 1)
				assert.Equal(t, at, events[0].Timestamp)
				if tc.supported {
					assert.Len(t, kt.Decode(t, events[0]), len(rows))
				} else {
					kt.RequireStatus(t, events[0], name, metricset.DispositionUnsupportedVersion, metricset.ReasonVersionBelowFloor)
				}
			}
		})
	}
}

func TestFaultsGiveOneStatusPoint(t *testing.T) {
	healthy := kt.Fixture(t, "task_manager_btu.healthy.9.6.0.json")

	for _, tc := range []struct {
		name        string
		utilization kt.Response
		disposition metricset.Disposition
		reason      metricset.Reason
	}{
		{"not JSON", ok([]byte("<html>")), metricset.DispositionObservationUnavailable, metricset.ReasonDecodeError},
		{"server error", kt.Response{Status: 500, Body: []byte("{}")}, metricset.DispositionObservationUnavailable, metricset.ReasonHTTP5xx},
		{"no access", kt.Response{Status: 403, Body: []byte("{}")}, metricset.DispositionUnauthorized, metricset.ReasonHTTP403},
		{"no snapshot yet", ok(kt.With(t, healthy, map[string]any{"stats": map[string]any{}, "last_update": nil})),
			metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey},
		{"update time is not a time", ok(kt.With(t, healthy, map[string]any{"last_update": "yesterday"})),
			metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := kt.FetchEvent(t, name, serve("9.6.0", tc.utilization))

			kt.RequireStatus(t, e, name, tc.disposition, tc.reason)
		})
	}

	for _, key := range []string{"stats.value.load", "last_update"} {
		t.Run("missing core key "+key, func(t *testing.T) {
			e := kt.FetchEvent(t, name, serve("9.6.0", ok(kt.With(t, healthy, map[string]any{key: nil}))))

			kt.RequireStatus(t, e, name, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey)
		})
	}
}

// TestRole is AC-19 for a role that is known: a ui process is not requested and
// is reported as not applicable at every boundary, any other is polled.
func TestRole(t *testing.T) {
	healthy := kt.Fixture(t, "task_manager_btu.healthy.9.6.0.json")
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
			routes := serve("9.6.0", kt.Response{Status: 200, Body: healthy, Requests: &requests})
			if tc.source != "" {
				// The server fails the test on any other path, the identity included.
				routes = map[string]kt.Response{utilizationPath: routes[utilizationPath]}
			}
			ms := kt.NewMetricSet(t, name, routes, tc.cfg)

			for i := range 2 {
				at := kt.Boundary.Add(time.Duration(i) * kt.Interval)
				events := kt.FetchAt(t, ms, at)

				require.Len(t, events, 1)
				assert.Equal(t, at, events[0].Timestamp)
				if tc.source != "" {
					kt.RequireStatus(t, events[0], name, metricset.DispositionRoleNotApplicable, tc.source)
				} else {
					requireSpecs(t, events[0])
				}
			}
			if tc.source != "" {
				assert.Zero(t, requests.Load())
			} else {
				assert.EqualValues(t, 2, requests.Load())
			}
		})
	}
}

// TestNotFound is AC-19 for the 404 of the endpoint: a process of unknown role
// is not one that runs background tasks and is asked again at every boundary,
// and the 404 of a process of known role is a fault.
func TestNotFound(t *testing.T) {
	component := func(c string) map[string]any { return map[string]any{"fields": map[string]any{"ece.component": c}} }

	for _, tc := range []struct {
		name        string
		cfg         map[string]any
		disposition metricset.Disposition
	}{
		{"neither", nil, metricset.DispositionRoleNotApplicable},
		{"background tasks by the setting", map[string]any{"role": "background_tasks"}, metricset.DispositionObservationUnavailable},
		{"background tasks by the component", component("kibana-background-tasks"), metricset.DispositionObservationUnavailable},
		{"single by the setting", map[string]any{"role": "single"}, metricset.DispositionObservationUnavailable},
		{"single by the component", component("kibana"), metricset.DispositionObservationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			ms := kt.NewMetricSet(t, name, serve("9.6.0", kt.Response{Status: 404, Body: []byte("{}"), Requests: &requests}), tc.cfg)

			for i := range 2 {
				at := kt.Boundary.Add(time.Duration(i) * kt.Interval)
				events := kt.FetchAt(t, ms, at)

				require.Len(t, events, 1)
				assert.Equal(t, at, events[0].Timestamp)
				kt.RequireStatus(t, events[0], name, tc.disposition, metricset.ReasonHTTP404)
			}
			assert.EqualValues(t, 2, requests.Load())
		})
	}
}
