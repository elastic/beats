// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package kibana_alerting_health

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/auto_ops_testing"
	kt "github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/kibana_testing"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_kibana/metricset"
)

const name = "kibana_alerting_health"

// serve returns the routes of a Kibana of the version that answers the health request with health.
func serve(version string, health kt.Response) map[string]kt.Response {
	return map[string]kt.Response{"/api/status": kt.Identity(version), healthPath: health}
}

// TestHealthyFixtures is AC-1 for every fixture: what is emitted is what the
// specs say, and the module adds nothing else.
func TestHealthyFixtures(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"alerting_health.healthy.*.json", func(t *testing.T, _ string, v string, body []byte) {
		e := kt.FetchEvent(t, name, serve(v, kt.Response{Status: 200, Body: body}))

		var specs []*metricset.PointSpec
		for _, r := range rows {
			specs = append(specs, r.Spec)
		}
		kt.RequireSpecs(t, e, specs)
	})
}

func TestUnauthorizedFixtures(t *testing.T) {
	auto_ops_testing.RunTestsForGlobFiles(t, kt.Fixtures+"alerting_health.unauthorized.*.json", func(t *testing.T, _ string, v string, body []byte) {
		e := kt.FetchEvent(t, name, serve(v, kt.Response{Status: 401, Body: body}))

		kt.RequireStatus(t, e, name, metricset.DispositionUnauthorized, metricset.ReasonHTTP401)
	})
}

func TestPointValues(t *testing.T) {
	body := kt.With(t, kt.Fixture(t, "alerting_health.healthy.9.6.0.json"), map[string]any{
		"is_sufficiently_secure":                             false,
		"has_permanent_encryption_key":                       true,
		"alerting_framework_health.decryption_health.status": "ok",
		"alerting_framework_health.execution_health.status":  "warn",
		"alerting_framework_health.read_health.status":       "error",
	})

	e := kt.FetchEvent(t, name, serve("9.6.0", kt.Response{Status: 200, Body: body}))

	var got []any
	for _, p := range kt.Decode(t, e) {
		got = append(got, []any{p.Spec.Name, p.Attrs, p.Value})
	}
	component := func(c string) map[string]any { return map[string]any{"kibana.alerting.health.component": c} }
	assert.Equal(t, []any{
		[]any{"autoops.kibana.alerting.sufficiently_secure", map[string]any{}, int64(0)},
		[]any{"autoops.kibana.alerting.encryption_key.permanent", map[string]any{}, int64(1)},
		[]any{"autoops.kibana.alerting.health.severity", component("decryption"), int64(0)},
		[]any{"autoops.kibana.alerting.health.severity", component("execution"), int64(1)},
		[]any{"autoops.kibana.alerting.health.severity", component("read"), int64(2)},
	}, got)
}

// TestFloor checks that the endpoint is requested from 8.0 and not before, and
// that the status is reported at every boundary. NewMetricSet fails the test on
// a request to a path that is not in the routes.
func TestFloor(t *testing.T) {
	healthy := kt.Fixture(t, "alerting_health.healthy.9.6.0.json")
	for _, tc := range []struct {
		version   string
		supported bool
	}{
		{"7.17.29", false},
		{"8.0.0", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			routes := map[string]kt.Response{"/api/status": kt.Identity(tc.version)}
			if tc.supported {
				routes = serve(tc.version, kt.Response{Status: 200, Body: healthy})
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
	healthy := kt.Fixture(t, "alerting_health.healthy.9.6.0.json")

	for _, tc := range []struct {
		name        string
		health      kt.Response
		disposition metricset.Disposition
		reason      metricset.Reason
	}{
		{"not JSON", kt.Response{Status: 200, Body: []byte("<html>")}, metricset.DispositionObservationUnavailable, metricset.ReasonDecodeError},
		{"server error", kt.Response{Status: 500, Body: []byte("{}")}, metricset.DispositionObservationUnavailable, metricset.ReasonHTTP5xx},
		{"no access to a rule type", kt.Response{Status: 403, Body: []byte("{}")}, metricset.DispositionUnauthorized, metricset.ReasonHTTP403},
		{"unknown status", kt.Response{Status: 200, Body: kt.With(t, healthy, map[string]any{
			"alerting_framework_health.read_health.status": "fine",
		})}, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := kt.FetchEvent(t, name, serve("9.6.0", tc.health))

			kt.RequireStatus(t, e, name, tc.disposition, tc.reason)
		})
	}

	for _, key := range []string{
		"is_sufficiently_secure",
		"has_permanent_encryption_key",
		"alerting_framework_health.decryption_health.status",
		"alerting_framework_health.execution_health.status",
		"alerting_framework_health.read_health.status",
	} {
		t.Run("missing core key "+key, func(t *testing.T) {
			e := kt.FetchEvent(t, name, serve("9.6.0", kt.Response{Status: 200, Body: kt.With(t, healthy, map[string]any{key: nil})}))

			kt.RequireStatus(t, e, name, metricset.DispositionIncompletePayload, metricset.ReasonMissingCoreKey)
		})
	}
}
