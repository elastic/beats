// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package billing

import (
	"fmt"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/consumption/armconsumption"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/costmanagement/armcostmanagement"

	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/azure"
)

// Client represents the azure client which will make use of the azure sdk go metrics related clients
type Client struct {
	BillingService Service
	Config         azure.Config
	Log            *logp.Logger
}

// NewClient builds a new client for the azure billing service
func NewClient(config azure.Config, logger *logp.Logger) (*Client, error) {
	usageService, err := NewService(config, logger)
	if err != nil {
		return nil, err
	}
	client := &Client{
		BillingService: usageService,
		Config:         config,
		Log:            logger.Named("azure billing client"),
	}
	return client, nil
}

// Scope returns the Azure scope the billing data is queried for:
// "subscriptions/{id}", "/providers/Microsoft.Billing/departments/{id}", or
// "/providers/Microsoft.Billing/billingAccounts/{id}".
func (client *Client) Scope() string {
	if client.Config.BillingScopeDepartment != "" {
		return fmt.Sprintf("/providers/Microsoft.Billing/departments/%s", client.Config.BillingScopeDepartment)
	}
	if client.Config.BillingScopeAccountId != "" {
		return fmt.Sprintf("/providers/Microsoft.Billing/billingAccounts/%s", client.Config.BillingScopeAccountId)
	}
	return fmt.Sprintf("subscriptions/%s", client.Config.SubscriptionId)
}

// GetUsageDetails fetches the usage details of the usage interval and passes
// each page to onPage as it arrives. Paging stops when onPage returns false.
//
// Pages are not accumulated: a large scope or lookback can hold hundreds of
// thousands of usage rows, more than fits in memory at once.
func (client *Client) GetUsageDetails(timeOpts TimeIntervalOptions, onPage func(page []armconsumption.UsageDetailClassification) bool) error {
	scope := client.Scope()

	client.Log.
		With("billing.scope", scope).
		With("billing.usage.start_time", timeOpts.usageStart).
		With("billing.usage.end_time", timeOpts.usageEnd).
		Infow("Getting usage details for scope")

	filter := fmt.Sprintf(
		"properties/usageStart ge '%s' and properties/usageEnd le '%s'",
		timeOpts.usageStart.Format(time.RFC3339Nano),
		timeOpts.usageEnd.Format(time.RFC3339Nano),
	)

	err := client.BillingService.GetUsageDetails(
		scope,
		"properties/meterDetails",
		filter,
		armconsumption.MetrictypeActualCostMetricType,
		timeOpts.usageStart.Format("2006-01-02"), // startDate
		timeOpts.usageEnd.Format("2006-01-02"),   // endDate
		onPage,
	)
	if err != nil {
		return fmt.Errorf("retrieving usage details failed in client: %w", err)
	}

	return nil
}

// GetForecast fetches the actual and forecast costs of the forecast interval.
func (client *Client) GetForecast(timeOpts TimeIntervalOptions) (armcostmanagement.QueryResult, error) {
	scope := client.Scope()

	client.Log.
		With("billing.scope", scope).
		With("billing.forecast.start_time", timeOpts.forecastStart).
		With("billing.forecast.end_time", timeOpts.forecastEnd).
		Infow("Getting forecast for scope")

	queryResult, err := client.BillingService.GetForecast(scope, timeOpts.forecastStart, timeOpts.forecastEnd)
	if err != nil {
		return armcostmanagement.QueryResult{}, fmt.Errorf("retrieving forecast - forecast costs failed in client: %w", err)
	}

	return queryResult, nil
}
