// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration
// +build !integration

package node_stats

import (
	"slices"
	"testing"

	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/auto_ops_testing"

	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/metricset"
)

func expectValidParsedData(t *testing.T, data metricset.FetcherData[NodesStats]) {
	require.NoError(t, data.Error)
	require.Equal(t, 0, len(data.Reporter.GetErrors()))
	// 2 <= len(events)
	require.LessOrEqual(t, 2, len(data.Reporter.GetEvents()))

	events := data.Reporter.GetEvents()

	auto_ops_testing.CheckAllEventsUseSameTransactionId(t, events)

	nodeList := auto_ops_testing.GetEventsWithField(t, events, "nodes")

	require.Equal(t, 1, len(nodeList))
	require.LessOrEqual(t, 1, len(auto_ops_testing.GetObjectValue(nodeList[0].MetricSetFields, "nodes").(map[string]string)))

	nodeStats := auto_ops_testing.GetEventsWithField(t, events, "name")

	require.LessOrEqual(t, 1, len(nodeStats))
}

func expectValidParsedDetailed(t *testing.T, data metricset.FetcherData[NodesStats]) {
	expectValidParsedData(t, data)

	events := data.Reporter.GetEvents()

	nodeListEvents := auto_ops_testing.GetEventsWithField(t, events, "nodes")
	nodeListEvent := nodeListEvents[0]
	nodeList := auto_ops_testing.GetObjectValue(nodeListEvent.MetricSetFields, "nodes").(map[string]string)

	if data.Version == "7.17.0" {
		require.Equal(t, 1, len(nodeList))
		require.Equal(t, "instance-0000000001", nodeList["deX3GDaCSQSINcDCm-AtDw"])
	} else if data.Version == "8.15.3" {
		require.Equal(t, 59, len(nodeList))
		require.Equal(t, "instance-0000000001", nodeList["deX3GDaCSQSINcDCm-AtDw"])
		require.Equal(t, "instance-0000000105", nodeList["AwqTc41oSDqGpaGKgdBGpA"])
	}

	nodeStatsEvents := auto_ops_testing.GetEventsWithField(t, events, "name")
	node1 := nodeStatsEvents[slices.IndexFunc(nodeStatsEvents, func(event mb.Event) bool { return event.MetricSetFields["name"] == "instance-0000000001" })]
	node1MetricSet := node1.MetricSetFields

	require.Equal(t, "deX3GDaCSQSINcDCm-AtDw", node1MetricSet["id"])
	require.Equal(t, "instance-0000000001", node1MetricSet["name"])

	if data.Version == "7.17.0" {
		require.Equal(t, 1, len(nodeStatsEvents))
		require.EqualValues(t, 1, nodeStatsEvents[0].ModuleFields["total_amount_of_fractions"])

		// metricset fields
		require.Equal(t, "10.42.0.2", node1MetricSet["host"])
		require.Equal(t, true, node1MetricSet["is_elected_master"])
		require.ElementsMatch(t, []string{"data_content", "data_hot", "ingest", "master", "remote_cluster_client", "transform"}, node1MetricSet["roles"])
		require.EqualValues(t, 2337, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.docs.count"))
		require.EqualValues(t, 45203023, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.store.size_in_bytes"))
		require.EqualValues(t, 45203023, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.store.total_data_set_size_in_bytes"))
		require.EqualValues(t, 1390859, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.indexing.index_total"))
		require.EqualValues(t, 942011, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.indexing.index_time_in_millis"))
		require.EqualValues(t, 164, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.indexing.index_failed"))
		require.EqualValues(t, 73560, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.merges.total"))
		require.EqualValues(t, 1101515, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.merges.total_time_in_millis"))
		require.EqualValues(t, 2387966, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.search.query_total"))
		require.EqualValues(t, 1742827, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.search.query_time_in_millis"))
		require.EqualValues(t, 50, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.segments.count"))
		require.EqualValues(t, 2, auto_ops_testing.GetObjectValue(node1MetricSet, "thread_pool.write.threads"))
		require.EqualValues(t, 1777, auto_ops_testing.GetObjectValue(node1MetricSet, "thread_pool.write.completed"))
		require.EqualValues(t, 1, auto_ops_testing.GetObjectValue(node1MetricSet, "thread_pool.snapshot.threads"))
		require.EqualValues(t, 397269, auto_ops_testing.GetObjectValue(node1MetricSet, "thread_pool.snapshot.completed"))

		// no node in this fixture advertises the allowlisted attributes
		require.Nil(t, auto_ops_testing.GetObjectValue(node1MetricSet, "attributes"))
	} else if data.Version == "8.15.3" {
		require.Equal(t, 59, len(nodeStatsEvents))
		require.EqualValues(t, 59, nodeStatsEvents[0].ModuleFields["total_amount_of_fractions"])

		// metricset fields
		require.Equal(t, "172.22.238.181", node1MetricSet["host"])
		require.Equal(t, false, node1MetricSet["is_elected_master"])
		require.ElementsMatch(t, []string{"data_content", "data_hot", "ingest", "remote_cluster_client", "transform"}, node1MetricSet["roles"])
		require.EqualValues(t, 3836668558, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.docs.count"))
		require.EqualValues(t, 814301334447, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.store.size_in_bytes"))
		require.EqualValues(t, 814301334447, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.store.total_data_set_size_in_bytes"))
		require.EqualValues(t, 187857964532, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.indexing.index_total"))
		require.EqualValues(t, 23116646135, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.indexing.index_time_in_millis"))
		require.EqualValues(t, 266, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.indexing.index_failed"))
		require.EqualValues(t, 36933162, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.merges.total"))
		require.EqualValues(t, 34264942295, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.merges.total_time_in_millis"))
		require.EqualValues(t, 175109606, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.search.query_total"))
		require.EqualValues(t, 3464297906, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.search.query_time_in_millis"))
		require.EqualValues(t, 5358, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.segments.count"))
		require.EqualValues(t, 277737431206550, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.bulk.total_size_in_bytes"))
		require.EqualValues(t, 17452535488, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.bulk.total_operations"))
		require.EqualValues(t, 32, auto_ops_testing.GetObjectValue(node1MetricSet, "thread_pool.write.threads"))
		require.EqualValues(t, 24175874622, auto_ops_testing.GetObjectValue(node1MetricSet, "thread_pool.write.completed"))
		require.EqualValues(t, 1, auto_ops_testing.GetObjectValue(node1MetricSet, "thread_pool.snapshot.threads"))
		require.EqualValues(t, 383009, auto_ops_testing.GetObjectValue(node1MetricSet, "thread_pool.snapshot.completed"))

		// both allowlisted attributes present
		require.Equal(t, "zone-0", auto_ops_testing.GetObjectValue(node1MetricSet, "attributes.logical_availability_zone"))
		require.Equal(t, "aws.es.datahot.i3", auto_ops_testing.GetObjectValue(node1MetricSet, "attributes.instance_configuration"))

		// only one of the two present: the missing one must not fail the node
		node105MetricSet := nodeStatsEvents[slices.IndexFunc(nodeStatsEvents, func(event mb.Event) bool { return event.MetricSetFields["name"] == "instance-0000000105" })].MetricSetFields
		require.Equal(t, "zone-2", auto_ops_testing.GetObjectValue(node105MetricSet, "attributes.logical_availability_zone"))
		require.Nil(t, auto_ops_testing.GetObjectValue(node105MetricSet, "attributes.instance_configuration"))

		// neither present: no empty attributes object is emitted
		node107MetricSet := nodeStatsEvents[slices.IndexFunc(nodeStatsEvents, func(event mb.Event) bool { return event.MetricSetFields["name"] == "instance-0000000107" })].MetricSetFields
		require.Nil(t, auto_ops_testing.GetObjectValue(node107MetricSet, "attributes"))
	} else if data.Version == "9.2.0" {
		require.Equal(t, 1, len(nodeStatsEvents))
		require.EqualValues(t, 1, nodeStatsEvents[0].ModuleFields["total_amount_of_fractions"])

		// metricset fields
		require.Equal(t, "172.23.176.224", node1MetricSet["host"])
		require.Equal(t, false, node1MetricSet["is_elected_master"])
		require.ElementsMatch(t, []string{"data_content", "data_hot", "ingest", "master", "remote_cluster_client", "transform"}, node1MetricSet["roles"])
		require.EqualValues(t, 2902603, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.docs.count"))
		require.EqualValues(t, 593809157, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.bulk.total_size_in_bytes"))
		// fixture reports index_failed=155 and index_failed_due_to_version_conflict=155
		require.EqualValues(t, 0, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.indexing.index_failed"))
		require.Nil(t, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.indexing.index_failed_due_to_version_conflict"))
		require.EqualValues(t, 646725, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.bulk.total_operations"))
		require.EqualValues(t, 2818360, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.dense_vector.count"))
		require.EqualValues(t, 4510292000, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.dense_vector.off_heap.total_size_bytes"))

		// both allowlisted attributes present
		require.Equal(t, "zone-1", auto_ops_testing.GetObjectValue(node1MetricSet, "attributes.logical_availability_zone"))
		require.Equal(t, "gcp.es.datahot.n2.68x10x45", auto_ops_testing.GetObjectValue(node1MetricSet, "attributes.instance_configuration"))
	}

	// some ignored values
	require.Nil(t, auto_ops_testing.GetObjectValue(node1MetricSet, "indices.shard_stats"))
}

func expectValidParsedDetailedWithNoCache(t *testing.T, data metricset.FetcherData[NodesStats]) {
	expectValidParsedDetailed(t, data)

	nodeStatsEvents := auto_ops_testing.GetEventsWithField(t, data.Reporter.GetEvents(), "name")
	node1 := nodeStatsEvents[slices.IndexFunc(nodeStatsEvents, func(event mb.Event) bool { return event.MetricSetFields["name"] == "instance-0000000001" })]
	node1MetricSet := node1.MetricSetFields

	require.Nil(t, node1MetricSet["index_failed_rate_per_second"])
	require.Nil(t, node1MetricSet["index_rate_per_second"])
	require.Nil(t, node1MetricSet["merge_rate_per_second"])
	require.Nil(t, node1MetricSet["search_rate_per_second"])
	require.Nil(t, node1MetricSet["ingest_docs_per_second"])
	require.Nil(t, node1MetricSet["ingest_bytes_per_second"])
	require.Nil(t, node1MetricSet["bulk_bytes_per_second"])
	require.Nil(t, node1MetricSet["bulk_operations_per_second"])
	require.Nil(t, node1MetricSet["index_latency_in_millis"])
	require.Nil(t, node1MetricSet["merge_latency_in_millis"])
	require.Nil(t, node1MetricSet["search_latency_in_millis"])
	// no previous sample → cgroup CPU percent must be absent
	require.Nil(t, auto_ops_testing.GetObjectValue(node1MetricSet, "os.cgroup.cpu.usage_percent"))
}

func expectValidParsedDetailedWithCache(t *testing.T, data metricset.FetcherData[NodesStats]) {
	expectValidParsedDetailed(t, data)

	nodeStatsEvents := auto_ops_testing.GetEventsWithField(t, data.Reporter.GetEvents(), "name")
	node1 := nodeStatsEvents[slices.IndexFunc(nodeStatsEvents, func(event mb.Event) bool { return event.MetricSetFields["name"] == "instance-0000000001" })]
	node1MetricSet := node1.MetricSetFields

	// cache_test.go checks for actual caching with exact timing
	require.NotNil(t, node1MetricSet["index_failed_rate_per_second"])
	require.NotNil(t, node1MetricSet["index_rate_per_second"])
	require.NotNil(t, node1MetricSet["merge_rate_per_second"])
	require.NotNil(t, node1MetricSet["search_rate_per_second"])
	require.NotNil(t, node1MetricSet["index_latency_in_millis"])
	require.NotNil(t, node1MetricSet["merge_latency_in_millis"])
	require.NotNil(t, node1MetricSet["search_latency_in_millis"])

	// ingest rates use docs/store which are present on all ES versions
	require.NotNil(t, node1MetricSet["ingest_docs_per_second"])
	require.NotNil(t, node1MetricSet["ingest_bytes_per_second"])
	// bulk rates require indices.bulk which is only present on ES 8+
	if data.Version == "7.17.0" {
		require.Nil(t, node1MetricSet["bulk_bytes_per_second"])
		require.Nil(t, node1MetricSet["bulk_operations_per_second"])
	} else {
		require.NotNil(t, node1MetricSet["bulk_bytes_per_second"])
		require.NotNil(t, node1MetricSet["bulk_operations_per_second"])
	}
	// all three fixture versions carry cgroup counters with a positive quota; the cache
	// is seeded with zero prev-counters (getNodeStatsForNode), so the delta equals the
	// fixture value and the enricher always emits a positive percentage.
	cgroupCpuPct := auto_ops_testing.GetObjectValue(node1MetricSet, "os.cgroup.cpu.usage_percent")
	require.NotNil(t, cgroupCpuPct, "expected os.cgroup.cpu.usage_percent to be set")
	require.Greater(t, cgroupCpuPct.(int64), int64(0))
}

// Expect a valid response from Elasticsearch to create N events
func TestProperlyHandlesResponse(t *testing.T) {
	metricset.RunTestsForFetcherWithGlobFilesAndSetup(t, "./_meta/test/nodes_stats.*.json", setupSuccessfulServer(), useNamedMetricSet, expectValidParsedData, clearCache)
}

// Expect a valid response from Elasticsearch to create N events
func TestProperlyHandlesResponseWithDetails(t *testing.T) {
	metricset.RunTestsForFetcherWithGlobFilesAndSetup(t, "./_meta/test/nodes_stats.*.json", setupSuccessfulServer(), useNamedMetricSet, expectValidParsedDetailedWithNoCache, clearCache)
}

// Expect a valid response from Elasticsearch to create N events that run after a previous run that sets up the cache.
func TestProperlyHandlesResponseWithDetailsWithCache(t *testing.T) {
	metricset.RunTestsForFetcherWithGlobFilesAndSetup(t, "./_meta/test/nodes_stats.*.json", setupSuccessfulServer(), useNamedMetricSet, expectValidParsedDetailedWithCache, func() {
		previous := getNodeStatsForNode(0)
		// the 9.2.0 fixture reports only version conflicts, which are excluded, so index_failed is 0 and must not
		// look like a counter reset compared to the cached sample
		_, _ = previous.Put("indices.indexing.index_failed", int64(0))

		initCache(map[string]mapstr.M{
			"deX3GDaCSQSINcDCm-AtDw": previous,
		}, 10)
	})
}

func TestExcludeVersionConflictsFromIndexFailed(t *testing.T) {
	tests := []struct {
		name     string
		node     map[string]any
		metrics  mapstr.M
		expected any
	}{
		{
			name:     "conflict field absent leaves value unchanged",
			node:     map[string]any{"indices": map[string]any{"indexing": map[string]any{"index_failed": float64(10)}}},
			metrics:  mapstr.M{"indices": mapstr.M{"indexing": mapstr.M{"index_failed": int64(10)}}},
			expected: int64(10),
		},
		{
			name:     "conflicts are subtracted",
			node:     map[string]any{"indices": map[string]any{"indexing": map[string]any{"index_failed": float64(10), "index_failed_due_to_version_conflict": float64(4)}}},
			metrics:  mapstr.M{"indices": mapstr.M{"indexing": mapstr.M{"index_failed": int64(10)}}},
			expected: int64(6),
		},
		{
			name:     "conflicts greater than failures are clamped",
			node:     map[string]any{"indices": map[string]any{"indexing": map[string]any{"index_failed": float64(3), "index_failed_due_to_version_conflict": float64(10)}}},
			metrics:  mapstr.M{"indices": mapstr.M{"indexing": mapstr.M{"index_failed": int64(3)}}},
			expected: int64(0),
		},
		{
			name:     "non numeric conflict value is ignored",
			node:     map[string]any{"indices": map[string]any{"indexing": map[string]any{"index_failed": float64(10), "index_failed_due_to_version_conflict": "oops"}}},
			metrics:  mapstr.M{"indices": mapstr.M{"indexing": mapstr.M{"index_failed": int64(10)}}},
			expected: int64(10),
		},
		{
			name:     "index_failed absent is not created",
			node:     map[string]any{"indices": map[string]any{"indexing": map[string]any{"index_failed_due_to_version_conflict": float64(4)}}},
			metrics:  mapstr.M{"indices": mapstr.M{"indexing": mapstr.M{}}},
			expected: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			excludeVersionConflictsFromIndexFailed(test.node, test.metrics)

			value, _ := test.metrics.GetValue("indices.indexing.index_failed")

			require.Equal(t, test.expected, value, "unexpected index_failed")
		})
	}
}
