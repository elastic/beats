// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package azure

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/monitor/armmonitor"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

// fetchTestMetricSet returns a MetricSet whose client lists the given resources and maps
// one metric definition to each of them.
func fetchTestMetricSet(t *testing.T, service *MockService, resourceIDs ...string) *MetricSet {
	t.Helper()
	return fetchTestMetricSetWithNamespaces(t, service, []string{"Microsoft.Test/things"}, resourceIDs...)
}

// fetchTestMetricSetWithNamespaces returns a MetricSet whose client lists the given
// resources and maps one metric definition per namespace to each of them. No namespaces
// means the mapper skips every metric, as it does with `ignore_unsupported: true`.
func fetchTestMetricSetWithNamespaces(t *testing.T, service *MockService, namespaces []string, resourceIDs ...string) *MetricSet {
	t.Helper()
	client := NewMockClient(logptest.NewTestingLogger(t, ""))
	client.Config = resourceQueryConfig
	client.AzureMonitorService = service

	var resources []*armresources.GenericResourceExpanded
	for _, id := range resourceIDs {
		resources = append(resources, &armresources.GenericResourceExpanded{
			ID: new(id), Name: new(id), Location: new("westeurope"), Type: new("Microsoft.Test/things"),
		})
	}
	service.On("GetResourceDefinitions", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(resources, nil)

	mapMetrics := func(_ context.Context, _ *Client, resources []*armresources.GenericResourceExpanded, _ ResourceConfig) ([]Metric, error) {
		var metrics []Metric
		for _, r := range resources {
			for _, namespace := range namespaces {
				metrics = append(metrics, Metric{
					ResourceId:    *r.ID,
					ResourceSubId: *r.ID,
					Namespace:     namespace,
					Names:         []string{"Requests"},
					Aggregations:  "Total",
					TimeGrain:     "PT5M",
				})
			}
		}
		return metrics, nil
	}
	return &MetricSet{Client: client, MapMetrics: mapMetrics}
}

func newFetchReporter() *MockReporterV2 {
	r := &MockReporterV2{}
	r.On("Error", mock.Anything).Return(true)
	r.On("Event", mock.Anything).Return(true)
	return r
}

func TestFetchStatus(t *testing.T) {
	t.Run("no resources found returns an error", func(t *testing.T) {
		m := fetchTestMetricSet(t, &MockService{})

		err := fetch(t.Context(), m, newFetchReporter())

		require.Error(t, err)
		assert.NotErrorAs(t, err, new(mb.PartialMetricsError), "an empty resource list must not be reported as partial")
		assert.Contains(t, err.Error(), "no resources were found")
	})

	t.Run("all resources failing returns an error", func(t *testing.T) {
		service := &MockService{}
		service.On("GetMetricValues", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "", errors.New("401 Unauthorized"))
		m := fetchTestMetricSet(t, service, "res-1", "res-2")

		err := fetch(t.Context(), m, newFetchReporter())

		require.Error(t, err)
		assert.NotErrorAs(t, err, new(mb.PartialMetricsError), "all resources failing must not be reported as partial")
		assert.Contains(t, err.Error(), "2 of 2 resources")
		assert.Contains(t, err.Error(), "401 Unauthorized")
	})

	t.Run("some resources failing returns a partial metrics error", func(t *testing.T) {
		service := &MockService{}
		service.On("GetMetricValues", "res-1", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "", errors.New("429 Too Many Requests"))
		service.On("GetMetricValues", "res-2", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "PT5M", nil)
		m := fetchTestMetricSet(t, service, "res-1", "res-2")

		err := fetch(t.Context(), m, newFetchReporter())

		require.Error(t, err)
		assert.ErrorAs(t, err, new(mb.PartialMetricsError), "some resources failing must be reported as partial")
		assert.Contains(t, err.Error(), "1 of 2 resources")
		assert.Contains(t, err.Error(), "429 Too Many Requests")
	})

	t.Run("resources found but every metric skipped returns no error", func(t *testing.T) {
		// With `ignore_unsupported: true` the mapper can skip every configured
		// metric of a resource that was found. That is not a failure.
		m := fetchTestMetricSetWithNamespaces(t, &MockService{}, nil, "res-1")

		assert.NoError(t, fetch(t.Context(), m, newFetchReporter()))
	})

	t.Run("failure while the other resource is not due returns an error", func(t *testing.T) {
		service := &MockService{}
		service.On("GetMetricValues", "res-1", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "", errors.New("401 Unauthorized"))
		service.On("GetMetricValues", "res-2", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "PT5M", nil).Once()
		m := fetchTestMetricSet(t, service, "res-1", "res-2")

		// First fetch: res-2 succeeds, so the failure of res-1 is partial.
		err := fetch(t.Context(), m, newFetchReporter())
		require.Error(t, err)
		assert.ErrorAs(t, err, new(mb.PartialMetricsError), "a failure next to a successful query must be reported as partial")

		// Second fetch: res-2 is not due (PT5M time grain), so no query succeeds.
		err = fetch(t.Context(), m, newFetchReporter())
		require.Error(t, err)
		assert.NotErrorAs(t, err, new(mb.PartialMetricsError), "a failure next to a skipped resource must not be reported as partial")
		assert.Contains(t, err.Error(), "401 Unauthorized")
		service.AssertExpectations(t)
	})

	t.Run("success then failure for the same resource returns a partial metrics error", func(t *testing.T) {
		service := &MockService{}
		service.On("GetMetricValues", "res-1", "Microsoft.Test/ok", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "PT5M", nil)
		service.On("GetMetricValues", "res-1", "Microsoft.Test/failing", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "", errors.New("500 Internal Server Error"))
		m := fetchTestMetricSetWithNamespaces(t, service, []string{"Microsoft.Test/ok", "Microsoft.Test/failing"}, "res-1")

		err := fetch(t.Context(), m, newFetchReporter())

		require.Error(t, err)
		assert.ErrorAs(t, err, new(mb.PartialMetricsError), "a resource with one successful query must be reported as partial")
		assert.Contains(t, err.Error(), "1 of 1 resources")
		assert.Contains(t, err.Error(), "500 Internal Server Error")
	})

	t.Run("no failures returns no error", func(t *testing.T) {
		service := &MockService{}
		service.On("GetMetricValues", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "PT5M", nil)
		m := fetchTestMetricSet(t, service, "res-1", "res-2")

		assert.NoError(t, fetch(t.Context(), m, newFetchReporter()))
	})
}

func TestFetchKeepsCachedResourcesWhenRefreshFails(t *testing.T) {
	resources := []*armresources.GenericResourceExpanded{{
		ID: new("res-1"), Name: new("res-1"), Location: new("westeurope"), Type: new("Microsoft.Test/things"),
	}}
	service := &MockService{}
	service.On("GetResourceDefinitions", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(resources, nil).Once()
	service.On("GetResourceDefinitions", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]*armresources.GenericResourceExpanded(nil), errors.New("503 Service Unavailable")).Once()
	service.On("GetMetricValues", "res-1", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]armmonitor.Metric{}, "PT5M", nil).Twice()

	m := fetchTestMetricSet(t, &MockService{}, "res-1")
	m.Client.AzureMonitorService = service
	m.Client.ResourceConfigurations.RefreshInterval = time.Hour

	// First fetch: discovery succeeds and the metric values are collected.
	require.NoError(t, fetch(t.Context(), m, newFetchReporter()), "the first fetch must succeed")

	// Second fetch: the refresh interval has expired and listing the resources fails.
	m.Client.ResourceConfigurations.lastUpdate.Time = time.Time{}
	err := fetch(t.Context(), m, newFetchReporter())
	assert.ErrorContains(t, err, "503 Service Unavailable", "a failed refresh must be reported")

	// Third fetch: before the refresh interval expires again, with the metrics due,
	// the cached resources and metric definitions must still be queried.
	m.Client.MetricRegistry = NewMetricRegistry(m.Client.Log)
	assert.NoError(t, fetch(t.Context(), m, newFetchReporter()), "a failed refresh must not drop the cached resources")
	assert.Len(t, m.Client.Resources, 1, "the cached resources must be kept after a failed refresh")

	service.AssertExpectations(t)
}

func TestNewServiceSetsTryTimeout(t *testing.T) {
	config := Config{
		ClientId:       "client-id",
		ClientSecret:   "client-secret",
		TenantId:       "00000000-0000-0000-0000-000000000000",
		SubscriptionId: "00000000-0000-0000-0000-000000000000",
	}
	service, err := NewService(config, logptest.NewTestingLogger(t, ""))
	require.NoError(t, err)

	assert.Equal(t, defaultTryTimeout, service.clientOptions.Retry.TryTimeout,
		"every Azure client must time out a stalled request instead of waiting forever")
}
