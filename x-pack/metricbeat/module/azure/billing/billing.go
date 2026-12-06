// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package billing

import (
	"errors"
	"fmt"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/consumption/armconsumption"
	"github.com/gofrs/uuid/v5"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/metricbeat/mb/parse"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/azure"
)

// init registers the MetricSet with the central registry as soon as the program
// starts. The New function will be called later to instantiate an instance of
// the MetricSet for each host defined in the module's configuration. After the
// MetricSet has been created then Fetch will begin to be called periodically.
func init() {
	mb.Registry.MustAddMetricSet("azure", "billing", New, mb.WithHostParser(parse.EmptyHostParser))
}

// MetricSet holds any configuration or state information. It must implement
// the mb.MetricSet interface. And this is best achieved by embedding
// mb.BaseMetricSet because it implements all the required mb.MetricSet
// interface methods except for Fetch.
type MetricSet struct {
	mb.BaseMetricSet
	client *Client
	log    *logp.Logger
}

// New creates a new instance of the MetricSet. New is responsible for unpacking
// any MetricSet specific configuration options if there are any.
func New(base mb.BaseMetricSet) (mb.MetricSet, error) {
	var config azure.Config
	err := base.Module().UnpackConfig(&config)
	if err != nil {
		return nil, fmt.Errorf("error unpack raw module config using UnpackConfig: %w", err)
	}
	// instantiate monitor client
	billingClient, err := NewClient(config, base.Logger())
	if err != nil {
		return nil, fmt.Errorf("error initializing the billing client: module azure - billing metricset: %w", err)
	}
	return &MetricSet{
		BaseMetricSet: base,
		client:        billingClient,
		log:           base.Logger().Named("azure billing"),
	}, nil
}

// TimeIntervalOptions represents the options used to retrieve the billing data.
type TimeIntervalOptions struct {
	// Usage details start time (UTC).
	usageStart time.Time
	// Usage details end time (UTC).
	usageEnd time.Time
	// Forecast start time (UTC).
	forecastStart time.Time
	// Forecast end time (UTC).
	forecastEnd time.Time
}

// FetchContext identifies one run of the metricset. Every event produced by the
// run carries the same ID and timestamp, so a consumer can tell a fetch apart
// from earlier fetches of the same days and keep only the most recent one. A
// run that fails part way can have published only some of its usage details.
// This matters because the metricset re-fetches whole days on every run, and the
// Usage Details API does not give individual rows a unique identifier.
type FetchContext struct {
	// ID is unique per run.
	ID string
	// Time is the reference time of the run. It becomes the @timestamp of every
	// event of the run.
	Time time.Time
}

// Fetch methods implements the data gathering and data conversion to the right metricset
// It publishes the event which is then forwarded to the output. In case
// of an error set the Error field of mb.Event or simply call report.Error().
func (m *MetricSet) Fetch(report mb.ReporterV2) error {
	// reference time used to calculate usage and forecast time intervals.
	referenceTime := time.Now()

	fetchID, err := uuid.NewV4()
	if err != nil {
		return fmt.Errorf("error generating the fetch ID: %w", err)
	}
	fetch := FetchContext{ID: fetchID.String(), Time: referenceTime.UTC()}

	usageStart, usageEnd := usageIntervalFrom(referenceTime, m.client.Config.BillingUsageLookback)
	forecastStart, forecastEnd := forecastIntervalFrom(referenceTime, m.client.Config.BillingForecastWindow)

	timeIntervalOptions := TimeIntervalOptions{
		usageStart:    usageStart,
		usageEnd:      usageEnd,
		forecastStart: forecastStart,
		forecastEnd:   forecastEnd,
	}

	m.log.
		With("billing.reference_time", referenceTime).
		With("billing.fetch_id", fetch.ID).
		Infow("Fetching billing data")

	scope := m.client.Scope()

	// Usage details are published page by page, as they arrive, so that memory
	// use depends on the page size rather than on the number of usage rows in
	// the scope and lookback. An error on a later page therefore leaves the
	// earlier pages published. The forecast is fetched even when the usage
	// details fail, and the other way around.
	var errs []error
	reporterOpen := true
	usageRows, usageEvents := 0, 0
	var skipped SkippedUsageDetails
	usageErr := m.client.GetUsageDetails(timeIntervalOptions, func(page []armconsumption.UsageDetailClassification) bool {
		usageRows += len(page)
		events, pageSkipped := UsageDetailsEvents(page, scope, timeIntervalOptions, fetch)
		skipped.Add(pageSkipped)
		for _, event := range events {
			if !report.Event(event) {
				reporterOpen = false
				return false
			}
			usageEvents++
		}
		m.log.
			With("billing.fetch_id", fetch.ID).
			With("billing.usage.page_rows", len(page)).
			With("billing.usage.rows", usageRows).
			Debugw("Published usage details page")
		return true
	})
	skippedErr := skipped.Err()
	if skippedErr != nil {
		errs = append(errs, fmt.Errorf("error mapping usage details: %w", skippedErr))
	}
	if usageErr != nil {
		errs = append(errs, fmt.Errorf("error retrieving usage information: %w", usageErr))
	}
	if !reporterOpen {
		return nil
	}
	// Mark the usage details of this fetch as complete, so that a consumer
	// keeping only the most recent fetch of a day can skip a fetch that failed
	// part way, or was killed, and fall back to an earlier complete one. A
	// fetch that skipped rows it could not map is not complete either: marking
	// it so would let it replace an earlier collection holding those rows.
	usageComplete := usageErr == nil && skippedErr == nil
	if usageComplete {
		if !report.Event(usageCompleteEvent(m.client.Config.SubscriptionId, scope, timeIntervalOptions, fetch)) {
			return nil
		}
	}

	forecastEvents := 0
	forecast, err := m.client.GetForecast(timeIntervalOptions)
	if err != nil {
		errs = append(errs, fmt.Errorf("error retrieving forecast information: %w", err))
	} else {
		events, err := getEventsFromQueryResult(forecast, m.client.Config.SubscriptionId, scope, fetch, m.log)
		if err != nil {
			errs = append(errs, fmt.Errorf("error mapping forecast: %w", err))
		}
		for _, event := range events {
			if !report.Event(event) {
				return nil
			}
			forecastEvents++
		}
	}

	m.log.
		With("billing.fetch_id", fetch.ID).
		With("billing.usage.rows", usageRows).
		With("billing.usage.events", usageEvents).
		With("billing.forecast.events", forecastEvents).
		Infow("Finished fetching billing data")

	err = errors.Join(errs...)
	if err != nil && usageErr == nil && (usageEvents > 0 || usageComplete) {
		// Every page of usage details was read: report the error without
		// marking the metricset as failing, so that a forecast that keeps
		// failing does not turn the module Degraded while usage details keep
		// arriving. A failed page is not partial even when earlier pages were
		// published, so that a pager that keeps failing part way, and never
		// completes a collection, still turns the module Degraded. Forecast
		// events alone do not count either.
		return mb.PartialMetricsError{Err: err}
	}
	return err
}

// usageIntervalFrom returns the start/end times (UTC) of the usage period given the
// reference time and a lookback duration.
//
// The usage period ends at start-of-today minus one second (i.e. yesterday 23:59:59 UTC)
// and starts lookback duration before that.
//
// For example, with reference 2007-01-09 09:41:00Z and a 24h lookback, the usage period is:
//
//	2007-01-08 00:00:00Z -> 2007-01-08 23:59:59Z
//
// With a 72h lookback it covers the three previous full days:
//
//	2007-01-06 00:00:00Z -> 2007-01-08 23:59:59Z
func usageIntervalFrom(reference time.Time, lookback time.Duration) (time.Time, time.Time) {
	startOfToday := reference.UTC().Truncate(24 * time.Hour)
	return startOfToday.Add(-lookback), startOfToday.Add(-time.Second)
}

// forecastIntervalFrom returns the start/end times (UTC) of the forecast period given the
// reference time and a window duration.
//
// The forecast period always starts at reference minus 2 days (00:00:00 UTC) and extends
// forward for the given window duration.
//
// For example, with reference 2007-01-09 09:41:00Z and a 30-day (720h) window:
//
//	2007-01-07T00:00:00Z -> 2007-02-05T23:59:59Z
func forecastIntervalFrom(reference time.Time, window time.Duration) (time.Time, time.Time) {
	forecastStart := reference.UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour)
	forecastEnd := forecastStart.Add(window).Add(-time.Second)
	return forecastStart, forecastEnd
}
