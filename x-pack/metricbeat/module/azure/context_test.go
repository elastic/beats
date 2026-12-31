// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package azure

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/monitor/armmonitor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

// The metric metricsets must receive the fetch context, so stopping the
// metricset cancels the Azure calls in flight.
var _ mb.ReportingMetricSetV2WithContext = (*MetricSet)(nil)

// staticCredential returns a token without calling Azure.
type staticCredential struct{}

func (staticCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// transportFunc adapts a function to policy.Transporter.
type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

// stallingTransport never answers: it returns only when the request context ends.
func stallingTransport(started chan<- struct{}) transportFunc {
	return func(req *http.Request) (*http.Response, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
}

// throttlingTransport answers every request with 429 and a long Retry-After.
func throttlingTransport(answered chan<- struct{}) transportFunc {
	return func(req *http.Request) (*http.Response, error) {
		select {
		case answered <- struct{}{}:
		default:
		}
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": []string{"600"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"TooManyRequests"}}`)),
			Request:    req,
		}, nil
	}
}

func newTestService(t *testing.T, transport policy.Transporter) *MonitorService {
	t.Helper()
	config := Config{SubscriptionId: "00000000-0000-0000-0000-000000000000"}
	options := policy.ClientOptions{
		Transport: transport,
		// Disable the SDK retries so the tests exercise only the module's own waits.
		Retry: policy.RetryOptions{MaxRetries: -1},
	}
	service, err := newService(config, staticCredential{}, options, logptest.NewTestingLogger(t, ""))
	require.NoError(t, err)
	return service
}

// returnsAfterCancel runs call, cancels its context once signal fires and
// returns the error of call, failing the test if call does not return.
func returnsAfterCancel(t *testing.T, signal <-chan struct{}, call func(ctx context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- call(ctx) }()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the transport")
	}
	cancel()

	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not return after the context was canceled")
		return nil
	}
}

func TestMonitorServiceStopsWhenContextIsCanceled(t *testing.T) {
	t.Run("stalled metric values request", func(t *testing.T) {
		started := make(chan struct{}, 1)
		service := newTestService(t, stallingTransport(started))

		err := returnsAfterCancel(t, started, func(ctx context.Context) error {
			_, _, err := service.GetMetricValues(ctx, "/subscriptions/s/resourceGroups/g/providers/Microsoft.Test/things/a",
				"Microsoft.Test/things", "PT5M", "2026-01-01T00:00:00Z/2026-01-01T00:05:00Z", []string{"Requests"}, "Total", "")
			return err
		})

		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("stalled resource listing", func(t *testing.T) {
		started := make(chan struct{}, 1)
		service := newTestService(t, stallingTransport(started))

		err := returnsAfterCancel(t, started, func(ctx context.Context) error {
			_, err := service.GetResourceDefinitions(ctx, nil, nil, "", "resourceType eq 'Microsoft.Test/things'")
			return err
		})

		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("wait for Retry-After while listing metric definitions", func(t *testing.T) {
		answered := make(chan struct{}, 1)
		service := newTestService(t, throttlingTransport(answered))

		err := returnsAfterCancel(t, answered, func(ctx context.Context) error {
			_, err := service.GetMetricDefinitionsWithRetry(ctx, "/subscriptions/s/resourceGroups/g/providers/Microsoft.Test/things/a", "Microsoft.Test/things")
			return err
		})

		assert.ErrorIs(t, err, context.Canceled)
	})
}

type contextKey struct{}

func TestFetchPassesContextToService(t *testing.T) {
	ctx := context.WithValue(context.Background(), contextKey{}, "fetch")

	service := &MockService{}
	service.On("GetMetricValues", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]armmonitor.Metric{}, "PT5M", nil)
	m := fetchTestMetricSet(t, service, "res-1")

	require.NoError(t, m.Fetch(ctx, newFetchReporter()))

	seen := service.Contexts()
	require.NotEmpty(t, seen)
	for _, c := range seen {
		assert.Equal(t, "fetch", c.Value(contextKey{}), "every Azure call must run with the fetch context")
	}
}
