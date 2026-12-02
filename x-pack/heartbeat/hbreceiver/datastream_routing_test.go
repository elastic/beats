// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package hbreceiver

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/elastic/beats/v7/heartbeat/monitors/jobs"
	"github.com/elastic/beats/v7/heartbeat/monitors/plugin"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/processors/add_data_stream"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/heartbeat/cmd/agentconfig"
	"github.com/elastic/beats/v7/x-pack/libbeat/management"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"
	"github.com/elastic/elastic-agent-client/v7/pkg/proto"
)

// The real browser/api monitors need node, so the test runs stand-ins that
// emit what synthexec emits for one journey: a root event plus continuations
// tagged with a sub-dataset (see
// x-pack/heartbeat/monitors/browser/synthexec/enrich.go). Keyed by the policy
// monitor type, which is also the base dataset.
var fakeSyntheticsPlugins = map[string][]string{
	"browser": {"browser.network", "browser.screenshot"},
	"api":     {"api.network"},
}

// fakeMonitorType is the Heartbeat monitor type the stand-in for monitorType is
// registered as. The real browser/api monitors are linked into the receiver, so
// the stand-ins can't take their names. Routing doesn't depend on it: the
// data_stream setting and add_data_stream decide where events are written.
func fakeMonitorType(monitorType string) string {
	return "fake-" + monitorType
}

func init() {
	for monitorType, datasets := range fakeSyntheticsPlugins {
		plugin.Register(fakeMonitorType(monitorType), fakeSyntheticsMake(datasets))
	}
}

func fakeSyntheticsMake(datasets []string) plugin.PluginMake {
	return func(_ string, _ *config.C, _ beat.Info) (plugin.Plugin, error) {
		// Like synthexec, each event's job returns the next one, so the summarizer
		// sees them sequentially rather than as parallel continuations.
		var next func(i int) jobs.Job
		next = func(i int) jobs.Job {
			return func(event *beat.Event) ([]jobs.Job, error) {
				if i > 0 {
					ds := datasets[i-1]
					add_data_stream.SetEventDataset(event, ds)
					_, _ = event.PutValue("fake.sub_dataset", ds)
				}
				if i == len(datasets) {
					return nil, nil
				}
				return []jobs.Job{next(i + 1)}, nil
			}
		}
		return plugin.Plugin{Jobs: []jobs.Job{next(0)}, Endpoints: 1}, nil
	}
}

type routedEvent struct {
	index string
	body  mapstr.M
}

// TestSyntheticsSubDatasetRouting checks that browser/api sub-dataset events
// (network, screenshot) keep their own data stream in receiver mode, as they do
// in process mode. With an explicit index, every event is written there but
// still carries the policy's data_stream.* fields.
func TestSyntheticsSubDatasetRouting(t *testing.T) {
	cases := []struct {
		name        string
		monitorType string
		index       string
	}{
		{name: "browser", monitorType: "browser"},
		{name: "api", monitorType: "api"},
		{name: "browser with explicit index", monitorType: "browser", index: "custom-index"},
		{name: "api with explicit index", monitorType: "api", index: "custom-index"},
	}

	for _, tc := range cases {
		unit := newSyntheticsUnit(t, newMonitorSource(tc.monitorType, tc.index), tc.monitorType)

		t.Run(tc.name+"/process", func(t *testing.T) {
			assertRouting(t, processMonitor(t, unit), tc.monitorType, tc.index)
		})
		t.Run(tc.name+"/otel-translated", func(t *testing.T) {
			// elastic-agent's OTel translation
			// (internal/pkg/otel/translate/otelconfig.go getInputsForUnit).
			assertRouting(t, receiverMonitor(t, unit), tc.monitorType, tc.index)
		})
	}
}

func newMonitorSource(monitorType, index string) map[string]any {
	source := map[string]any{
		"id":       "my-" + monitorType + "-monitor",
		"name":     "My " + monitorType + " monitor",
		"type":     fakeMonitorType(monitorType),
		"schedule": "@every 1h",
		"enabled":  true,
		"origin":   "ui",
	}
	if index != "" {
		source["index"] = index
	}
	return source
}

// assertRouting runs the monitor once and checks where its root and
// sub-dataset events are written and the data_stream.* fields they carry.
func assertRouting(t *testing.T, monitor map[string]any, monitorType, index string) {
	t.Helper()
	wantIndex := func(dataset string) string {
		if index != "" {
			return index
		}
		return "synthetics-" + dataset + "-" + testNamespace
	}

	subDatasets := fakeSyntheticsPlugins[monitorType]
	events := runMonitorOnce(t, monitor, subDatasets)

	root, ok := findSubDatasetEvent(events(), "")
	require.True(t, ok, "no root event received")
	assert.Equal(t, wantIndex(monitorType), root.index, "root event index")
	assertDataStream(t, root, monitorType)

	for _, ds := range subDatasets {
		ev, ok := findSubDatasetEvent(events(), ds)
		require.Truef(t, ok, "no %s event received", ds)
		assert.Equalf(t, wantIndex(ds), ev.index, "%s event index", ds)
		assertDataStream(t, ev, ds)
	}
}

func assertDataStream(t *testing.T, ev routedEvent, dataset string) {
	t.Helper()
	flat := ev.body.Flatten()
	assert.Equalf(t, dataset, flat["data_stream.dataset"], "%s event data_stream.dataset", dataset)
	assert.Equalf(t, dataset, flat["event.dataset"], "%s event event.dataset", dataset)
	assert.Equalf(t, "synthetics", flat["data_stream.type"], "%s event data_stream.type", dataset)
	assert.Equalf(t, testNamespace, flat["data_stream.namespace"], "%s event data_stream.namespace", dataset)
}

// A non-default namespace, so a dropped namespace can't hide behind
// add_data_stream's "default" fallback.
const testNamespace = "custom-ns"

var testAgentInfo = &client.AgentInfo{ID: "agent-id", Version: "9.9.0"}

// newSyntheticsUnit builds a unit like Elastic Agent sends it: the input
// source nests the streams (read by agentconfig.Transform), and Streams carries
// the same streams as protos (read by the OTel translation).
func newSyntheticsUnit(t *testing.T, source map[string]any, monitorType string) *proto.UnitExpectedConfig {
	t.Helper()
	streamID := monitorType + "-my-monitor"
	dataStream := map[string]any{"type": "synthetics", "dataset": monitorType}

	streamSource := mapstr.M(source).Clone()
	streamSource["data_stream"] = dataStream
	inputSource, err := structpb.NewStruct(map[string]any{
		"id":          "synthetics/" + streamID,
		"name":        "synthetics-1",
		"data_stream": map[string]any{"namespace": testNamespace},
		"streams":     []any{map[string]any(streamSource)},
	})
	require.NoError(t, err, "building input source")

	src, err := structpb.NewStruct(source)
	require.NoError(t, err, "building stream source")

	return &proto.UnitExpectedConfig{
		Id:         "synthetics/" + streamID,
		Type:       "synthetics/" + monitorType,
		Name:       "synthetics-1",
		Source:     inputSource,
		DataStream: &proto.DataStream{Namespace: testNamespace},
		Streams: []*proto.Stream{{
			Id:         streamID,
			DataStream: &proto.DataStream{Type: "synthetics", Dataset: monitorType},
			Source:     src,
		}},
	}
}

// processMonitor runs the unit through agentconfig.Transform, as the Heartbeat
// process does, so the test follows any change made to it.
func processMonitor(t *testing.T, unit *proto.UnitExpectedConfig) map[string]any {
	t.Helper()
	cfgs, err := agentconfig.Transform(unit, testAgentInfo)
	require.NoError(t, err, "transforming unit like the process runtime does")
	require.Len(t, cfgs, 1, "one monitor per stream")

	var m mapstr.M
	require.NoError(t, cfgs[0].Config.Unpack(&m), "unpacking monitor config")
	return map[string]any(m)
}

func receiverMonitor(t *testing.T, unit *proto.UnitExpectedConfig) map[string]any {
	t.Helper()
	inputs, err := management.CreateInputsFromStreamsForReceiver(unit, "logs", testAgentInfo)
	require.NoError(t, err, "translating unit like elastic-agent does")
	require.Len(t, inputs, 1, "one monitor per stream")
	return inputs[0]
}

func runMonitorOnce(t *testing.T, monitor map[string]any, subDatasets []string) func() []routedEvent {
	t.Helper()

	var mu sync.Mutex
	var got []routedEvent
	sink, err := consumer.NewLogs(func(_ context.Context, ld plog.Logs) error {
		mu.Lock()
		defer mu.Unlock()
		for _, rl := range ld.ResourceLogs().All() {
			for _, sl := range rl.ScopeLogs().All() {
				for _, lr := range sl.LogRecords().All() {
					idx, _ := lr.Attributes().Get("elasticsearch.index")
					got = append(got, routedEvent{index: idx.Str(), body: lr.Body().Map().AsRaw()})
				}
			}
		}
		return nil
	})
	require.NoError(t, err, "creating log sink")

	cfg := &Config{Beatconfig: map[string]any{
		"heartbeat":               map[string]any{"monitors": []any{monitor}},
		"queue.mem.flush.timeout": "0s",
		"path.home":               t.TempDir(),
	}}
	factory := NewFactoryWithSettings(Settings{Home: t.TempDir()})
	set := receiver.Settings{
		ID: component.NewIDWithName(factory.Type(), t.Name()),
		// Not zaptest: monitors/logger keeps a process-wide logger, which would
		// outlive this test and panic on the next subtest's run log.
		Logger: zap.NewNop(),
	}
	rec, err := factory.CreateLogs(t.Context(), set, cfg, sink)
	require.NoError(t, err, "creating receiver")
	require.NoError(t, rec.Start(t.Context(), componenttest.NewNopHost()), "starting receiver")
	t.Cleanup(func() { assert.NoError(t, rec.Shutdown(context.Background()), "stopping receiver") })

	snapshot := func() []routedEvent {
		mu.Lock()
		defer mu.Unlock()
		return append([]routedEvent(nil), got...)
	}
	require.Eventually(t, func() bool {
		for _, ds := range subDatasets {
			if _, ok := findSubDatasetEvent(snapshot(), ds); !ok {
				return false
			}
		}
		return true
	}, 30*time.Second, 100*time.Millisecond, "monitor did not emit its sub-dataset events")
	return snapshot
}

func findSubDatasetEvent(events []routedEvent, ds string) (routedEvent, bool) {
	for _, ev := range events {
		// A root event has no fake.sub_dataset; ds "" matches it.
		v, _ := ev.body.GetValue("fake.sub_dataset")
		if v == nil {
			v = ""
		}
		if v == ds {
			return ev, true
		}
	}
	return routedEvent{}, false
}
