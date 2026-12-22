// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobtestcol

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/collector/client"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/extension/extensionmiddleware"
)

// RoutingType is the routing middleware's type in a collector configuration.
var RoutingType = component.MustNewType("beats_job_test_routing")

// Route is one request the routing middleware sent.
type Route struct {
	Endpoint string
	APIKey   string
	Path     string
}

// Routes records the requests the routing middleware sent, for a test to
// inspect.
type Routes struct {
	mu      sync.Mutex
	routes  []Route
	delay   time.Duration
	delayed int
}

// Delay makes every request from now on wait d before it is sent, or until
// its context ends, as a slow destination would.
func (r *Routes) Delay(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.delay = d
}

// Delayed is how many requests have started waiting because of Delay.
func (r *Routes) Delayed() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.delayed
}

func (r *Routes) startDelay() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.delay > 0 {
		r.delayed++
	}
	return r.delay
}

// All returns every request routed so far.
func (r *Routes) All() []Route {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Route(nil), r.routes...)
}

func (r *Routes) add(route Route) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, route)
}

// NewRoutingFactory returns the factory of a client middleware that sends
// each exporter request to the destination in its client metadata, as the
// worker's managed_inputs_routing extension does, and records it in routes.
func NewRoutingFactory(routes *Routes) extension.Factory {
	return extension.NewFactory(
		RoutingType,
		func() component.Config { return &struct{}{} },
		func(context.Context, extension.Settings, component.Config) (extension.Extension, error) {
			return &routing{routes: routes}, nil
		},
		component.StabilityLevelDevelopment,
	)
}

type routing struct {
	routes *Routes
}

var _ extensionmiddleware.HTTPClient = (*routing)(nil)

func (*routing) Start(context.Context, component.Host) error { return nil }
func (*routing) Shutdown(context.Context) error              { return nil }

func (r *routing) GetHTTPRoundTripper(context.Context) (extensionmiddleware.WrapHTTPRoundTripperFunc, error) {
	return func(_ context.Context, base http.RoundTripper) (http.RoundTripper, error) {
		return &roundTripper{base: base, routes: r.routes}, nil
	}, nil
}

type roundTripper struct {
	base   http.RoundTripper
	routes *Routes
}

// RoundTrip refuses a request without its destination in its client
// metadata, as the worker does, so a job whose metadata was lost fails.
func (rt *roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	md := client.FromContext(req.Context()).Metadata
	endpoint := first(md.Get(MetadataKeyDestinationEndpoint))
	if endpoint == "" {
		return nil, fmt.Errorf("missing %q in client metadata; cannot route request", MetadataKeyDestinationEndpoint)
	}
	apiKey := first(md.Get(MetadataKeyDestinationAPIKey))
	if apiKey == "" {
		return nil, fmt.Errorf("missing %q in client metadata; refusing to send unauthenticated", MetadataKeyDestinationAPIKey)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("destination endpoint: %w", err)
	}

	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = u.Scheme, u.Host
	out.URL.Path = strings.TrimRight(u.Path, "/") + req.URL.Path
	out.URL.RawPath = ""
	out.Host = ""
	out.Header.Set("Authorization", "ApiKey "+apiKey)
	rt.routes.add(Route{Endpoint: endpoint, APIKey: apiKey, Path: out.URL.Path})
	if d := rt.routes.startDelay(); d > 0 {
		select {
		case <-time.After(d):
		case <-req.Context().Done():
			err = req.Context().Err()
		}
	}
	var resp *http.Response
	if err == nil {
		resp, err = rt.base.RoundTrip(out)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = timeoutNotRetried{err}
	}
	return resp, err
}

// timeoutNotRetried marks a request that timed out so that the exporter does
// not retry it, as the worker does: the exporter retries every error but
// context.Canceled, and a destination that never answers would otherwise hold
// a stopping collector for every attempt.
type timeoutNotRetried struct{ err error }

func (e timeoutNotRetried) Error() string { return e.err.Error() }

func (e timeoutNotRetried) Unwrap() []error { return []error{e.err, context.Canceled} }

func first(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}
