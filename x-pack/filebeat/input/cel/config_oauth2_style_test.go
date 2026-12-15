// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package cel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

// tokenRequest is what a token endpoint saw in one request.
type tokenRequest struct {
	basic  bool // The request had HTTP Basic credentials.
	params bool // The request had client_id and client_secret in its form.
}

// styleServer is a token endpoint that can refuse one of the ways of sending
// client credentials, and an API that requires the token.
type styleServer struct {
	rejectBasic  bool
	rejectParams bool

	mu       sync.Mutex
	requests []tokenRequest
}

func (s *styleServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api" {
		if r.Header.Get("Authorization") != "Bearer token-value" {
			w.WriteHeader(http.StatusUnauthorized)
		}
		return
	}
	err := r.ParseForm()
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_, _, basic := r.BasicAuth()
	got := tokenRequest{basic: basic, params: r.PostForm.Get("client_id") != "" && r.PostForm.Get("client_secret") != ""}
	s.mu.Lock()
	s.requests = append(s.requests, got)
	s.mu.Unlock()
	if (got.basic && s.rejectBasic) || (got.params && s.rejectParams) || (!got.basic && !got.params) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token-value", "token_type": "Bearer", "expires_in": 3600})
}

func TestOAuth2AuthStyle(t *testing.T) {
	tests := []struct {
		name         string
		style        string
		rejectBasic  bool
		rejectParams bool
		user         string // Set for the password grant.
		want         []tokenRequest
		wantFail     bool // The token request is expected to fail.
	}{
		{
			name:        "in_params_with_basic_rejected",
			style:       "in_params",
			rejectBasic: true,
			want:        []tokenRequest{{params: true}},
		},
		{
			name:         "in_header_with_params_rejected",
			style:        "in_header",
			rejectParams: true,
			want:         []tokenRequest{{basic: true}},
		},
		{
			// An explicit in_header must not fall back to the body, which
			// auto_detect does.
			name:        "in_header_with_basic_rejected",
			style:       "in_header",
			rejectBasic: true,
			want:        []tokenRequest{{basic: true}},
			wantFail:    true,
		},
		{
			name:        "default_tries_header_first",
			style:       "",
			rejectBasic: true,
			want:        []tokenRequest{{basic: true}, {params: true}},
		},
		{
			name:        "auto_detect_tries_header_first",
			style:       "auto_detect",
			rejectBasic: true,
			want:        []tokenRequest{{basic: true}, {params: true}},
		},
		{
			name:        "password_grant_in_params_with_basic_rejected",
			style:       "in_params",
			rejectBasic: true,
			user:        "user",
			want:        []tokenRequest{{params: true}},
		},
		{
			name:        "password_grant_in_header_with_basic_rejected",
			style:       "in_header",
			rejectBasic: true,
			user:        "user",
			want:        []tokenRequest{{basic: true}},
			wantFail:    true,
		},
		{
			name:         "password_grant_in_header_with_params_rejected",
			style:        "in_header",
			rejectParams: true,
			user:         "user",
			want:         []tokenRequest{{basic: true}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := &styleServer{rejectBasic: test.rejectBasic, rejectParams: test.rejectParams}
			srv := httptest.NewServer(s)
			defer srv.Close()

			secret := "client-secret-value"
			o := &oAuth2Config{
				AuthStyle:    test.style,
				ClientID:     "client-id",
				ClientSecret: &secret,
				TokenURL:     srv.URL + "/token",
			}
			if test.user != "" {
				o.User = test.user
				o.Password = "user-password"
			}
			err := o.Validate()
			if err != nil {
				t.Fatalf("unexpected error from Validate: %v", err)
			}
			// The password grant fetches its token when the client is made,
			// and the client credentials grant when the first request is sent.
			status, err := apiStatus(t, o, srv.URL+"/api")
			switch {
			case test.wantFail && err == nil:
				t.Errorf("request succeeded with status %d; want a token error", status)
			case !test.wantFail && err != nil:
				t.Fatalf("unexpected error from request: %v", err)
			case !test.wantFail && status != http.StatusOK:
				t.Errorf("API status = %d; want %d", status, http.StatusOK)
			}

			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.requests) != len(test.want) {
				t.Fatalf("token requests = %+v; want %+v", s.requests, test.want)
			}
			for i, want := range test.want {
				if s.requests[i] != want {
					t.Errorf("token request %d = %+v; want %+v", i, s.requests[i], want)
				}
			}
		})
	}
}

// apiStatus makes a request to url with the client that o makes, and returns
// the status of the response.
func apiStatus(t *testing.T, o *oAuth2Config, url string) (int, error) {
	t.Helper()
	cli, err := o.client(t.Context(), http.DefaultClient, logptest.NewTestingLogger(t, ""))
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("unexpected error from NewRequestWithContext: %v", err)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func TestOAuth2AuthStyleValidate(t *testing.T) {
	secret := "client-secret-value"
	tests := []struct {
		name     string
		style    string
		provider oAuth2Provider
		federate bool
		wantErr  string
	}{
		{name: "unset"},
		{name: "in_header", style: "in_header"},
		{name: "in_params", style: "in_params"},
		{name: "auto_detect", style: "auto_detect"},
		{name: "unknown_style", style: "in_body", wantErr: `unsupported auth_style "in_body"`},
		{name: "unknown_provider_is_reported_by_validate", style: "in_params", provider: "foo", wantErr: `unknown provider "foo"`},
		{name: "azure_provider_allowed", style: "in_params", provider: "azure"},
		{name: "azure_cloud_connectors_rejected", style: "in_params", provider: "azure", federate: true, wantErr: "auth_style cannot be used with azure.use_cloud_connectors"},
		{name: "google_provider_rejected", style: "in_params", provider: "google", wantErr: `auth_style cannot be used with the "google" provider`},
		{name: "box_provider_rejected", style: "in_params", provider: "box", wantErr: `auth_style cannot be used with the "box" provider`},
		{name: "okta_provider_rejected", style: "in_header", provider: "okta", wantErr: `auth_style cannot be used with the "okta" provider`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := oAuth2Config{ //nolint:gosec // fake credential in a test
				AuthStyle:               test.style,
				Provider:                test.provider,
				AzureUseCloudConnectors: test.federate,
				ClientID:                "id",
				ClientSecret:            &secret,
				TokenURL:                "https://example.com/token",
			}
			if test.provider == "azure" {
				cfg.TokenURL = ""
				cfg.AzureTenantID = "tenant"
			}
			if test.provider == "google" || test.provider == "okta" || test.provider == "box" {
				// The error for the style is reported before the provider's own checks.
				cfg.TokenURL, cfg.ClientID, cfg.ClientSecret = "", "", nil
			}
			err := cfg.Validate()
			switch {
			case test.wantErr == "" && err != nil:
				t.Errorf("unexpected error from Validate: %v", err)
			case test.wantErr != "" && err == nil:
				t.Errorf("Validate() = nil; want error containing %q", test.wantErr)
			case test.wantErr != "" && !strings.Contains(err.Error(), test.wantErr):
				t.Errorf("Validate() = %q; want error containing %q", err, test.wantErr)
			}
		})
	}
}

func TestOAuth2AuthStyleUnpack(t *testing.T) {
	tests := []struct {
		name      string
		yaml      string
		wantStyle string
		wantErr   string
	}{
		{
			name: "nested_block",
			yaml: `
oauth2:
  auth_style: in_params
  client.id: id
  client.secret: client-secret-value
  token_url: https://example.com/token
`,
			wantStyle: "in_params",
		},
		{
			name: "dotted_keys",
			yaml: `
oauth2.auth_style: in_header
oauth2.client.id: id
oauth2.client.secret: client-secret-value
oauth2.token_url: https://example.com/token
`,
			wantStyle: "in_header",
		},
		{
			name: "unset",
			yaml: `
oauth2:
  client.id: id
  client.secret: client-secret-value
  token_url: https://example.com/token
`,
		},
		{
			name: "unknown_style",
			yaml: `
oauth2:
  auth_style: in_body
  client.id: id
  client.secret: client-secret-value
  token_url: https://example.com/token
`,
			wantErr: `unsupported auth_style "in_body"`,
		},
		{
			name: "google_provider",
			yaml: `
oauth2:
  provider: google
  auth_style: in_params
`,
			wantErr: `auth_style cannot be used with the "google" provider`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, err := conf.NewConfigWithYAML([]byte(test.yaml), "")
			if err != nil {
				t.Fatalf("unexpected error from NewConfigWithYAML: %v", err)
			}
			var cfg authConfig
			err = c.Unpack(&cfg)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("Unpack() = %v; want error containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error from Unpack: %v", err)
			}
			if cfg.OAuth2 == nil {
				t.Fatal("oauth2 config was not unpacked")
			}
			if cfg.OAuth2.AuthStyle != test.wantStyle {
				t.Errorf("AuthStyle = %q; want %q", cfg.OAuth2.AuthStyle, test.wantStyle)
			}
		})
	}
}
