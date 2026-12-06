// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package billing

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/consumption/armconsumption"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/costmanagement/armcostmanagement"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/azure"
)

var (
	config = azure.Config{}
)

func TestClient(t *testing.T) {
	usageStart, usageEnd := usageIntervalFrom(time.Now(), 24*time.Hour)
	forecastStart, forecastEnd := forecastIntervalFrom(time.Now(), 30*24*time.Hour)
	opts := TimeIntervalOptions{
		usageStart:    usageStart,
		usageEnd:      usageEnd,
		forecastStart: forecastStart,
		forecastEnd:   forecastEnd,
	}

	t.Run("forecast error", func(t *testing.T) {
		client := NewMockClient(logptest.NewTestingLogger(t, ""))
		client.Config = config
		m := &MockService{}
		m.On("GetForecast", mock.Anything, mock.Anything, mock.Anything).Return(armcostmanagement.QueryResult{}, errors.New("invalid query"))
		client.BillingService = m
		_, err := client.GetForecast(opts)
		assert.ErrorContains(t, err, "invalid query", "the forecast error must be returned")
		m.AssertExpectations(t)
	})

	t.Run("usage details pages are passed on one at a time", func(t *testing.T) {
		client := NewMockClient(logptest.NewTestingLogger(t, ""))
		client.Config = config
		m := &MockService{}
		pages := [][]armconsumption.UsageDetailClassification{
			{legacyUsageDetail("a"), legacyUsageDetail("b")},
			{legacyUsageDetail("c")},
		}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(pages, nil)
		client.BillingService = m

		var got []int
		err := client.GetUsageDetails(opts, func(page []armconsumption.UsageDetailClassification) bool {
			got = append(got, len(page))
			return true
		})
		assert.NoError(t, err, "no error is expected")
		assert.Equal(t, []int{2, 1}, got, "each page must be passed on separately")
		m.AssertExpectations(t)
	})

	t.Run("usage details error", func(t *testing.T) {
		client := NewMockClient(logptest.NewTestingLogger(t, ""))
		client.Config = config
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New("throttled"))
		client.BillingService = m

		err := client.GetUsageDetails(opts, func([]armconsumption.UsageDetailClassification) bool { return true })
		assert.ErrorContains(t, err, "throttled", "the usage details error must be returned")
		m.AssertExpectations(t)
	})
}

func TestClientUsesRangeFilterForUsageDetails(t *testing.T) {
	opts := TimeIntervalOptions{
		usageStart:    time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC),
		usageEnd:      time.Date(2026, 7, 21, 23, 59, 59, 0, time.UTC),
		forecastStart: time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC),
		forecastEnd:   time.Date(2026, 8, 17, 23, 59, 59, 0, time.UTC),
	}

	client := NewMockClient(logptest.NewTestingLogger(t, ""))
	client.Config = azure.Config{SubscriptionId: "sub"}
	m := &MockService{}

	expectedFilter := "properties/usageStart ge '2026-07-19T00:00:00Z' and properties/usageEnd le '2026-07-21T23:59:59Z'"
	m.On(
		"GetUsageDetails",
		"subscriptions/sub",
		"properties/meterDetails",
		expectedFilter,
		armconsumption.MetrictypeActualCostMetricType,
		"2026-07-19",
		"2026-07-21",
	).Return(nil, nil)
	m.On("GetForecast", "subscriptions/sub", opts.forecastStart, opts.forecastEnd).Return(armcostmanagement.QueryResult{}, nil)
	client.BillingService = m

	err := client.GetUsageDetails(opts, func([]armconsumption.UsageDetailClassification) bool { return true })
	assert.NoError(t, err, "no error is expected")
	_, err = client.GetForecast(opts)
	assert.NoError(t, err, "no error is expected")
	m.AssertExpectations(t)
}

func TestClientReportsQueriedScope(t *testing.T) {
	opts := TimeIntervalOptions{
		usageStart:    time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC),
		usageEnd:      time.Date(2026, 7, 21, 23, 59, 59, 0, time.UTC),
		forecastStart: time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC),
		forecastEnd:   time.Date(2026, 8, 17, 23, 59, 59, 0, time.UTC),
	}

	cases := []struct {
		name   string
		config azure.Config
		scope  string
	}{
		{"subscription", azure.Config{SubscriptionId: "sub"}, "subscriptions/sub"},
		{"department", azure.Config{SubscriptionId: "sub", BillingScopeDepartment: "10432"}, "/providers/Microsoft.Billing/departments/10432"},
		{"billing account", azure.Config{SubscriptionId: "sub", BillingScopeAccountId: "acc"}, "/providers/Microsoft.Billing/billingAccounts/acc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewMockClient(logptest.NewTestingLogger(t, ""))
			client.Config = tc.config
			m := &MockService{}
			m.On("GetUsageDetails", tc.scope, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
			m.On("GetForecast", tc.scope, mock.Anything, mock.Anything).Return(armcostmanagement.QueryResult{}, nil)
			client.BillingService = m

			assert.Equal(t, tc.scope, client.Scope(), "unexpected scope")
			err := client.GetUsageDetails(opts, func([]armconsumption.UsageDetailClassification) bool { return true })
			assert.NoError(t, err, "no error is expected")
			_, err = client.GetForecast(opts)
			assert.NoError(t, err, "no error is expected")
			m.AssertExpectations(t)
		})
	}
}
