// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package graph

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/azuread/fetcher"
)

func TestDoRequest(t *testing.T) {
	oldDelay, oldMax := retryBaseDelay, maxRetryAfter
	retryBaseDelay, maxRetryAfter = time.Millisecond, 2*time.Second
	t.Cleanup(func() { retryBaseDelay, maxRetryAfter = oldDelay, oldMax })

	type response struct {
		status int
		header map[string]string
		body   string
		drop   bool // Close the connection without a response.
	}
	for _, test := range []struct {
		name        string
		responses   []response // Responses before a 200 response.
		wantReqs    int
		wantExpires int
		wantErr     error // The error the result must wrap, if any.
		wantFail    bool  // Whether the request fails.
		minElapsed  time.Duration
	}{
		{name: "ok", wantReqs: 1},
		{name: "server_error", responses: []response{{status: 500}, {status: 503}}, wantReqs: 3},
		{name: "bad_gateway", responses: []response{{status: 502}}, wantReqs: 2},
		// Trying again would get the same answer.
		{name: "not_implemented", responses: []response{{status: 501}}, wantReqs: 1, wantFail: true},
		{name: "server_error_then_not_implemented", responses: []response{{status: 500}, {status: 501}}, wantReqs: 2, wantFail: true},
		{name: "too_many_requests", responses: []response{{status: 429}}, wantReqs: 2},
		{name: "retry_after", responses: []response{{status: 429, header: map[string]string{"Retry-After": "1"}}}, wantReqs: 2, minElapsed: time.Second},
		{name: "unauthorized", responses: []response{{status: 401}}, wantReqs: 2, wantExpires: 1},
		{name: "unauthorized_twice", responses: []response{{status: 401}, {status: 401}}, wantReqs: 2, wantExpires: 2, wantFail: true},
		{name: "network_error", responses: []response{{drop: true}}, wantReqs: 2},
		{name: "inner_sync_state_not_found", responses: []response{{status: 400, body: `{"error":{"code":"badRequest","innerError":{"code":"syncStateNotFound"}}}`}}, wantReqs: 1, wantErr: fetcher.ErrDeltaExpired, wantFail: true},
		{name: "gone", responses: []response{{status: 410}}, wantReqs: 1, wantErr: fetcher.ErrDeltaExpired, wantFail: true},
		{name: "sync_state_not_found", responses: []response{{status: 400, body: `{"error":{"code":"syncStateNotFound"}}`}}, wantReqs: 1, wantErr: fetcher.ErrDeltaExpired, wantFail: true},
		{name: "bad_request", responses: []response{{status: 400, body: `{"error":{"code":"BadRequest"}}`}}, wantReqs: 1, wantFail: true},
		{name: "not_found", responses: []response{{status: 404}}, wantReqs: 1, wantFail: true},
		{name: "exhausted", responses: slices.Repeat([]response{{status: 500}}, maxRequestAttempts), wantReqs: maxRequestAttempts, wantFail: true},
		{name: "unavailable_retry_after", responses: []response{{status: 503, header: map[string]string{"Retry-After": "1"}}}, wantReqs: 2, minElapsed: time.Second},
		// The wait is capped at maxRetryAfter, so this does not wait an hour.
		{name: "retry_after_capped", responses: []response{{status: 429, header: map[string]string{"Retry-After": "3600"}}}, wantReqs: 2, minElapsed: 2 * time.Second},
		{name: "expired_token_other_status", responses: []response{{status: 404, body: `{"error":{"code":"SyncStateNotFound"}}`}}, wantReqs: 1, wantErr: fetcher.ErrDeltaExpired, wantFail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var (
				mu        sync.Mutex
				reqs      int
				responses = test.responses
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				reqs++
				if len(responses) == 0 {
					_, _ = w.Write([]byte("{}"))
					return
				}
				resp := responses[0]
				responses = responses[1:]
				if resp.drop {
					hj, ok := w.(http.Hijacker)
					if !ok {
						t.Error("response writer cannot be hijacked")
						return
					}
					conn, _, err := hj.Hijack()
					if err != nil {
						t.Errorf("hijack connection: %v", err)
						return
					}
					conn.Close()
					return
				}
				for k, v := range resp.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(resp.status)
				_, _ = w.Write([]byte(resp.body))
			}))
			defer srv.Close()

			auth := &countingAuth{}
			f := &graph{client: srv.Client(), logger: logptest.NewTestingLogger(t, ""), auth: auth}
			start := time.Now()
			// An uncapped Retry-After wait ends with the context.
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			body, err := f.doRequest(ctx, srv.URL+"/users/delta", nil)
			if elapsed := time.Since(start); elapsed < test.minElapsed {
				t.Errorf("doRequest took %v; want at least %v", elapsed, test.minElapsed)
			}
			if body != nil {
				_, _ = io.Copy(io.Discard, body)
				body.Close()
			}
			if (err != nil) != test.wantFail {
				t.Errorf("doRequest error = %v; want failure %t", err, test.wantFail)
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Errorf("doRequest error = %v; want it to wrap %v", err, test.wantErr)
			}
			mu.Lock()
			defer mu.Unlock()
			if reqs != test.wantReqs {
				t.Errorf("doRequest made %d requests; want %d", reqs, test.wantReqs)
			}
			if auth.expires != test.wantExpires {
				t.Errorf("doRequest expired the token %d times; want %d", auth.expires, test.wantExpires)
			}
		})
	}
}

// countingAuth is an authenticator that counts the times its token is
// expired.
type countingAuth struct {
	expires int
}

func (a *countingAuth) Token(context.Context) (string, error) { return "token", nil }
func (a *countingAuth) Expire()                               { a.expires++ }
func (a *countingAuth) SetLogger(*logp.Logger)                {}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		value  string
		want   time.Duration
		wantOK bool
	}{
		{value: "", wantOK: false},
		{value: "7", want: 7 * time.Second, wantOK: true},
		{value: now.Add(time.Minute).Format(http.TimeFormat), want: time.Minute, wantOK: true},
		{value: now.Add(-time.Minute).Format(http.TimeFormat), want: 0, wantOK: true},
		{value: "soon", wantOK: false},
		{value: "-1", wantOK: false},
		{value: "+5", wantOK: false},
		{value: "1.5", wantOK: false},
		// Too long to convert without overflow, so bounded.
		{value: "10000000000", want: time.Duration(math.MaxInt64).Truncate(time.Second), wantOK: true},
		{value: "100000000000000000000", want: math.MaxInt64, wantOK: true},
	} {
		got, ok := retryAfter(test.value, now)
		if got != test.want || ok != test.wantOK {
			t.Errorf("retryAfter(%q) = %v, %t; want %v, %t", test.value, got, ok, test.want, test.wantOK)
		}
	}
}

// TestDoRequestBudget checks that retries are limited by a budget that
// several requests share.
func TestDoRequestBudget(t *testing.T) {
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = old })

	var (
		mu   sync.Mutex
		reqs int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	f := &graph{client: srv.Client(), logger: logptest.NewTestingLogger(t, ""), auth: &countingAuth{}}
	budget := &retryBudget{limit: 2, window: time.Hour}
	for _, wantReqs := range []int{3, 1} { // Two retries, and then none.
		mu.Lock()
		reqs = 0
		mu.Unlock()
		_, err := f.doRequest(t.Context(), srv.URL+"/devices/id/registeredOwners", budget)
		if err == nil {
			t.Error("doRequest with a failing server succeeded")
		}
		mu.Lock()
		if reqs != wantReqs {
			t.Errorf("doRequest made %d requests; want %d", reqs, wantReqs)
		}
		mu.Unlock()
	}
}

// TestDoRequestBudgetUnauthorized checks that trying again with a new
// token after a 401 response does not need the budget.
func TestDoRequestBudgetUnauthorized(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reqs++
		if reqs == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()

	f := &graph{client: srv.Client(), logger: logptest.NewTestingLogger(t, ""), auth: &countingAuth{}}
	body, err := f.doRequest(t.Context(), srv.URL+"/devices/id/registeredOwners", &retryBudget{limit: 0, window: time.Hour})
	if err != nil {
		t.Fatalf("doRequest with a spent budget after a 401 response: %v", err)
	}
	body.Close()
	mu.Lock()
	defer mu.Unlock()
	if reqs != 2 {
		t.Errorf("doRequest made %d requests; want 2", reqs)
	}
}

// TestNewOwnershipBudget checks that the fetcher that New makes limits
// the retries of registered owner and user requests across all devices.
func TestNewOwnershipBudget(t *testing.T) {
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = old })

	ids := []string{
		"00000000-0000-4000-8000-0000000000d1",
		"00000000-0000-4000-8000-0000000000d2",
		"00000000-0000-4000-8000-0000000000d3",
	}
	var (
		mu        sync.Mutex
		ownerReqs int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/devices/delta") {
			var devices []map[string]string
			for _, id := range ids {
				devices = append(devices, map[string]string{"id": id})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"value": devices, "@odata.deltaLink": "delta"})
			return
		}
		mu.Lock()
		ownerReqs++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg, err := config.NewConfigFrom(map[string]any{"api_endpoint": srv.URL})
	if err != nil {
		t.Fatalf("make config: %v", err)
	}
	f, err := New(t.Context(), "test", cfg, logptest.NewTestingLogger(t, ""), &countingAuth{}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	devices, _, err := f.Devices(t.Context(), "")
	if err != nil {
		t.Fatalf("Devices: %v", err)
	}
	if len(devices) != len(ids) {
		t.Errorf("Devices returned %d devices; want %d", len(devices), len(ids))
	}
	mu.Lock()
	defer mu.Unlock()
	// A first attempt for the owners and the users of each device, and
	// the retries that the budget allows, fewer than they would make
	// without it.
	if want := 2*len(ids) + ownershipRetryLimit; ownerReqs != want {
		t.Errorf("registered owner and user requests = %d; want %d", ownerReqs, want)
	}
}

// TestRetryBudgetWindow checks that retries older than the window no
// longer count against the budget.
func TestRetryBudgetWindow(t *testing.T) {
	start := time.Now()
	b := &retryBudget{limit: 2, window: 5 * time.Minute}
	for i := range 2 {
		if !b.take(start.Add(time.Duration(i) * time.Minute)) {
			t.Fatalf("budget refused retry %d of 2", i+1)
		}
	}
	if b.take(start.Add(2 * time.Minute)) {
		t.Error("budget allowed a retry after spending the limit")
	}
	if !b.take(start.Add(5*time.Minute + time.Second)) {
		t.Error("budget refused a retry once the oldest left the window")
	}
}

// TestNewTimeout checks that Graph requests time out by default.
func TestNewTimeout(t *testing.T) {
	cfg, err := config.NewConfigFrom(map[string]any{})
	if err != nil {
		t.Fatalf("make config: %v", err)
	}
	f, err := New(t.Context(), "test", cfg, logptest.NewTestingLogger(t, ""), &countingAuth{}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	impl, ok := f.(*graph)
	if !ok {
		t.Fatalf("New returned a %T; want *graph", f)
	}
	if got, want := impl.client.Timeout, 90*time.Second; got != want {
		t.Errorf("client timeout = %v; want %v", got, want)
	}
}
