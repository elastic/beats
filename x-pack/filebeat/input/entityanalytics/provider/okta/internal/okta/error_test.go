// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package okta

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

// TestGetDetailsErrorStatus checks that the error for a failed response
// includes its status, with the Okta error or the start of the body.
func TestGetDetailsErrorStatus(t *testing.T) {
	long := strings.Repeat("x", 300)
	for _, test := range []struct {
		name     string
		status   int
		body     string
		want     string
		wantOkta bool // Whether the error wraps an *Error.
	}{
		{name: "okta_error", status: 403, body: `{"errorSummary":"You do not have permission."}`, want: "403 Forbidden: you do not have permission", wantOkta: true},
		{name: "not_json", status: 502, body: "<html>bad gateway</html>", want: "502 Bad Gateway: <html>bad gateway</html>"},
		{name: "empty_object", status: 500, body: "{}", want: "500 Internal Server Error: {}"},
		{name: "empty", status: 503, body: "", want: "503 Service Unavailable: empty response body"},
		{name: "long", status: 500, body: long, want: "500 Internal Server Error: " + long[:256] + " (truncated)"},
		{name: "long_multibyte", status: 500, body: "x" + strings.Repeat("é", 200), want: "500 Internal Server Error: x" + strings.Repeat("é", 127) + " (truncated)"},
		{name: "long_invalid_utf8", status: 500, body: "\xff" + long, want: "500 Internal Server Error: " + long[:255] + " (truncated)"},
		{name: "undecodable_success", status: 200, body: `{"profile":{"email":"user@example.com"`, want: "200 OK: decode response: unexpected end of JSON input"},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("parse server URL: %v", err)
			}

			_, _, err = GetUserGroupDetails(t.Context(), srv.Client(), u.Host, "token", "user-1", NewRateLimiter(time.Minute, nil), logptest.NewTestingLogger(t, ""))
			if err == nil {
				t.Fatal("GetUserGroupDetails succeeded; want an error")
			}
			if got := err.Error(); got != test.want {
				t.Errorf("GetUserGroupDetails error = %q; want %q", got, test.want)
			}
			var e *Error
			if got := errors.As(err, &e); got != test.wantOkta {
				t.Errorf("GetUserGroupDetails error wraps an *Error = %t; want %t", got, test.wantOkta)
			}
		})
	}
}
