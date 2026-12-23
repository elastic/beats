// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.
// This file was contributed to by generative AI

package fbreceiver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/pipeline"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/elastic/beats/v7/libbeat/autodiscover"
	"github.com/elastic/beats/v7/pkg/autodiscover/bus"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/keystore"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/paths"
	"github.com/elastic/beats/v7/x-pack/otel/oteltest"
	"github.com/elastic/go-ucfg"
)

func TestNewReceiver(t *testing.T) {
	monitorSocket := genSocketPath(t)
	monitorHost := hostFromSocket(monitorSocket)
	config := Config{
		Beatconfig: map[string]any{
			"queue.mem.flush.timeout": "0s",
			"filebeat": map[string]any{
				"inputs": []map[string]any{
					{
						"type":    "benchmark",
						"enabled": true,
						"message": "test",
						"count":   1,
					},
					{
						"type":    "filestream",
						"enabled": true,
						"id":      "must-be-unique",
						"paths":   []string{"none"},
					},
				},
			},
			"logging": map[string]any{
				"level": "debug",
				"selectors": []string{
					"*",
				},
			},
			"path.home":               t.TempDir(),
			"http.enabled":            true,
			"http.host":               monitorHost,
			"management.otel.enabled": true,
		},
	}

	oteltest.CheckReceivers(oteltest.CheckReceiversParams{
		T: t,
		Receivers: []oteltest.ReceiverConfig{
			{
				Name:    "r1",
				Beat:    "filebeat",
				Config:  &config,
				Factory: NewFactoryWithSettings(Settings{Home: t.TempDir()}),
			},
		},
		AssertFunc: func(c *assert.CollectT, logs map[string][]mapstr.M, zapLogs *observer.ObservedLogs) {
			_ = zapLogs
			require.Lenf(c, logs["r1"], 1, "expected 1 log, got %d", len(logs["r1"]))
			assert.Equal(c, "test", logs["r1"][0].Flatten()["message"], "expected message field to contain string 'test'")
			var lastError strings.Builder
			assert.Conditionf(c, func() bool {
				return getFromSocket(t, &lastError, monitorSocket, "stats")
			}, "failed to connect to monitoring socket, stats endpoint, last error was: %s", &lastError)
			assert.Conditionf(c, func() bool {
				return getFromSocket(t, &lastError, monitorSocket, "inputs")
			}, "failed to connect to monitoring socket, inputs endpoint, last error was: %s", &lastError)
			assert.Condition(c, func() bool {
				processorsLoaded := zapLogs.FilterMessageSnippet("Generated new processors")
				assert.Empty(c, processorsLoaded.All(), "processors loaded but none expected")
				// Check that add_host_metadata enrichment is not done.
				return assert.NotContains(c, logs["r1"][0].Flatten(), "host.architecture")
			}, "failed to check processors loaded")
			assert.Condition(c, func() bool {
				metricsSkipped := zapLogs.FilterMessageSnippet("Skipping metrics logging")
				return assert.NotEmpty(t, metricsSkipped.All(), "metric reporter did not initialize")
			}, "failed to check metrics logging")
		},
	})
}

type mockBuilder struct{}

func (mockBuilder) CreateConfig(_ bus.Event, _ ...ucfg.Option) []*conf.C {
	return nil
}

type mockProvider struct{}

func (mockProvider) Start() {}

func (mockProvider) Stop() {}

func (mockProvider) String() string {
	return "mock provider"
}

func TestReceiverRecreatesAutodiscoverBuilders(t *testing.T) {
	id := uuid.NewV4()
	builderType := "mock-builder-" + id.String()
	providerType := "mock-provider-" + id.String()

	var builderCalls atomic.Int32
	builder := func(_ *conf.C, _ *logp.Logger, _ *paths.Path) (autodiscover.Builder, error) {
		builderCalls.Add(1)
		return mockBuilder{}, nil
	}
	provider := func(_ string, _ bus.Bus, _ uuid.UUID, c *conf.C, _ keystore.Keystore, logger *logp.Logger, path *paths.Path) (autodiscover.Provider, error) {
		var config struct {
			Builders []*conf.C `config:"builders"`
		}
		if err := c.Unpack(&config); err != nil {
			return nil, fmt.Errorf("unpack mock provider config: %w", err)
		}
		if _, err := autodiscover.NewBuilders(logger, config.Builders, nil, nil, path); err != nil {
			return nil, fmt.Errorf("create mock builders: %w", err)
		}
		return mockProvider{}, nil
	}
	require.NoError(t, autodiscover.Registry.AddBuilder(builderType, builder), "failed to register mock builder")
	require.NoError(t, autodiscover.Registry.AddProvider(providerType, provider), "failed to register mock provider")

	tmpDir := t.TempDir()
	factory := NewFactory()
	config := &Config{
		Beatconfig: map[string]any{
			"filebeat": map[string]any{
				"autodiscover": map[string]any{
					"providers": []any{
						map[string]any{
							"type": providerType,
							"builders": []any{
								map[string]any{
									"type": builderType,
								},
							},
						},
					},
				},
			},
			"path.home": tmpDir,
		},
	}
	settings := receiver.Settings{ID: component.NewID(factory.Type())}
	settings.Logger = zap.NewNop()

	for attempt := range 2 {
		receiver, err := factory.CreateLogs(t.Context(), settings, config, nil)
		require.NoErrorf(t, err, "failed to create receiver on attempt %d", attempt+1)
		require.NoErrorf(t, receiver.Start(t.Context(), componenttest.NewNopHost()), "failed to start receiver on attempt %d", attempt+1)
		require.Eventuallyf(t, func() bool {
			return builderCalls.Load() == int32(attempt+1)
		}, 5*time.Second, 10*time.Millisecond, "expected Registry.BuildBuilder to invoke the registered builder on attempt %d", attempt+1)
		require.NoErrorf(t, receiver.Shutdown(t.Context()), "failed to shut down receiver on attempt %d", attempt+1)
	}
}

func BenchmarkFactory(b *testing.B) {
	for _, level := range []zapcore.Level{zapcore.InfoLevel, zapcore.DebugLevel} {
		b.Run(level.String(), func(b *testing.B) {
			benchmarkFactoryWithLogLevel(b, level)
		})
	}
}

func benchmarkFactoryWithLogLevel(b *testing.B, level zapcore.Level) {
	tmpDir := b.TempDir()

	cfg := &Config{
		Beatconfig: map[string]any{
			"filebeat": map[string]any{
				"inputs": []map[string]any{
					{
						"type":    "benchmark",
						"enabled": true,
						"message": "test",
						"count":   10,
					},
				},
			},
			"logging": map[string]any{
				"level": level.String(),
				"selectors": []string{
					"*",
				},
			},
			"path.home": tmpDir,
		},
	}

	var zapLogs bytes.Buffer
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.Lock(zapcore.AddSync(&zapLogs)),
		level)

	factory := NewFactoryWithSettings(Settings{Home: tmpDir})

	receiverSettings := receiver.Settings{}
	receiverSettings.Logger = zap.New(core)
	receiverSettings.ID = component.NewIDWithName(factory.Type(), "r1")

	b.ResetTimer()
	for b.Loop() {
		rcvr, err := factory.CreateLogs(b.Context(), receiverSettings, cfg, nil)
		require.NoError(b, err)
		err = rcvr.Shutdown(b.Context())
		require.NoError(b, err)
	}
}

// multiReceiverConfig creates a Config for testing multiple receivers.
// Each receiver gets a unique home path and a JavaScript processor that loads from its own path.config directory.
func multiReceiverConfig(helper multiReceiverHelper) *Config {
	return &Config{
		Beatconfig: map[string]any{
			"queue.mem.flush.timeout": "0s",
			"filebeat": map[string]any{
				"inputs": []map[string]any{
					{
						"type":    "benchmark",
						"enabled": true,
						"message": "test",
						"count":   1,
						// Each receiver gets a JavaScript processor that loads from its own
						// path.config directory, adding a unique marker field to verify isolation.
						"processors": []map[string]any{
							{
								"script": map[string]any{
									"lang": "javascript",
									"file": "processor.js",
									"tag":  "js-" + helper.jsMarker,
								},
							},
						},
					},
					{
						"type":                              "filestream",
						"enabled":                           true,
						"id":                                "must-be-unique",
						"paths":                             []string{helper.ingest},
						"file_identity.native":              nil,
						"prospector.scanner.check_interval": "100ms",
					},
				},
			},
			"logging": map[string]any{
				"level": "info",
				"selectors": []string{
					"*",
				},
			},
			"path.home":    helper.home,
			"http.enabled": true,
			"http.host":    hostFromSocket(helper.monitorSocket),
		},
	}
}

type multiReceiverHelper struct {
	name          string
	home          string
	ingest        string
	jsMarker      string
	monitorSocket string
}

func newMultiReceiverHelper(t *testing.T, number int) multiReceiverHelper {
	const (
		scriptFormat = `function process(event) { event.Put("js_marker", %q); return event; }`
	)

	home := t.TempDir()

	// Create JavaScript processor files in each receiver's home directory.
	// Each script adds a unique marker field to verify path isolation.
	jsMarker := fmt.Sprintf("receiver%d", number)
	writeFile(t, filepath.Join(home, "processor.js"), fmt.Sprintf(scriptFormat, jsMarker))

	return multiReceiverHelper{
		name:          fmt.Sprintf("r%d", number),
		home:          home,
		ingest:        filepath.Join(t.TempDir(), fmt.Sprintf("test%d.log", number)),
		jsMarker:      jsMarker,
		monitorSocket: genSocketPath(t),
	}
}

// TestMultipleReceivers verifies that multiple receivers can be instantiated in isolation, started, and can ingest logs
// without interfering with each other.
func TestMultipleReceivers(t *testing.T) {
	const nReceivers = 2

	factory := NewFactoryWithSettings(Settings{Home: t.TempDir()})

	helpers := make([]multiReceiverHelper, nReceivers)
	configs := make([]oteltest.ReceiverConfig, nReceivers)
	for i := range helpers {
		helper := newMultiReceiverHelper(t, i)
		helpers[i] = helper
		configs[i] = oteltest.ReceiverConfig{
			Name:    helper.name,
			Beat:    "filebeat",
			Config:  multiReceiverConfig(helper),
			Factory: factory,
		}
	}

	oteltest.CheckReceivers(oteltest.CheckReceiversParams{
		T:           t,
		NumRestarts: 5,
		Receivers:   configs,
		AssertFunc: func(c *assert.CollectT, logs map[string][]mapstr.M, zapLogs *observer.ObservedLogs) {
			allMetaData := make([]string, 0, nReceivers)
			allRegData := make([]string, 0, nReceivers)
			for _, helper := range helpers {
				writeFile(c, helper.ingest, "A log line")

				require.NotEmptyf(c, logs[helper.name], "receiver %v does not have any logs", helper)

				assert.Equalf(c, "test", logs[helper.name][0].Flatten()["message"], "expected %v message field to be 'test'", helper)

				// Verify that each receiver used its own JavaScript processor script.
				// This demonstrates path isolation: each receiver loads processor.js from its own path.config.
				assert.Equalf(c, helper.jsMarker, logs[helper.name][0].Flatten()["js_marker"], "expected %v to have js_marker from its own script", helper)

				// Make sure that each receiver has a separate logger
				// instance and does not interfere with others. Previously, the
				// logger in Beats was global, causing logger fields to be
				// overwritten when multiple receivers started in the same process.
				startLogs := zapLogs.FilterMessageSnippet("Beat ID").FilterField(zap.String("otelcol.component.id", "filebeatreceiver/"+helper.name))
				assert.Equalf(c, 1, startLogs.Len(), "%v should have a single start log", helper)

				startMetricsLogs := zapLogs.FilterMessageSnippet("Skipping metrics logging").FilterField(zap.String("otelcol.component.id", "filebeatreceiver/"+helper.name))
				assert.Equalf(c, 1, startMetricsLogs.Len(), "%v should have a single skipping metrics logging entry", helper)

				metaPath := filepath.Join(helper.home, "/data/meta.json")
				assert.FileExistsf(c, metaPath, "%s of %v should exist", metaPath, helper)
				metaData, err := os.ReadFile(metaPath)
				assert.NoError(c, err)
				allMetaData = append(allMetaData, string(metaData))

				var lastError strings.Builder
				assert.Conditionf(c, func() bool {
					return getFromSocket(t, &lastError, helper.monitorSocket, "stats")
				}, "failed to connect to monitoring socket of %v, stats endpoint, last error was: %s", helper, &lastError)
				assert.Conditionf(c, func() bool {
					return getFromSocket(t, &lastError, helper.monitorSocket, "inputs")
				}, "failed to connect to monitoring socket of %v, inputs endpoint, last error was: %s", helper, &lastError)

				ingestJson, err := json.Marshal(helper.ingest)
				assert.NoError(c, err)

				regPath := filepath.Join(helper.home, "/data/registry/filebeat/log.json")
				assert.FileExistsf(c, regPath, "receiver %v filebeat registry should exist", helper)
				regData, err := os.ReadFile(regPath)
				allRegData = append(allRegData, string(regData))
				assert.NoError(c, err)
				assert.Containsf(c, string(regData), string(ingestJson), "receiver %v registry should contain '%s', but was: %s", helper, string(ingestJson), string(regData))
			}

			for i := range nReceivers {
				for j := range nReceivers {
					if i == j {
						continue
					}
					h1 := helpers[i]
					h2 := helpers[j]
					assert.NotEqualf(c, allMetaData[i], allMetaData[j], "meta data files between %v and %v should be different", h1, h2)
					assert.NotContainsf(c, allRegData[i], allRegData[j], "receiver %v registry should not contain data from %v registry", h1, h2)
				}
			}
		},
	})
}

// TestRegistrarLazyStart verifies that a receiver only starts the registrar
// (and loads its states) when it runs a V1 input, and that each receiver
// decides on its own.
func TestRegistrarLazyStart(t *testing.T) {
	const loadedMsg = "States Loaded from registrar"

	factory := NewFactoryWithSettings(Settings{Home: t.TempDir()})

	newConfig := func(inputType string, ingest string, home string) *Config {
		input := map[string]any{
			"type":    inputType,
			"enabled": true,
			"id":      "lazy-" + inputType,
			"paths":   []string{ingest},
		}
		if inputType == "filestream" {
			input["file_identity.native"] = nil
			input["prospector.scanner.check_interval"] = "100ms"
		} else {
			input["allow_deprecated_use"] = true
			input["scan_frequency"] = "100ms"
		}
		return &Config{
			Beatconfig: map[string]any{
				"queue.mem.flush.timeout": "0s",
				"filebeat": map[string]any{
					"inputs": []map[string]any{input},
				},
				"logging": map[string]any{
					"level":     "info",
					"selectors": []string{"*"},
				},
				"path.home": home,
			},
		}
	}

	type receiverCase struct {
		name, inputType, ingest, home string
		wantLoaded                    int
	}
	cases := []receiverCase{
		{name: "fs", inputType: "filestream", wantLoaded: 0},
		{name: "log", inputType: "log", wantLoaded: 1},
	}
	configs := make([]oteltest.ReceiverConfig, len(cases))
	for i := range cases {
		cases[i].ingest = filepath.Join(t.TempDir(), cases[i].name+".log")
		cases[i].home = t.TempDir()
		configs[i] = oteltest.ReceiverConfig{
			Name:    cases[i].name,
			Beat:    "filebeat",
			Config:  newConfig(cases[i].inputType, cases[i].ingest, cases[i].home),
			Factory: factory,
		}
	}

	oteltest.CheckReceivers(oteltest.CheckReceiversParams{
		T:           t,
		NumRestarts: 1,
		Receivers:   configs,
		AssertFunc: func(c *assert.CollectT, logs map[string][]mapstr.M, zapLogs *observer.ObservedLogs) {
			for _, tc := range cases {
				writeFile(c, tc.ingest, "A log line")
				require.NotEmptyf(c, logs[tc.name], "receiver %s does not have any logs", tc.name)

				loaded := zapLogs.
					FilterMessageSnippet(loadedMsg).
					FilterField(zap.String("otelcol.component.id", "filebeatreceiver/"+tc.name))
				assert.Equalf(c, tc.wantLoaded, loaded.Len(),
					"receiver %s (%s input) should log %q %d time(s)", tc.name, tc.inputType, loadedMsg, tc.wantLoaded)
			}
		},
	})
}

func TestReceiverStatus(t *testing.T) {
	benchmarkInputId := "benchmark-id"
	inputStatusAttributes := func(state string, msg string) pcommon.Map {
		eventAttributes := pcommon.NewMap()
		inputStatuses := eventAttributes.PutEmptyMap("inputs")
		benchmarkStatus := inputStatuses.PutEmptyMap(benchmarkInputId)
		benchmarkStatus.PutStr("status", state)
		benchmarkStatus.PutStr("error", msg)
		return eventAttributes
	}
	expectedDegradedErrorMessage := "benchmark input degraded"
	expectedFailedErrorMessage := "benchmark input failed"
	testCases := []struct {
		name            string
		status          *componentstatus.Event
		benchmarkStatus string
	}{
		{
			name: "failed input",
			status: componentstatus.NewEvent(
				componentstatus.StatusPermanentError,
				componentstatus.WithError(errors.New(expectedFailedErrorMessage)),
				componentstatus.WithAttributes(inputStatusAttributes(
					componentstatus.StatusPermanentError.String(), expectedFailedErrorMessage)),
			),
			benchmarkStatus: "failed",
		},
		{
			name: "degraded input",
			status: componentstatus.NewEvent(
				componentstatus.StatusRecoverableError,
				componentstatus.WithError(errors.New(expectedDegradedErrorMessage)),
				componentstatus.WithAttributes(inputStatusAttributes(
					componentstatus.StatusRecoverableError.String(), expectedDegradedErrorMessage)),
			),
			benchmarkStatus: "degraded",
		},
		{
			name: "running input",
			status: componentstatus.NewEvent(componentstatus.StatusOK,
				componentstatus.WithAttributes(inputStatusAttributes(
					componentstatus.StatusOK.String(), ""))),
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			config := Config{
				Beatconfig: map[string]any{
					"queue.mem.flush.timeout": "0s",
					"filebeat": map[string]any{
						"inputs": []map[string]any{
							{
								"id":      benchmarkInputId,
								"type":    "benchmark",
								"enabled": true,
								"message": "test",
								"eps":     1,
								"status":  test.benchmarkStatus,
							},
						},
					},
					"logging": map[string]any{
						"level": "debug",
						"selectors": []string{
							"*",
						},
					},
					"path.home": t.TempDir(),
				},
			}
			oteltest.CheckReceivers(oteltest.CheckReceiversParams{
				T: t,
				Receivers: []oteltest.ReceiverConfig{
					{
						Name:    "r1",
						Beat:    "filebeat",
						Config:  &config,
						Factory: NewFactoryWithSettings(Settings{Home: t.TempDir()}),
					},
				},
				Status: test.status,
			})
		})
	}
}

func genSocketPath(t *testing.T) string {
	t.Helper()
	socketName := uuid.NewV4()
	// Use os.TempDir() for short Unix socket paths
	sockPath := filepath.Join(os.TempDir(), socketName.String()+".sock")
	t.Cleanup(func() { _ = os.Remove(sockPath) })
	return sockPath
}

func getFromSocket(t *testing.T, sb *strings.Builder, socketPath string, endpoint string) bool {
	// skip windows for now
	if runtime.GOOS == "windows" {
		return true
	}
	client := http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		},
	}
	defer client.CloseIdleConnections()
	url, err := url.JoinPath("http://unix", endpoint)
	if err != nil {
		sb.Reset()
		fmt.Fprintf(sb, "JoinPath failed: %s", err)
		return false
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		sb.Reset()
		fmt.Fprintf(sb, "error creating request: %s", err)
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		sb.Reset()
		fmt.Fprintf(sb, "client.Get failed: %s", err)
		return false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		sb.Reset()
		fmt.Fprintf(sb, "io.ReadAll of body failed: %s", err)
		return false
	}
	if len(body) <= 0 {
		sb.Reset()
		sb.WriteString("body too short")
		return false
	}

	if endpoint == "inputs" {
		var data []any
		if err := json.Unmarshal(body, &data); err != nil {
			sb.Reset()
			fmt.Fprintf(sb, "json unmarshal of body failed: %s\n", err)
			fmt.Fprintf(sb, "body was %v\n", body)
			return false
		}

		if len(data) <= 0 {
			sb.Reset()
			sb.WriteString("json array didn't have any entries")
			return false
		}
	} else {
		var data map[string]any
		if err := json.Unmarshal(body, &data); err != nil {
			sb.Reset()
			fmt.Fprintf(sb, "json unmarshal of body failed: %s\n", err)
			fmt.Fprintf(sb, "body was %v\n", body)
			return false
		}

		if len(data) <= 0 {
			sb.Reset()
			sb.WriteString("json didn't have any keys")
			return false
		}
	}

	return true
}

func hasInputMetricsFromUnixSocket(t *testing.T, socketPath string, inputID string) error {
	// skip windows for now
	if runtime.GOOS == "windows" {
		return nil
	}

	client := http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		},
	}
	defer client.CloseIdleConnections()

	inputsURL, err := url.JoinPath("http://unix", "inputs")
	if err != nil {
		return fmt.Errorf("JoinPath failed: %w", err)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, inputsURL, nil)
	if err != nil {
		return fmt.Errorf("error creating request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("client.Get failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("io.ReadAll of body failed: %w", err)
	}

	if len(body) <= 0 {
		return errors.New("body too short")
	}

	var inputs []map[string]any
	if err := json.Unmarshal(body, &inputs); err != nil {
		return fmt.Errorf("json unmarshal of body failed: %w (body=%q)", err, body)
	}

	if len(inputs) <= 0 {
		return errors.New("json array didn't have any entries")
	}

	for _, input := range inputs {
		id, _ := input["id"].(string)
		if id != inputID {
			continue
		}
		return nil
	}

	return fmt.Errorf("input %q not found in /inputs payload", inputID)
}

type logGenerator struct {
	t           *testing.T
	tmpDir      string
	f           *os.File
	sequenceNum atomic.Int64
	currentFile string
	waitReady   func()
}

func newLogGenerator(t *testing.T, tmpDir string) *logGenerator {
	return &logGenerator{
		t:      t,
		tmpDir: tmpDir,
	}
}

func (g *logGenerator) Start() {
	if g.currentFile != "" {
		os.Remove(g.currentFile)
	}

	filePath := filepath.Join(g.tmpDir, "input.log")

	f, err := os.Create(filePath)
	require.NoError(g.t, err)
	g.f = f
	g.currentFile = filePath
	g.sequenceNum.Store(0)
	if g.waitReady != nil {
		g.waitReady()
	}
}

func (g *logGenerator) Stop() {
	if g.f != nil {
		require.NoError(g.t, g.f.Close())
		g.f = nil
	}
	if g.currentFile != "" {
		os.Remove(g.currentFile)
		g.currentFile = ""
	}
}

func (g *logGenerator) Generate() []receivertest.UniqueIDAttrVal {
	id := receivertest.UniqueIDAttrVal(strconv.FormatInt(g.sequenceNum.Add(1), 10))

	_, err := fmt.Fprintln(g.f, `{"id": "`+id+`", "message": "log message"}`)
	require.NoError(g.t, err, "failed to write log line to file")
	require.NoError(g.t, g.f.Sync(), "failed to sync log file")

	return []receivertest.UniqueIDAttrVal{id}
}

// TestConsumeContract tests the ConsumeLogs contract for otelconsumer.
//
// The following scenarios are tested:
// - Always succeed. We expect all data passed to ConsumeLogs to be delivered.
// - Random non-permanent error. We expect the batch to be retried.
// - Random permanent error. We expect the batch to be dropped.
// - Random error. We expect the batch to be retried or dropped based on the error type.
func TestConsumeContract(t *testing.T) {
	defer oteltest.VerifyNoLeaks(t)

	tmpDir := t.TempDir()
	monitorSocket := genSocketPath(t)
	const (
		logsPerTest       = 100
		filestreamInputID = "filestream-test"
	)

	gen := newLogGenerator(t, tmpDir)
	gen.waitReady = func() {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			err := hasInputMetricsFromUnixSocket(t, monitorSocket, filestreamInputID)
			assert.NoError(c, err, "receiver input metrics are not ready")
		}, 30*time.Second, 100*time.Millisecond)
	}

	t.Setenv("OTELCONSUMER_RECEIVERTEST", "1")

	cfg := &Config{
		Beatconfig: map[string]any{
			"queue.mem.flush.timeout": "0s",
			"processors":              []map[string]any{},
			"filebeat": map[string]any{
				"inputs": []map[string]any{
					{
						"type":    "filestream",
						"id":      filestreamInputID,
						"enabled": true,
						"paths": []string{
							filepath.Join(tmpDir, "input.log"),
						},
						"file_identity.native": map[string]any{},
						"prospector": map[string]any{
							"scanner": map[string]any{
								"fingerprint.enabled": false,
								"check_interval":      "0.1s",
							},
						},
						"backoff": map[string]any{
							"init": "10ms",
							"max":  "100ms",
						},
						"parsers": []map[string]any{
							{
								"ndjson": map[string]any{
									"document_id": "id",
								},
							},
						},
					},
				},
			},
			"http.enabled": true,
			"http.host":    hostFromSocket(monitorSocket),
			"logging": map[string]any{
				"level": "debug",
				"selectors": []string{
					"*",
				},
			},
			"path.home": tmpDir,
			"path.logs": tmpDir,
		},
	}

	// Run the contract checker. This will trigger test failures if any problems are found.
	receivertest.CheckConsumeContract(receivertest.CheckConsumeContractParams{
		T:             t,
		Factory:       NewFactoryWithSettings(Settings{Home: t.TempDir()}),
		Signal:        pipeline.SignalLogs,
		Config:        cfg,
		Generator:     gen,
		GenerateCount: logsPerTest,
	})
}

// TestShutdownDrainTimeout is a regression test for the filebeat receiver
// shutdown drain duration.
//
// The slow consumer blocks until the drain context is cancelled, so the
// elapsed shutdown time equals the drain timeout. We only assert a lower bound
// (>= receiverPublisherCloseTimeout - 500ms) rather than an upper bound, so
// the test never flakes due to CI load while still catching any regression that
// reduces the drain timeout below the expected value.
func TestShutdownDrainTimeout(t *testing.T) {
	defer oteltest.VerifyNoLeaks(t)

	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "input.log")
	for range 20 {
		writeFile(t, logFile, `{"message": "drain timeout test"}`)
	}

	consumerCalledCh := make(chan struct{})
	var consumerCalledOnce sync.Once
	slowConsumer, err := consumer.NewLogs(func(ctx context.Context, _ plog.Logs) error {
		consumerCalledOnce.Do(func() { close(consumerCalledCh) })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(30 * time.Second):
			return nil
		}
	})
	require.NoError(t, err)

	cfg := &Config{
		Beatconfig: map[string]any{
			"queue.mem.flush.timeout": "0s",
			"filebeat": map[string]any{
				"inputs": []map[string]any{
					{
						"type":                 "filestream",
						"enabled":              true,
						"id":                   "drain-timeout-test",
						"paths":                []string{logFile},
						"file_identity.native": map[string]any{},
						"prospector": map[string]any{
							"scanner": map[string]any{
								"check_interval":      "50ms",
								"fingerprint.enabled": false,
							},
						},
					},
				},
			},
			"path.home": tmpDir,
			"path.logs": tmpDir,
			"logging":   map[string]any{"level": "info"},
		},
	}

	factory := NewFactoryWithSettings(Settings{Home: tmpDir})
	var settings receiver.Settings
	settings.ID = component.NewIDWithName(factory.Type(), "r1")
	settings.Logger = zap.NewNop()

	r, err := factory.CreateLogs(t.Context(), settings, cfg, slowConsumer)
	require.NoError(t, err)
	require.NoError(t, r.Start(t.Context(), componenttest.NewNopHost()))

	// Guard: wait until events are in flight before triggering shutdown.
	// Without this, shutdown starts before any batches exist and the drain
	// completes trivially fast, making the test a no-op.
	select {
	case <-consumerCalledCh:
	case <-time.After(30 * time.Second):
		t.Fatal("ConsumeLogs was never called; events never reached the pipeline")
	}

	start := time.Now()
	require.NoError(t, r.Shutdown(t.Context()))
	elapsed := time.Since(start)

	// Only a lower bound: CI load can make wall-clock time arbitrarily large,
	// so an upper bound would cause spurious failures on loaded runners.
	const (
		receiverPublisherCloseTimeout = 5 * time.Second
		minExpected                   = receiverPublisherCloseTimeout - 500*time.Millisecond
	)
	assert.GreaterOrEqual(t, elapsed, minExpected,
		"shutdown completed in %v, expected >= %v; was shutdown_timeout injection removed?",
		elapsed, minExpected)
}

func TestReceiverHook(t *testing.T) {
	cfg := Config{
		Beatconfig: map[string]any{
			"filebeat": map[string]any{
				"inputs": []map[string]any{
					{
						"type":    "benchmark",
						"enabled": true,
						"message": "test",
						"count":   1,
					},
				},
			},
			"management.otel.enabled": true,
			"path.home":               t.TempDir(),
		},
	}
	receiverSettings := receiver.Settings{
		ID: component.MustNewID(Name),
		TelemetrySettings: component.TelemetrySettings{
			Logger: zap.NewNop(),
		},
	}
	// For filebeatreceiver, we expect 3 hooks to be registered:
	// 	one for beat metrics, one for input metrics and one for getting the registry.
	oteltest.TestReceiverHook(t, &cfg, NewFactoryWithSettings(Settings{Home: t.TempDir()}), receiverSettings, 3)
}

func hostFromSocket(socket string) string {
	if runtime.GOOS == "windows" {
		return "npipe:///" + filepath.Base(socket)
	}
	return "unix://" + socket
}

func writeFile(t require.TestingT, path string, data string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	require.NoErrorf(t, err, "Could not open file %s", path)
	defer f.Close()
	_, err = f.WriteString(data + "\n")
	require.NoErrorf(t, err, "Could not write %s to file %s", data, path)
}

func TestComponentLifecycle(t *testing.T) {
	cfg := &Config{
		Beatconfig: map[string]any{
			"filebeat": map[string]any{
				"inputs": []map[string]any{
					{
						"type":    "benchmark",
						"enabled": true,
						"message": "test",
						"count":   1,
					},
				},
			},
			"path.home": t.TempDir(),
		},
	}
	oteltest.CheckReceiverLifecycle(t, NewFactoryWithSettings(Settings{Home: t.TempDir()}), cfg)
}
