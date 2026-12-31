// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !requirefips

package azure

import (
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/config"
)

func TestConfigInitDefaults(t *testing.T) {
	var cfg Config
	cfg.InitDefaults()

	assert.Equal(t, 24*time.Hour, cfg.BillingUsageLookback, "expected the default billing usage lookback")
	assert.Equal(t, 30*24*time.Hour, cfg.BillingForecastWindow, "expected the default billing forecast window")
	assert.Equal(t, "PT5M", cfg.DefaultTimeGrain, "expected the default resource time grain")
}

func TestConfigUnpackAppliesDefaults(t *testing.T) {
	rawConfig, err := config.NewConfigFrom(validConfig(map[string]any{
		"billing_usage_lookback": "72h",
	}))
	require.NoError(t, err, "expected the test configuration to be created")

	var cfg Config
	require.NoError(t, rawConfig.Unpack(&cfg), "expected the configuration to unpack")

	assert.Equal(t, 72*time.Hour, cfg.BillingUsageLookback, "expected the configured billing usage lookback")
	assert.Equal(t, 30*24*time.Hour, cfg.BillingForecastWindow, "expected the default billing forecast window")
	assert.Equal(t, "PT5M", cfg.DefaultTimeGrain, "expected the default resource time grain")
}

func TestConfigUnpackValidatesBillingDurations(t *testing.T) {
	tests := []struct {
		name    string
		values  map[string]any
		wantErr string
	}{
		{
			name: "accepts positive whole-day durations",
			values: map[string]any{
				"billing_usage_lookback":  "72h",
				"billing_forecast_window": "336h",
			},
		},
		{
			name:    "rejects zero usage lookback",
			values:  map[string]any{"billing_usage_lookback": "0s"},
			wantErr: "billing_usage_lookback must be a positive multiple of 24h, got 0s",
		},
		{
			name:    "rejects negative usage lookback",
			values:  map[string]any{"billing_usage_lookback": "-24h"},
			wantErr: "billing_usage_lookback must be a positive multiple of 24h, got -24h0m0s",
		},
		{
			name:    "rejects partial-day usage lookback",
			values:  map[string]any{"billing_usage_lookback": "36h"},
			wantErr: "billing_usage_lookback must be a positive multiple of 24h, got 36h0m0s",
		},
		{
			name:    "rejects zero forecast window",
			values:  map[string]any{"billing_forecast_window": "0s"},
			wantErr: "billing_forecast_window must be a positive multiple of 24h, got 0s",
		},
		{
			name:    "rejects negative forecast window",
			values:  map[string]any{"billing_forecast_window": "-24h"},
			wantErr: "billing_forecast_window must be a positive multiple of 24h, got -24h0m0s",
		},
		{
			name:    "rejects partial-day forecast window",
			values:  map[string]any{"billing_forecast_window": "36h"},
			wantErr: "billing_forecast_window must be a positive multiple of 24h, got 36h0m0s",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rawConfig, err := config.NewConfigFrom(validConfig(test.values))
			require.NoError(t, err, "expected the test configuration to be created")

			var cfg Config
			err = rawConfig.Unpack(&cfg)
			if test.wantErr == "" {
				assert.NoError(t, err, "expected the billing durations to be accepted")
				return
			}
			assert.ErrorContains(t, err, test.wantErr, "expected the invalid billing duration to be rejected")
		})
	}
}

func TestConfigUnpackClientSecret(t *testing.T) {
	tests := []struct {
		name    string
		values  map[string]any
		wantErr string
	}{
		{
			name:    "rejects a missing client_secret",
			values:  map[string]any{},
			wantErr: "client_secret is required unless use_cloud_connectors is true",
		},
		{
			name:   "accepts a missing client_secret with use_cloud_connectors",
			values: map[string]any{"use_cloud_connectors": true},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			values := validConfig(test.values)
			delete(values, "client_secret")
			rawConfig, err := config.NewConfigFrom(values)
			require.NoError(t, err, "expected the test configuration to be created")

			var cfg Config
			err = rawConfig.Unpack(&cfg)
			if test.wantErr == "" {
				assert.NoError(t, err, "expected the configuration without client_secret to be accepted")
				return
			}
			assert.ErrorContains(t, err, test.wantErr, "expected the configuration without client_secret to be rejected")
		})
	}
}

func TestConfigUnpackUseCloudConnectorsCloud(t *testing.T) {
	tests := []struct {
		name    string
		values  map[string]any
		wantErr string
	}{
		{
			name:   "accepts the public cloud",
			values: map[string]any{"use_cloud_connectors": true},
		},
		{
			name:    "rejects the US Government cloud",
			values:  map[string]any{"use_cloud_connectors": true, "resource_manager_endpoint": "https://management.usgovcloudapi.net/"},
			wantErr: "login.microsoftonline.us is a sovereign cloud Entra endpoint",
		},
		{
			name:    "rejects the US Government cloud with the public Entra endpoint",
			values:  map[string]any{"use_cloud_connectors": true, "resource_manager_endpoint": "https://management.usgovcloudapi.net/", "active_directory_endpoint": "https://login.microsoftonline.com/"},
			wantErr: "management.usgovcloudapi.net is a sovereign cloud resource",
		},
		{
			name:    "rejects the China cloud with the public Entra endpoint",
			values:  map[string]any{"use_cloud_connectors": true, "resource_manager_endpoint": "https://management.chinacloudapi.cn/", "active_directory_endpoint": "https://login.microsoftonline.com/"},
			wantErr: "management.chinacloudapi.cn is a sovereign cloud resource",
		},
		{
			name:    "rejects a mixed-case US Government resource manager endpoint with the public Entra endpoint",
			values:  map[string]any{"use_cloud_connectors": true, "resource_manager_endpoint": "https://Management.USGovCloudAPI.net/", "active_directory_endpoint": "https://login.microsoftonline.com/"},
			wantErr: "management.usgovcloudapi.net is a sovereign cloud resource",
		},
		{
			name:    "rejects a US Government resource manager audience",
			values:  map[string]any{"use_cloud_connectors": true, "resource_manager_audience": "https://management.core.usgovcloudapi.net/"},
			wantErr: "management.core.usgovcloudapi.net is a sovereign cloud resource",
		},
		{
			name:   "accepts a custom resource manager endpoint with the public Entra endpoint",
			values: map[string]any{"use_cloud_connectors": true, "resource_manager_endpoint": "https://management.local.azurestack.external/", "active_directory_endpoint": "https://login.microsoftonline.com/"},
		},
		{
			name:   "accepts the US Government cloud without use_cloud_connectors",
			values: map[string]any{"resource_manager_endpoint": "https://management.usgovcloudapi.net/"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rawConfig, err := config.NewConfigFrom(validConfig(test.values))
			require.NoError(t, err, "expected the test configuration to be created")

			var cfg Config
			err = rawConfig.Unpack(&cfg)
			if test.wantErr == "" {
				assert.NoError(t, err, "expected the configuration to be accepted")
				return
			}
			assert.ErrorContains(t, err, test.wantErr, "expected the sovereign cloud configuration to be rejected")
		})
	}
}

func validConfig(values map[string]any) map[string]any {
	cfg := map[string]any{
		"client_id":       "client",
		"client_secret":   "secret",
		"tenant_id":       "tenant",
		"subscription_id": "subscription",
		"period":          "1m",
	}
	maps.Copy(cfg, values)
	return cfg
}

func TestGroupMetricsDefinitionsByResourceId(t *testing.T) {

	t.Run("Group metrics definitions by resource ID", func(t *testing.T) {
		metrics := []Metric{
			{
				ResourceId: "resource-1",
				Namespace:  "namespace-1",
				Names:      []string{"metric-1"},
			},
			{
				ResourceId: "resource-1",
				Namespace:  "namespace-1",
				Names:      []string{"metric-2"},
			},
			{
				ResourceId: "resource-1",
				Namespace:  "namespace-1",
				Names:      []string{"metric-3"},
			},
		}

		metricsByResourceId := groupMetricsDefinitionsByResourceId(metrics)

		assert.Equal(t, 1, len(metricsByResourceId))
		assert.Equal(t, 3, len(metricsByResourceId["resource-1"]))
	})
}

func TestCalculateTimespan(t *testing.T) {
	t.Run("Collection period greater than the time grain (PT1M metric every 5 minutes)", func(t *testing.T) {
		referenceTime, _ := time.Parse(time.RFC3339, "2024-07-30T18:56:00Z")
		timeGrain := "PT1M"
		cfg := Config{
			Period: 5 * time.Minute,
		}

		startTime, endTime := calculateTimespan(referenceTime, timeGrain, cfg)

		require.Equal(t, "2024-07-30T18:51:00Z", startTime.Format(time.RFC3339))
		require.Equal(t, "2024-07-30T18:56:00Z", endTime.Format(time.RFC3339))
	})

	t.Run("Collection period equal to time grain (PT1M metric every 1 minutes)", func(t *testing.T) {
		referenceTime, _ := time.Parse(time.RFC3339, "2024-07-30T18:56:00Z")
		timeGrain := "PT1M"
		cfg := Config{
			Period: 1 * time.Minute,
		}

		startTime, endTime := calculateTimespan(referenceTime, timeGrain, cfg)

		require.Equal(t, "2024-07-30T18:55:00Z", startTime.Format(time.RFC3339))
		require.Equal(t, "2024-07-30T18:56:00Z", endTime.Format(time.RFC3339))
	})

	t.Run("Collection period equal to time grain (PT5M metric every 5 minutes)", func(t *testing.T) {
		referenceTime, _ := time.Parse(time.RFC3339, "2024-07-30T18:56:00Z")
		timeGrain := "PT5M"
		cfg := Config{
			Period: 5 * time.Minute,
		}

		startTime, endTime := calculateTimespan(referenceTime, timeGrain, cfg)

		require.Equal(t, "2024-07-30T18:51:00Z", startTime.Format(time.RFC3339))
		require.Equal(t, "2024-07-30T18:56:00Z", endTime.Format(time.RFC3339))
	})

	t.Run("Collection period equal to time grain (PT1H metric every 60 minutes)", func(t *testing.T) {
		referenceTime, _ := time.Parse(time.RFC3339, "2024-07-30T18:56:00Z")
		timeGrain := "PT1H"
		cfg := Config{
			Period: 60 * time.Minute,
		}

		startTime, endTime := calculateTimespan(referenceTime, timeGrain, cfg)

		require.Equal(t, "2024-07-30T17:56:00Z", startTime.Format(time.RFC3339))
		require.Equal(t, "2024-07-30T18:56:00Z", endTime.Format(time.RFC3339))
	})

	t.Run("Collection period is less that time grain (PT1H metric every 5 minutes)", func(t *testing.T) {
		referenceTime, _ := time.Parse(time.RFC3339, "2024-07-30T18:56:00Z")
		timeGrain := "PT1H"
		cfg := Config{
			Period: 5 * time.Minute,
		}
		startTime, endTime := calculateTimespan(referenceTime, timeGrain, cfg)

		require.Equal(t, "2024-07-30T17:56:00Z", startTime.Format(time.RFC3339))
		require.Equal(t, "2024-07-30T18:56:00Z", endTime.Format(time.RFC3339))
	})

}

func TestCalculateTimespanWithLatency(t *testing.T) {
	t.Run("Collection period greater than the time grain (PT1M metric every 5 minutes)", func(t *testing.T) {
		referenceTime, _ := time.Parse(time.RFC3339, "2024-07-30T18:56:00Z")
		timeGrain := "PT1M"
		cfg := Config{
			Period:  5 * time.Minute,
			Latency: 1 * time.Minute,
		}

		startTime, endTime := calculateTimespan(referenceTime, timeGrain, cfg)

		require.Equal(t, "2024-07-30T18:50:00Z", startTime.Format(time.RFC3339))
		require.Equal(t, "2024-07-30T18:55:00Z", endTime.Format(time.RFC3339))
	})

	t.Run("Collection period equal to time grain (PT1M metric every 1 minutes)", func(t *testing.T) {
		referenceTime, _ := time.Parse(time.RFC3339, "2024-07-30T18:56:00Z")
		timeGrain := "PT1M"
		cfg := Config{
			Period:  1 * time.Minute,
			Latency: 1 * time.Minute,
		}

		startTime, endTime := calculateTimespan(referenceTime, timeGrain, cfg)

		require.Equal(t, "2024-07-30T18:54:00Z", startTime.Format(time.RFC3339))
		require.Equal(t, "2024-07-30T18:55:00Z", endTime.Format(time.RFC3339))
	})
}
