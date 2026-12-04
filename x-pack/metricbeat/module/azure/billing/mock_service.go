// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package billing

import (
	"time"

	"github.com/stretchr/testify/mock"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/consumption/armconsumption"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/costmanagement/armcostmanagement"

	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/azure"
)

// MockService mock for the azure monitor services
type MockService struct {
	mock.Mock
}

// NewMockClient instantiates a new client with the mock billing service
func NewMockClient(logger *logp.Logger) *Client {
	return &Client{
		new(MockService),
		azure.Config{},
		logger.Named("test azure monitor"),
	}
}

// GetForecast is a mock function for the billing service
func (service *MockService) GetForecast(
	scope string,
	startTime,
	endTime time.Time,
) (armcostmanagement.QueryResult, error) {
	args := service.Called(scope, startTime, endTime)
	return args.Get(0).(armcostmanagement.QueryResult), args.Error(1)
}

// GetUsageDetails is a mock function for the billing service. The mocked call
// returns the pages to deliver ([][]armconsumption.UsageDetailClassification)
// and the error to return once they are delivered, which simulates a failure on
// a later page.
func (service *MockService) GetUsageDetails(
	scope string,
	expand string,
	filter string,
	metricType armconsumption.Metrictype,
	startDate string,
	endDate string,
	onPage func(page []armconsumption.UsageDetailClassification) bool,
) error {
	args := service.Called(scope, expand, filter, metricType, startDate, endDate)
	pages, _ := args.Get(0).([][]armconsumption.UsageDetailClassification)
	for _, page := range pages {
		if !onPage(page) {
			return nil
		}
	}
	return args.Error(1)
}
