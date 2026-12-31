// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pmetric"

	s "github.com/elastic/beats/v7/libbeat/common/schema"
)

func TestStatusPoint(t *testing.T) {
	for _, tc := range []struct {
		name        string
		metricset   string
		disposition Disposition
		reason      Reason
	}{
		{"endpoint refused", "kibana_stats", DispositionUnauthorized, ReasonHTTP401},
		{"panic", "kibana_alerting_health", DispositionObservationUnavailable, ReasonPanic},
		{"role from the setting", "kibana_task_manager_btu", DispositionRoleNotApplicable, ReasonRoleSetting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			point := StatusPoint(tc.metricset, tc.disposition, tc.reason)
			payload, err := Build(Resource{InstanceID: "id"}, tc.metricset, testTime, testStart, []Point{point})
			require.NoError(t, err)

			_, sm := roundTrip(t, payload)
			assert.Equal(t, []decodedMetric{{
				Name: "autoops.kibana.collection.status", Unit: "1", Type: pmetric.MetricTypeGauge,
				Points: []decodedPoint{{
					Time: tsNanos,
					Attrs: map[string]any{
						"autoops.kibana.collection.metricset":   tc.metricset,
						"autoops.kibana.collection.disposition": string(tc.disposition),
						"autoops.kibana.collection.reason":      string(tc.reason),
					},
					Value: int64(1),
				}},
			}}, decodeMetrics(sm))
		})
	}
}

func TestApplyReason(t *testing.T) {
	missing := s.NewKeyNotFoundError("process.uptime_ms")
	unreadable := s.NewWrongFormatError("status.overall", "unknown status level fine")

	for _, tc := range []struct {
		name string
		err  error
		want Reason
	}{
		{"missing key", missing, ReasonMissingCoreKey},
		{"unreadable value", unreadable, ReasonDecodeError},
		{"both, joined as Apply does", errors.Join(unreadable, missing), ReasonMissingCoreKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ApplyReason(tc.err))
		})
	}
}

func TestHostStateResourceIsTheLastKnownIdentity(t *testing.T) {
	var healthy atomic.Bool
	srv := serve(t, map[string]http.HandlerFunc{"/api/status": func(w http.ResponseWriter, r *http.Request) {
		if healthy.Load() {
			answer(200, fixture(t, "status.healthy.9.6.0.json"))(w, r)
			return
		}
		answer(503, fixture(t, "status.degraded.9.6.0.json"))(w, r)
	}})
	c := newClient(t, srv.URL)
	state := new(HostState)
	boundary := time.Now().Truncate(bucketInterval)

	const host = "kibana.example:5601"
	configured := Resource{InstanceID: host, NodeRoles: "ui"}
	known := Resource{InstanceID: "a252256e-7484-45cc-87d5-5d5b4aca459d", Version: "9.6.0", Name: "77b805d2e1e4", NodeRoles: "ui"}

	assert.Equal(t, configured, state.Resource(host, RoleUI), "before any request")
	for i, step := range []struct {
		healthy bool
		want    Resource
	}{
		{healthy: false, want: configured}, // the identity has never been known
		{healthy: true, want: known},
		{healthy: false, want: known}, // a failure after it keeps it
		{healthy: false, want: known},
		{healthy: true, want: known},
	} {
		healthy.Store(step.healthy)
		_, err := state.Identity(t.Context(), c, boundary.Add(time.Duration(i)*bucketInterval))
		assert.Equal(t, !step.healthy, err != nil, "step %d", i)
		assert.Equal(t, step.want, state.Resource(host, RoleUI), "step %d", i)
	}
}
