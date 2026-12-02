// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package azure

import (
	"errors"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/monitor/armmonitor"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func strPtr(s string) *string { return &s }

// fetchTestMetricSet returns a MetricSet whose client lists the given resources and maps
// one metric definition to each of them.
func fetchTestMetricSet(t *testing.T, service *MockService, resourceIDs ...string) *MetricSet {
	t.Helper()
	client := NewMockClient(logptest.NewTestingLogger(t, ""))
	client.Config = resourceQueryConfig
	client.AzureMonitorService = service

	var resources []*armresources.GenericResourceExpanded
	for _, id := range resourceIDs {
		resources = append(resources, &armresources.GenericResourceExpanded{
			ID: strPtr(id), Name: strPtr(id), Location: strPtr("westeurope"), Type: strPtr("Microsoft.Test/things"),
		})
	}
	service.On("GetResourceDefinitions", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(resources, nil)

	mapMetrics := func(_ *Client, resources []*armresources.GenericResourceExpanded, _ ResourceConfig) ([]Metric, error) {
		var metrics []Metric
		for _, r := range resources {
			metrics = append(metrics, Metric{
				ResourceId:    *r.ID,
				ResourceSubId: *r.ID,
				Namespace:     "Microsoft.Test/things",
				Names:         []string{"Requests"},
				Aggregations:  "Total",
				TimeGrain:     "PT5M",
			})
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

		err := fetch(m, newFetchReporter())

		require.Error(t, err)
		assert.False(t, errors.As(err, &mb.PartialMetricsError{}), "an empty resource list must not be reported as partial")
		assert.Contains(t, err.Error(), "no resources were found")
	})

	t.Run("all resources failing returns an error", func(t *testing.T) {
		service := &MockService{}
		service.On("GetMetricValues", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "", errors.New("401 Unauthorized"))
		m := fetchTestMetricSet(t, service, "res-1", "res-2")

		err := fetch(m, newFetchReporter())

		require.Error(t, err)
		assert.False(t, errors.As(err, &mb.PartialMetricsError{}), "all resources failing must not be reported as partial")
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

		err := fetch(m, newFetchReporter())

		require.Error(t, err)
		assert.True(t, errors.As(err, &mb.PartialMetricsError{}), "some resources failing must be reported as partial")
		assert.Contains(t, err.Error(), "1 of 2 resources")
		assert.Contains(t, err.Error(), "429 Too Many Requests")
	})

	t.Run("no failures returns no error", func(t *testing.T) {
		service := &MockService{}
		service.On("GetMetricValues", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]armmonitor.Metric{}, "PT5M", nil)
		m := fetchTestMetricSet(t, service, "res-1", "res-2")

		assert.NoError(t, fetch(m, newFetchReporter()))
	})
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
