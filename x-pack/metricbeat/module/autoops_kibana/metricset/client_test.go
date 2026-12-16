// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/metricbeat/mb"
	mbtest "github.com/elastic/beats/v7/metricbeat/mb/testing"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/transport"
)

// serve starts a server that answers the given paths and fails the test on any other.
func serve(t *testing.T, routes map[string]http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler, ok := routes[r.URL.Path]
		if !ok {
			t.Errorf("unexpected request %s", r.URL)
			http.Error(w, "unexpected path", http.StatusInternalServerError)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newClient(t *testing.T, hostURL string) *Client {
	t.Helper()
	c, err := NewClient(mbtest.NewTestModule(t, map[string]any{}), mb.HostData{SanitizedURI: hostURL}, logptest.NewTestingLogger(t, ""))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

func TestGetBuildsTheRequest(t *testing.T) {
	srv := serve(t, map[string]http.HandlerFunc{"/prefix/api/stats": func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		assert.True(t, ok)
		assert.Equal(t, "monitor", user)
		assert.Equal(t, "secret", password)
		assert.Equal(t, "extended=true&exclude_usage=true", r.URL.RawQuery)
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, "body")
	}})

	c, err := NewClient(mbtest.NewTestModule(t, map[string]any{}),
		mb.HostData{SanitizedURI: srv.URL + "/prefix/", User: "monitor", Password: "secret"}, logptest.NewTestingLogger(t, ""))
	require.NoError(t, err)
	t.Cleanup(c.Close)

	body, status, err := c.Get(t.Context(), "/api/stats", "extended=true&exclude_usage=true")
	require.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, status)
	assert.Equal(t, "body", string(body))
}

// userAgentModule is a test module with a User-Agent, as the modules of a
// running Beat have.
type userAgentModule struct {
	*mbtest.TestModule
	userAgent string
}

func (m userAgentModule) UserAgent() string { return m.userAgent }

func TestGetAppliesTheHTTPSettingsOfTheHelper(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("token-1\n"), 0o600))

	srv := serve(t, map[string]http.HandlerFunc{"/api/stats": func(_ http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Elastic-Metricbeat/test", r.Header.Get("User-Agent"))
		assert.Equal(t, "custom", r.Header.Get("X-Custom"))
		assert.Equal(t, "Bearer token-1", r.Header.Get("Authorization"))
	}})

	m := userAgentModule{
		TestModule: mbtest.NewTestModule(t, map[string]any{
			"headers":           map[string]any{"X-Custom": "custom"},
			"bearer_token_file": tokenFile,
		}),
		userAgent: "Elastic-Metricbeat/test",
	}
	c, err := NewClient(m, mb.HostData{SanitizedURI: srv.URL}, logptest.NewTestingLogger(t, ""))
	require.NoError(t, err)
	t.Cleanup(c.Close)

	_, status, err := c.Get(t.Context(), "/api/stats", "")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
}

func TestNewClientFailsOnAMissingBearerTokenFile(t *testing.T) {
	m := mbtest.NewTestModule(t, map[string]any{"bearer_token_file": filepath.Join(t.TempDir(), "missing")})
	_, err := NewClient(m, mb.HostData{SanitizedURI: "http://kibana"}, logptest.NewTestingLogger(t, ""))
	require.Error(t, err)
}

// timeoutRecorder is a dialer builder that records the connect timeout it is
// asked to make a dialer for.
type timeoutRecorder struct{ timeout time.Duration }

func (r *timeoutRecorder) Make(timeout time.Duration) (transport.Dialer, error) {
	r.timeout = timeout
	return transport.NetDialer(timeout), nil
}

func (*timeoutRecorder) String() string { return "recorder" }

func TestNewClientConnectTimeout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config map[string]any
		want   time.Duration
	}{
		{"default", map[string]any{}, 2 * time.Second},
		{"configured", map[string]any{"connect_timeout": "5s"}, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &timeoutRecorder{}
			c, err := NewClient(mbtest.NewTestModule(t, tc.config),
				mb.HostData{SanitizedURI: "http://kibana", Transport: recorder}, logptest.NewTestingLogger(t, ""))
			require.NoError(t, err)
			t.Cleanup(c.Close)
			assert.Equal(t, tc.want, recorder.timeout)
		})
	}
}

func TestGetBodyLimit(t *testing.T) {
	size := 0
	srv := serve(t, map[string]http.HandlerFunc{"/big": func(w http.ResponseWriter, _ *http.Request) {
		// No Content-Length: the limit has to hold for a streamed body.
		w.(http.Flusher).Flush()
		fmt.Fprint(w, strings.Repeat("x", size))
	}})
	c := newClient(t, srv.URL)

	size = maxResponseBytes
	body, _, err := c.Get(t.Context(), "/big", "")
	require.NoError(t, err)
	assert.Len(t, body, maxResponseBytes)

	size = maxResponseBytes + 1
	body, status, err := c.Get(t.Context(), "/big", "")
	require.ErrorIs(t, err, ErrResponseTooLarge)
	assert.Nil(t, body)
	assert.Equal(t, http.StatusOK, status)
	disposition, reason := Classify(err, status)
	assert.Equal(t, DispositionObservationUnavailable, disposition)
	assert.Equal(t, ReasonResponseTooLarge, reason)
}

// TestGetFailures checks that what the real transport returns classifies as
// intended.
func TestGetFailures(t *testing.T) {
	slow := serve(t, map[string]http.HandlerFunc{"/slow": func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}})
	unexpected := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request %s", r.URL) })
	closed := httptest.NewServer(unexpected)
	closed.Close()
	untrusted := httptest.NewTLSServer(unexpected)
	t.Cleanup(untrusted.Close)

	for _, tc := range []struct {
		name    string
		host    string
		path    string
		timeout time.Duration
		reason  Reason
	}{
		{"slow handler", slow.URL, "/slow", 200 * time.Millisecond, ReasonTimeout},
		// The deadline is generous so that the error comes from the transport:
		// on macOS and Windows verifying a certificate is slow.
		{"closed port", closed.URL, "/", 10 * time.Second, ReasonConnectionRefused},
		{"certificate of an unknown authority", untrusted.URL, "/", 10 * time.Second, ReasonTLS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()

			_, _, err := newClient(t, tc.host).Get(ctx, tc.path, "")
			require.Error(t, err)
			disposition, reason := Classify(err, 0)
			assert.Equal(t, DispositionObservationUnavailable, disposition)
			assert.Equal(t, tc.reason, reason)
		})
	}
}

func TestClassify(t *testing.T) {
	timeout := &url.Error{Op: "Get", URL: "http://kibana", Err: context.DeadlineExceeded}
	dns := &url.Error{Op: "Get", URL: "http://kibana", Err: &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", IsNotFound: true}}}
	dnsTimeout := &net.DNSError{Err: "i/o timeout", IsTimeout: true}

	for _, tc := range []struct {
		name        string
		err         error
		status      int
		disposition Disposition
		reason      Reason
	}{
		{"401", nil, 401, DispositionUnauthorized, ReasonHTTP401},
		{"403", nil, 403, DispositionUnauthorized, ReasonHTTP403},
		{"404", nil, 404, DispositionObservationUnavailable, ReasonHTTP404},
		{"other 4xx", nil, 429, DispositionObservationUnavailable, ReasonHTTP4xx},
		{"500", nil, 500, DispositionObservationUnavailable, ReasonHTTP5xx},
		{"503", nil, 503, DispositionObservationUnavailable, ReasonHTTP5xx},
		{"status below 400 that is not accepted", nil, 204, DispositionObservationUnavailable, ReasonDecodeError},
		{"timeout", timeout, 0, DispositionObservationUnavailable, ReasonTimeout},
		{"dns", dns, 0, DispositionObservationUnavailable, ReasonDNS},
		{"dns that timed out", dnsTimeout, 0, DispositionObservationUnavailable, ReasonDNS},
		{"unknown authority", x509.UnknownAuthorityError{}, 0, DispositionObservationUnavailable, ReasonTLS},
		{"wrong host name", x509.HostnameError{Host: "kibana"}, 0, DispositionObservationUnavailable, ReasonTLS},
		{"expired certificate", x509.CertificateInvalidError{Reason: x509.Expired}, 0, DispositionObservationUnavailable, ReasonTLS},
		{"too large", fmt.Errorf("GET: %w", ErrResponseTooLarge), 200, DispositionObservationUnavailable, ReasonResponseTooLarge},
		{"other transport error", errors.New("connection reset by peer"), 0, DispositionObservationUnavailable, ReasonConnectionRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disposition, reason := Classify(tc.err, tc.status)
			assert.Equal(t, tc.disposition, disposition)
			assert.Equal(t, tc.reason, reason)
		})
	}
}
