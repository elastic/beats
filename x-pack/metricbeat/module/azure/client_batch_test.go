// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package azure

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/monitor/query/azmetrics"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

var count = azmetrics.MetricUnit("Count")

func mockConcurrentMapResourceMetrics(_ context.Context, client *BatchClient, resources []*armresources.GenericResourceExpanded, resourceConfig ResourceConfig, wg *sync.WaitGroup) {
}

func TestInitResourcesForBatch(t *testing.T) {
	logger := logptest.NewTestingLogger(t, "")
	t.Run("return error when no resource options defined", func(t *testing.T) {
		client := NewMockBatchClient(logger)
		err := client.InitResources(t.Context(), mockConcurrentMapResourceMetrics)
		assert.Error(t, err, "no resource options defined")
	})
	t.Run("return error failed to retrieve resources", func(t *testing.T) {
		client := NewMockBatchClient(logger)
		client.Config = resourceQueryConfig
		m := &MockService{}
		m.On("GetResourceDefinitions", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([]*armresources.GenericResourceExpanded{}, errors.New("invalid resource query"))
		client.AzureMonitorService = m
		mr := MockReporterV2{}
		mr.On("Error", mock.Anything).Return(true)
		err := client.InitResources(t.Context(), mockConcurrentMapResourceMetrics)
		assert.Error(t, err, "failed to retrieve resources: invalid resource query")
		m.AssertExpectations(t)
	})
	t.Run("does not panic when all resource configs return an empty list", func(t *testing.T) {
		client := NewMockBatchClient(logger)
		client.Config = resourceQueryConfig
		m := &MockService{}
		// empty list + nil error: the "no resources of this type exist" path
		m.On("GetResourceDefinitions", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([]*armresources.GenericResourceExpanded{}, nil)
		client.AzureMonitorService = m

		err := client.InitResources(t.Context(), mockConcurrentMapResourceMetrics)
		require.NoError(t, err)

		// The closer goroutine launched by InitResources runs asynchronously and
		// will panic on close(nil) if the channels were never initialized.
		time.Sleep(100 * time.Millisecond)
	})
}

func TestGetMetricsInBatch(t *testing.T) {
	logger := logptest.NewTestingLogger(t, "")
	client := NewMockBatchClient(logger)
	client.Config = resourceIDConfig

	t.Run("return no error when no metric values are returned but log and send event", func(t *testing.T) {

		criteria := ResDefGroupingCriteria{
			Namespace:      "namespace",
			SubscriptionID: "subscription",
			Location:       "West Europe",
			Names:          strings.Join([]string{"TotalRequests", "Capacity"}, ","),
			TimeGrain:      "PT1M",
			Dimensions:     getDimensionKey([]Dimension{{Name: "location", Value: "West Europe"}}),
		}
		metrics := []Metric{
			{
				Namespace:    "namespace",
				Names:        []string{"TotalRequests", "Capacity"},
				Aggregations: "Average,Total",
				Dimensions:   []Dimension{{Name: "location", Value: "West Europe"}},
			},
		}

		groupedMetrics := map[ResDefGroupingCriteria][]Metric{
			criteria: metrics,
		}
		referenceTime := time.Now().UTC().Truncate(time.Second)
		client.ResourceConfigurations = ConcurrentResourceConfig{
			MetricDefinitions: MetricDefinitions{
				Update: true,
				Metrics: map[string][]Metric{
					"resourceId1": {
						{
							Namespace:    "namespace",
							Names:        []string{"TotalRequests", "Capacity"},
							Aggregations: "Average,Total",
							Dimensions:   []Dimension{{Name: "location", Value: "West Europe"}},
						},
					},
				},
			},
		}
		m := &MockService{}
		m.On("QueryResources", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().
			Return([]azmetrics.MetricData{}, errors.New("invalid parameters or no metrics found"))
		client.AzureMonitorService = m
		mr := MockReporterV2{}
		mr.On("Error", mock.Anything).Return(true)
		results := client.GetMetricsInBatch(t.Context(), groupedMetrics, referenceTime, &mr)
		assert.Empty(t, results, "expected no metric values when QueryResources returns an error")
		m.AssertExpectations(t)
	})

	t.Run("multiple aggregation types", func(t *testing.T) {
		client := NewMockBatchClient(logger)
		criteria := ResDefGroupingCriteria{
			Namespace:      "Microsoft.EventHub/Namespaces",
			SubscriptionID: "subscription",
			Location:       "West Europe",
			Names:          strings.Join([]string{"ActiveConnections"}, ","),
			TimeGrain:      "PT1M",
			Dimensions:     getDimensionKey([]Dimension{{Name: "location", Value: "West Europe"}}),
		}
		metricsDef := []Metric{
			{
				Namespace:    "Microsoft.EventHub/Namespaces",
				Names:        []string{"ActiveConnections"},
				Aggregations: "Maximum,Minimum,Average",
				Dimensions:   []Dimension{{Name: "location", Value: "West Europe"}},
			},
		}

		groupedMetrics := map[ResDefGroupingCriteria][]Metric{
			criteria: metricsDef,
		}
		referenceTime := time.Now().UTC()
		m := &MockService{}
		metrics := []azmetrics.Metric{
			{
				ID: new("test"),
				Name: &azmetrics.LocalizableString{
					Value:          new("ActiveConnections"),
					LocalizedValue: new("Active Connections"),
				},
				TimeSeries: []azmetrics.TimeSeriesElement{
					{
						Data: []azmetrics.MetricValue{
							{
								Average:   new(1.0),
								Maximum:   new(2.0),
								Minimum:   new(3.0),
								TimeStamp: new(time.Now()),
							},
						},
					},
				},
				Type:               new("Microsoft.Insights/metrics"),
				Unit:               &count,
				DisplayDescription: new("Total Active Connections for Microsoft.EventHub."),
				ErrorCode:          new("Success"),
			},
		}

		m.On("QueryResources", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
			[]azmetrics.MetricData{{
				EndTime:        new("2025-01-28T15:00:00Z"),
				StartTime:      new("2025-01-28T14:00:00Z"),
				Values:         metrics,
				Interval:       new("PT1H"),
				Namespace:      new("Microsoft.EventHub/Namespaces"),
				ResourceID:     new("resourceId1"),
				ResourceRegion: new("West Europe")}},
			nil,
		)

		client.AzureMonitorService = m
		mr := MockReporterV2{}

		metricValues := client.GetMetricsInBatch(t.Context(), groupedMetrics, referenceTime, &mr)
		require.Len(t, metricValues, 1, "expected exactly one metric value group")
		require.Len(t, metricValues[0].Values, 1, "expected exactly one value in the metric group")

		assert.InDelta(t, 1.0, *metricValues[0].Values[0].avg, 0.0001)
		assert.InDelta(t, 2.0, *metricValues[0].Values[0].max, 0.0001)
		assert.InDelta(t, 3.0, *metricValues[0].Values[0].min, 0.0001)

		m.AssertExpectations(t)
	})
}
