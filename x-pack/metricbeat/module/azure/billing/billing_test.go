// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package billing

import (
	"errors"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/consumption/armconsumption"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/costmanagement/armcostmanagement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/elastic/beats/v7/metricbeat/mb"
	mbtest "github.com/elastic/beats/v7/metricbeat/mb/testing"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/azure"
)

func TestUsagePeriodFrom(t *testing.T) {
	t.Run("returns the start and end times for the usage period", func(t *testing.T) {
		referenceTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-09 09:41:00")
		assert.NoError(t, err)
		expectedStartTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-08 00:00:00")
		assert.NoError(t, err)
		expectedEndTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-08 23:59:59")
		assert.NoError(t, err)

		actualStartTime, actualEndTime := usageIntervalFrom(referenceTime, 24*time.Hour)

		assert.Equal(t, expectedStartTime, actualStartTime)
		assert.Equal(t, expectedEndTime, actualEndTime)
	})

	t.Run("widens the window when lookback is 72h", func(t *testing.T) {
		referenceTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-09 09:41:00")
		assert.NoError(t, err)
		// 72h lookback from start-of-today (2007-01-09 00:00:00) → 2007-01-06 00:00:00
		// end always = start-of-today minus one second → 2007-01-08 23:59:59
		expectedStartTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-06 00:00:00")
		assert.NoError(t, err)
		expectedEndTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-08 23:59:59")
		assert.NoError(t, err)

		actualStartTime, actualEndTime := usageIntervalFrom(referenceTime, 72*time.Hour)

		assert.Equal(t, expectedStartTime, actualStartTime)
		assert.Equal(t, expectedEndTime, actualEndTime)
	})
}

func TestForecastPeriodFrom(t *testing.T) {
	t.Run("returns the start and end times for the forecast period", func(t *testing.T) {
		referenceTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-09 09:41:00")
		assert.NoError(t, err)

		expectedStartTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-07 00:00:00")
		assert.NoError(t, err)
		expectedEndTime, err := time.Parse("2006-01-02 15:04:05", "2007-02-05 23:59:59")
		assert.NoError(t, err)

		actualStartTime, actualEndTime := forecastIntervalFrom(referenceTime, 30*24*time.Hour)

		assert.Equal(t, expectedStartTime, actualStartTime)
		assert.Equal(t, expectedEndTime, actualEndTime)
	})

	t.Run("uses the configured window duration", func(t *testing.T) {
		referenceTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-09 09:41:00")
		assert.NoError(t, err)

		// forecast always starts at reference - 2 days; end = start + window - 1s
		// with a 7-day window: 2007-01-07 00:00:00 + 7d - 1s = 2007-01-13 23:59:59
		expectedStartTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-07 00:00:00")
		assert.NoError(t, err)
		expectedEndTime, err := time.Parse("2006-01-02 15:04:05", "2007-01-13 23:59:59")
		assert.NoError(t, err)

		actualStartTime, actualEndTime := forecastIntervalFrom(referenceTime, 7*24*time.Hour)

		assert.Equal(t, expectedStartTime, actualStartTime)
		assert.Equal(t, expectedEndTime, actualEndTime)
	})
}

// legacyUsageDetail returns a minimal legacy usage detail with the given ID.
func legacyUsageDetail(id string) *armconsumption.LegacyUsageDetail {
	kind := armconsumption.UsageDetailsKindLegacy
	return &armconsumption.LegacyUsageDetail{
		ID:         &id,
		Kind:       &kind,
		Properties: &armconsumption.LegacyUsageDetailProperties{},
	}
}

// forecastResult returns a forecast QueryResult with one actual cost row.
func forecastResult() armcostmanagement.QueryResult {
	return armcostmanagement.QueryResult{
		Properties: &armcostmanagement.QueryProperties{
			Columns: []*armcostmanagement.QueryColumn{
				column("Cost", "Number"),
				column("UsageDate", "Number"),
				column("CostStatus", "String"),
				column("Currency", "String"),
			},
			Rows: [][]any{{float64(1), float64(20261001), "Actual", "USD"}},
		},
	}
}

// closingReporter is a reporter that is closed after accepting limit events.
type closingReporter struct {
	mbtest.CapturingReporterV2
	limit int
}

func (r *closingReporter) Event(event mb.Event) bool {
	if len(r.GetEvents()) >= r.limit {
		return false
	}
	return r.CapturingReporterV2.Event(event)
}

func TestFetch(t *testing.T) {
	pages := [][]armconsumption.UsageDetailClassification{
		{legacyUsageDetail("a"), legacyUsageDetail("b")},
		{legacyUsageDetail("c")},
	}

	newMetricSet := func(t *testing.T, m *MockService) *MetricSet {
		logger := logptest.NewTestingLogger(t, "")
		client := NewMockClient(logger)
		client.Config = azure.Config{SubscriptionId: "sub", BillingUsageLookback: 24 * time.Hour, BillingForecastWindow: 30 * 24 * time.Hour}
		client.BillingService = m
		return &MetricSet{client: client, log: logger}
	}

	countUsage := func(events []mb.Event) (usage, forecast, complete int) {
		for _, e := range events {
			if ok, _ := e.MetricSetFields.HasKey("billing_period_id"); ok {
				usage++
			} else if ok, _ := e.MetricSetFields.HasKey("usage_complete"); ok {
				complete++
			} else {
				forecast++
			}
		}
		return usage, forecast, complete
	}

	t.Run("publishes every page and the forecast", func(t *testing.T) {
		m := &MockService{}
		m.On("GetUsageDetails", "subscriptions/sub", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(pages, nil)
		m.On("GetForecast", "subscriptions/sub", mock.Anything, mock.Anything).Return(forecastResult(), nil)
		reporter := &mbtest.CapturingReporterV2{}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.NoError(t, err, "no error is expected")
		usage, forecast, complete := countUsage(reporter.GetEvents())
		assert.Equal(t, 3, usage, "all usage rows of all pages must be published")
		assert.Equal(t, 1, forecast, "the forecast must be published")
		assert.Equal(t, 1, complete, "the fetch must be marked complete")

		fetchIDs := map[any]struct{}{}
		for _, e := range reporter.GetEvents() {
			id, _ := e.MetricSetFields.GetValue("fetch_id")
			fetchIDs[id] = struct{}{}
		}
		assert.Len(t, fetchIDs, 1, "every event of the fetch must share one fetch_id")

		for _, e := range reporter.GetEvents() {
			if ok, _ := e.MetricSetFields.HasKey("usage_complete"); !ok {
				continue
			}
			start, _ := e.MetricSetFields.GetValue("usage_start")
			end, _ := e.MetricSetFields.GetValue("usage_end")
			assert.IsType(t, time.Time{}, start, "the complete marker must carry the usage start")
			assert.IsType(t, time.Time{}, end, "the complete marker must carry the usage end")
		}
		m.AssertExpectations(t)
	})

	t.Run("keeps published pages and the forecast when a later page fails", func(t *testing.T) {
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(pages, errors.New("429 too many requests"))
		m.On("GetForecast", mock.Anything, mock.Anything, mock.Anything).Return(forecastResult(), nil)
		reporter := &mbtest.CapturingReporterV2{}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.ErrorContains(t, err, "429 too many requests", "the page error must be returned")
		assert.NotErrorAs(t, err, &mb.PartialMetricsError{}, "a failed page must not be a partial error, so that a pager that keeps failing turns the module Degraded")
		usage, forecast, complete := countUsage(reporter.GetEvents())
		assert.Equal(t, 3, usage, "pages read before the error must be published")
		assert.Equal(t, 1, forecast, "the forecast must be published despite the usage details error")
		assert.Equal(t, 0, complete, "a fetch that failed part way must not be marked complete")
		m.AssertExpectations(t)
	})

	t.Run("keeps usage details when the forecast fails", func(t *testing.T) {
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(pages, nil)
		m.On("GetForecast", mock.Anything, mock.Anything, mock.Anything).Return(armcostmanagement.QueryResult{}, errors.New("forecast unavailable"))
		reporter := &mbtest.CapturingReporterV2{}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.ErrorContains(t, err, "forecast unavailable", "the forecast error must be returned")
		assert.ErrorAs(t, err, &mb.PartialMetricsError{}, "an error after publishing data must be a partial error")
		usage, forecast, complete := countUsage(reporter.GetEvents())
		assert.Equal(t, 3, usage, "usage rows must be published despite the forecast error")
		assert.Equal(t, 0, forecast, "no forecast event is expected")
		assert.Equal(t, 1, complete, "a forecast error must not make the usage details incomplete")
		m.AssertExpectations(t)
	})

	t.Run("returns a plain error when nothing is published", func(t *testing.T) {
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New("unauthorized"))
		m.On("GetForecast", mock.Anything, mock.Anything, mock.Anything).Return(armcostmanagement.QueryResult{}, errors.New("unauthorized"))
		reporter := &mbtest.CapturingReporterV2{}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.ErrorContains(t, err, "unauthorized", "the error must be returned")
		assert.NotErrorAs(t, err, &mb.PartialMetricsError{}, "a fetch that published nothing must not be a partial error")
		assert.Empty(t, reporter.GetEvents(), "no event is expected")
		m.AssertExpectations(t)
	})

	t.Run("returns a plain error when only the forecast is published", func(t *testing.T) {
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New("403 forbidden"))
		m.On("GetForecast", mock.Anything, mock.Anything, mock.Anything).Return(forecastResult(), nil)
		reporter := &mbtest.CapturingReporterV2{}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.ErrorContains(t, err, "403 forbidden", "the usage details error must be returned")
		assert.NotErrorAs(t, err, &mb.PartialMetricsError{}, "usage details that fail entirely must not be hidden by the forecast")
		usage, forecast, complete := countUsage(reporter.GetEvents())
		assert.Equal(t, 0, usage, "no usage row is expected")
		assert.Equal(t, 1, forecast, "the forecast must be published")
		assert.Equal(t, 0, complete, "a failed fetch must not be marked complete")
		m.AssertExpectations(t)
	})

	t.Run("returns a partial error when an empty usage fetch is complete", func(t *testing.T) {
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([][]armconsumption.UsageDetailClassification{{}}, nil)
		m.On("GetForecast", mock.Anything, mock.Anything, mock.Anything).Return(armcostmanagement.QueryResult{}, errors.New("forecast unavailable"))
		reporter := &mbtest.CapturingReporterV2{}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.ErrorAs(t, err, &mb.PartialMetricsError{}, "a complete usage fetch must make a forecast error partial")
		_, _, complete := countUsage(reporter.GetEvents())
		assert.Equal(t, 1, complete, "an empty usage fetch must be marked complete")
		m.AssertExpectations(t)
	})

	t.Run("does not mark a fetch with skipped rows complete", func(t *testing.T) {
		unsupportedPages := [][]armconsumption.UsageDetailClassification{
			{legacyUsageDetail("a"), &armconsumption.UsageDetail{}},
		}
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(unsupportedPages, nil)
		m.On("GetForecast", mock.Anything, mock.Anything, mock.Anything).Return(forecastResult(), nil)
		reporter := &mbtest.CapturingReporterV2{}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.ErrorContains(t, err, "skipped 1 usage details", "the skipped row must be reported")
		assert.ErrorAs(t, err, &mb.PartialMetricsError{}, "published usage rows must make the error partial")
		usage, _, complete := countUsage(reporter.GetEvents())
		assert.Equal(t, 1, usage, "the supported row must be published")
		assert.Equal(t, 0, complete, "a fetch with skipped rows must not be marked complete")
		m.AssertExpectations(t)
	})

	t.Run("reports rows skipped across pages in one error", func(t *testing.T) {
		unsupportedPages := [][]armconsumption.UsageDetailClassification{
			{legacyUsageDetail("a"), &armconsumption.UsageDetail{}},
			{legacyUsageDetail("b"), &armconsumption.UsageDetail{}},
			{&armconsumption.UsageDetail{}},
		}
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(unsupportedPages, nil)
		m.On("GetForecast", mock.Anything, mock.Anything, mock.Anything).Return(forecastResult(), nil)
		reporter := &mbtest.CapturingReporterV2{}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.ErrorAs(t, err, &mb.PartialMetricsError{}, "published usage rows must make the error partial")
		assert.EqualError(t, err, "error mapping usage details: skipped 3 usage details in an unsupported format: not legacy nor modern", "skipped rows of every page must be added up in one error")
		m.AssertExpectations(t)
	})

	t.Run("returns a plain error when every row is skipped", func(t *testing.T) {
		unsupportedPages := [][]armconsumption.UsageDetailClassification{
			{&armconsumption.UsageDetail{}},
		}
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(unsupportedPages, nil)
		m.On("GetForecast", mock.Anything, mock.Anything, mock.Anything).Return(forecastResult(), nil)
		reporter := &mbtest.CapturingReporterV2{}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.NotErrorAs(t, err, &mb.PartialMetricsError{}, "a fetch that mapped no usage row must not be a partial error")
		usage, _, complete := countUsage(reporter.GetEvents())
		assert.Equal(t, 0, usage, "no usage row is expected")
		assert.Equal(t, 0, complete, "a fetch with skipped rows must not be marked complete")
		m.AssertExpectations(t)
	})

	t.Run("stops when the reporter is closed", func(t *testing.T) {
		m := &MockService{}
		m.On("GetUsageDetails", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(pages, nil)
		reporter := &closingReporter{limit: 1}

		err := newMetricSet(t, m).Fetch(reporter)
		assert.NoError(t, err, "a closed reporter is not an error")
		assert.Len(t, reporter.GetEvents(), 1, "no event is expected after the reporter is closed")
		m.AssertNotCalled(t, "GetForecast", mock.Anything, mock.Anything, mock.Anything)
		m.AssertExpectations(t)
	})
}
