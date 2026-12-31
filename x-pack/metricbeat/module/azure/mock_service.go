// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package azure

import (
	"context"
	"sync"

	"github.com/Azure/azure-sdk-for-go/sdk/monitor/query/azmetrics"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/monitor/armmonitor"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/stretchr/testify/mock"

	"github.com/elastic/beats/v7/metricbeat/mb"
)

// MockService mock for the azure monitor services
type MockService struct {
	mock.Mock

	contextsMu sync.Mutex
	contexts   []context.Context
}

func (client *MockService) record(ctx context.Context) {
	client.contextsMu.Lock()
	defer client.contextsMu.Unlock()
	client.contexts = append(client.contexts, ctx)
}

// Contexts returns the contexts the service methods were called with, in order.
func (client *MockService) Contexts() []context.Context {
	client.contextsMu.Lock()
	defer client.contextsMu.Unlock()
	return append([]context.Context(nil), client.contexts...)
}

// GetResourceDefinitionById is a mock function for the azure service
func (client *MockService) GetResourceDefinitionById(ctx context.Context, id string) (armresources.GenericResource, error) {
	client.record(ctx)
	args := client.Called(id)
	return args.Get(0).(armresources.GenericResource), args.Error(1)
}

// GetResourceDefinitions is a mock function for the azure service
func (client *MockService) GetResourceDefinitions(ctx context.Context, id []string, group []string, rType string, query string) ([]*armresources.GenericResourceExpanded, error) {
	client.record(ctx)
	args := client.Called(id, group, rType, query)
	return args.Get(0).([]*armresources.GenericResourceExpanded), args.Error(1)
}

// GetMetricDefinitionsWithRetry is a mock function for the azure service
func (client *MockService) GetMetricDefinitionsWithRetry(ctx context.Context, resourceId string, namespace string) (armmonitor.MetricDefinitionCollection, error) {
	client.record(ctx)
	args := client.Called(resourceId, namespace)
	return args.Get(0).(armmonitor.MetricDefinitionCollection), args.Error(1)
}

// GetMetricNamespaces is a mock function for the azure service
func (client *MockService) GetMetricNamespaces(ctx context.Context, resourceId string) (armmonitor.MetricNamespaceCollection, error) {
	client.record(ctx)
	args := client.Called(resourceId)
	return args.Get(0).(armmonitor.MetricNamespaceCollection), args.Error(1)
}

// GetMetricValues is a mock function for the azure service
func (client *MockService) GetMetricValues(ctx context.Context, resourceId string, namespace string, timegrain string, timespan string, metricNames []string, aggregations string, filter string) ([]armmonitor.Metric, string, error) {
	client.record(ctx)
	args := client.Called(resourceId, namespace, timegrain, timespan, metricNames, aggregations, filter)
	return args.Get(0).([]armmonitor.Metric), args.String(1), args.Error(2)
}

// QueryResources is a mock function for the azure service
func (client *MockService) QueryResources(
	ctx context.Context,
	resourceIDs []string,
	subscriptionID string,
	namespace string,
	timegrain string,
	startTime string,
	endTime string,
	metricNames []string,
	aggregations string,
	filter string,
	location string) ([]azmetrics.MetricData, error) {
	client.record(ctx)

	args := client.Called(resourceIDs, subscriptionID, namespace, timegrain, startTime, endTime, metricNames, aggregations, filter, location)

	return args.Get(0).([]azmetrics.MetricData), args.Error(1)
}

// MockReporterV2 mock implementation for testing purposes
type MockReporterV2 struct {
	mock.Mock
}

// Event function is mock implementation for testing purposes
func (reporter *MockReporterV2) Event(event mb.Event) bool {
	args := reporter.Called(event)
	return args.Get(0).(bool)
}

// Error is mock implementation for testing purposes
func (reporter *MockReporterV2) Error(err error) bool {
	args := reporter.Called(err)
	return args.Get(0).(bool)
}
