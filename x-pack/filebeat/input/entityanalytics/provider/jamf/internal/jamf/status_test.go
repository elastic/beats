// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jamf

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestTokenIsValidFor(t *testing.T) {
	const grace = time.Minute
	for _, test := range []struct {
		name    string
		expires time.Duration // From now.
		want    bool
	}{
		{name: "expires_after_grace", expires: 2 * grace, want: true},
		{name: "expires_within_grace", expires: grace / 2, want: false},
		{name: "expired", expires: -grace / 2, want: false},
	} {
		tok := Token{Token: "token", Expires: time.Now().Add(test.expires)}
		if got := tok.IsValidFor(grace); got != test.want {
			t.Errorf("%s: IsValidFor(%v) = %t; want %t", test.name, grace, got, test.want)
		}
	}
}

// TestStatusErrors checks that a failed or empty response is an error that
// includes its status, for the token and computers endpoints.
func TestStatusErrors(t *testing.T) {
	long := strings.Repeat("x", 300)
	for _, test := range []struct {
		name     string
		status   int
		body     string
		want     string
		wantJamf bool // Whether the error wraps an *Error.
	}{
		{name: "forbidden_empty", status: 403, body: "", want: "403 Forbidden: empty response body"},
		{name: "jamf_error", status: 401, body: `{"httpStatus":401,"errors":[{"code":"INVALID_TOKEN","description":"Unauthorized"}]}`, want: "401 Unauthorized: error http status: 401: code=INVALID_TOKEN description=Unauthorized", wantJamf: true},
		{name: "not_json", status: 502, body: "<html>bad gateway</html>", want: "502 Bad Gateway: <html>bad gateway</html>"},
		{name: "long", status: 500, body: long, want: "500 Internal Server Error: " + long[:256] + " (truncated)"},
		{name: "long_multibyte", status: 500, body: "x" + strings.Repeat("é", 200), want: "500 Internal Server Error: x" + strings.Repeat("é", 127) + " (truncated)"},
		{name: "long_invalid_utf8", status: 500, body: "\xff" + long, want: "500 Internal Server Error: " + long[:255] + " (truncated)"},
		{name: "success_empty", status: 200, body: "", want: "200 OK: empty response body"},
	} {
		for _, call := range []struct {
			name string
			fn   func(ctx context.Context, cli *http.Client, tenant string) error
		}{
			{name: "token", fn: func(ctx context.Context, cli *http.Client, tenant string) error {
				_, err := GetToken(ctx, cli, tenant, "user", "pass")
				return err
			}},
			{name: "computers", fn: func(ctx context.Context, cli *http.Client, tenant string) error {
				tok := Token{Token: "token", Expires: time.Now().Add(time.Hour)}
				_, err := GetComputers(ctx, cli, tenant, tok, nil)
				return err
			}},
		} {
			t.Run(test.name+"_"+call.name, func(t *testing.T) {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(test.status)
					_, _ = w.Write([]byte(test.body))
				}))
				defer srv.Close()
				u, err := url.Parse(srv.URL)
				if err != nil {
					t.Fatalf("parse server URL: %v", err)
				}

				err = call.fn(t.Context(), srv.Client(), u.Host)
				if err == nil {
					t.Fatalf("%s succeeded; want an error", call.name)
				}
				if got := err.Error(); got != test.want {
					t.Errorf("%s error = %q; want %q", call.name, got, test.want)
				}
				var e *Error
				if got := errors.As(err, &e); got != test.wantJamf {
					t.Errorf("%s error wraps an *Error = %t; want %t", call.name, got, test.wantJamf)
				}
			})
		}
	}
}
