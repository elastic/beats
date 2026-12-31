// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package management

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"
	"github.com/elastic/elastic-agent-client/v7/pkg/proto"
)

func TestBareConfig(t *testing.T) {
	// config with datastreams, metadata, etc, removed
	rawExpected := proto.UnitExpectedConfig{
		Id:   "system/metrics-system-default-system",
		Type: "system/metrics",
		Name: "system-1",
		Streams: []*proto.Stream{
			{
				Id: "system/metrics-system.filesystem-default-system",
				Source: requireNewStruct(t, map[string]any{
					"metricsets": []any{"filesystem"},
					"period":     "1m",
				}),
			},
		},
	}

	cfgMap := buildConfigMap(t, &rawExpected, &client.AgentInfo{ID: "beat-ID", Version: "8.0.0", Snapshot: true, Tags: []string{"production", "team-payments"}})

	// Actual checks
	processorFields := map[string]any{
		"add_fields.fields.stream_id": "system/metrics-system.filesystem-default-system",
		"add_fields.fields.dataset":   "generic",
		"add_fields.fields.namespace": "default",
		"add_fields.fields.type":      "log",
		"add_fields.fields.input_id":  "system/metrics-system-default-system",
		"add_fields.fields.id":        "beat-ID",
		"add_tags.tags":               []any{"production", "team-payments"},
	}
	findFieldsInProcessors(t, processorFields, cfgMap)
}

func TestBareConfigForReceiver(t *testing.T) {
	// config with datastreams, metadata, etc, removed
	rawExpected := proto.UnitExpectedConfig{
		Id:   "system/metrics-system-default-system",
		Type: "system/metrics",
		Name: "system-1",
		Streams: []*proto.Stream{
			{
				Id: "system/metrics-system.filesystem-default-system",
				Source: requireNewStruct(t, map[string]any{
					"metricsets": []any{"filesystem"},
					"period":     "1m",
				}),
			},
		},
	}

	streams, err := CreateInputsFromStreamsForReceiver(&rawExpected, "log", &client.AgentInfo{ID: "beat-ID", Version: "8.0.0", Snapshot: true, Tags: []string{"production", "team-payments"}})
	require.NoError(t, err, "error in CreateInputsFromStreamsForReceiver")
	reloadCfg, err := CreateReloadConfigFromInputs(streams)
	require.NoError(t, err, "error in CreateReloadConfigFromInputs")
	cfgMap := mapstr.M{}
	err = reloadCfg[0].Config.Unpack(&cfgMap)
	require.NoError(t, err, "error in unpack for config %#v", reloadCfg[0].Config)

	// Actual checks
	processorFields := map[string]any{
		"add_agent_metadata.stream_id":             "system/metrics-system.filesystem-default-system",
		"add_agent_metadata.data_stream.dataset":   "generic",
		"add_agent_metadata.data_stream.namespace": "default",
		"add_agent_metadata.data_stream.type":      "log",
		"add_agent_metadata.input_id":              "system/metrics-system-default-system",
		"add_agent_metadata.elastic_agent.id":      "beat-ID",
		"add_agent_metadata.tags":                  []any{"production", "team-payments"},
	}
	findFieldsInProcessors(t, processorFields, cfgMap)
}

// add_agent_metadata sets the policy data stream for every receiver input except
// Synthetics, where Heartbeat routes screenshot and network events to their own
// datasets and gets the policy data stream through its data_stream setting.
func TestReceiverAgentMetadataDataStream(t *testing.T) {
	cases := []struct {
		inputType      string
		heartbeatOwned bool
	}{
		{inputType: "system/metrics"},
		{inputType: "filestream"},
		{inputType: "synthetics/browser", heartbeatOwned: true},
		{inputType: "synthetics/api", heartbeatOwned: true},
	}

	for _, tc := range cases {
		t.Run(tc.inputType, func(t *testing.T) {
			rawExpected := proto.UnitExpectedConfig{
				Id:         "unit-id",
				Type:       tc.inputType,
				DataStream: &proto.DataStream{Namespace: "custom-ns"},
				Streams: []*proto.Stream{{
					Id:         "stream-id",
					DataStream: &proto.DataStream{Type: "metrics", Dataset: "e2e"},
					Source:     requireNewStruct(t, map[string]any{"period": "1m"}),
				}},
			}
			inputs, err := CreateInputsFromStreamsForReceiver(&rawExpected, "logs", &client.AgentInfo{ID: "agent-id", Version: "9.7.0"})
			require.NoError(t, err)
			require.Len(t, inputs, 1)
			reloadCfg, err := CreateReloadConfigFromInputs(inputs)
			require.NoError(t, err)
			cfgMap := mapstr.M{}
			require.NoError(t, reloadCfg[0].Config.Unpack(&cfgMap))

			findFieldsInProcessors(t, map[string]any{"add_agent_metadata.elastic_agent.id": "agent-id"}, cfgMap)
			wantDataStream := map[string]any{"type": "metrics", "dataset": "e2e", "namespace": "custom-ns"}
			if tc.heartbeatOwned {
				procList, ok := cfgMap["processors"].([]any)
				require.True(t, ok, "must be a list of processors")
				for _, proc := range procList {
					p, ok := proc.(map[string]any)
					require.True(t, ok, "must be a map[string]any")
					hasMetadataDataStream, err := mapstr.M(p).HasKey("add_agent_metadata.data_stream")
					require.NoError(t, err)
					assert.False(t, hasMetadataDataStream, "add_agent_metadata must not overwrite the Synthetics data stream")
				}
				gotDataStream, err := cfgMap.GetValue("data_stream")
				require.NoError(t, err, "Heartbeat needs the policy data stream")
				assert.Equal(t, wantDataStream, gotDataStream)
			} else {
				findFieldsInProcessors(t, map[string]any{"add_agent_metadata.data_stream": wantDataStream}, cfgMap)
			}
		})
	}
}

func TestGlobalProcessInject(t *testing.T) {
	// config with datastreams, metadata, etc, removed
	rawExpected := proto.UnitExpectedConfig{
		Id:   "system/metrics-system-default-system",
		Type: "system/metrics",
		Name: "system-1",
		Streams: []*proto.Stream{
			{
				Id: "system/metrics-system.filesystem-default-system",
				Source: requireNewStruct(t, map[string]any{
					"metricsets": []any{"filesystem"},
					"period":     "1m",
				}),
			},
		},
		Source: requireNewStruct(t, map[string]any{
			"processors": []any{
				map[string]any{
					"add_fields": map[string]any{
						"fields": map[string]any{
							"cluster": map[string]any{
								"name": "kind",
								"url":  "kind-control-plane:6443",
							},
						},
						"target": "orchestrator",
					},
				},
			},
		}),
	}

	cfgMap := buildConfigMap(t, &rawExpected, &client.AgentInfo{ID: "beat-ID", Version: "8.0.0", Snapshot: true})
	processorFields := map[string]any{
		"add_fields.fields.stream_id":    "system/metrics-system.filesystem-default-system", // make sure we're not overwiting anything
		"add_fields.fields.dataset":      "generic",
		"add_fields.fields.cluster.name": "kind", // actual test for the global processors
		"add_fields.target":              "orchestrator",
	}
	findFieldsInProcessors(t, processorFields, cfgMap)
}

func TestGlobalProcessorsInjectedOnceForSimpleConfig(t *testing.T) {
	addTags := map[string]any{"add_tags": map[string]any{"tags": []any{"global"}}}
	raw := &proto.UnitExpectedConfig{
		Id:   "filestream-1",
		Type: "filestream",
		Source: requireNewStruct(t, map[string]any{
			"type":       "filestream",
			"paths":      []any{"/tmp/*.log"},
			"processors": []any{addTags},
		}),
	}
	agentInfo := &client.AgentInfo{ID: "beat-ID", Version: "8.0.0"}

	cases := map[string]struct {
		create func() ([]map[string]any, error)
		want   []any
	}{
		"CreateInputsFromStreams": {
			create: func() ([]map[string]any, error) {
				return CreateInputsFromStreams(raw, "logs", agentInfo)
			},
			want: []any{
				mapstr.M{"add_fields": mapstr.M{"fields": mapstr.M{"input_id": "filestream-1"}, "target": "@metadata"}},
				mapstr.M{"add_fields": mapstr.M{"fields": mapstr.M{"dataset": "generic", "namespace": "default", "type": "logs"}, "target": "data_stream"}},
				mapstr.M{"add_fields": mapstr.M{"fields": mapstr.M{"dataset": "generic"}, "target": "event"}},
				mapstr.M{"add_fields": mapstr.M{"fields": mapstr.M{"id": "beat-ID", "snapshot": false, "version": "8.0.0"}, "target": "elastic_agent"}},
				mapstr.M{"add_fields": mapstr.M{"fields": mapstr.M{"id": "beat-ID"}, "target": "agent"}},
				addTags,
			},
		},
		"CreateInputsFromStreamsForReceiver": {
			create: func() ([]map[string]any, error) {
				return CreateInputsFromStreamsForReceiver(raw, "logs", agentInfo)
			},
			want: []any{
				mapstr.M{"add_agent_metadata": mapstr.M{
					"data_stream":   mapstr.M{"dataset": "generic", "namespace": "default", "type": "logs"},
					"elastic_agent": mapstr.M{"id": "beat-ID", "snapshot": false, "version": "8.0.0"},
					"input_id":      "filestream-1",
				}},
				addTags,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			inputs, err := tc.create()
			require.NoError(t, err)
			require.Len(t, inputs, 1)
			assert.Equal(t, tc.want, inputs[0]["processors"])
		})
	}
}

func TestIndexPrecedence(t *testing.T) {

	withSource := func(source map[string]any) *proto.UnitExpectedConfig {
		return &proto.UnitExpectedConfig{
			DataStream: &proto.DataStream{
				Namespace: "default",
			},
			Id:       "filestream-filestream",
			Type:     "filestream",
			Name:     "filestream-1",
			Revision: 1,
			Meta: &proto.Meta{
				Package: &proto.Package{
					Name:    "filestream",
					Version: "1.3.0",
				},
			},
			Streams: []*proto.Stream{
				{
					Id: "filestream-filestream.generic",
					DataStream: &proto.DataStream{
						Dataset: "filestream.generic",
						Type:    "logs",
					},
					Source: requireNewStruct(t, source),
				},
			},
		}
	}

	t.Run("index takes precedence", func(t *testing.T) {
		source := map[string]any{
			"data_stream": map[string]any{
				"dataset": "filestream.generic",
			},
			"index": "logs",
			"paths": []any{"/logs/*"},
		}

		cfgMap := buildConfigMap(t, withSource(source), &client.AgentInfo{ID: "beat-ID", Version: "8.0.0", Snapshot: true})
		require.Equal(t, "logs", cfgMap["index"])
		require.Nil(t, cfgMap["data_stream"])
	})

	t.Run("data_stream forms an index", func(t *testing.T) {
		source := map[string]any{
			"data_stream": map[string]any{
				"dataset": "filestream.generic",
			},
			"paths": []any{"/logs/*"},
		}

		cfgMap := buildConfigMap(t, withSource(source), &client.AgentInfo{ID: "beat-ID", Version: "8.0.0", Snapshot: true})
		require.Equal(t, "logs-filestream.generic-default", cfgMap["index"])
		require.NotNil(t, cfgMap["data_stream"])
	})
}

func TestMBGenerate(t *testing.T) {
	sourceStream := requireNewStruct(t, map[string]any{
		"metricsets": []any{"filesystem"},
		"period":     "1m",
		"processors": []any{
			map[string]any{
				"drop_event.when.regexp": map[string]any{
					"system.filesystem.mount_point": "^/(sys|cgroup|proc|dev|etc|host|lib|snap)($|/)",
				},
			},
		},
	})

	rawExpected := proto.UnitExpectedConfig{
		DataStream: &proto.DataStream{
			Namespace: "default",
		},
		Id:       "system/metrics-system-default-system",
		Type:     "system/metrics",
		Name:     "system-1",
		Revision: 1,
		Meta: &proto.Meta{
			Package: &proto.Package{
				Name:    "system",
				Version: "1.17.0",
			},
		},
		Streams: []*proto.Stream{
			{
				Id: "system/metrics-system.filesystem-default-system",
				DataStream: &proto.DataStream{
					Dataset: "system.filesystem",
					Type:    "metrics",
				},
				Source: sourceStream,
			},
		},
	}

	cfgMap := buildConfigMap(t, &rawExpected, &client.AgentInfo{ID: "beat-ID", Version: "8.0.0", Snapshot: true})
	configFields := map[string]any{
		"drop_event":                  nil,
		"add_fields.fields.stream_id": "system/metrics-system.filesystem-default-system",
		"add_fields.fields.dataset":   "system.filesystem",
		"add_fields.fields.input_id":  "system/metrics-system-default-system",
		"add_fields.fields.id":        "beat-ID",
	}
	findFieldsInProcessors(t, configFields, cfgMap)

}

func TestOutputGen(t *testing.T) {
	testExpected := proto.UnitExpectedConfig{
		Type: "elasticsearch",
		Source: requireNewStruct(t, map[string]any{
			"hosts":    []any{"localhost:9200"},
			"username": "elastic",
			"password": "changeme",
		}),
	}

	cfg, err := GroupByOutputs(&testExpected)
	require.NoError(t, err)
	testStruct := mapstr.M{}
	err = cfg.Config.Unpack(&testStruct)
	require.NoError(t, err)
	innerCfg, exists := testStruct["elasticsearch"]
	assert.True(t, exists, "elasticsearch key does not exist")
	innerCfgMap, ok := innerCfg.(map[string]any)
	require.True(t, ok, "must be a map[string]any")
	_, pwExists := innerCfgMap["password"]
	assert.True(t, pwExists, "password config not found")

}

func TestOutputIndex(t *testing.T) {
	dataStreamType := "unused"
	stream := &proto.Stream{
		DataStream: &proto.DataStream{
			Type:      "synthetics",
			Dataset:   "icmp",
			Namespace: "example", // This should *not* get applied.
		},
	}
	unit := &proto.UnitExpectedConfig{
		DataStream: &proto.DataStream{
			Namespace: "default",
		},
	}
	inStream := map[string]any{}
	outStream := injectIndexStream(dataStreamType, unit, stream, inStream)
	require.Equal(t, "synthetics-icmp-example", outStream["index"])

	//test Defaults
	emptyStream := &proto.Stream{DataStream: &proto.DataStream{}}
	emptyUnit := &proto.UnitExpectedConfig{DataStream: &proto.DataStream{}}
	outDefaultIndex := injectIndexStream(dataStreamType, emptyUnit, emptyStream, inStream)
	require.Equal(t, "unused-generic-default", outDefaultIndex["index"])

}

func requireNewStruct(t testing.TB, v map[string]any) *structpb.Struct {
	str, err := structpb.NewStruct(v)
	if err != nil {
		require.NoError(t, err)
	}
	return str
}

func findFieldsInProcessors(t *testing.T, configFields map[string]any, cfgMap mapstr.M) {
	for key, val := range configFields {
		gotKey := false
		gotVal := false
		var got any
		procList, ok := cfgMap["processors"].([]any)
		require.True(t, ok, "must be a list of objects")
		for _, proc := range procList {
			p, ok := proc.(map[string]any)
			require.True(t, ok, "must be a map[string]any")
			processor := mapstr.M(p)
			found, err := processor.GetValue(key)
			if err == nil {
				gotKey = true
				if val == nil {
					gotVal = true
				} else {
					if assert.ObjectsAreEqual(val, found) {
						gotVal = true
					} else {
						got = found
					}
				}
			}
		}
		assert.True(t, gotKey, "did not find key for %s", key)
		assert.True(t, gotVal, "got incorrect value for %s, expected %v, got %v", key, val, got)
	}
}

func TestMetadataFromDatastreamValues(t *testing.T) {
	cases := map[string]struct {
		defaultDataStreamType string
		expected              *proto.UnitExpectedConfig
		streamExpected        *proto.Stream

		expectedStreamType string
		expectedDataset    string
		expectedNamespace  string
	}{
		// defaults test case
		"default_type": {
			defaultDataStreamType: "logs",

			expectedStreamType: "logs",
			expectedDataset:    DefaultDatasetName,
			expectedNamespace:  DefaultNamespaceName,
		},

		// type test cases
		"type_from_expected": {
			defaultDataStreamType: "logs",
			expected: &proto.UnitExpectedConfig{
				DataStream: &proto.DataStream{
					Type: "expected-metrics",
				},
			},

			expectedStreamType: "expected-metrics",
			expectedDataset:    DefaultDatasetName,
			expectedNamespace:  DefaultNamespaceName,
		},
		"type_from_stream": {
			defaultDataStreamType: "logs",
			streamExpected: &proto.Stream{
				DataStream: &proto.DataStream{
					Type: "stream-metrics",
				},
			},

			expectedStreamType: "stream-metrics",
			expectedDataset:    DefaultDatasetName,
			expectedNamespace:  DefaultNamespaceName,
		},
		"type_from_both": {
			defaultDataStreamType: "logs",
			expected: &proto.UnitExpectedConfig{
				DataStream: &proto.DataStream{
					Type: "expected-metrics",
				},
			},
			streamExpected: &proto.Stream{
				DataStream: &proto.DataStream{
					Type: "stream-metrics",
				},
			},

			expectedStreamType: "expected-metrics",
			expectedDataset:    DefaultDatasetName,
			expectedNamespace:  DefaultNamespaceName,
		},

		// dataset test cases
		"dataset_from_expected": {
			defaultDataStreamType: "logs",
			expected: &proto.UnitExpectedConfig{
				DataStream: &proto.DataStream{
					Dataset: "expected-dataset",
				},
			},

			expectedStreamType: "logs",
			expectedDataset:    "expected-dataset",
			expectedNamespace:  DefaultNamespaceName,
		},
		"dataset_from_stream": {
			defaultDataStreamType: "logs",
			streamExpected: &proto.Stream{
				DataStream: &proto.DataStream{
					Dataset: "stream-dataset",
				},
			},

			expectedStreamType: "logs",
			expectedDataset:    "stream-dataset",
			expectedNamespace:  DefaultNamespaceName,
		},
		"dataset_from_both": {
			defaultDataStreamType: "logs",
			expected: &proto.UnitExpectedConfig{
				DataStream: &proto.DataStream{
					Dataset: "expected-dataset",
				},
			},
			streamExpected: &proto.Stream{
				DataStream: &proto.DataStream{
					Dataset: "stream-dataset",
				},
			},

			expectedStreamType: "logs",
			expectedDataset:    "expected-dataset",
			expectedNamespace:  DefaultNamespaceName,
		},

		// namespace test cases
		"namespace_from_expected": {
			defaultDataStreamType: "logs",
			expected: &proto.UnitExpectedConfig{
				DataStream: &proto.DataStream{
					Namespace: "expected-namespace",
				},
			},

			expectedStreamType: "logs",
			expectedDataset:    DefaultDatasetName,
			expectedNamespace:  "expected-namespace",
		},
		"namespace_from_stream": {
			defaultDataStreamType: "logs",
			streamExpected: &proto.Stream{
				DataStream: &proto.DataStream{
					Namespace: "stream-namespace",
				},
			},

			expectedStreamType: "logs",
			expectedDataset:    DefaultDatasetName,
			expectedNamespace:  "stream-namespace",
		},
		"namespace_from_both": {
			defaultDataStreamType: "logs",
			expected: &proto.UnitExpectedConfig{
				DataStream: &proto.DataStream{
					Namespace: "expected-namespace",
				},
			},
			streamExpected: &proto.Stream{
				DataStream: &proto.DataStream{
					Namespace: "stream-namespace",
				},
			},

			expectedStreamType: "logs",
			expectedDataset:    DefaultDatasetName,
			expectedNamespace:  "expected-namespace",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			streamType, dataset, namespace := metadataFromDatastreamValues(tc.defaultDataStreamType, tc.expected, tc.streamExpected)
			require.Equal(t, tc.expectedStreamType, streamType)
			require.Equal(t, tc.expectedDataset, dataset)
			require.Equal(t, tc.expectedNamespace, namespace)
		})
	}
}

func buildConfigMap(t *testing.T, unitRaw *proto.UnitExpectedConfig, agentInfo *client.AgentInfo) mapstr.M {
	reloadCfg, err := generateBeatConfig(unitRaw, agentInfo)
	require.NoError(t, err, "error in generateBeatConfig")
	cfgMap := mapstr.M{}
	err = reloadCfg[0].Config.Unpack(&cfgMap)
	require.NoError(t, err, "error in unpack for config %#v", reloadCfg[0].Config)
	return cfgMap
}

// BenchmarkInjectGlobalProcessors injects the global processors into every
// stream of a unit, the cost per stream must not grow with the stream count.
func BenchmarkInjectGlobalProcessors(b *testing.B) {
	for _, streams := range []int{500, 2000, 8000} {
		b.Run(strconv.Itoa(streams), func(b *testing.B) {
			protoStreams := make([]*proto.Stream, streams)
			for i := range protoStreams {
				protoStreams[i] = &proto.Stream{
					Id:     "stream-" + strconv.Itoa(i),
					Source: requireNewStruct(b, map[string]any{"period": "1m"}),
				}
			}
			// The source of the unit holds every stream.
			streamList := make([]any, streams)
			for i := range streamList {
				streamList[i] = map[string]any{"id": "stream-" + strconv.Itoa(i), "period": "1m"}
			}
			expected := &proto.UnitExpectedConfig{
				Streams: protoStreams,
				Source: requireNewStruct(b, map[string]any{
					"processors": []any{map[string]any{"add_fields": map[string]any{"target": "orchestrator"}}},
					"streams":    streamList,
				}),
			}

			for b.Loop() {
				for range streams {
					injectGlobalProcesssors(expected, map[string]any{"period": "1m"})
				}
			}
		})
	}
}
