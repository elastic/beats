// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration
// +build !integration

package cluster_settings

import (
	"strings"
	"testing"

	"github.com/elastic/beats/v7/metricbeat/mb"
	mbtest "github.com/elastic/beats/v7/metricbeat/mb/testing"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/auto_ops_testing"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/metricset"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/utils"

	"github.com/stretchr/testify/require"
)

// Tests that Cluster Info is consistently reported, the Cluster Name, and the dynamic status from the filename
func expectValidParsedData(t *testing.T, data metricset.FetcherData[map[string]interface{}]) {
	require.NoError(t, data.Error)
	require.Equal(t, 0, len(data.Reporter.GetErrors()))
	require.Equal(t, 1, len(data.Reporter.GetEvents()))

	event := data.Reporter.GetEvents()[0]

	auto_ops_testing.CheckEventWithoutTransactionId(t, event, data.ClusterInfo)

	// metrics exist
	require.True(t, len(*event.MetricSetFields.FlattenKeys()) > 3)

	// filename includes the "display_name" as the second part
	displayName := strings.Split(data.File, ".")[1]

	require.Equal(t, displayName, auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.metadata.display_name"))

	// schema is expected to drop this field if it appears (it does in one file)
	require.Nil(t, auto_ops_testing.GetObjectValue(event.MetricSetFields, "ignored_field"))

	// fixtures are told apart by display name: stateful clusters are "my-cluster", the rest are Serverless projects
	switch displayName {
	case "my-cluster":
		expectStatefulSettings(t, data, event)

		// min_search_vcu only exists on Serverless, so stateful clusters never report it
		require.NotContains(t, auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search"), "min_search_vcu")
	case "my-search-project", "my-unset-project":
		expectServerlessSettings(t, event, displayName)
	default:
		require.Failf(t, "unexpected fixture", "no expectations for display name %q in %s", displayName, data.File)
	}
}

func expectServerlessSettings(t *testing.T, event mb.Event, displayName string) {
	require.Equal(t, "20000", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.max_shards_per_node"))
	require.ElementsMatch(t, []string{"/usr/share/elasticsearch/data"}, auto_ops_testing.GetObjectValue(event.MetricSetFields, "path.data"))

	// the other serverless.search settings are unaffected and keep being reported as strings
	require.Equal(t, "1d", auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.boost_window"))
	require.Equal(t, "200", auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.search_power_max"))
	require.Equal(t, "200", auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.search_power_min"))

	switch displayName {
	case "my-search-project":
		// persistent "4" overrides the "-1" default and is reported as a whole number, not a string
		require.Equal(t, int64(4), auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.min_search_vcu"))

		// persistent watermarks override the disabled (-1b) defaults and are reported as bytes
		require.Equal(t, int64(800)<<30, auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.low_watermark.data_size"))
		require.Equal(t, int64(1)<<40, auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.high_watermark.data_size"))
		require.Equal(t, int64(90), auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.high_watermark.hysteresis_percentage"))
	case "my-unset-project":
		// only the "-1" default exists, which means unset: the field is omitted instead of reported as -1
		require.NotContains(t, auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search"), "min_search_vcu")

		// both watermarks are disabled (-1b) so their data_size is omitted, while the default hysteresis is kept
		require.Nil(t, auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.low_watermark.data_size"))
		require.Nil(t, auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.high_watermark.data_size"))
		// the low watermark has nothing left, so its empty object is not emitted; the high one keeps the hysteresis
		require.Nil(t, auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.low_watermark"))
		require.Equal(t, int64(95), auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.high_watermark.hysteresis_percentage"))
	default:
		require.Failf(t, "unexpected serverless fixture", "no expectations for display name %q", displayName)
	}
}

func expectStatefulSettings(t *testing.T, data metricset.FetcherData[map[string]any], event mb.Event) {
	// Settings are flattened with precedence: transient > persistent > defaults
	require.Equal(t, "4000", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.max_shards_per_node"))
	require.ElementsMatch(t, []string{"/app/data"}, auto_ops_testing.GetObjectValue(event.MetricSetFields, "path.data"))
	require.Equal(t, "3", auto_ops_testing.GetObjectValue(event.MetricSetFields, "serverless.search.search_power_min"))

	// the frozen flood stage watermark is reported alongside the regular flood stage watermark
	require.Equal(t, "95%", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.allocation.disk.watermark.flood_stage"))
	require.Equal(t, "95%", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.allocation.disk.watermark.flood_stage_frozen"))

	// allocation and rebalance settings present in every supported version
	require.Equal(t, "all", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.allocation.enable"))
	require.Equal(t, "all", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.rebalance.enable"))
	require.Equal(t, "4", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.allocation.node_initial_primaries_recoveries"))
	require.Equal(t, "true", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.allocation.disk.threshold_enabled"))

	// awareness attributes are a list setting, so they survive as an array rather than a string
	require.ElementsMatch(t, []string{"region", "logical_availability_zone"}, auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.allocation.awareness.attributes"))

	// gateway.* is static node-scoped config, so it is only ever reported from defaults
	require.Equal(t, "0", auto_ops_testing.GetObjectValue(event.MetricSetFields, "gateway.expected_data_nodes"))
	require.Equal(t, "-1", auto_ops_testing.GetObjectValue(event.MetricSetFields, "gateway.recover_after_data_nodes"))
	require.Equal(t, "5m", auto_ops_testing.GetObjectValue(event.MetricSetFields, "gateway.recover_after_time"))

	// version-specific settings
	if data.Version == "7.17.0" {
		// the pre-8.0 gateway settings, removed in 8.0 in favour of the *_data_nodes variants
		require.Equal(t, "0", auto_ops_testing.GetObjectValue(event.MetricSetFields, "gateway.expected_nodes"))
		require.Equal(t, "-1", auto_ops_testing.GetObjectValue(event.MetricSetFields, "gateway.recover_after_nodes"))

		// transient overrides persistent for auto_create_index
		require.Equal(t, "false", auto_ops_testing.GetObjectValue(event.MetricSetFields, "action.auto_create_index"))

		// the shard filter groups accept _tier alongside _ip/_host/_name
		require.Equal(t, "", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.allocation.exclude._tier"))
		require.Equal(t, "", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.allocation.include._tier"))
		require.Equal(t, "", auto_ops_testing.GetObjectValue(event.MetricSetFields, "cluster.routing.allocation.require._tier"))

		// discovery.zen.* is a 7.x-only namespace
		require.Equal(t, "-1", auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen.minimum_master_nodes"))
		require.Equal(t, "3s", auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen.ping_timeout"))
		require.Equal(t, "60000ms", auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen.join_timeout"))
		require.Equal(t, "30s", auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen.publish_timeout"))
		require.Equal(t, "30s", auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen.fd.ping_timeout"))
		require.Equal(t, "30000ms", auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen.master_election.wait_for_joins_timeout"))
		// list settings are reported as empty arrays rather than dropped
		require.Equal(t, []any{}, auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen.hosts_provider"))

		// `hosts` is a list and `hosts.resolve_timeout` a literal dotted sibling key: both are reported
		require.Equal(t, []any{}, auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen.ping.unicast.hosts"))
		require.Equal(t, "5s", auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen.ping.unicast.hosts_resolve_timeout"))

		// this cluster has no archived settings, so the key is absent rather than empty
		require.NotContains(t, event.MetricSetFields, "archived")
	} else if data.Version == "8.15.3" {
		require.Equal(t, ".ent-search-*-logs-*,-.ent-search-*,+*", auto_ops_testing.GetObjectValue(event.MetricSetFields, "action.auto_create_index"))

		// discovery.zen.* was removed in 8.0, so nothing is reported for it
		require.Nil(t, auto_ops_testing.GetObjectValue(event.MetricSetFields, "discovery.zen"))

		// likewise the pre-8.0 gateway settings
		require.Nil(t, auto_ops_testing.GetObjectValue(event.MetricSetFields, "gateway.expected_nodes"))
		require.Nil(t, auto_ops_testing.GetObjectValue(event.MetricSetFields, "gateway.recover_after_nodes"))

		// archived setting names are reported with the `archived.` prefix stripped, unioned across
		// persistent and transient rather than one scope overriding the other, and sorted. The
		// fixture nests most keys but leaves `disk.include_relocations` as a literal dotted key,
		// because Elasticsearch emits both shapes.
		require.Equal(t, []string{
			"cluster.routing.allocation.disk.include_relocations",
			"search.remote.connect",
			"xpack.monitoring.exporters.cloud_monitoring.type",
		}, auto_ops_testing.GetObjectValue(event.MetricSetFields, "archived"))
	}
}

// Expect a valid response from Elasticsearch to create a single event
func TestProperlyHandlesResponse(t *testing.T) {
	metricset.RunTestsForServerlessMetricSetWithGlobFiles(t, "./_meta/test/cluster_settings.*.json", ClusterSettingsMetricSet, func(r mb.ReporterV2, info *utils.ClusterInfo, settings *map[string]any) error {
		return eventsMapping(logptest.NewTestingLogger(t, ""), r, info, settings)
	}, expectValidParsedData)
}

func TestCollectArchivedSettings(t *testing.T) {
	tests := map[string]struct {
		settings map[string]any
		expected []string
	}{
		"no archived settings": {
			settings: map[string]any{
				"persistent": map[string]any{"cluster": map[string]any{"max_shards_per_node": "4000"}},
				"transient":  map[string]any{},
			},
			expected: nil,
		},
		"an empty archived object contributes no names": {
			settings: map[string]any{
				"persistent": map[string]any{"archived": map[string]any{}},
			},
			expected: nil,
		},
		"nested and literal dotted keys flatten to the same shape": {
			settings: map[string]any{
				"persistent": map[string]any{
					"archived": map[string]any{
						"search": map[string]any{"remote": map[string]any{"connect": "false"}},
						"cluster": map[string]any{
							"routing": map[string]any{"allocation.disk.include_relocations": "false"},
						},
					},
				},
			},
			expected: []string{
				"cluster.routing.allocation.disk.include_relocations",
				"search.remote.connect",
			},
		},
		"persistent and transient are unioned, not overridden": {
			settings: map[string]any{
				"persistent": map[string]any{
					"archived": map[string]any{"xpack": map[string]any{"monitoring": map[string]any{"enabled": "true"}}},
				},
				"transient": map[string]any{
					"archived": map[string]any{"search": map[string]any{"remote": map[string]any{"connect": "false"}}},
				},
			},
			expected: []string{"search.remote.connect", "xpack.monitoring.enabled"},
		},
		"a name archived in both scopes is reported once": {
			settings: map[string]any{
				"persistent": map[string]any{
					"archived": map[string]any{"search": map[string]any{"remote": map[string]any{"connect": "false"}}},
				},
				"transient": map[string]any{
					"archived": map[string]any{"search": map[string]any{"remote": map[string]any{"connect": "true"}}},
				},
			},
			expected: []string{"search.remote.connect"},
		},
		"list values are reported by name only": {
			settings: map[string]any{
				"persistent": map[string]any{
					"archived": map[string]any{"discovery": map[string]any{"zen": map[string]any{"hosts_provider": []any{"file"}}}},
				},
			},
			expected: []string{"discovery.zen.hosts_provider"},
		},
		"defaults are ignored: archived settings only exist in cluster state": {
			settings: map[string]any{
				"defaults": map[string]any{
					"archived": map[string]any{"search": map[string]any{"remote": map[string]any{"connect": "false"}}},
				},
			},
			expected: nil,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.expected, collectArchivedSettings(test.settings))
		})
	}
}

// Go randomises map iteration order, so the same response must still produce an identical list.
func TestCollectArchivedSettingsIsDeterministic(t *testing.T) {
	settings := map[string]any{
		"persistent": map[string]any{
			"archived": map[string]any{
				"xpack":   map[string]any{"monitoring": map[string]any{"enabled": "true"}},
				"search":  map[string]any{"remote": map[string]any{"connect": "false"}},
				"cluster": map[string]any{"routing": map[string]any{"allocation.disk.include_relocations": "false"}},
			},
		},
		"transient": map[string]any{
			"archived": map[string]any{"node": map[string]any{"max_local_storage_nodes": "1"}},
		},
	}

	first := collectArchivedSettings(settings)

	for range 50 {
		require.Equal(t, first, collectArchivedSettings(settings))
	}
}

// serverlessScope builds one scope (defaults/persistent/transient) of a _cluster/settings response.
func serverlessScope(settings map[string]any) map[string]any {
	return map[string]any{"serverless": map[string]any{"search": settings}}
}

// min_search_vcu is the only numeric setting here: Elasticsearch returns it as a string, `-1` means
// unset, and it must reach the event as an int64 (or not at all) so it can be mapped as a number.
func TestMinSearchVCU(t *testing.T) {
	const key = "serverless.search.min_search_vcu"

	tests := map[string]struct {
		settings map[string]any
		// nil means the field must be absent from the event
		expected any
	}{
		"read from defaults": {
			settings: map[string]any{"defaults": serverlessScope(map[string]any{"min_search_vcu": "8"})},
			expected: int64(8),
		},
		"read from persistent": {
			settings: map[string]any{
				"defaults":   map[string]any{},
				"persistent": serverlessScope(map[string]any{"min_search_vcu": "8"}),
			},
			expected: int64(8),
		},
		"read from transient": {
			settings: map[string]any{
				"defaults":  map[string]any{},
				"transient": serverlessScope(map[string]any{"min_search_vcu": "8"}),
			},
			expected: int64(8),
		},
		"persistent overrides the unset default": {
			settings: map[string]any{
				"defaults":   serverlessScope(map[string]any{"min_search_vcu": "-1"}),
				"persistent": serverlessScope(map[string]any{"min_search_vcu": "4"}),
			},
			expected: int64(4),
		},
		"transient overrides persistent and defaults": {
			settings: map[string]any{
				"defaults":   serverlessScope(map[string]any{"min_search_vcu": "-1"}),
				"persistent": serverlessScope(map[string]any{"min_search_vcu": "8"}),
				"transient":  serverlessScope(map[string]any{"min_search_vcu": "12"}),
			},
			expected: int64(12),
		},
		"unset (-1) default is ignored": {
			settings: map[string]any{"defaults": serverlessScope(map[string]any{"min_search_vcu": "-1"})},
			expected: nil,
		},
		"unset (-1) persistent is ignored": {
			settings: map[string]any{
				"defaults":   map[string]any{},
				"persistent": serverlessScope(map[string]any{"min_search_vcu": "-1"}),
			},
			expected: nil,
		},
		"unset (-1) in a higher scope hides a lower scope value": {
			settings: map[string]any{
				"defaults":   map[string]any{},
				"persistent": serverlessScope(map[string]any{"min_search_vcu": "8"}),
				"transient":  serverlessScope(map[string]any{"min_search_vcu": "-1"}),
			},
			expected: nil,
		},
		"absent everywhere": {
			settings: map[string]any{
				"defaults":   serverlessScope(map[string]any{}),
				"persistent": serverlessScope(map[string]any{}),
			},
			expected: nil,
		},
		"no serverless settings at all (stateful cluster)": {
			settings: map[string]any{"defaults": map[string]any{}, "persistent": map[string]any{}},
			expected: nil,
		},
		"null value": {
			settings: map[string]any{
				"defaults":   map[string]any{},
				"persistent": serverlessScope(map[string]any{"min_search_vcu": nil}),
			},
			expected: nil,
		},
		"null in a higher scope hides a valid lower scope value": {
			settings: map[string]any{
				"defaults":  serverlessScope(map[string]any{"min_search_vcu": "8"}),
				"transient": serverlessScope(map[string]any{"min_search_vcu": nil}),
			},
			expected: nil,
		},
		"non-string in a higher scope hides a valid lower scope value": {
			settings: map[string]any{
				"defaults":   serverlessScope(map[string]any{"min_search_vcu": "8"}),
				"persistent": serverlessScope(map[string]any{"min_search_vcu": true}),
			},
			expected: nil,
		},
		"non-numeric value": {
			settings: map[string]any{"defaults": serverlessScope(map[string]any{"min_search_vcu": "abc"})},
			expected: nil,
		},
		"fractional value": {
			settings: map[string]any{"defaults": serverlessScope(map[string]any{"min_search_vcu": "2.5"})},
			expected: nil,
		},
		"negative value other than -1": {
			settings: map[string]any{"defaults": serverlessScope(map[string]any{"min_search_vcu": "-5"})},
			expected: nil,
		},
		"empty string": {
			settings: map[string]any{"defaults": serverlessScope(map[string]any{"min_search_vcu": ""})},
			expected: nil,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// a sibling setting proves an unset or malformed min_search_vcu never breaks the event
			settings := test.settings
			settings["persistent"] = withSiblings(settings["persistent"])

			reporter := &mbtest.CapturingReporterV2{}
			info := auto_ops_testing.CreateClusterInfo("8.11.0")

			require.NoError(t, eventsMapping(logptest.NewTestingLogger(t, ""), reporter, &info, &settings))
			require.Empty(t, reporter.GetErrors(), "no error events are expected")
			require.Len(t, reporter.GetEvents(), 1, "exactly one event is expected")

			fields := reporter.GetEvents()[0].MetricSetFields

			require.Equal(t, "3", auto_ops_testing.GetObjectValue(fields, "serverless.search.search_power_min"), "sibling settings must be kept")

			if test.expected == nil {
				require.NotContains(t, auto_ops_testing.GetObjectValue(fields, "serverless.search"), "min_search_vcu", "unset settings must be omitted")
				return
			}

			require.Equal(t, test.expected, auto_ops_testing.GetObjectValue(fields, key), "must be reported as a whole number")
		})
	}
}

// withSiblings adds search_power_min next to whatever the persistent scope already holds.
func withSiblings(persistent any) map[string]any {
	scope, ok := persistent.(map[string]any)
	if !ok {
		scope = map[string]any{}
	}

	search, ok := scope["serverless"].(map[string]any)
	if !ok {
		search = map[string]any{"search": map[string]any{}}
		scope["serverless"] = search
	}

	search["search"].(map[string]any)["search_power_min"] = "3"

	return scope
}
<<<<<<< HEAD
=======

// the watermark data_size settings are byte sizes ("100gb"); `-1b` means disabled. They must reach the
// event as an int64 number of bytes (or not at all) so they can be mapped as a number and aggregated.
func TestWatermarkDataSize(t *testing.T) {
	const (
		lowKey  = "serverless.search.low_watermark.data_size"
		highKey = "serverless.search.high_watermark.data_size"
	)

	watermarks := func(low any, high any) map[string]any {
		return serverlessScope(map[string]any{
			"low_watermark":  map[string]any{"data_size": low},
			"high_watermark": map[string]any{"data_size": high},
		})
	}

	tests := map[string]struct {
		settings map[string]any
		// nil means the field must be absent from the event
		low  any
		high any
	}{
		"both set in persistent": {
			settings: map[string]any{"defaults": watermarks("-1b", "-1b"), "persistent": watermarks("800gb", "1tb")},
			low:      int64(800) << 30,
			high:     int64(1) << 40,
		},
		"every unit is read in powers of 1024": {
			settings: map[string]any{"defaults": watermarks("1KB", "2mb"), "persistent": watermarks("1pb", "5b")},
			low:      int64(1) << 50,
			high:     int64(5),
		},
		"units on the defaults scope": {
			settings: map[string]any{"defaults": watermarks("1kb", "2mb")},
			low:      int64(1) << 10,
			high:     int64(2) << 20,
		},
		"disabled defaults are omitted": {
			settings: map[string]any{"defaults": watermarks("-1b", "-1b")},
		},
		"transient overrides persistent": {
			settings: map[string]any{
				"defaults":   watermarks("-1b", "-1b"),
				"persistent": watermarks("800gb", "1tb"),
				"transient":  watermarks("100gb", "200gb"),
			},
			low:  int64(100) << 30,
			high: int64(200) << 30,
		},
		"disabled in a higher scope hides a lower scope value": {
			settings: map[string]any{
				"defaults":   map[string]any{},
				"persistent": watermarks("800gb", "1tb"),
				"transient":  watermarks("-1b", "-1b"),
			},
		},
		"null in a higher scope hides a lower scope value": {
			settings: map[string]any{
				"defaults":  watermarks("800gb", "1tb"),
				"transient": watermarks(nil, nil),
			},
		},
		"non-string in a higher scope hides a lower scope value": {
			settings: map[string]any{
				"defaults":   watermarks("800gb", "1tb"),
				"persistent": watermarks(true, 5),
			},
		},
		"each watermark is independent": {
			settings: map[string]any{"defaults": watermarks("-1b", "1tb")},
			high:     int64(1) << 40,
		},
		"invalid values": {
			settings: map[string]any{"defaults": watermarks("abc", "10xb")},
		},
		"short suffixes": {
			settings: map[string]any{"defaults": watermarks("-1b", "-1b"), "persistent": watermarks("800g", "1t")},
			low:      int64(800) << 30,
			high:     int64(1) << 40,
		},
		"remaining short suffixes": {
			settings: map[string]any{"defaults": watermarks("-1b", "-1b"), "persistent": watermarks("2K", "1p")},
			low:      int64(2) << 10,
			high:     int64(1) << 50,
		},
		"megabyte short suffix": {
			settings: map[string]any{"defaults": watermarks("-1b", "-1b"), "persistent": watermarks("3m", "1b")},
			low:      int64(3) << 20,
			high:     int64(1),
		},
		"whitespace around the number and unit": {
			settings: map[string]any{"defaults": watermarks("-1b", "-1b"), "persistent": watermarks("800 gb", " 1tb ")},
			low:      int64(800) << 30,
			high:     int64(1) << 40,
		},
		"unit-less zero": {
			settings: map[string]any{"defaults": watermarks("-1b", "-1b"), "persistent": watermarks("0", "0")},
			low:      int64(0),
			high:     int64(0),
		},
		"fractional values": {
			settings: map[string]any{"defaults": watermarks("-1b", "-1b"), "persistent": watermarks("1.5tb", "0.5g")},
			low:      int64(3) << 39,
			high:     int64(1) << 29,
		},
		"fractional values are rounded up to whole bytes like Elasticsearch": {
			settings: map[string]any{"defaults": watermarks("-1b", "-1b"), "persistent": watermarks("1.1kb", "0.01kb")},
			low:      int64(1127),
			high:     int64(11),
		},
		"negative fractional values": {
			settings: map[string]any{"defaults": watermarks("-0.0001kb", "-1.5gb")},
		},
		"unit-less non-zero values": {
			settings: map[string]any{"defaults": watermarks("100", "5")},
		},
		"fractional bytes": {
			settings: map[string]any{"defaults": watermarks("1.5b", "1.5")},
		},
		"overflowing values": {
			settings: map[string]any{"defaults": watermarks("99999999pb", "9000000000000000000.5k")},
		},
		"empty and negative values": {
			settings: map[string]any{"defaults": watermarks("", "-5gb")},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			settings := test.settings

			reporter := &mbtest.CapturingReporterV2{}
			info := auto_ops_testing.CreateClusterInfo("8.11.0")

			require.NoError(t, eventsMapping(logptest.NewTestingLogger(t, ""), reporter, &info, &settings))
			require.Empty(t, reporter.GetErrors(), "no error events are expected")
			require.Len(t, reporter.GetEvents(), 1, "exactly one event is expected")

			fields := reporter.GetEvents()[0].MetricSetFields

			// the watermarks hold nothing but data_size here, so an omitted size must not leave an empty object
			for key, expected := range map[string]any{lowKey: test.low, highKey: test.high} {
				if expected == nil {
					require.Nil(t, auto_ops_testing.GetObjectValue(fields, key), "%s must be omitted", key)
					require.Nil(t, auto_ops_testing.GetObjectValue(fields, strings.TrimSuffix(key, ".data_size")), "%s must not leave an empty object", key)
					continue
				}

				require.Equal(t, expected, auto_ops_testing.GetObjectValue(fields, key), "%s must be reported in bytes", key)
			}
		})
	}
}

// the hysteresis percentage is a whole number between 50 and 100; anything else is dropped.
func TestWatermarkHysteresisPercentage(t *testing.T) {
	const key = "serverless.search.high_watermark.hysteresis_percentage"

	hysteresis := func(value any) map[string]any {
		return serverlessScope(map[string]any{"high_watermark": map[string]any{"hysteresis_percentage": value}})
	}

	tests := map[string]struct {
		settings map[string]any
		// nil means the field must be absent from the event
		expected any
	}{
		"default":                   {settings: map[string]any{"defaults": hysteresis("95")}, expected: int64(95)},
		"persistent overrides":      {settings: map[string]any{"defaults": hysteresis("95"), "persistent": hysteresis("80")}, expected: int64(80)},
		"transient overrides":       {settings: map[string]any{"defaults": hysteresis("95"), "transient": hysteresis("100")}, expected: int64(100)},
		"lower bound":               {settings: map[string]any{"defaults": hysteresis("50")}, expected: int64(50)},
		"upper bound":               {settings: map[string]any{"defaults": hysteresis("100")}, expected: int64(100)},
		"below lower bound":         {settings: map[string]any{"defaults": hysteresis("49")}},
		"above upper bound":         {settings: map[string]any{"defaults": hysteresis("101")}},
		"negative":                  {settings: map[string]any{"defaults": hysteresis("-1")}},
		"out of range hides lower":  {settings: map[string]any{"defaults": hysteresis("95"), "transient": hysteresis("30")}},
		"fractional":                {settings: map[string]any{"defaults": hysteresis("95.5")}},
		"non-numeric":               {settings: map[string]any{"defaults": hysteresis("abc")}},
		"null":                      {settings: map[string]any{"defaults": hysteresis(nil)}},
		"invalid hides lower scope": {settings: map[string]any{"defaults": hysteresis("95"), "transient": hysteresis("abc")}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			settings := test.settings

			reporter := &mbtest.CapturingReporterV2{}
			info := auto_ops_testing.CreateClusterInfo("8.11.0")

			require.NoError(t, eventsMapping(logptest.NewTestingLogger(t, ""), reporter, &info, &settings))
			require.Empty(t, reporter.GetErrors(), "no error events are expected")
			require.Len(t, reporter.GetEvents(), 1, "exactly one event is expected")

			fields := reporter.GetEvents()[0].MetricSetFields

			if test.expected == nil {
				require.Nil(t, auto_ops_testing.GetObjectValue(fields, key), "invalid values must be omitted")
				return
			}

			require.Equal(t, test.expected, auto_ops_testing.GetObjectValue(fields, key))
		})
	}
}

// routingScope builds one scope (defaults/persistent/transient) of a _cluster/settings response
// holding only cluster.routing settings.
func routingScope(settings map[string]any) map[string]any {
	return map[string]any{"cluster": map[string]any{"routing": settings}}
}

// use_adaptive_replica_selection is read by the analyzer's ENABLE_ADAPTIVE_REPLICA_SELECTION check,
// which stays silent when the value is missing, so it must be reported with the same
// transient > persistent > defaults precedence as every other setting.
func TestUseAdaptiveReplicaSelection(t *testing.T) {
	const key = "cluster.routing.use_adaptive_replica_selection"

	tests := map[string]struct {
		settings map[string]any
		// nil means the field must be absent from the event
		expected any
	}{
		"read from defaults": {
			settings: map[string]any{"defaults": routingScope(map[string]any{"use_adaptive_replica_selection": "true"})},
			expected: "true",
		},
		"persistent overrides defaults": {
			settings: map[string]any{
				"defaults":   routingScope(map[string]any{"use_adaptive_replica_selection": "true"}),
				"persistent": routingScope(map[string]any{"use_adaptive_replica_selection": "false"}),
			},
			expected: "false",
		},
		"transient overrides persistent and defaults": {
			settings: map[string]any{
				"defaults":   routingScope(map[string]any{"use_adaptive_replica_selection": "true"}),
				"persistent": routingScope(map[string]any{"use_adaptive_replica_selection": "false"}),
				"transient":  routingScope(map[string]any{"use_adaptive_replica_selection": "true"}),
			},
			expected: "true",
		},
		"absent everywhere": {
			settings: map[string]any{
				"defaults":   routingScope(map[string]any{"allocation": map[string]any{"enable": "all"}}),
				"persistent": routingScope(map[string]any{}),
			},
			expected: nil,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			settings := test.settings

			reporter := &mbtest.CapturingReporterV2{}
			info := auto_ops_testing.CreateClusterInfo("8.11.0")

			require.NoError(t, eventsMapping(logptest.NewTestingLogger(t, ""), reporter, &info, &settings))
			require.Empty(t, reporter.GetErrors(), "no error events are expected")
			require.Len(t, reporter.GetEvents(), 1, "exactly one event is expected")

			fields := reporter.GetEvents()[0].MetricSetFields

			if test.expected == nil {
				_, err := fields.GetValue(key)
				require.Error(t, err, "a missing setting must be omitted, not reported empty")
				return
			}

			require.Equal(t, test.expected, auto_ops_testing.GetObjectValue(fields, key), "setting must be reported with scope precedence applied")
		})
	}
}
>>>>>>> cd0b687 ([AutoOps] Fetch VectorDB storage watermark cluster settings (#55000))
