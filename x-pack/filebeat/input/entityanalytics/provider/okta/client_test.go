// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package okta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-retryablehttp"

	"github.com/elastic/beats/v7/libbeat/common"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/transport/tlscommon"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/okta/internal/okta"
)

// TestNewClientRetries checks which failed requests the client retries.
// API requests are not retried on a 429 response, which the request loop
// handles by waiting for the rate limit to reset. Token requests are.
func TestNewClientRetries(t *testing.T) {
	for _, test := range []struct {
		name       string
		auth       string // "token", "secret" or "jwk"
		token      []int  // Statuses of the token responses before success.
		api        []int  // Statuses of the API responses before success.
		wantStatus int
		wantTokens int
		wantAPI    int
	}{
		{name: "token_server_error", auth: "token", api: []int{500}, wantStatus: 200, wantAPI: 2},
		{name: "token_too_many_requests", auth: "token", api: []int{429}, wantStatus: 429, wantAPI: 1},
		{name: "token_retries_exhausted", auth: "token", api: []int{500, 500, 500, 500}, wantStatus: 500, wantAPI: 4},
		{name: "secret_server_error", auth: "secret", api: []int{500}, wantStatus: 200, wantTokens: 1, wantAPI: 2},
		{name: "secret_too_many_requests", auth: "secret", api: []int{429}, wantStatus: 429, wantTokens: 1, wantAPI: 1},
		{name: "secret_token_errors", auth: "secret", token: []int{500, 429}, wantStatus: 200, wantTokens: 3, wantAPI: 1},
		{name: "jwk_token_errors", auth: "jwk", token: []int{503, 429}, wantStatus: 200, wantTokens: 3, wantAPI: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var (
				mu         sync.Mutex
				tokens     int
				apiReqs    int
				tokenFails = test.token
				apiFails   = test.api
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.URL.Path == "/token" {
					tokens++
					if len(tokenFails) != 0 {
						w.WriteHeader(tokenFails[0])
						tokenFails = tokenFails[1:]
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token", "token_type": "Bearer", "expires_in": 3600})
					return
				}
				apiReqs++
				if len(apiFails) != 0 {
					w.WriteHeader(apiFails[0])
					apiFails = apiFails[1:]
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			cfg := testRetryConfig()
			switch test.auth {
			case "secret":
				cfg.OAuth2 = &oAuth2Config{ClientID: "client", ClientSecret: "secret", Scopes: []string{"okta.users.read"}, TokenURL: srv.URL + "/token"}
			case "jwk":
				cfg.OAuth2 = &oAuth2Config{ClientID: "client", Scopes: []string{"okta.users.read"}, TokenURL: srv.URL + "/token", OktaJWKJSON: common.JSONBlob(testOktaJWKJSON)}
			}
			cli, err := newClient(t.Context(), cfg, logptest.NewTestingLogger(t, ""))
			if err != nil {
				t.Fatalf("newClient: %v", err)
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/users", nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			resp, err := cli.Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != test.wantStatus {
				t.Errorf("request status = %d; want %d", resp.StatusCode, test.wantStatus)
			}
			mu.Lock()
			defer mu.Unlock()
			if tokens != test.wantTokens {
				t.Errorf("token requests made = %d; want %d", tokens, test.wantTokens)
			}
			if apiReqs != test.wantAPI {
				t.Errorf("API requests made = %d; want %d", apiReqs, test.wantAPI)
			}
		})
	}
}

// TestNewClientJWKTokenErrorIsLazy checks that a token endpoint that fails
// does not stop the client being made, so that the failure fails a sync,
// which is retried, and not the input. An unusable key is still reported
// at once.
func TestNewClientJWKTokenErrorIsLazy(t *testing.T) {
	var (
		mu     sync.Mutex
		tokens int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	cfg := testRetryConfig()
	cfg.OAuth2 = &oAuth2Config{ClientID: "client", Scopes: []string{"okta.users.read"}, TokenURL: srv.URL + "/token", OktaJWKJSON: common.JSONBlob(testOktaJWKJSON)}
	cli, err := newClient(t.Context(), cfg, logptest.NewTestingLogger(t, ""))
	if err != nil {
		t.Fatalf("newClient with a failing token endpoint: %v", err)
	}
	mu.Lock()
	if tokens != 0 {
		t.Errorf("newClient made %d token requests; want 0", tokens)
	}
	mu.Unlock()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/users", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := cli.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Error("request with a failing token endpoint succeeded")
	}

	cfg.OAuth2.OktaJWKJSON = common.JSONBlob(`{"kty":"RSA","n":1}`)
	_, err = newClient(t.Context(), cfg, logptest.NewTestingLogger(t, ""))
	if err == nil {
		t.Error("newClient with an unusable key succeeded")
	}
}

// TestRateLimitWaitsForReset checks that an API request that gets a 429
// response through the client waits before it is tried again: until the
// reset that X-Rate-Limit-Reset gives, even with a fixed rate limit, or for
// a backoff when the response has no rate limit headers. The fixed limit
// lets a request through every 100ms, so it does not make the wait itself.
func TestRateLimitWaitsForReset(t *testing.T) {
	for _, test := range []struct {
		name    string
		headers bool // Whether the 429 response has rate limit headers.
	}{
		{name: "reset_header", headers: true},
		{name: "no_headers", headers: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				apiReqs int
			)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				apiReqs++
				if apiReqs == 1 {
					if test.headers {
						w.Header().Set("X-Rate-Limit-Limit", "600")
						w.Header().Set("X-Rate-Limit-Remaining", "0")
						// Two seconds ahead, so that the reset is at least a second
						// after the Date header, which is written later.
						w.Header().Set("X-Rate-Limit-Reset", fmt.Sprint(time.Now().Add(2*time.Second).Unix()))
					}
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `[{"id":"user-1"}]`)
			}))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("parse server URL: %v", err)
			}

			cfg := testRetryConfig()
			cfg.Request.Transport.TLS = &tlscommon.Config{VerificationMode: tlscommon.VerifyNone}
			limit := 600
			cfg.LimitFixed = &limit
			log := logptest.NewTestingLogger(t, "")
			cli, err := newClient(t.Context(), cfg, log)
			if err != nil {
				t.Fatalf("newClient: %v", err)
			}
			lim := okta.NewRateLimiter(cfg.LimitWindow, cfg.LimitFixed)

			start := time.Now()
			users, _, err := okta.GetUserDetails(t.Context(), cli, u.Host, "token", "", nil, okta.OmitNone, lim, log)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("GetUserDetails: %v", err)
			}
			if len(users) != 1 {
				t.Errorf("GetUserDetails returned %d users; want 1", len(users))
			}
			// The reset is at least a second after the response's Date,
			// and the backoff starts at a second.
			if elapsed < time.Second {
				t.Errorf("GetUserDetails took %v; want at least 1s for the wait after the 429", elapsed)
			}
			mu.Lock()
			defer mu.Unlock()
			if apiReqs != 2 {
				t.Errorf("API requests made = %d; want 2", apiReqs)
			}
		})
	}
}

// TestNewClientTokenRetryBudget checks that the retries of token requests
// share a budget, so that a failing token endpoint is not retried in full
// for each API request.
func TestNewClientTokenRetryBudget(t *testing.T) {
	var (
		mu     sync.Mutex
		tokens int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/token" {
			tokens++
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		t.Errorf("unexpected API request without a token")
	}))
	defer srv.Close()

	cfg := testRetryConfig()
	cfg.OAuth2 = &oAuth2Config{ClientID: "client", ClientSecret: "secret", Scopes: []string{"okta.users.read"}, TokenURL: srv.URL + "/token"}
	cli, err := newClient(t.Context(), cfg, logptest.NewTestingLogger(t, ""))
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}

	// Enough API requests for their token retries to exceed the budget.
	calls := tokenRetryLimit/(*cfg.Request.Retry.MaxAttempts) + 2
	for range calls {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/users", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := cli.Do(req)
		if err == nil {
			resp.Body.Close()
			t.Fatal("request with a failing token endpoint succeeded")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	// One first attempt for each API request, and the budget of retries.
	if want := calls + tokenRetryLimit; tokens != want {
		t.Errorf("token requests made = %d; want %d", tokens, want)
	}
}

// TestNewClientEnrichRetryBudget checks that the retries of enrichment
// requests share a budget, and that other API requests are retried in full.
func TestNewClientEnrichRetryBudget(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs++
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	cfg := testRetryConfig()
	cfg.OktaToken = "token"
	cli, err := newClient(t.Context(), cfg, logptest.NewTestingLogger(t, ""))
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	attempts := *cfg.Request.Retry.MaxAttempts
	do := func(ctx context.Context) int {
		mu.Lock()
		reqs = 0
		mu.Unlock()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/users/user-1/groups", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		resp.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		return reqs
	}

	// Enough enrichment requests for their retries to exceed the budget.
	enrich := enrichmentContext(t.Context())
	calls := enrichRetryLimit/attempts + 2
	var total int
	for range calls {
		total += do(enrich)
	}
	// One first attempt for each request, and the budget of retries.
	if want := calls + enrichRetryLimit; total != want {
		t.Errorf("enrichment requests made = %d; want %d", total, want)
	}
	if got, want := do(t.Context()), 1+attempts; got != want {
		t.Errorf("other requests made = %d; want %d", got, want)
	}
}

// TestRetryBudget checks that a client with a retry budget stops retrying
// when the budget is spent, and that a failed last attempt spends nothing.
func TestRetryBudget(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs++
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	wait := time.Millisecond
	budget := &retryBudget{limit: 3, window: time.Hour}
	for _, test := range []struct {
		attempts int // max_attempts, the retries allowed for each request.
		wantReqs int
	}{
		{attempts: 1, wantReqs: 2}, // One retry spent; the check after the last attempt spends nothing.
		{attempts: 5, wantReqs: 3}, // The other two retries spent.
		{attempts: 5, wantReqs: 1}, // No retries left.
	} {
		retry := retryConfig{MaxAttempts: &test.attempts, WaitMin: &wait, WaitMax: &wait}
		cli := retryingClient(srv.Client(), retry, retryablehttp.DefaultRetryPolicy, allRequests(budget), logptest.NewTestingLogger(t, ""))
		mu.Lock()
		reqs = 0
		mu.Unlock()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		resp.Body.Close()
		mu.Lock()
		if reqs != test.wantReqs {
			t.Errorf("requests made with max_attempts %d = %d; want %d", test.attempts, reqs, test.wantReqs)
		}
		mu.Unlock()
	}
}

// TestRetryBudgetWindow checks that retries older than the window no
// longer count against the budget.
func TestRetryBudgetWindow(t *testing.T) {
	start := time.Now()
	b := &retryBudget{limit: 2, window: 5 * time.Minute}
	b.spend(start)
	b.spend(start.Add(time.Minute))
	if b.available(start.Add(2 * time.Minute)) {
		t.Error("budget available after spending the limit")
	}
	if !b.available(start.Add(5*time.Minute + time.Second)) {
		t.Error("budget not available once the oldest retry left the window")
	}
}

// testRetryConfig returns the default configuration with short retry waits.
func testRetryConfig() conf {
	cfg := defaultConfig()
	wait := time.Millisecond
	attempts := 3
	cfg.Request.Retry = retryConfig{MaxAttempts: &attempts, WaitMin: &wait, WaitMax: &wait}
	return cfg
}
