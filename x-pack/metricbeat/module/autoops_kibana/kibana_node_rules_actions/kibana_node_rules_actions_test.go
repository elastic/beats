// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package kibana_node_rules_actions

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/auto_ops_testing"
	kt "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_testing"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const name = "kibana_node_rules_actions"

func ok(body []byte) kt.Response { return kt.Response{Status: 200, Body: body} }

// healthy returns the routes of a Kibana of the version, which answers both
// requests with the fixtures of the version.
func healthy(t *testing.T, version string) map[string]kt.Response {
	return map[string]kt.Response{
		"/api/status": kt.Identity(version),
		rulesPath:     ok(kt.Fixture(t, "node_rules.healthy."+version+".json")),
		actionsPath:   ok(kt.Fixture(t, "node_actions.healthy."+version+".json")),
	}
}

// TestHealthyFixtures is AC-1 for every fixture: what is emitted is what the
// specs say, and the module adds nothing else.
func TestHealthyFixtures(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"node_rules.healthy.*.json", func(t *testing.T, _ string, v string, _ []byte) {
		e := kt.FetchEvent(t, name, healthy(t, v))

		var specs []*metricset.PointSpec
		for _, r := range rows {
			specs = append(specs, r.Spec)
		}
		kt.RequireSpecs(t, e, specs)
	})
}

// TestUnauthorizedFixtures serves each endpoint in turn with its 401 fixture.
func TestUnauthorizedFixtures(t *testing.T) {
	for endpoint, path := range map[string]string{"node_rules": rulesPath, "node_actions": actionsPath} {
		t.Run(endpoint, func(t *testing.T) {
			auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+endpoint+".unauthorized.*.json", func(t *testing.T, _ string, v string, body []byte) {
				routes := healthy(t, v)
				routes[path] = kt.Response{Status: 401, Body: body}

				e := kt.FetchEvent(t, name, routes)

				kt.RequireStatus(t, e, name, metricset.DispositionUnauthorized, metricset.ReasonHTTP401)
			})
		})
	}
}

func TestPointValues(t *testing.T) {
	routes := healthy(t, "9.6.0")
	routes[rulesPath] = ok(kt.With(t, routes[rulesPath].Body, map[string]any{
		"node_rules.executions": 10.0, "node_rules.failures": 3.0, "node_rules.timeouts": 2.0,
	}))
	routes[actionsPath] = ok(kt.With(t, routes[actionsPath].Body, map[string]any{
		"node_actions.executions": 7.0, "node_actions.failures": 7.0, "node_actions.timeouts": 1.0,
	}))

	e := kt.FetchEvent(t, name, routes)

	var got []any
	for _, p := range kt.Decode(t, e) {
		got = append(got, []any{p.Spec.Name, p.Attrs, p.Value})
	}
	status := func(k, v string) map[string]any { return map[string]any{k: v} }
	none := map[string]any{}
	assert.Equal(t, []any{
		[]any{"autoops.kibana.alerting.rule_run.count", status("kibana.alerting.rule_run.status", "success"), int64(7)},
		[]any{"autoops.kibana.alerting.rule_run.count", status("kibana.alerting.rule_run.status", "error"), int64(3)},
		[]any{"autoops.kibana.alerting.rule_run.timeout.count", none, int64(2)},
		[]any{"autoops.kibana.actions.action_run.count", status("kibana.actions.action_run.status", "success"), int64(0)},
		[]any{"autoops.kibana.actions.action_run.count", status("kibana.actions.action_run.status", "error"), int64(7)},
		[]any{"autoops.kibana.actions.action_run.timeout.count", none, int64(1)},
	}, got)
}

// TestFloor checks that neither endpoint is requested before 8.3, and both are
// from 8.3, and that the status is reported at every boundary. NewMetricSet
// fails the test on a request to a path that is not in the routes.
func TestFloor(t *testing.T) {
	for _, tc := range []struct {
		version   string
		supported bool
	}{
		{"8.2.9", false},
		{"8.3.0", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			routes := map[string]kt.Response{"/api/status": kt.Identity(tc.version)}
			if tc.supported {
				routes = healthy(t, "9.6.0")
				routes["/api/status"] = kt.Identity(tc.version)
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

// TestFaultsGiveOneStatusPoint also checks that a failed request ends the
// metricset: the routes have no path that is requested after it, and
// NewMetricSet fails the test on a request to a path that is not in the routes.
func TestFaultsGiveOneStatusPoint(t *testing.T) {
	rules := kt.Fixture(t, "node_rules.healthy.9.6.0.json")
	identity := kt.Identity("9.6.0")
	serverError := kt.Response{Status: 500, Body: []byte("{}")}

	for _, tc := range []struct {
		name        string
		routes      map[string]kt.Response
		disposition metricset.Disposition
		reason      metricset.Reason
	}{
		{"the rules fail", map[string]kt.Response{"/api/status": identity, rulesPath: serverError},
			metricset.DispositionObservationUnavailable, metricset.ReasonHTTP5xx},
		{"the actions fail", map[string]kt.Response{"/api/status": identity, rulesPath: ok(rules), actionsPath: serverError},
			metricset.DispositionObservationUnavailable, metricset.ReasonHTTP5xx},
		{"the actions are not JSON", map[string]kt.Response{"/api/status": identity, rulesPath: ok(rules), actionsPath: ok([]byte("<html>"))},
			metricset.DispositionObservationUnavailable, metricset.ReasonDecodeError},
		{"the actions answer has no metric", map[string]kt.Response{"/api/status": identity, rulesPath: ok(rules), actionsPath: ok([]byte(`{"cluster_uuid":"c"}`))},
			metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := kt.FetchEvent(t, name, tc.routes)

			kt.RequireStatus(t, e, name, tc.disposition, tc.reason)
		})
	}

	for path, keys := range map[string][]string{
		rulesPath:   {"node_rules.executions", "node_rules.failures", "node_rules.timeouts"},
		actionsPath: {"node_actions.executions", "node_actions.failures", "node_actions.timeouts"},
	} {
		for _, key := range keys {
			t.Run("missing core key "+key, func(t *testing.T) {
				routes := healthy(t, "9.6.0")
				routes[path] = ok(kt.With(t, routes[path].Body, map[string]any{key: nil}))

				e := kt.FetchEvent(t, name, routes)

				kt.RequireStatus(t, e, name, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey)
			})
		}
	}
}
