// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/plog"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/acker"
	"github.com/elastic/beats/v7/libbeat/management/status"
	_ "github.com/elastic/beats/v7/libbeat/processors/actions" // add_fields, as a program running jobs registers it
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/filebeat/processors/decode_cef"
	"github.com/elastic/beats/v7/x-pack/libbeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

const (
	testID   = "test-job"
	testType = "test-input"
)

// testPlugin is the plugin of an input that, in each cycle, publishes the
// number of events its events setting gives, then is exhausted.
func testPlugin(createErr error) PluginFactory {
	return func(log *logp.Logger, scheduler schedule.Scheduler) v2.Plugin {
		return v2.Plugin{
			Name:    testType,
			Manager: &testManager{scheduler: scheduler, createErr: createErr},
		}
	}
}

type testManager struct {
	scheduler schedule.Scheduler
	createErr error
}

func (m *testManager) Create(cfg *conf.C) (v2.Input, error) {
	if m.createErr != nil {
		return nil, m.createErr
	}
	settings := struct {
		Events int `config:"events"`
	}{}
	if err := cfg.Unpack(&settings); err != nil {
		return nil, err
	}
	return &testInput{events: settings.Events, scheduler: m.scheduler}, nil
}

func (m *testManager) Close() {}

type testInput struct {
	events    int
	scheduler schedule.Scheduler
}

func (in *testInput) Name() string              { return testType }
func (in *testInput) Test(v2.TestContext) error { return nil }

func (in *testInput) Run(ctx v2.Context, pipeline beat.PipelineConnector) error {
	client, err := pipeline.ConnectWith(beat.ClientConfig{EventListener: acker.Counting(func(int) {})})
	if err != nil {
		return err
	}
	defer client.Close()
	ctx.UpdateStatus(status.Running, "")
	return in.scheduler.Run(ctx.Cancelation, time.Minute, func(context.Context, schedule.Budget) (schedule.Outcome, error) {
		for i := range in.events {
			client.Publish(beat.Event{
				Timestamp: time.Now(),
				Fields:    mapstr.M{"message": "line", "i": i, "empty": nil},
				Meta:      mapstr.M{},
			})
		}
		return schedule.Exhausted, nil
	})
}

// record is a log record as the consumer received it.
type record struct {
	body       map[string]any
	attributes map[string]any
}

// runJob runs one job of the input configured by settings through an
// OTelPipeline, and returns its report and the records the consumer received.
func runJob(t *testing.T, plugin PluginFactory, settings map[string]any) (jobruntime.Report, []record) {
	t.Helper()
	var (
		mu      sync.Mutex
		records []record
	)
	next, err := consumer.NewLogs(func(_ context.Context, ld plog.Logs) error {
		mu.Lock()
		defer mu.Unlock()
		for _, rl := range ld.ResourceLogs().All() {
			for _, sl := range rl.ScopeLogs().All() {
				for _, lr := range sl.LogRecords().All() {
					records = append(records, record{body: lr.Body().Map().AsRaw(), attributes: lr.Attributes().AsRaw()})
				}
			}
		}
		return nil
	})
	require.NoError(t, err, "build the consumer")

	log := logptest.NewTestingLogger(t, "")
	info := beat.Info{Beat: "filebeat", Version: "9.9.9", Name: "host-1", Hostname: "host-1", Logger: log}
	p, err := jobruntime.NewOTelPipeline(jobruntime.OTelSettings{Info: info, Consumer: next})
	require.NoError(t, err, "build the pipeline")
	t.Cleanup(func() { _ = p.Disconnect(context.Background()) })

	input, err := NewInput(info, plugin, conf.MustNewConfigFrom(settings))
	require.NoError(t, err, "build the job input")
	rep := jobruntime.Run(t.Context(), jobruntime.Job{ID: testID, InputType: testType, Logger: log, Pipeline: p, Budget: time.Minute}, input)

	mu.Lock()
	defer mu.Unlock()
	return rep, records
}

func TestNewInput(t *testing.T) {
	t.Run("the input runs one cycle with Filebeat's common input settings", func(t *testing.T) {
		rep, records := runJob(t, testPlugin(nil), map[string]any{
			"events":                          3,
			"tags":                            []string{"forwarded"},
			"fields":                          map[string]any{"team": "a"},
			"fields_under_root":               true,
			"pipeline":                        "my-pipeline",
			"index":                           "my-index",
			"keep_null":                       true,
			"publisher_pipeline.disable_host": true,
			"processors": []any{
				map[string]any{"add_fields": map[string]any{
					"target": "data_stream",
					"fields": map[string]any{"type": "logs", "dataset": "test.events", "namespace": "default"},
				}},
				map[string]any{"add_fields": map[string]any{"target": "agent", "fields": map[string]any{"name": "agentless-1"}}},
			},
		})

		require.NoError(t, rep.Err, "the job succeeds")
		assert.Equal(t, schedule.Exhausted, rep.Outcome, "the cycle ran under the job's scheduler")
		assert.EqualValues(t, 3, rep.Acked, "every event is acknowledged")
		assert.Equal(t, status.Running, rep.Health.Status, "the input's status reaches the report")
		require.Len(t, records, 3, "the consumer receives every event")

		for _, r := range records {
			assert.Equal(t, []any{"forwarded"}, r.body["tags"], "tags are added")
			assert.Equal(t, "a", r.body["team"], "fields are added under the root")
			assert.Contains(t, r.body, "empty", "keep_null keeps null fields")
			assert.NotContains(t, r.body, "host", "disable_host drops host.name")
			assert.Equal(t, map[string]any{"type": testType}, r.body["input"], "input.type is the job's input type")
			agent, _ := r.body["agent"].(map[string]any)
			assert.Equal(t, "agentless-1", agent["name"], "the input's processors run, and the builtin agent fields do not overwrite them")
			assert.Equal(t, "filebeat", agent["type"], "the builtin agent fields are added")
			assert.Equal(t, "test.events", r.attributes["data_stream.dataset"], "the data stream routes the record")
			assert.Equal(t, "my-pipeline", r.attributes["elasticsearch.ingest_pipeline"], "the ingest pipeline is set")
			assert.Equal(t, "my-index", r.attributes["elasticsearch.index"], "the index setting sets the record's index")
		}
	})

	t.Run("host.name is added unless disabled", func(t *testing.T) {
		rep, records := runJob(t, testPlugin(nil), map[string]any{"events": 1})
		require.NoError(t, rep.Err, "the job succeeds")
		require.Len(t, records, 1, "the consumer receives the event")
		assert.Equal(t, map[string]any{"name": "host-1"}, records[0].body["host"], "host.name is the Beat's")
		assert.NotContains(t, records[0].body, "empty", "null fields are dropped without keep_null")
	})

	t.Run("a configuration for another input type is refused", func(t *testing.T) {
		rep, records := runJob(t, testPlugin(nil), map[string]any{"type": "cel", "events": 1})
		require.ErrorContains(t, rep.Err, `for type "cel", not the job's "test-input"`, "the job fails")
		assert.Empty(t, records, "nothing is published")
	})

	t.Run("an input that cannot be created is refused", func(t *testing.T) {
		_, err := NewInput(beat.Info{}, testPlugin(errors.New("no queue_url")), conf.NewConfig())
		require.ErrorContains(t, err, "configure input: no queue_url", "NewInput fails with the input's error, before any run")
	})

	t.Run("invalid processors are refused", func(t *testing.T) {
		_, err := NewInput(beat.Info{}, testPlugin(nil), conf.MustNewConfigFrom(map[string]any{
			"processors": []any{map[string]any{"no_such_processor": map[string]any{}}},
		}))
		require.ErrorContains(t, err, "the processor action no_such_processor does not exist", "NewInput fails, before any run")
	})

	t.Run("the processors the program registers are available", func(t *testing.T) {
		decode_cef.InitializeModule()
		rep, records := runJob(t, testPlugin(nil), map[string]any{
			"events": 1,
			"processors": []any{
				map[string]any{"decode_cef": map[string]any{"field": "message", "ignore_missing": true, "ignore_failure": true}},
			},
		})
		require.NoError(t, rep.Err, "decode_cef, which the program registered, runs")
		assert.Len(t, records, 1, "the event is delivered")
	})

	t.Run("a processor the program did not register is refused", func(t *testing.T) {
		_, err := NewInput(beat.Info{}, testPlugin(nil), conf.MustNewConfigFrom(map[string]any{
			"processors": []any{map[string]any{"add_cloud_metadata": map[string]any{}}},
		}))
		require.ErrorContains(t, err, "the processor action add_cloud_metadata does not exist", "NewInput registers no processors of its own")
	})

	t.Run("NewInput needs a plugin and a configuration", func(t *testing.T) {
		_, err := NewInput(beat.Info{}, nil, conf.NewConfig())
		assert.Error(t, err, "a nil plugin is refused")
		_, err = NewInput(beat.Info{}, testPlugin(nil), nil)
		assert.Error(t, err, "a nil configuration is refused")
	})
}
