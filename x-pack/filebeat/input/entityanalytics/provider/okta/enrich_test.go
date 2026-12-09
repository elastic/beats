// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package okta

import (
	"cmp"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/okta/internal/okta"
)

// TestAddUserMetadataFailureKeepsStored checks that a failed enrichment
// request keeps the user's stored metadata of that kind, unless it was not
// found, and that the other kinds are updated.
func TestAddUserMetadataFailureKeepsStored(t *testing.T) {
	// The responses the server gives when a request does not fail.
	responses := map[string]string{
		"/groups":      `[{"id":"new-group"}]`,
		"/factors":     `[{"id":"new-factor"}]`,
		"/roles":       `[{"id":"role-1","role":"custom-1","type":"CUSTOM"}]`,
		"/devices":     `[{"id":"new-device"}]`,
		"/permissions": `{"permissions":[{"label":"new-permission"}]}`,
	}
	// The metadata the user has once each kind of request fails, by the
	// kind of metadata. Each kind but the failing one is updated.
	for _, test := range []struct {
		fail   string
		status int // The status of the failure; zero means 500.
		want   map[string]string
	}{
		{fail: "/groups", want: map[string]string{"group": "old-group", "factor": "new-factor", "role": "role-1", "permission": "new-permission", "device": "new-device"}},
		{fail: "/factors", want: map[string]string{"group": "new-group", "factor": "old-factor", "role": "role-1", "permission": "new-permission", "device": "new-device"}},
		{fail: "/roles", want: map[string]string{"group": "new-group", "factor": "new-factor", "role": "old-role", "permission": "old-permission", "device": "new-device"}},
		{fail: "/permissions", want: map[string]string{"group": "new-group", "factor": "new-factor", "role": "role-1", "permission": "old-permission", "device": "new-device"}},
		{fail: "/devices", want: map[string]string{"group": "new-group", "factor": "new-factor", "role": "role-1", "permission": "new-permission", "device": "old-device"}},
		{fail: "/groups", status: http.StatusNotFound, want: map[string]string{"group": "", "factor": "new-factor", "role": "role-1", "permission": "new-permission", "device": "new-device"}},
		{fail: "/permissions", status: http.StatusNotFound, want: map[string]string{"group": "new-group", "factor": "new-factor", "role": "role-1", "permission": "", "device": "new-device"}},
	} {
		name := strings.TrimPrefix(test.fail, "/")
		if test.status != 0 {
			name += "_" + strconv.Itoa(test.status)
		}
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for suffix, body := range responses {
					if !strings.HasSuffix(r.URL.Path, suffix) {
						continue
					}
					if suffix == test.fail {
						w.WriteHeader(cmp.Or(test.status, http.StatusInternalServerError))
						_, _ = w.Write([]byte(`{"errorSummary":"server error"}`))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(body))
					return
				}
				t.Errorf("unexpected request for %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("parse server URL: %v", err)
			}

			p := &oktaInput{
				cfg: conf{
					OktaDomain: u.Host,
					OktaToken:  "token",
					EnrichWith: []string{"groups", "factors", "roles", "perms", "devices"},
				},
				client: srv.Client(),
				lim:    okta.NewRateLimiter(time.Minute, nil),
				logger: logptest.NewTestingLogger(t, ""),
			}
			state := &stateStore{users: map[string]*User{"user-1": {
				User:    okta.User{ID: "user-1"},
				Groups:  []okta.Group{{ID: "old-group"}},
				Factors: []okta.Factor{{ID: "old-factor"}},
				Roles:   []okta.Role{{ID: "old-role", RoleID: "custom-1", Type: "CUSTOM", Permissions: []okta.Permission{{Label: "old-permission"}}}},
				Devices: []okta.Device{{ID: "old-device"}},
			}}}

			su := p.addUserMetadata(t.Context(), okta.User{ID: "user-1"}, state, map[string][]okta.Permission{})

			got := map[string]string{}
			if len(su.Groups) == 1 {
				got["group"] = su.Groups[0].ID
			}
			if len(su.Factors) == 1 {
				got["factor"] = su.Factors[0].ID
			}
			if len(su.Roles) == 1 {
				got["role"] = su.Roles[0].ID
				if len(su.Roles[0].Permissions) == 1 {
					got["permission"] = su.Roles[0].Permissions[0].Label
				}
			}
			if len(su.Devices) == 1 {
				got["device"] = su.Devices[0].ID
			}
			for kind, want := range test.want {
				if got[kind] != want {
					t.Errorf("addUserMetadata %s = %q; want %q", kind, got[kind], want)
				}
			}
		})
	}
}

// TestAddUserMetadataEnrichmentContext checks that enrichment requests are
// made with the context that puts their retries under the enrichment
// budget.
func TestAddUserMetadataEnrichmentContext(t *testing.T) {
	var reqs atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	wait := time.Millisecond
	attempts := 3
	retry := retryConfig{MaxAttempts: &attempts, WaitMin: &wait, WaitMax: &wait}
	// A spent budget, so that an enrichment request is not retried.
	budget := &retryBudget{limit: 0, window: time.Hour}
	p := &oktaInput{
		cfg: conf{
			OktaDomain: u.Host,
			OktaToken:  "token",
			EnrichWith: []string{"groups"},
		},
		client: retryingClient(srv.Client(), retry, retryUnlessRateLimited, enrichmentRequests(budget), logptest.NewTestingLogger(t, "")),
		lim:    okta.NewRateLimiter(time.Minute, nil),
		logger: logptest.NewTestingLogger(t, ""),
	}
	state := &stateStore{users: map[string]*User{}}
	p.addUserMetadata(t.Context(), okta.User{ID: "user-1"}, state, map[string][]okta.Permission{})
	if got := reqs.Load(); got != 1 {
		t.Errorf("group requests made = %d; want 1, with no retries", got)
	}
}
