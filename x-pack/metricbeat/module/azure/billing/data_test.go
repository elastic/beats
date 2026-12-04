// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package billing

import (
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/consumption/armconsumption"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/costmanagement/armcostmanagement"
	"github.com/stretchr/testify/assert"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

// TestEventMapping tests that mapping a QueryResult into a list of events is accurate.
func TestEventMapping(t *testing.T) {
	logger := logptest.NewTestingLogger(t, "TestEventMapping")

	ID := "ID"
	kind := armconsumption.UsageDetailsKindLegacy
	name := "test"
	billingAccountId := "123"
	startDate := time.Time{}
	tagName := "team"
	tagValue := "obs-cloud-monitoring"

	//
	// Usage Details
	//

	charge := 8.123456
	unitPrice := 1.25
	quantity := 12.5

	var props = armconsumption.LegacyUsageDetailProperties{
		BillingAccountID:       &billingAccountId,
		BillingAccountName:     &name,
		BillingPeriodStartDate: &startDate,
		BillingPeriodEndDate:   &startDate,
		Cost:                   &charge,
		InvoiceSection:         &name,
		Product:                &name,
		UnitPrice:              &unitPrice,
		Quantity:               &quantity,
	}
	var legacy = &armconsumption.LegacyUsageDetail{
		ID:         &ID,
		Kind:       &kind,
		Properties: &props,
		Tags: map[string]*string{
			tagName: &tagValue,
		},
	}

	//
	// Forecast
	//
	actualCost := float64(0.11)
	forecastCost := float64(0.11)
	// I know, it's weird, but the API returns the usage date as a number using
	// this unusual format.
	actualUsageDate := float64(20200807)
	forecastUsageDate := float64(20200808)
	rows := [][]any{
		{actualCost, actualUsageDate, "Actual", "USD"},
		{forecastCost, forecastUsageDate, "Forecast", "USD"},
	}

	var forecastQueryResult = armcostmanagement.QueryResult{
		Properties: &armcostmanagement.QueryProperties{
			Columns: []*armcostmanagement.QueryColumn{
				column("Cost", "Number"),
				column("UsageDate", "Number"),
				column("CostStatus", "String"),
				column("Currency", "String"),
			},
			Rows: rows,
		},
	}

	//
	// Run the tests
	//
	usageStart, usageEnd := usageIntervalFrom(time.Now(), 24*time.Hour)
	forecastStart, forecastEnd := forecastIntervalFrom(time.Now(), 30*24*time.Hour)
	opts := TimeIntervalOptions{
		usageStart:    usageStart,
		usageEnd:      usageEnd,
		forecastStart: forecastStart,
		forecastEnd:   forecastEnd,
	}

	scope := "/providers/Microsoft.Billing/departments/123"
	fetch := FetchContext{ID: "fetch-1", Time: time.Date(2026, 10, 5, 0, 6, 10, 0, time.UTC)}

	events, skipped := UsageDetailsEvents([]armconsumption.UsageDetailClassification{legacy}, scope, opts, fetch)
	assert.NoError(t, skipped.Err(), "no usage row must be skipped")
	forecastEvents, err := getEventsFromQueryResult(forecastQueryResult, "sub", scope, fetch, logger)
	assert.NoError(t, err)
	events = append(events, forecastEvents...)
	assert.Len(t, events, 3)

	//
	// Check the results
	//
	for _, event := range events {
		// Every event of a run shares the fetch identity, its timestamp, and the
		// scope the data was queried for, whether it is a usage detail or a
		// forecast row.
		fetchID, _ := event.MetricSetFields.GetValue("fetch_id")
		assert.Equal(t, "fetch-1", fetchID)
		scope, _ := event.MetricSetFields.GetValue("scope")
		assert.Equal(t, "/providers/Microsoft.Billing/departments/123", scope)
		assert.Equal(t, fetch.Time, event.Timestamp)

		if ok, _ := event.MetricSetFields.HasKey("department_name"); ok {
			//
			// The event is a usage detail
			//
			val1, _ := event.MetricSetFields.GetValue("account_name")
			assert.Equal(t, val1, &name)
			val2, _ := event.MetricSetFields.GetValue("product")
			assert.Equal(t, val2, &name)
			val3, _ := event.MetricSetFields.GetValue("department_name")
			assert.Equal(t, val3, &name)
			tags, _ := event.ModuleFields.GetValue("resource.tags")
			assert.Equal(t, map[string]*string{tagName: &tagValue}, tags)

		} else {
			//
			// The event is a forecast
			//

			// Check the actual cost
			isActual, _ := event.MetricSetFields.HasKey("actual_cost")
			if isActual {
				cost, _ := event.MetricSetFields.GetValue("actual_cost")
				assert.InDelta(t, actualCost, cost, 0.0001)
				dt, _ := time.Parse("2006-01-02", "2020-08-07")
				usageDate, _ := event.MetricSetFields.GetValue("usage_date")
				assert.Equal(t, usageDate, dt)
			}

			// Check the forecast cost
			isForecast, _ := event.MetricSetFields.HasKey("forecast_cost")
			if isForecast {
				cost, _ := event.MetricSetFields.GetValue("forecast_cost")
				assert.InDelta(t, forecastCost, cost, 0.0001)
				dt, _ := time.Parse("2006-01-02", "2020-08-08")
				usageDate, _ := event.MetricSetFields.GetValue("usage_date")
				assert.Equal(t, usageDate, dt)
			}

			if !isActual && !isForecast {
				assert.Fail(t, "Event is neither an actual nor a forecast")
			}
		}
	}
}

func TestUsageDetailsEventsSkipsUnsupportedRows(t *testing.T) {
	fetch := FetchContext{ID: "fetch-1", Time: time.Date(2026, 10, 5, 0, 6, 10, 0, time.UTC)}
	page := []armconsumption.UsageDetailClassification{
		legacyUsageDetail("a"),
		&armconsumption.UsageDetail{}, // neither legacy nor modern
		legacyUsageDetail("b"),
	}

	events, skipped := UsageDetailsEvents(page, "subscriptions/sub", TimeIntervalOptions{}, fetch)
	assert.EqualError(t, skipped.Err(), "skipped 1 usage details in an unsupported format: not legacy nor modern", "the skipped row must be reported")
	assert.Len(t, events, 2, "the supported rows must still be mapped")
}

func TestUsageDetailsEventsHandlesMissingFields(t *testing.T) {
	fetch := FetchContext{ID: "fetch-1", Time: time.Date(2026, 10, 5, 0, 6, 10, 0, time.UTC)}
	modernKind := armconsumption.UsageDetailsKindModern
	legacyKind := armconsumption.UsageDetailsKindLegacy
	page := []armconsumption.UsageDetailClassification{
		// modern row without instance name nor resource group, e.g. a marketplace charge
		&armconsumption.ModernUsageDetail{Kind: &modernKind, Properties: &armconsumption.ModernUsageDetailProperties{}},
		&armconsumption.ModernUsageDetail{Kind: &modernKind},
		&armconsumption.LegacyUsageDetail{Kind: &legacyKind},
	}

	var events []mb.Event
	var skipped SkippedUsageDetails
	assert.NotPanics(t, func() {
		events, skipped = UsageDetailsEvents(page, "subscriptions/sub", TimeIntervalOptions{}, fetch)
	}, "rows with missing fields must not panic")
	assert.EqualError(t, skipped.Err(), "skipped 2 usage details without properties", "rows without properties must be reported as skipped")
	if assert.Len(t, events, 1, "the modern row with properties must be mapped") {
		ok, _ := events[0].ModuleFields.HasKey("resource.name")
		assert.False(t, ok, "a missing instance name must leave resource.name out")
		ok, _ = events[0].ModuleFields.HasKey("resource.group")
		assert.False(t, ok, "a missing resource group must leave resource.group out")
	}
}

func TestGetEventsFromQueryResult(t *testing.T) {
	logger := logptest.NewTestingLogger(t, "TestGetEventsFromQueryResult")
	subscriptionID := "sub"
	scope := "subscriptions/sub"
	fetch := FetchContext{ID: "fetch-1", Time: time.Date(2026, 10, 5, 0, 6, 10, 0, time.UTC)}

	columns := []*armcostmanagement.QueryColumn{
		column("Cost", "Number"),
		column("UsageDate", "Number"),
		column("CostStatus", "String"),
		column("Currency", "String"),
	}

	t.Run("no columns", func(t *testing.T) {
		queryResult := armcostmanagement.QueryResult{}

		events, err := getEventsFromQueryResult(queryResult, subscriptionID, scope, fetch, logger)
		assert.Equal(t, []mb.Event{}, events)
		assert.Error(t, err)
	})

	t.Run("wrong number of column", func(t *testing.T) {
		badColumns := []*armcostmanagement.QueryColumn{
			column("Cost", "Number"),
			column("UsageDate", "Number"),
			column("CostStatus", "String"),
			column("Currency", "String"),
			column("UnexpectedColumn", "String"),
		}
		queryResult := armcostmanagement.QueryResult{
			Properties: &armcostmanagement.QueryProperties{
				Columns: badColumns,
				Rows:    nil,
			},
		}

		events, err := getEventsFromQueryResult(queryResult, subscriptionID, scope, fetch, logger)
		assert.Equal(t, []mb.Event{}, events)
		assert.EqualError(t, err, "unsupported forecasts QueryResult format: got 5 columns instead of 4")
	})

	t.Run("no rows", func(t *testing.T) {
		queryResult := armcostmanagement.QueryResult{
			Properties: &armcostmanagement.QueryProperties{
				Columns: columns,
				Rows:    nil,
			},
		}

		events, err := getEventsFromQueryResult(queryResult, subscriptionID, scope, fetch, logger)
		assert.Equal(t, []mb.Event{}, events)
		assert.NoError(t, err)
	})

	t.Run("wrong number of elements in a row", func(t *testing.T) {
		rows := [][]any{
			{float64(1), float64(2), "Actual", "USD", "UnexpectedValue"},
		}
		queryResult := armcostmanagement.QueryResult{
			Properties: &armcostmanagement.QueryProperties{
				Columns: columns,
				Rows:    rows,
			},
		}

		events, err := getEventsFromQueryResult(queryResult, subscriptionID, scope, fetch, logger)
		assert.Equal(t, []mb.Event{}, events)
		assert.NoError(t, err)
	})

	t.Run("drop rows with a wrong type", func(t *testing.T) {
		rows := [][]any{
			{float64(1), float64(20220818), "Actual", "USD"}, // good row, this will be mapped as event
			{42, float64(20220818), "Actual", "USD"},         // wrong cost type
			{float64(1), 20220818, "Actual", "USD"},          // wrong usage date type
			{float64(1), float64(20220818), 42, "USD"},       // wrong cost status type
			{float64(1), float64(20220818), "Actual", 42},    // wrong currency type
		}
		queryResult := armcostmanagement.QueryResult{
			Properties: &armcostmanagement.QueryProperties{
				Columns: columns,
				Rows:    rows,
			},
		}

		events, err := getEventsFromQueryResult(queryResult, subscriptionID, scope, fetch, logger)
		assert.Len(t, events, 1)
		assert.NoError(t, err)

		fetchID, _ := events[0].MetricSetFields.GetValue("fetch_id")
		assert.Equal(t, fetch.ID, fetchID)
		gotScope, _ := events[0].MetricSetFields.GetValue("scope")
		assert.Equal(t, scope, gotScope)
		assert.Equal(t, fetch.Time, events[0].Timestamp)
	})
}

func column(name, type_ string) *armcostmanagement.QueryColumn {
	return &armcostmanagement.QueryColumn{Name: &name, Type: &type_}
}
