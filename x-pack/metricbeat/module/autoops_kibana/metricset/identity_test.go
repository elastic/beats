// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"cmp"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "_meta", "test", name))
	require.NoError(t, err)
	return string(body)
}

// answer serves body with the status on /api/status.
func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func TestIdentity(t *testing.T) {
	boundary := time.Now().Truncate(bucketInterval)

	for _, tc := range []struct {
		name        string
		file        string // fixture that is the body, else body is
		body        string
		status      int
		info        InstanceInfo
		version     string
		disposition Disposition
		reason      Reason
	}{
		{file: "status.healthy.8.0.1.json", status: 200, version: "8.0.1",
			info: InstanceInfo{UUID: "4057f231-3adc-48e4-a24e-ba028afaa522", Name: "61b41dd85512"}},
		{file: "status.healthy.8.7.1.json", status: 200, version: "8.7.1",
			info: InstanceInfo{UUID: "9fe16a17-ae3e-4a6d-9e9f-5441152d3808", Name: "a95553e448b7"}},
		{file: "status.healthy.9.6.0.json", status: 200, version: "9.6.0",
			info: InstanceInfo{UUID: "a252256e-7484-45cc-87d5-5d5b4aca459d", Name: "77b805d2e1e4"}},
		{file: "status.redacted.9.6.0.json", status: 200, disposition: DispositionUnauthorized, reason: ReasonRedactedResponse},
		{file: "status.unauthorized.8.0.1.json", status: 401, disposition: DispositionUnauthorized, reason: ReasonHTTP401},
		{file: "status.unauthorized.8.7.1.json", status: 401, disposition: DispositionUnauthorized, reason: ReasonHTTP401},
		{file: "status.degraded.8.0.1.json", status: 503, disposition: DispositionObservationUnavailable, reason: ReasonHTTP5xx},
		{file: "status.degraded.8.7.1.json", status: 503, disposition: DispositionObservationUnavailable, reason: ReasonHTTP5xx},
		{file: "status.degraded.9.6.0.json", status: 503, disposition: DispositionObservationUnavailable, reason: ReasonHTTP5xx},
		{name: "503 that has an identity", status: 503, body: `{"name":"kb","uuid":"abc","version":{"number":"8.7.1"}}`,
			version: "8.7.1", info: InstanceInfo{UUID: "abc", Name: "kb"}},
		{name: "503 that is not JSON", status: 503, body: "Kibana server is not ready yet",
			disposition: DispositionObservationUnavailable, reason: ReasonHTTP5xx},
		{name: "200 that is not JSON", status: 200, body: "<html>",
			disposition: DispositionObservationUnavailable, reason: ReasonDecodeError},
		{name: "200 with a version that is not semver", status: 200, body: `{"uuid":"abc","version":{"number":"latest"}}`,
			disposition: DispositionObservationUnavailable, reason: ReasonDecodeError},
	} {
		t.Run(cmp.Or(tc.file, tc.name), func(t *testing.T) {
			body := tc.body
			if tc.file != "" {
				body = fixture(t, tc.file)
			}
			srv := serve(t, map[string]http.HandlerFunc{"/api/status": answer(tc.status, body)})

			info, err := new(HostState).Identity(t.Context(), newClient(t, srv.URL), boundary)

			if tc.reason != "" {
				var failure *IdentityError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, tc.disposition, failure.Disposition)
				assert.Equal(t, tc.reason, failure.Reason)
				assert.Equal(t, InstanceInfo{}, info)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.info.UUID, info.UUID)
			assert.Equal(t, tc.info.Name, info.Name)
			assert.Equal(t, tc.version, info.Version.String())
		})
	}
}

func TestIdentitySixCallersMakeOneRequest(t *testing.T) {
	var calls atomic.Int32
	srv := serve(t, map[string]http.HandlerFunc{"/api/status": func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		// Long enough for the other callers to queue behind this request.
		time.Sleep(100 * time.Millisecond)
		answer(200, fixture(t, "status.healthy.8.7.1.json"))(w, r)
	}})
	c := newClient(t, srv.URL)
	state := new(HostState)
	boundary := time.Now().Truncate(bucketInterval)

	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			info, err := state.Identity(t.Context(), c, boundary)
			assert.NoError(t, err)
			assert.Equal(t, "9fe16a17-ae3e-4a6d-9e9f-5441152d3808", info.UUID)
		})
	}
	wg.Wait()

	assert.EqualValues(t, 1, calls.Load())
}

func TestIdentityTwoPortsKeepTwoIdentities(t *testing.T) {
	a := serve(t, map[string]http.HandlerFunc{"/api/status": answer(200, fixture(t, "status.healthy.8.0.1.json"))})
	b := serve(t, map[string]http.HandlerFunc{"/api/status": answer(200, fixture(t, "status.healthy.9.6.0.json"))})
	boundary := time.Now().Truncate(bucketInterval)

	infoA, err := new(HostState).Identity(t.Context(), newClient(t, a.URL), boundary)
	require.NoError(t, err)
	infoB, err := new(HostState).Identity(t.Context(), newClient(t, b.URL), boundary)
	require.NoError(t, err)

	assert.Equal(t, "4057f231-3adc-48e4-a24e-ba028afaa522", infoA.UUID)
	assert.Equal(t, "a252256e-7484-45cc-87d5-5d5b4aca459d", infoB.UUID)
}

func TestIdentityCachesAFailureForItsBoundary(t *testing.T) {
	var calls atomic.Int32
	var available atomic.Bool
	srv := serve(t, map[string]http.HandlerFunc{"/api/status": func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if available.Load() {
			answer(200, fixture(t, "status.healthy.9.6.0.json"))(w, r)
			return
		}
		answer(503, fixture(t, "status.degraded.9.6.0.json"))(w, r)
	}})
	c := newClient(t, srv.URL)
	state := new(HostState)
	boundary := time.Now().Truncate(bucketInterval)

	for range 3 {
		_, err := state.Identity(t.Context(), c, boundary)
		var failure *IdentityError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, ReasonHTTP5xx, failure.Reason)
	}
	assert.EqualValues(t, 1, calls.Load(), "the failure is cached for its boundary")

	// Kibana recovers, but nothing is requested until the next boundary.
	available.Store(true)
	_, err := state.Identity(t.Context(), c, boundary)
	require.Error(t, err)
	assert.EqualValues(t, 1, calls.Load())

	next := boundary.Add(bucketInterval)
	for range 3 {
		info, err := state.Identity(t.Context(), c, next)
		require.NoError(t, err)
		assert.Equal(t, "a252256e-7484-45cc-87d5-5d5b4aca459d", info.UUID)
	}
	assert.EqualValues(t, 2, calls.Load(), "the success is requested once and cached for its boundary")
}

func TestIdentityLevels(t *testing.T) {
	boundary := time.Now().Truncate(bucketInterval)

	for _, tc := range []struct {
		name          string
		file          string // fixture that is the body, else body is
		body          string
		status        int
		overall       string
		elasticsearch string
	}{
		{file: "status.healthy.8.0.1.json", status: 200, overall: "available", elasticsearch: "available"},
		{file: "status.healthy.8.7.1.json", status: 200, overall: "available", elasticsearch: "available"},
		{file: "status.healthy.8.8.2.json", status: 200, overall: "available", elasticsearch: "available"},
		{file: "status.healthy.9.6.0.json", status: 200, overall: "available", elasticsearch: "available"},
		{name: "503 that has an identity", status: 503, overall: "critical", elasticsearch: "unavailable",
			body: `{"uuid":"abc","version":{"number":"8.7.1"},"status":{"overall":{"level":"critical"},"core":{"elasticsearch":{"level":"unavailable"}}}}`},
		{name: "no levels", status: 200, body: `{"uuid":"abc","version":{"number":"7.17.29"}}`},
	} {
		t.Run(cmp.Or(tc.file, tc.name), func(t *testing.T) {
			body := tc.body
			if tc.file != "" {
				body = fixture(t, tc.file)
			}
			srv := serve(t, map[string]http.HandlerFunc{"/api/status": answer(tc.status, body)})

			info, err := new(HostState).Identity(t.Context(), newClient(t, srv.URL), boundary)

			require.NoError(t, err)
			assert.Equal(t, tc.overall, info.OverallLevel)
			assert.Equal(t, tc.elasticsearch, info.ElasticsearchLevel)
		})
	}
}
