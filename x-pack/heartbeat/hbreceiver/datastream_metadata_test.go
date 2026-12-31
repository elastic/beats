// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package hbreceiver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/processors/actions/addagentmetadata"
	"github.com/elastic/beats/v7/libbeat/processors/add_data_stream"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

func TestAddAgentMetadataPreservesSyntheticsSubDataset(t *testing.T) {
	cases := []struct {
		name         string
		baseDataset  string
		eventDataset string
	}{
		{name: "browser network", baseDataset: "browser", eventDataset: "browser.network"},
		{name: "browser screenshot", baseDataset: "browser", eventDataset: "browser.screenshot"},
		{name: "api network", baseDataset: "api", eventDataset: "api.network"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const namespace = "custom-ns"
			event := &beat.Event{Fields: mapstr.M{}}

			// Synthetics marks the event's sub-dataset before add_data_stream
			// writes event.dataset and data_stream.*.
			add_data_stream.SetEventDataset(event, tc.eventDataset)
			ds := add_data_stream.New(add_data_stream.DataStream{
				Type: "synthetics", Dataset: tc.baseDataset, Namespace: namespace,
			})
			got, err := ds.Run(event)
			require.NoError(t, err, "setting the Heartbeat event data stream")

			metadata := addagentmetadata.New(addagentmetadata.Config{
				DataStream: &addagentmetadata.DataStreamConfig{
					Type: "synthetics", Dataset: tc.baseDataset, Namespace: namespace,
				},
				ElasticAgent: &addagentmetadata.ElasticAgentConfig{ID: "agent-id", Version: "9.0.0"},
			})
			got, err = metadata.Run(got)
			require.NoError(t, err, "adding agent metadata")

			flat := got.Fields.Flatten()
			assert.Equal(t, tc.eventDataset, flat["event.dataset"], "event.dataset must keep the Heartbeat sub-dataset")
			assert.Equal(t, tc.eventDataset, flat["data_stream.dataset"], "data_stream.dataset must keep the Heartbeat sub-dataset")
			assert.Equal(t, "synthetics", flat["data_stream.type"], "data stream type must stay synthetics")
			assert.Equal(t, namespace, flat["data_stream.namespace"], "data stream namespace must stay unchanged")
			assert.Equal(t, "agent-id", flat["elastic_agent.id"], "agent metadata must still be added")
		})
	}
}
