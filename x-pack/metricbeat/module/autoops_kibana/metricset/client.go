// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"

	"github.com/elastic/beats/v7/metricbeat/helper"
	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/transport/httpcommon"
)

// maxResponseBytes bounds the memory one response can take. A larger body is a
// fault, not a payload to truncate.
const maxResponseBytes = 4 << 20

// ErrResponseTooLarge is returned by Client.Get when the body exceeds maxResponseBytes.
var ErrResponseTooLarge = errors.New("response body exceeds the size limit")

// Client makes the GET requests of one Kibana host.
type Client struct {
	http      *http.Client
	transport *http.Transport
	base      *url.URL
	user      string
	password  string
}

// NewClient builds a client for the host from the module config, the same way
// the stock kibana module does: credentials come from the host data and the
// `ssl.*` settings from the config. It does no I/O.
func NewClient(m mb.Module, h mb.HostData, l *logp.Logger) (*Client, error) {
	base, err := url.Parse(h.SanitizedURI)
	if err != nil {
		return nil, fmt.Errorf("invalid host %q: %w", h.SanitizedURI, err)
	}

	cfg := helper.Config{Transport: httpcommon.DefaultHTTPTransportSettings()}
	if err := m.UnpackConfig(&cfg); err != nil {
		return nil, err
	}

	c := &Client{base: base, user: h.User, password: h.Password}
	// The transport is kept because the client wraps it in round trippers and
	// only the transport can close its idle connections.
	c.http, err = cfg.Transport.Client(
		httpcommon.WithLogger(l),
		httpcommon.WithTransportFunc(func(t *http.Transport) { c.transport = t }),
	)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Get requests the path of the host and returns the body and the HTTP status.
// The request ends with ctx, is never retried, and its body is read up to
// maxResponseBytes: a longer one gives ErrResponseTooLarge.
func (c *Client) Get(ctx context.Context, path, rawQuery string) ([]byte, int, error) {
	u := c.base.JoinPath(path)
	u.RawQuery = rawQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	if c.user != "" || c.password != "" {
		req.SetBasicAuth(c.user, c.password)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	// httpcommon.ReadAllWithLimit would cut a body without Content-Length at
	// the limit and report no error.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if len(body) > maxResponseBytes {
		return nil, resp.StatusCode, ErrResponseTooLarge
	}
	return body, resp.StatusCode, nil
}

// Close closes the idle connections of the client.
func (c *Client) Close() {
	c.transport.CloseIdleConnections()
}

// Classify returns the disposition and reason to report for a request that
// failed: err is the error of Client.Get, or nil with the HTTP status when the
// status is the failure. A transport error that is not a timeout, a DNS or a
// certificate error is reported as a refused connection, and the 404 of a Task
// Manager endpoint on a process of unknown role is for MetricSet.GetJSON to turn
// into role_not_applicable.
func Classify(err error, status int) (Disposition, Reason) {
	if err != nil {
		var dnsErr *net.DNSError
		var netErr net.Error
		switch {
		case errors.Is(err, ErrResponseTooLarge):
			return DispositionObservationUnavailable, ReasonResponseTooLarge
		case errors.As(err, &dnsErr):
			return DispositionObservationUnavailable, ReasonDNS
		case isTLSError(err):
			return DispositionObservationUnavailable, ReasonTLS
		// context.DeadlineExceeded and the client timeout are net.Errors too.
		case errors.As(err, &netErr) && netErr.Timeout():
			return DispositionObservationUnavailable, ReasonTimeout
		}
		return DispositionObservationUnavailable, ReasonConnectionRefused
	}

	switch {
	case status == http.StatusUnauthorized:
		return DispositionUnauthorized, ReasonHTTP401
	case status == http.StatusForbidden:
		return DispositionUnauthorized, ReasonHTTP403
	case status == http.StatusNotFound:
		return DispositionObservationUnavailable, ReasonHTTP404
	case status >= 500:
		return DispositionObservationUnavailable, ReasonHTTP5xx
	case status >= 400:
		return DispositionObservationUnavailable, ReasonHTTP4xx
	}
	// A status below 400 that the caller does not accept.
	return DispositionObservationUnavailable, ReasonDecodeError
}

// isTLSError reports a certificate the TLS dialer of Beats rejected.
func isTLSError(err error) bool {
	var (
		unknownCA x509.UnknownAuthorityError
		hostname  x509.HostnameError
		invalid   x509.CertificateInvalidError
	)
	return errors.As(err, &unknownCA) || errors.As(err, &hostname) || errors.As(err, &invalid)
}
