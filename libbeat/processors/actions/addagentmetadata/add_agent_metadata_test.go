// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package addagentmetadata

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/processors"
	"github.com/elastic/beats/v7/libbeat/processors/actions/addfields"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

var testCfg = Config{
	InputID:  "unique-system-metrics-input",
	StreamID: "stream-abc-123",
	DataStream: &DataStreamConfig{
		Dataset:   "system.cpu",
		Namespace: "default",
		Type:      "metrics",
	},
	ElasticAgent: &ElasticAgentConfig{
		ID:       "db87c002-3ed1-4929-9edd-98cb6f76b2b1",
		Snapshot: true,
		Version:  "9.3.0",
	},
	Tags: []string{"production", "team-payments"},
}

func TestAddAgentMetadata(t *testing.T) {
	p := New(testCfg)

	event := &beat.Event{
		Timestamp: time.Now(),
		Fields:    mapstr.M{"existing_field": "keep_me"},
	}

	result, err := p.Run(event)
	require.NoError(t, err)
	require.NotNil(t, result)

	// Verify @metadata
	assert.Equal(t, "unique-system-metrics-input", result.Meta["input_id"])
	assert.Equal(t, "stream-abc-123", result.Meta["stream_id"])

	// Verify data_stream
	ds, ok := result.Fields["data_stream"].(mapstr.M)
	require.True(t, ok)
	assert.Equal(t, "system.cpu", ds["dataset"])
	assert.Equal(t, "default", ds["namespace"])
	assert.Equal(t, "metrics", ds["type"])

	// Verify event.dataset
	ev, ok := result.Fields["event"].(mapstr.M)
	require.True(t, ok)
	assert.Equal(t, "system.cpu", ev["dataset"])

	// Verify elastic_agent
	ea, ok := result.Fields["elastic_agent"].(mapstr.M)
	require.True(t, ok)
	assert.Equal(t, "db87c002-3ed1-4929-9edd-98cb6f76b2b1", ea["id"])
	assert.Equal(t, true, ea["snapshot"])
	assert.Equal(t, "9.3.0", ea["version"])

	// Verify agent.id mirrors elastic_agent.id
	ag, ok := result.Fields["agent"].(mapstr.M)
	require.True(t, ok)
	assert.Equal(t, "db87c002-3ed1-4929-9edd-98cb6f76b2b1", ag["id"])

	// Verify tags
	assert.Equal(t, []string{"production", "team-payments"}, result.Fields["tags"])

	// Verify pre-existing fields are preserved
	assert.Equal(t, "keep_me", result.Fields["existing_field"])
}

func TestAddAgentMetadata_NilEvent(t *testing.T) {
	p := New(testCfg)
	result, err := p.Run(nil)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestAddAgentMetadata_NilFieldsAndMeta(t *testing.T) {
	p := New(testCfg)
	event := &beat.Event{Timestamp: time.Now()}

	result, err := p.Run(event)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.NotNil(t, result.Meta)
	assert.NotNil(t, result.Fields)

	assert.Equal(t, "unique-system-metrics-input", result.Meta["input_id"])
	ds := result.Fields["data_stream"].(mapstr.M) //nolint:errcheck //it's a test
	assert.Equal(t, "system.cpu", ds["dataset"])
}

func TestAddAgentMetadata_OptionalFields(t *testing.T) {
	t.Run("no elastic_agent", func(t *testing.T) {
		cfg := Config{
			DataStream: &DataStreamConfig{
				Dataset:   "system.cpu",
				Namespace: "default",
				Type:      "metrics",
			},
		}
		p := New(cfg)
		event := &beat.Event{Timestamp: time.Now(), Fields: mapstr.M{}}

		result, err := p.Run(event)
		require.NoError(t, err)

		// input_id and stream_id should not be set when empty
		_, hasInputID := result.Meta["input_id"]
		assert.False(t, hasInputID)
		_, hasStreamID := result.Meta["stream_id"]
		assert.False(t, hasStreamID)
		_, hasElasticAgent := result.Fields["elastic_agent"]
		assert.False(t, hasElasticAgent)
		_, hasDS := result.Fields["data_stream"]
		assert.True(t, hasDS)
	})

	t.Run("no data_stream", func(t *testing.T) {
		cfg := Config{
			ElasticAgent: &ElasticAgentConfig{
				ID:      "agent-id",
				Version: "9.3.0",
			},
		}
		p := New(cfg)
		event := &beat.Event{Timestamp: time.Now(), Fields: mapstr.M{}}

		result, err := p.Run(event)
		require.NoError(t, err)

		// input_id and stream_id should not be set when empty
		_, hasInputID := result.Meta["input_id"]
		assert.False(t, hasInputID)
		_, hasStreamID := result.Meta["stream_id"]
		assert.False(t, hasStreamID)
		_, hasDS := result.Fields["data_stream"]
		assert.False(t, hasDS)
		_, hasElasticAgent := result.Fields["elastic_agent"]
		assert.True(t, hasElasticAgent)
	})
}

func TestAddAgentMetadata_PreservesExistingSubMaps(t *testing.T) {
	p := New(testCfg)
	event := &beat.Event{
		Timestamp: time.Now(),
		Meta:      mapstr.M{"existing_meta": "preserved"},
		Fields: mapstr.M{
			"agent": mapstr.M{"name": "my-host"},
			"event": mapstr.M{"module": "system"},
		},
	}

	result, err := p.Run(event)
	require.NoError(t, err)

	// Existing meta preserved
	assert.Equal(t, "preserved", result.Meta["existing_meta"])

	// Existing agent fields preserved alongside new ones
	ag := result.Fields["agent"].(mapstr.M) //nolint:errcheck //it's a test
	assert.Equal(t, "my-host", ag["name"])
	assert.Equal(t, testCfg.ElasticAgent.ID, ag["id"])

	// Existing event fields preserved alongside new ones
	ev := result.Fields["event"].(mapstr.M) //nolint:errcheck //it's a test
	assert.Equal(t, "system", ev["module"])
	assert.Equal(t, testCfg.DataStream.Dataset, ev["dataset"])
}

// The policy data stream must win over values the input set itself, matching
// the add_fields processors used in process mode. Metricbeat, for example, sets
// event.dataset to <module>.<metricset>, which the policy dataset replaces.
func TestAddAgentMetadata_OverwritesInputDataStream(t *testing.T) {
	p := New(testCfg)
	event := &beat.Event{
		Timestamp: time.Now(),
		Fields: mapstr.M{
			"event":       mapstr.M{"dataset": "system.load", "module": "system"},
			"data_stream": mapstr.M{"dataset": "system.load", "namespace": "other", "type": "logs"},
		},
	}

	result, err := p.Run(event)
	require.NoError(t, err)

	flat := result.Fields.Flatten()
	assert.Equal(t, testCfg.DataStream.Dataset, flat["event.dataset"], "policy dataset must replace event.dataset")
	assert.Equal(t, "system", flat["event.module"], "other event fields must be kept")
	assert.Equal(t, testCfg.DataStream.Dataset, flat["data_stream.dataset"])
	assert.Equal(t, testCfg.DataStream.Namespace, flat["data_stream.namespace"])
	assert.Equal(t, testCfg.DataStream.Type, flat["data_stream.type"])
}

func TestAddAgentMetadata_EventsDoNotAliasCachedMaps(t *testing.T) {
	p := New(testCfg)

	first, err := p.Run(&beat.Event{Timestamp: time.Now(), Fields: mapstr.M{}})
	require.NoError(t, err)
	first.Fields["elastic_agent"].(mapstr.M)["id"] = "tampered" //nolint:errcheck //it's a test
	first.Fields["data_stream"].(mapstr.M)["extra"] = "x"       //nolint:errcheck //it's a test
	first.Meta["input_id"] = "tampered"

	second, err := p.Run(&beat.Event{Timestamp: time.Now(), Fields: mapstr.M{}})
	require.NoError(t, err)
	assert.Equal(t, testCfg.ElasticAgent.ID, second.Fields["elastic_agent"].(mapstr.M)["id"]) //nolint:errcheck //it's a test
	_, hasExtra := second.Fields["data_stream"].(mapstr.M)["extra"]                           //nolint:errcheck //it's a test
	assert.False(t, hasExtra)
	assert.Equal(t, testCfg.InputID, second.Meta["input_id"])
}

func TestAddAgentMetadata_ConcurrentRun(t *testing.T) {
	p := New(testCfg)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				result, err := p.Run(&beat.Event{Timestamp: time.Now(), Fields: mapstr.M{}})
				if !assert.NoError(t, err) {
					return
				}
				result.Fields["elastic_agent"].(mapstr.M)["id"] = "tampered" //nolint:errcheck //it's a test
				assert.Equal(t, testCfg.StreamID, result.Meta["stream_id"])
			}
		})
	}
	wg.Wait()
}

func TestAddAgentMetadata_FromConfig(t *testing.T) {
	c, err := conf.NewConfigFrom(map[string]any{
		"input_id":  "test-input",
		"stream_id": "test-stream",
		"data_stream": map[string]any{
			"dataset":   "system.cpu",
			"namespace": "default",
			"type":      "metrics",
		},
		"elastic_agent": map[string]any{
			"id":       "agent-123",
			"snapshot": false,
			"version":  "9.3.0",
		},
		"tags": []string{"production", "team-payments"},
	})
	require.NoError(t, err)

	p, err := CreateAddAgentMetadata(c, nil)
	require.NoError(t, err)

	event := &beat.Event{Timestamp: time.Now(), Fields: mapstr.M{"tags": []string{"integration-tag"}}}
	result, err := p.Run(event)
	require.NoError(t, err)

	assert.Equal(t, "test-input", result.Meta["input_id"])
	ds := result.Fields["data_stream"].(mapstr.M) //nolint:errcheck //it's a test
	assert.Equal(t, "system.cpu", ds["dataset"])
	assert.Equal(t, []string{"integration-tag", "production", "team-payments"}, result.Fields["tags"])
}

func TestAddAgentMetadata_ExistingTags(t *testing.T) {
	tests := []struct {
		name string
		give any
		want any
	}{
		{
			name: "any list",
			give: []any{"integration-tag"},
			want: []any{"integration-tag", "production", "team-payments"},
		},
		{
			name: "string",
			give: "integration-tag",
			want: []string{"integration-tag", "production", "team-payments"},
		},
		{
			name: "not a list or a string",
			give: 42,
			want: 42,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := New(testCfg)
			event := &beat.Event{Timestamp: time.Now(), Fields: mapstr.M{"tags": tt.give}}

			result, err := p.Run(event)
			require.NoError(t, err)

			assert.Equal(t, tt.want, result.Fields["tags"])
		})
	}
}

func TestAddAgentMetadata_String(t *testing.T) {
	p := New(testCfg)
	s := p.String()
	assert.Contains(t, s, "add_agent_metadata")
	assert.Contains(t, s, testCfg.InputID)
	assert.Contains(t, s, testCfg.ElasticAgent.ID)
}

// equivalentAddFieldsProcessors returns the list of individual add_fields
// processors that produce the same result as a single add_agent_metadata
// processor. This is the baseline for benchmarking.
func equivalentAddFieldsProcessors(cfg Config) *processors.Processors {
	logger := logptest.NewTestingLogger(&testing.T{}, "")
	procs := processors.NewList(logger)

	if cfg.InputID != "" {
		procs.List = append(procs.List,
			addfields.MakeFieldsProcessor("@metadata", mapstr.M{"input_id": cfg.InputID}, true))
	}

	if cfg.DataStream != nil {
		procs.List = append(procs.List,
			addfields.MakeFieldsProcessor("data_stream", mapstr.M{
				"dataset":   cfg.DataStream.Dataset,
				"namespace": cfg.DataStream.Namespace,
				"type":      cfg.DataStream.Type,
			}, true),
			addfields.MakeFieldsProcessor("event", mapstr.M{
				"dataset": cfg.DataStream.Dataset,
			}, true),
		)
	}

	if cfg.StreamID != "" {
		procs.List = append(procs.List,
			addfields.MakeFieldsProcessor("@metadata", mapstr.M{"stream_id": cfg.StreamID}, true))
	}

	if cfg.ElasticAgent != nil {
		procs.List = append(procs.List,
			addfields.MakeFieldsProcessor("elastic_agent", mapstr.M{
				"id":       cfg.ElasticAgent.ID,
				"snapshot": cfg.ElasticAgent.Snapshot,
				"version":  cfg.ElasticAgent.Version,
			}, true),
			addfields.MakeFieldsProcessor("agent", mapstr.M{
				"id": cfg.ElasticAgent.ID,
			}, true))
	}

	if len(cfg.Tags) > 0 {
		procs.List = append(procs.List, addTags(cfg.Tags))
	}

	return procs
}

type addTags []string

func (t addTags) Run(event *beat.Event) (*beat.Event, error) {
	return event, mapstr.AddTags(event.Fields, t)
}

func (t addTags) String() string {
	return "add_tags"
}

// TestEquivalence verifies that the combined processor produces the exact same
// output as the chain of individual add_fields processors.
func TestEquivalence(t *testing.T) {
	combined := New(testCfg)
	separate := equivalentAddFieldsProcessors(testCfg)

	makeEvent := func() *beat.Event {
		return &beat.Event{
			Timestamp: time.Now(),
			Fields: mapstr.M{
				"host": mapstr.M{"name": "test-host"},
			},
		}
	}

	eventCombined := makeEvent()
	resultCombined, err := combined.Run(eventCombined)
	require.NoError(t, err)

	eventSeparate := makeEvent()
	resultSeparate, err := separate.Run(eventSeparate)
	require.NoError(t, err)

	assert.Equal(t, resultSeparate.Meta, resultCombined.Meta, "Meta should be equivalent")
	assert.Equal(t, resultSeparate.Fields, resultCombined.Fields, "Fields should be equivalent")
}
