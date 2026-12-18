// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build linux || darwin

package hbreceiver

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/elastic/beats/v7/heartbeat/security"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/heartbeat/monitors/browser/synthexec"
	"github.com/elastic/beats/v7/x-pack/libbeat/management"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"
	"github.com/elastic/elastic-agent-client/v7/pkg/proto"
)

func TestSyntheticsReceiverDataStreamRouting(t *testing.T) {
	if os.Geteuid() == 0 && security.NodeChildProcCred == nil {
		t.Skip("Heartbeat requires a non-root Synthetics runner")
	}

	// Replace the external runner only. The monitor still decodes the JSON,
	// enriches each event, and sends it through the receiver.
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "elastic-synthetics"), []byte(syntheticsRoutingRunner), 0700),
		"install the Synthetics runner fixture")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ELASTIC_SYNTHETICS_CAPABLE", "true")

	const namespace = "test-namespace"
	for _, tc := range []struct {
		monitorType string
		datasets    map[string]string
	}{
		{
			monitorType: "browser",
			datasets: map[string]string{
				synthexec.JourneyNetworkInfo: "browser.network",
				synthexec.StepScreenshot:     "browser.screenshot",
				synthexec.StepScreenshotRef:  "browser.screenshot",
				synthexec.ScreenshotBlock:    "browser.screenshot",
			},
		},
		{
			monitorType: "api",
			datasets:    map[string]string{synthexec.JourneyNetworkInfo: "api.network"},
		},
	} {
		t.Run(tc.monitorType, func(t *testing.T) {
			source := map[string]any{
				"id":       "routing-test",
				"name":     "Routing test",
				"type":     tc.monitorType,
				"schedule": "@every 1h",
				"origin":   "ui",
				"source":   map[string]any{"inline": map[string]any{"script": "// fixture"}},
			}
			translated := translateSyntheticsRoutingInput(t, source, tc.monitorType, namespace)
			control := maps.Clone(translated)
			delete(control, "index")
			const customIndex = "custom-index"
			source["index"] = customIndex
			explicitIndex := translateSyntheticsRoutingInput(t, source, tc.monitorType, namespace)
			baseIndex := "synthetics-" + tc.monitorType + "-" + namespace
			for _, run := range []struct {
				name         string
				monitor      map[string]any
				journeyIndex string
			}{
				{name: "without_index", monitor: control, journeyIndex: baseIndex},
				{name: "translated_config", monitor: translated, journeyIndex: baseIndex},
				{name: "explicit_index", monitor: explicitIndex, journeyIndex: customIndex},
			} {
				t.Run(run.name, func(t *testing.T) {
					datasets := maps.Clone(tc.datasets)
					datasets[synthexec.JourneyStart] = tc.monitorType
					logs := receiveSyntheticsRoutingLogs(t, run.monitor, datasets)
					for eventType, dataset := range datasets {
						log := logs[eventType]
						fields := mapstr.M(log.Body().Map().AsRaw()).Flatten()
						assert.Equal(t, dataset, fields["event.dataset"], "%s event dataset", eventType)
						assert.Equal(t, dataset, fields["data_stream.dataset"], "%s data stream dataset", eventType)
						assert.Equal(t, namespace, fields["data_stream.namespace"], "%s data stream namespace", eventType)
						wantIndex := "synthetics-" + dataset + "-" + namespace
						if eventType == synthexec.JourneyStart {
							wantIndex = run.journeyIndex
						}
						index, ok := log.Attributes().Get("elasticsearch.index")
						if assert.True(t, ok, "%s has an Elasticsearch index", eventType) {
							assert.Equal(t, wantIndex, index.Str(), "%s destination", eventType)
						}
					}
				})
			}
		})
	}
}

func translateSyntheticsRoutingInput(t *testing.T, source map[string]any, monitorType, namespace string) map[string]any {
	t.Helper()

	streamSource, err := structpb.NewStruct(source)
	require.NoError(t, err, "build the monitor source")
	unit := &proto.UnitExpectedConfig{
		Id:         "synthetics/" + monitorType + "-routing-test",
		Type:       "synthetics/" + monitorType,
		DataStream: &proto.DataStream{Namespace: namespace},
		Streams: []*proto.Stream{{
			Id:         "routing-test",
			Source:     streamSource,
			DataStream: &proto.DataStream{Type: "synthetics", Dataset: monitorType},
		}},
	}
	inputs, err := management.CreateInputsFromStreamsForReceiver(unit, "logs", &client.AgentInfo{
		ID: "agent-id", Version: "9.6.0",
	})
	require.NoError(t, err, "translate the Agent input")
	require.Len(t, inputs, 1, "translate one monitor")
	return inputs[0]
}

func receiveSyntheticsRoutingLogs(t *testing.T, monitor map[string]any, datasets map[string]string) map[string]plog.LogRecord {
	t.Helper()

	sink := new(consumertest.LogsSink)
	factory := NewFactoryWithSettings(Settings{Home: t.TempDir()})
	set := receiver.Settings{
		ID:     component.NewIDWithName(factory.Type(), t.Name()),
		Logger: zap.NewNop(),
	}
	rec, err := factory.CreateLogs(t.Context(), set, staticMonitorConfig(t, []map[string]any{monitor}), sink)
	require.NoError(t, err, "create the Heartbeat receiver")
	require.NoError(t, rec.Start(t.Context(), componenttest.NewNopHost()), "start the Heartbeat receiver")
	t.Cleanup(func() {
		assert.NoError(t, rec.Shutdown(context.Background()), "shut down the Heartbeat receiver")
	})

	found := make(map[string]plog.LogRecord)
	require.Eventually(t, func() bool {
		for _, logs := range sink.AllLogs() {
			for _, resource := range logs.ResourceLogs().All() {
				for _, scope := range resource.ScopeLogs().All() {
					for _, record := range scope.LogRecords().All() {
						fields := mapstr.M(record.Body().Map().AsRaw())
						eventType, err := fields.GetValue("synthetics.type")
						if kind, ok := eventType.(string); err == nil && ok && datasets[kind] != "" {
							found[kind] = record
						}
					}
				}
			}
		}
		return len(found) == len(datasets)
	}, 15*time.Second, 20*time.Millisecond, "receive all Synthetics events")
	return found
}

// The Synthetics command sends its structured events to file descriptor 3.
const syntheticsRoutingRunner = `#!/bin/sh
set -eu
cat >/dev/null
printf '{"@timestamp":1000000,"type":"journey/start","journey":{"id":"fixture","name":"Routing test","type":"%s"}}\n' "$ELASTIC_SYNTHETICS_MONITOR_TYPE" >&3
printf '%s\n' '{"@timestamp":1100000,"type":"journey/network_info"}' >&3
if [ "$ELASTIC_SYNTHETICS_MONITOR_TYPE" = browser ]; then
	cat >&3 <<'JSON'
{"@timestamp":1200000,"type":"step/screenshot","_id":"screenshot"}
{"@timestamp":1300000,"type":"step/screenshot_ref","_id":"reference"}
{"@timestamp":1400000,"type":"screenshot/block","_id":"block"}
JSON
fi
printf '%s\n' '{"@timestamp":1500000,"type":"journey/end","payload":{"status":"succeeded"}}' >&3
`
