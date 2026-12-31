// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/receiver"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc/credentials"

	"github.com/elastic/beats/v7/filebeat/cmd"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/cfgfile"
	"github.com/elastic/beats/v7/libbeat/common/acker"
	"github.com/elastic/beats/v7/libbeat/management"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/libbeat/statestore/backend"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/otel/otelmanager"
	"github.com/elastic/beats/v7/x-pack/otel/oteltest"
	otelstatus "github.com/elastic/beats/v7/x-pack/otel/status"
	oteltelemetry "github.com/elastic/beats/v7/x-pack/otel/telemetry"
)

// mockReceiverBeater is a minimal Beater that publishes a fixed number of
// events through the receiver's publisher pipeline and blocks until Stop. On
// stop it closes its client (stage one of the two-stage shutdown), modeling a
// well-behaved Beater that owns its inputs' shutdown (issue #49794).
type mockReceiverBeater struct {
	npub          int
	acked         *atomic.Int64
	initDone      chan struct{}
	done          chan struct{}
	stopOnce      sync.Once
	runCalledHook func()
}

func (m *mockReceiverBeater) Run(b *beat.Beat) error {
	if m.runCalledHook != nil {
		m.runCalledHook()
	}

	client, err := b.Publisher.ConnectWith(beat.ClientConfig{
		EventListener: acker.RawCounting(func(n int) { m.acked.Add(int64(n)) }),
	})
	if err != nil {
		return err
	}

	for i := 0; i < m.npub; i++ {
		client.Publish(beat.Event{
			Timestamp: time.Now(),
			Fields:    mapstr.M{"n": i},
		})
	}
	close(m.initDone)

	<-m.done
	// Beater owns shutdown sequencing: close the client before Run returns so
	// the pipeline can drain and finalize acknowledgments on Disconnect.
	_ = client.Close()
	return nil
}

func (m *mockReceiverBeater) Stop() {
	m.stopOnce.Do(func() { close(m.done) })
}

// TestBeatReceiverStartShutdown exercises the full beat-receiver lifecycle end
// to end: it builds a real BeatReceiver backed by the slabqueue-pool publisher
// pipeline (NewForReceiver), starts it, publishes events, and shuts it down. It
// verifies that:
//   - Shutdown completes promptly (it is bounded by receiverPublisherCloseTimeout,
//     so it never hangs even though the output drains during disconnect), and
//   - every published event is acknowledged by the time Shutdown returns, which
//     proves the output stays running and drains acks while the pipeline is
//     being disconnected (issues #50104, #50105, #49794).
func TestBeatReceiverStartShutdown(t *testing.T) {
	const npub = 5
	acked := &atomic.Int64{}
	mb := &mockReceiverBeater{
		npub:     npub,
		acked:    acked,
		initDone: make(chan struct{}),
		done:     make(chan struct{}),
	}
	creator := func(*beat.Beat, *conf.C) (beat.Beater, error) { return mb, nil }

	cfg := map[string]any{"path.home": t.TempDir()}
	b, err := NewBeatForReceiver(
		cmd.FilebeatSettings("filebeat"),
		cfg,
		consumertest.NewNop(), // accepts every batch -> events get acknowledged
		"test-receiver",
		zapcore.NewNopCore(),
	)
	require.NoError(t, err, "building the receiver beat should succeed")

	var rs receiver.Settings
	rs.Logger = zap.NewNop()
	rs.ID = component.NewIDWithName(component.MustNewType("mockbeatreceiver"), "r1")

	br, err := NewBeatReceiver(t.Context(), b, creator, rs)
	require.NoError(t, err, "creating the beat receiver should succeed")

	// Start blocks in beater.Run, so run it in a goroutine.
	startErr := make(chan error, 1)
	go func() { startErr <- br.Start(t.Context(), componenttest.NewNopHost()) }()

	// Wait until the beater is running and has published its events.
	select {
	case <-mb.initDone:
	case <-time.After(30 * time.Second):
		t.Fatal("beater did not start")
	}

	// Shutdown must complete promptly. If the output were torn down before the
	// queue drained, this would block for the full close timeout (or forever);
	// the timeout guard here catches a hang.
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- br.Shutdown(t.Context()) }()
	select {
	case err := <-shutdownDone:
		require.NoError(t, err, "Shutdown should not error")
	case <-time.After(30 * time.Second):
		t.Fatal("Shutdown hung — the output is likely not draining acknowledgments during disconnect")
	}

	// beater.Run (and therefore Start) must have returned after Stop.
	select {
	case err := <-startErr:
		require.NoError(t, err, "beater.Run should return cleanly")
	case <-time.After(10 * time.Second):
		t.Fatal("beater.Run did not return after Stop")
	}

	// Every published event must have been acknowledged by the time Shutdown
	// returned: this is the key end-to-end assertion that the output kept
	// consuming and acking while the pipeline was disconnected.
	assert.Equal(t, int64(npub), acked.Load(),
		"all published events must be acknowledged by the time Shutdown returns")
}

func TestBeatReceiverStartHookRunsBeforeRun(t *testing.T) {
	hookRan := &atomic.Bool{}
	runObservedHook := make(chan bool, 1)
	mb := &mockReceiverBeater{
		acked:    &atomic.Int64{},
		initDone: make(chan struct{}),
		done:     make(chan struct{}),
		runCalledHook: func() {
			runObservedHook <- hookRan.Load()
		},
	}
	creator := func(*beat.Beat, *conf.C) (beat.Beater, error) { return mb, nil }

	b, err := NewBeatForReceiver(
		cmd.FilebeatSettings("filebeat"),
		map[string]any{"path.home": t.TempDir()},
		consumertest.NewNop(),
		"test-receiver",
		zapcore.NewNopCore(),
	)
	require.NoError(t, err, "building the receiver beat should succeed")

	rs := receiver.Settings{
		ID: component.NewIDWithName(component.MustNewType("mockbeatreceiver"), "r1"),
		TelemetrySettings: component.TelemetrySettings{
			Logger: zap.NewNop(),
		},
	}
	br, err := NewBeatReceiver(t.Context(), b, creator, rs)
	require.NoError(t, err, "creating the beat receiver should succeed")

	host := componenttest.NewNopHost()
	br.SetStartHook(func(receivedHost component.Host) error {
		assert.Same(t, host, receivedHost, "start hook should receive the Start host")
		hookRan.Store(true)
		return nil
	})

	require.NoError(t, br.Start(t.Context(), host), "starting the Beat receiver should succeed")
	select {
	case observed := <-runObservedHook:
		assert.True(t, observed, "start hook should complete before beater.Run begins")
	case <-time.After(5 * time.Second):
		t.Fatal("beater.Run did not begin")
	}
	require.NoError(t, br.Shutdown(t.Context()), "shutting down the Beat receiver should succeed")
}

// fakeActionDiagExtension implements both otelmanager.DiagnosticExtension and
// otelmanager.ActionExtension, modeling elastic-agent's elasticdiagnostics
// extension for the purposes of testing that BeatReceiver.Start wires both
// into the beat's manager.
type fakeActionDiagExtension struct {
	mu                  sync.Mutex
	registeredDiagName  string
	diagHook            func() []byte
	registeredActionFor string
	unregisteredFor     string
	actionHandler       func(ctx context.Context, params map[string]any) (map[string]any, error)
}

func (f *fakeActionDiagExtension) Start(context.Context, component.Host) error { return nil }
func (f *fakeActionDiagExtension) Shutdown(context.Context) error              { return nil }

func (f *fakeActionDiagExtension) RegisterDiagnosticHook(name, _, _, _ string, hook func() []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registeredDiagName = name
	f.diagHook = hook
}

func (f *fakeActionDiagExtension) RegisterActionHandler(name string, handler func(ctx context.Context, params map[string]any) (map[string]any, error)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registeredActionFor = name
	f.actionHandler = handler
	return nil
}

func (f *fakeActionDiagExtension) UnregisterActionHandler(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unregisteredFor = name
	f.actionHandler = nil
}

// fakeExtensionHost is a component.Host exposing a fixed set of extensions.
type fakeExtensionHost struct {
	extensions map[component.ID]component.Component
}

func (h *fakeExtensionHost) GetExtensions() map[component.ID]component.Component {
	return h.extensions
}

// fakeAction implements management.Action for exercising OtelManager.RegisterAction.
type fakeAction struct {
	name     string
	executed atomic.Bool
}

func (a *fakeAction) Name() string { return a.name }

func (a *fakeAction) Execute(_ context.Context, _ map[string]any) (map[string]any, error) {
	a.executed.Store(true)
	return map[string]any{"ok": true}, nil
}

// TestBeatReceiverStart_WiresActionAndDiagnosticExtensions verifies that Start
// discovers an extension implementing otelmanager.DiagnosticExtension and
// otelmanager.ActionExtension on the collector host and wires both into the
// beat's OtelManager, so that Fleet actions (e.g. osquery live queries) routed
// to elastic-agent can reach this receiver instance.
func TestBeatReceiverStart_WiresActionAndDiagnosticExtensions(t *testing.T) {
	mb := &mockReceiverBeater{
		npub:     0,
		acked:    &atomic.Int64{},
		initDone: make(chan struct{}),
		done:     make(chan struct{}),
	}
	creator := func(*beat.Beat, *conf.C) (beat.Beater, error) { return mb, nil }

	cfg := map[string]any{
		"path.home":               t.TempDir(),
		"management.otel.enabled": true,
	}
	defer management.SetUnderAgent(false) // reset global state set by NewBeatForReceiver
	b, err := NewBeatForReceiver(
		cmd.FilebeatSettings("filebeat"),
		cfg,
		consumertest.NewNop(),
		"test-receiver",
		zapcore.NewNopCore(),
	)
	require.NoError(t, err, "building the receiver beat should succeed")

	// With management.otel.enabled, NewBeatForReceiver's manager factory produces
	// an *otelmanager.OtelManager.
	require.IsType(t, &otelmanager.OtelManager{}, b.Manager)

	var rs receiver.Settings
	rs.Logger = zap.NewNop()
	rs.ID = component.NewIDWithName(component.MustNewType("mockbeatreceiver"), "r1")

	br, err := NewBeatReceiver(t.Context(), b, creator, rs)
	require.NoError(t, err, "creating the beat receiver should succeed")
	br.SetDiagnosticsExtra(func() mapstr.M {
		return mapstr.M{
			"custom": mapstr.M{"value": 42},
			// Collides with the receiver's own beat.info.name, which must win.
			"beat": mapstr.M{"info": mapstr.M{"name": "from-extra"}},
		}
	})

	ext := &fakeActionDiagExtension{}
	host := &fakeExtensionHost{extensions: map[component.ID]component.Component{
		component.MustNewID("elastic_diagnostics"): ext,
	}}

	startErr := make(chan error, 1)
	go func() { startErr <- br.Start(t.Context(), host) }()

	select {
	case <-mb.initDone:
	case <-time.After(30 * time.Second):
		t.Fatal("beater did not start")
	}

	// The diagnostic hook is registered eagerly by Start itself.
	ext.mu.Lock()
	assert.Equal(t, "test-receiver", ext.registeredDiagName, "diagnostic hook should be registered under the receiver's component ID")
	ext.mu.Unlock()

	// beat_metrics.json carries the shared system metrics and the receiver's beat.info.
	ext.mu.Lock()
	hook := ext.diagHook
	ext.mu.Unlock()
	require.NotNil(t, hook, "diagnostic hook should have been registered")
	var snapshot map[string]any
	require.NoError(t, json.Unmarshal(hook(), &snapshot), "hook output should be valid JSON")
	beatNS, ok := snapshot["beat"].(map[string]any)
	require.True(t, ok, "beat_metrics.json should have a beat namespace, got %v", snapshot)
	for _, k := range []string{"memstats", "cpu", "runtime", "info"} {
		assert.Contains(t, beatNS, k, "beat_metrics.json should contain beat.%s", k)
	}
	assert.Contains(t, snapshot, "system", "beat_metrics.json should contain the system namespace")
	// The shared bridge reports itself as "beat" with no version.
	info, _ := beatNS["info"].(map[string]any)
	assert.Equal(t, b.Info.Version, info["version"], "beat.info must be the receiver's own, not the shared bridge's")
	assert.NotEqual(t, "beat", info["name"], "beat.info must be the receiver's own, not the shared bridge's")

	// Metrics from SetDiagnosticsExtra are merged in, without overwriting the receiver's own.
	custom, ok := snapshot["custom"].(map[string]any)
	require.True(t, ok, "beat_metrics.json should contain the extra custom namespace, got %v", snapshot)
	assert.EqualValues(t, 42, custom["value"], "the extra metric should be merged with its value")
	assert.NotEqual(t, "from-extra", info["name"], "the extra metrics must not overwrite the receiver's own beat.info.name")

	// The action extension is only set on the manager by Start; the actual
	// handler is registered once something (e.g. osquerybeat) calls
	// Manager.RegisterAction, which OtelManager forwards to the extension.
	act := &fakeAction{name: "osquery"}
	b.Manager.RegisterAction(act)

	ext.mu.Lock()
	assert.Equal(t, "test-receiver", ext.registeredActionFor, "action handler should be registered under the receiver's component ID")
	handler := ext.actionHandler
	ext.mu.Unlock()
	require.NotNil(t, handler, "action handler should have been registered with the extension")

	res, err := handler(t.Context(), map[string]any{"id": "abc"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"ok": true}, res)
	assert.True(t, act.executed.Load(), "invoking the registered handler should execute the underlying action")

	b.Manager.UnregisterAction(act)
	ext.mu.Lock()
	assert.Equal(t, "test-receiver", ext.unregisteredFor)
	assert.Nil(t, ext.actionHandler)
	ext.mu.Unlock()

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- br.Shutdown(t.Context()) }()
	select {
	case err := <-shutdownDone:
		require.NoError(t, err, "Shutdown should not error")
	case <-time.After(30 * time.Second):
		t.Fatal("Shutdown hung")
	}

	select {
	case err := <-startErr:
		require.NoError(t, err, "beater.Run should return cleanly")
	case <-time.After(10 * time.Second):
		t.Fatal("beater.Run did not return after Stop")
	}
}

// mockStorageBeater is a minimal Beater that also implements
// backend.WithESStateStoreExtension so that BeatReceiver.Start's storage
// preflight path is exercised.
type mockStorageBeater struct {
	mockReceiverBeater
}

func (m *mockStorageBeater) WithESStateStoreExtension(_ backend.Registry) {}

// TestBeatReceiverStartFailureShutdownDoesNotHang is a regression test for the
// nil-runDone hang.
func TestBeatReceiverStartFailureShutdownDoesNotHang(t *testing.T) {
	mb := &mockStorageBeater{
		mockReceiverBeater: mockReceiverBeater{
			acked:    &atomic.Int64{},
			initDone: make(chan struct{}),
			done:     make(chan struct{}),
		},
	}
	creator := func(*beat.Beat, *conf.C) (beat.Beater, error) { return mb, nil }

	cfg := map[string]any{
		"path.home": t.TempDir(),
		// Reference a storage extension that will not be present in the host.
		// This causes BeatReceiver.Start to return an error before launching
		// beater.Run, leaving runDone nil on the buggy path.
		"storage": "elasticsearch_storage/missing",
	}
	b, err := NewBeatForReceiver(
		cmd.FilebeatSettings("filebeat"),
		cfg,
		consumertest.NewNop(),
		"test-receiver",
		zapcore.NewNopCore(),
	)
	require.NoError(t, err, "building the receiver beat should succeed")

	var rs receiver.Settings
	rs.Logger = zap.NewNop()
	rs.ID = component.NewIDWithName(component.MustNewType("mockbeatreceiver"), "r1")

	br, err := NewBeatReceiver(t.Context(), b, creator, rs)
	require.NoError(t, err, "creating the beat receiver should succeed")

	// Reproduce the async wrapper pattern used by all beat receivers.
	var wg sync.WaitGroup
	wg.Go(func() {
		// Swallow the error, exactly as the wrapper receivers do.
		_ = br.Start(t.Context(), componenttest.NewNopHost())
	})
	// Wait for the goroutine to complete. Start has failed and returned; on the
	// buggy path runDone is still nil at this point.
	wg.Wait()

	// Shutdown must complete promptly even though Start failed before launching
	// beater.Run. Use t.Context() (no deadline during test execution) so that a
	// nil runDone would block indefinitely — a bounded context would mask the
	// bug by releasing the select via ctx.Done().
	done := make(chan error, 1)
	go func() { done <- br.Shutdown(t.Context()) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown hung after BeatReceiver.Start failed — nil runDone not fixed")
	}
}

// TestBeatReceiverShutdownWithoutStart covers the collector calling Shutdown on
// a receiver that was never started
func TestBeatReceiverShutdownWithoutStart(t *testing.T) {
	creator := func(*beat.Beat, *conf.C) (beat.Beater, error) { return &mockReceiverBeater{}, nil }

	b, err := NewBeatForReceiver(
		cmd.FilebeatSettings("filebeat"),
		map[string]any{"path.home": t.TempDir()},
		consumertest.NewNop(),
		"test-receiver",
		zapcore.NewNopCore(),
	)
	require.NoError(t, err, "building the receiver beat should succeed")

	rs := receiver.Settings{
		ID: component.NewIDWithName(component.MustNewType("mockbeatreceiver"), "r1"),
		TelemetrySettings: component.TelemetrySettings{
			Logger: zap.NewNop(),
		},
	}
	br, err := NewBeatReceiver(t.Context(), b, creator, rs)
	require.NoError(t, err, "creating the beat receiver should succeed")

	// Use t.Context() (no deadline during test execution) so that waiting on
	// a runDone that is never signaled would block indefinitely.
	done := make(chan error, 1)
	go func() { done <- br.Shutdown(t.Context()) }()
	select {
	case err := <-done:
		require.NoError(t, err, "Shutdown without Start should not error")
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown hung when Start was never called")
	}
}

func TestBeatReceiverStartHookFailureShutdownDoesNotHang(t *testing.T) {
	mb := &mockReceiverBeater{
		acked:    &atomic.Int64{},
		initDone: make(chan struct{}),
		done:     make(chan struct{}),
	}
	creator := func(*beat.Beat, *conf.C) (beat.Beater, error) { return mb, nil }

	b, err := NewBeatForReceiver(
		cmd.FilebeatSettings("filebeat"),
		map[string]any{"path.home": t.TempDir()},
		consumertest.NewNop(),
		"test-receiver",
		zapcore.NewNopCore(),
	)
	require.NoError(t, err, "building the receiver beat should succeed")

	rs := receiver.Settings{
		ID: component.NewIDWithName(component.MustNewType("mockbeatreceiver"), "r1"),
		TelemetrySettings: component.TelemetrySettings{
			Logger: zap.NewNop(),
		},
	}
	br, err := NewBeatReceiver(t.Context(), b, creator, rs)
	require.NoError(t, err, "creating the beat receiver should succeed")

	hookErr := errors.New("start hook failed")
	br.SetStartHook(func(component.Host) error {
		return hookErr
	})

	startErr := br.Start(t.Context(), componenttest.NewNopHost())
	require.ErrorIs(t, startErr, hookErr, "Start should return the start hook failure")

	// Shutdown must complete promptly even though Start failed before launching
	// beater.Run. Use t.Context() (no deadline during test execution) so that a
	// missing runDone signal would block indefinitely.
	done := make(chan error, 1)
	go func() { done <- br.Shutdown(t.Context()) }()
	select {
	case err := <-done:
		require.NoError(t, err, "Shutdown should consume the start failure signal without error")
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown hung after BeatReceiver.Start failed")
	}
}

// fakeHeadersSetter models the contrib headers_setter extension: a component
// implementing extensionauth.GRPCClient whose PerRPCCredentials resolve to a
// fixed set of headers.
type fakeHeadersSetter struct {
	headers  map[string]string
	credsErr error // returned by PerRPCCredentials
	metaErr  error // returned by GetRequestMetadata
}

func (f *fakeHeadersSetter) Start(context.Context, component.Host) error { return nil }
func (f *fakeHeadersSetter) Shutdown(context.Context) error              { return nil }

func (f *fakeHeadersSetter) PerRPCCredentials() (credentials.PerRPCCredentials, error) {
	if f.credsErr != nil {
		return nil, f.credsErr
	}
	return fakePerRPC{headers: f.headers, err: f.metaErr}, nil
}

type fakePerRPC struct {
	headers map[string]string
	err     error
}

func (f fakePerRPC) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	return maps.Clone(f.headers), nil
}

func (fakePerRPC) RequireTransportSecurity() bool { return false }

// plainExtension does not implement extensionauth.GRPCClient.
type plainExtension struct{}

func (plainExtension) Start(context.Context, component.Host) error { return nil }
func (plainExtension) Shutdown(context.Context) error              { return nil }

// agentHeadersSetterID returns an ID shaped like the ones Elastic Agent
// generates, e.g. "headers_setter/_agent-component/default".
func agentHeadersSetterID(name string) component.ID {
	return component.NewIDWithName(component.MustNewType(headersSetterType), agentComponentPrefix+name)
}

func TestHeadersFromExtensions(t *testing.T) {
	const ua = "Elastic-Filebeat/9.4.0 (linux; amd64; Managed; Privileged)"

	tests := []struct {
		name       string
		extensions map[component.ID]component.Component
		want       map[string]string
	}{
		{
			name:       "no extensions",
			extensions: map[component.ID]component.Component{},
			want:       nil,
		},
		{
			name: "other extension types are ignored even if they implement GRPCClient",
			extensions: map[component.ID]component.Component{
				component.MustNewIDWithName("beatsauth", agentComponentPrefix+"default"): &fakeHeadersSetter{headers: map[string]string{"User-Agent": ua}},
			},
			want: nil,
		},
		{
			name: "headers_setter not generated by Elastic Agent is ignored",
			extensions: map[component.ID]component.Component{
				component.MustNewID(headersSetterType):                   &fakeHeadersSetter{headers: map[string]string{"User-Agent": "user"}},
				component.MustNewIDWithName(headersSetterType, "custom"): &fakeHeadersSetter{headers: map[string]string{"User-Agent": "user"}},
			},
			want: nil,
		},
		{
			name:       "headers_setter without GRPCClient is skipped",
			extensions: map[component.ID]component.Component{agentHeadersSetterID("default"): plainExtension{}},
			want:       nil,
		},
		{
			name: "all configured headers are returned",
			extensions: map[component.ID]component.Component{
				agentHeadersSetterID("default"): &fakeHeadersSetter{headers: map[string]string{"User-Agent": ua, "X-Elastic-Team": "obs"}},
			},
			want: map[string]string{"User-Agent": ua, "X-Elastic-Team": "obs"},
		},
		{
			name: "PerRPCCredentials error yields no headers",
			extensions: map[component.ID]component.Component{
				agentHeadersSetterID("default"): &fakeHeadersSetter{credsErr: errors.New("additional_auth missing")},
			},
			want: nil,
		},
		{
			name: "GetRequestMetadata error yields no headers",
			extensions: map[component.ID]component.Component{
				agentHeadersSetterID("default"): &fakeHeadersSetter{metaErr: errors.New("value_file unreadable")},
			},
			want: nil,
		},
		{
			name: "multiple headers_setter: first by ID is used",
			extensions: map[component.ID]component.Component{
				agentHeadersSetterID("b"): &fakeHeadersSetter{headers: map[string]string{"User-Agent": "from-b"}},
				agentHeadersSetterID("a"): &fakeHeadersSetter{headers: map[string]string{"User-Agent": "from-a"}},
			},
			want: map[string]string{"User-Agent": "from-a"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := headersFromExtensions(t.Context(), tc.extensions, logptest.NewTestingLogger(t, ""))
			assert.Equal(t, tc.want, got, "unexpected headers read from extensions")
		})
	}
}

// TestBeatReceiverStart_UsesHeadersSetterUserAgent checks that Start replaces
// beat.Info.UserAgent with the one from the headers_setter extension before
// the beater runs, which is where inputs and modules copy it from.
func TestBeatReceiverStart_UsesHeadersSetterUserAgent(t *testing.T) {
	const ua = "Elastic-Filebeat/9.4.0 (linux; amd64; Managed; Privileged)"

	mb := &mockReceiverBeater{
		acked:    &atomic.Int64{},
		initDone: make(chan struct{}),
		done:     make(chan struct{}),
	}
	creator := func(*beat.Beat, *conf.C) (beat.Beater, error) { return mb, nil }

	b, err := NewBeatForReceiver(
		cmd.FilebeatSettings("filebeat"),
		map[string]any{"path.home": t.TempDir()},
		consumertest.NewNop(),
		"test-receiver",
		zapcore.NewNopCore(),
	)
	require.NoError(t, err, "building the receiver beat should succeed")
	require.NotEqual(t, ua, b.Info.UserAgent, "test precondition: the extension UA must differ from the generated one")

	var rs receiver.Settings
	rs.Logger = zap.NewNop()
	rs.ID = component.NewIDWithName(component.MustNewType("mockbeatreceiver"), "r1")

	br, err := NewBeatReceiver(t.Context(), b, creator, rs)
	require.NoError(t, err, "creating the beat receiver should succeed")

	host := &fakeExtensionHost{extensions: map[component.ID]component.Component{
		agentHeadersSetterID("default"): &fakeHeadersSetter{headers: map[string]string{"User-Agent": ua}},
	}}

	startErr := make(chan error, 1)
	go func() { startErr <- br.Start(t.Context(), host) }()

	select {
	case <-mb.initDone:
	case <-time.After(30 * time.Second):
		t.Fatal("beater did not start")
	}
	assert.Equal(t, ua, b.Info.UserAgent, "beat.Info.UserAgent should be the extension's User-Agent, not the generated one")

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- br.Shutdown(t.Context()) }()
	select {
	case err := <-shutdownDone:
		require.NoError(t, err, "Shutdown should not error")
	case <-time.After(30 * time.Second):
		t.Fatal("Shutdown hung")
	}
	select {
	case err := <-startErr:
		require.NoError(t, err, "beater.Run should return cleanly")
	case <-time.After(10 * time.Second):
		t.Fatal("beater.Run did not return after Stop")
	}
}

func TestReceiverSystemMetrics(t *testing.T) {
	release, err := oteltelemetry.AcquireSystemBridge(componenttest.NewNopTelemetrySettings())
	require.NoError(t, err, "acquiring the system bridge should succeed")
	defer release()

	system := receiverSystemMetrics()
	beatNS, ok := system["beat"].(map[string]any)
	require.True(t, ok, "system metrics should have a beat namespace, got %v", system)
	assert.Contains(t, beatNS, "memstats", "beat.memstats")
	assert.Contains(t, system, "system", "system namespace")
}

// TestReceiverHTTPStatsIncludesSystemMetrics checks that /stats serves the
// shared system metrics.
func TestReceiverHTTPStatsIncludesSystemMetrics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a unix socket")
	}
	// Unix socket paths are short; t.TempDir is too long on macOS.
	dir, err := os.MkdirTemp("/tmp", "hb")
	require.NoError(t, err, "creating the socket directory should succeed")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")

	mb := &mockReceiverBeater{acked: &atomic.Int64{}, initDone: make(chan struct{}), done: make(chan struct{})}
	creator := func(*beat.Beat, *conf.C) (beat.Beater, error) { return mb, nil }
	defer management.SetUnderAgent(false)
	b, err := NewBeatForReceiver(cmd.FilebeatSettings("filebeat"), map[string]any{
		"path.home":               t.TempDir(),
		"management.otel.enabled": true,
		"http.enabled":            true,
		"http.host":               "unix://" + socket,
	}, consumertest.NewNop(), "test-receiver", zapcore.NewNopCore())
	require.NoError(t, err, "building the receiver beat should succeed")

	var rs receiver.Settings
	rs.Logger = zap.NewNop()
	rs.ID = component.NewIDWithName(component.MustNewType("mockbeatreceiver"), "r1")
	br, err := NewBeatReceiver(t.Context(), b, creator, rs)
	require.NoError(t, err, "creating the beat receiver should succeed")
	startDone := make(chan error, 1)
	go func() { startDone <- br.Start(t.Context(), &fakeExtensionHost{}) }()
	defer func() {
		_ = br.Shutdown(t.Context())
		<-startDone
	}()
	select {
	case <-mb.initDone:
	case <-time.After(30 * time.Second):
		t.Fatal("beater did not start")
	}

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://unix/stats", nil)
	require.NoError(t, err, "building the /stats request should succeed")
	resp, err := client.Do(req)
	require.NoError(t, err, "GET /stats")
	defer resp.Body.Close()
	var stats map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&stats), "decode /stats")

	beatNS, ok := stats["beat"].(map[string]any)
	require.True(t, ok, "/stats should have a beat namespace, got %v", stats)
	for _, k := range []string{"memstats", "cpu", "runtime", "info"} {
		assert.Contains(t, beatNS, k, "/stats should contain beat.%s", k)
	}
	assert.Contains(t, stats, "system", "/stats should contain the system namespace")
	info, _ := beatNS["info"].(map[string]any)
	assert.NotEqual(t, "beat", info["name"], "beat.info must be the receiver's own")
}

// statusExtensionHost is a component.Host that exposes extensions and records
// the status events reported to it, as the collector does.
type statusExtensionHost struct {
	oteltest.MockHost
	extensions map[component.ID]component.Component
}

func (h *statusExtensionHost) GetExtensions() map[component.ID]component.Component {
	return h.extensions
}

// mockFactoryWrapperBeater is a Beater that takes the status factory wrapper,
// as the beaters that report the status of their inputs do.
type mockFactoryWrapperBeater struct {
	mockReceiverBeater
}

func (m *mockFactoryWrapperBeater) WithOtelFactoryWrapper(cfgfile.FactoryWrapper) {}

// runnerReporterManager is a manager that reports the status of inputs itself,
// as otelmanager.UnitsManager does for input units it can't turn into configs.
type runnerReporterManager struct {
	*otelmanager.OtelManager

	mu       sync.Mutex
	reporter otelmanager.RunnerReporter
}

func (m *runnerReporterManager) SetRunnerReporter(reporter otelmanager.RunnerReporter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reporter = reporter
}

func (m *runnerReporterManager) runnerReporter() otelmanager.RunnerReporter {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reporter
}

// TestBeatReceiverStart_WiresRunnerReporter verifies that Start gives a manager
// implementing otelmanager.WithRunnerReporter the same status reporter the
// beat's inputs report through, so a manager that gets its inputs over the
// control protocol can report an input it can't configure as failed.
func TestBeatReceiverStart_WiresRunnerReporter(t *testing.T) {
	mb := &mockFactoryWrapperBeater{mockReceiverBeater{
		acked:    &atomic.Int64{},
		initDone: make(chan struct{}),
		done:     make(chan struct{}),
	}}
	creator := func(*beat.Beat, *conf.C) (beat.Beater, error) { return mb, nil }

	cfg := map[string]any{
		"path.home":               t.TempDir(),
		"management.otel.enabled": true,
	}
	defer management.SetUnderAgent(false) // reset global state set by NewBeatForReceiver
	b, err := NewBeatForReceiver(
		cmd.FilebeatSettings("filebeat"),
		cfg,
		consumertest.NewNop(),
		"test-receiver",
		zapcore.NewNopCore(),
	)
	require.NoError(t, err, "building the receiver beat should succeed")
	manager := &runnerReporterManager{OtelManager: &otelmanager.OtelManager{}}
	b.Manager = manager

	var rs receiver.Settings
	rs.Logger = zap.NewNop()
	rs.ID = component.NewIDWithName(component.MustNewType("mockbeatreceiver"), "r1")

	br, err := NewBeatReceiver(t.Context(), b, creator, rs)
	require.NoError(t, err, "creating the beat receiver should succeed")

	host := &statusExtensionHost{}
	startErr := make(chan error, 1)
	go func() { startErr <- br.Start(t.Context(), host) }()

	select {
	case <-mb.initDone:
	case <-time.After(30 * time.Second):
		require.Fail(t, "beater did not start")
	}

	reporter := manager.runnerReporter()
	require.NotNil(t, reporter, "Start should give the manager a status reporter")

	// A status the manager reports for an input reaches the collector, with
	// the input statuses the collector status is aggregated from.
	reporter.SetRunners(manager, []string{"input-1"})
	inputReporter := reporter.GetReporterForRunner("input-1")
	require.NotNil(t, inputReporter, "the reporter should have an entry for a declared input")
	inputReporter.UpdateStatus(status.Failed, "broken config")
	evt := host.GetEvent()
	require.NotNil(t, evt, "the reported status should reach the host")
	assert.Equal(t, componentstatus.StatusPermanentError, evt.Status(), "a failed input should fail the component")
	inputs, ok := evt.Attributes().Get(otelstatus.InputStatusAttributesKey)
	require.True(t, ok, "the event should carry the input statuses, got %v", evt.Attributes().AsRaw())
	input, ok := inputs.Map().Get("input-1")
	require.True(t, ok, "the event should carry the status of input-1, got %v", inputs.Map().AsRaw())
	assert.Equal(t, map[string]any{
		"status": componentstatus.StatusPermanentError.String(),
		"error":  "broken config",
	}, input.Map().AsRaw(), "the input should be reported as failed with its error")

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- br.Shutdown(t.Context()) }()
	select {
	case err := <-shutdownDone:
		require.NoError(t, err, "Shutdown should not error")
	case <-time.After(30 * time.Second):
		require.Fail(t, "Shutdown hung")
	}
	select {
	case err := <-startErr:
		require.NoError(t, err, "beater.Run should return cleanly")
	case <-time.After(10 * time.Second):
		require.Fail(t, "beater.Run did not return after Stop")
	}
}
