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

package input_logfile

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/statestore"
	"github.com/elastic/beats/v7/libbeat/statestore/storetest"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

const testPluginName = "my_test_plugin"

type testSource struct {
	name string
}

func (s *testSource) Name() string {
	return s.name
}

func (s *testSource) LogPath() string {
	return s.name
}

type noopProspector struct{}

func (m noopProspector) Init(_, _ StoreUpdater, _ func(Source) string) error {
	return nil
}

func (m noopProspector) TakeOver(_ StoreUpdater, _ func(Source) string) error {
	return nil
}

func (m noopProspector) Run(_ v2.Context, _ StateMetadataUpdater, _ HarvesterGroup, _ *Metrics) {}

func (m noopProspector) Test() error {
	return nil
}

func TestSourceIdentifier_ID(t *testing.T) {
	testCases := map[string]struct {
		userID            string
		sources           []*testSource
		expectedSourceIDs []string
	}{
		"plugin with no user configured ID": {
			sources: []*testSource{
				{"unique_name"},
				{"another_unique_name"},
			},
			expectedSourceIDs: []string{
				testPluginName + "::.global::unique_name",
				testPluginName + "::.global::another_unique_name",
			},
		},
	}

	for name, test := range testCases {

		t.Run(name, func(t *testing.T) {
			srcIdentifier, err := NewSourceIdentifier(testPluginName, test.userID)
			if err != nil {
				t.Fatalf("cannot create identifier: %v", err)
			}

			for i, src := range test.sources {
				t.Run(name+"_with_src: "+src.Name(), func(t *testing.T) {
					srcID := srcIdentifier.ID(src)
					assert.Equal(t, test.expectedSourceIDs[i], srcID)
				})
			}
		})
	}
}

func TestSourceIdentifier_MatchesInput(t *testing.T) {
	testCases := map[string]struct {
		userID      string
		matchingIDs []string
	}{
		"plugin with no user configured ID": {
			matchingIDs: []string{
				testPluginName + "::.global::my_id",
				testPluginName + "::.global::path::my_id",
				testPluginName + "::.global::" + testPluginName + "::my_id",
			},
		},
		"plugin with user configured ID": {
			userID: "my-id",
			matchingIDs: []string{
				testPluginName + "::my-id::my_id",
				testPluginName + "::my-id::path::my_id",
				testPluginName + "::my-id::" + testPluginName + "::my_id",
			},
		},
	}

	for name, test := range testCases {
		t.Run(name, func(t *testing.T) {
			srcIdentifier, err := NewSourceIdentifier(testPluginName, test.userID)
			if err != nil {
				t.Fatalf("cannot create identifier: %v", err)
			}

			for _, id := range test.matchingIDs {
				t.Run(name+"_with_id: "+id, func(t *testing.T) {
					assert.True(t, srcIdentifier.MatchesInput(id))
				})
			}
		})
	}
}

func TestSourceIdentifier_NotMatchesInput(t *testing.T) {
	testCases := map[string]struct {
		userID         string
		notMatchingIDs []string
	}{
		"plugin with user configured ID": {
			userID: "my-id",
			notMatchingIDs: []string{
				testPluginName + "-other-id::my_id",
				"my-id::path::my_id",
			},
		},
	}

	for name, test := range testCases {
		t.Run(name, func(t *testing.T) {
			srcIdentifier, err := NewSourceIdentifier(testPluginName, test.userID)
			if err != nil {
				t.Fatalf("cannot create identifier: %v", err)
			}

			for _, id := range test.notMatchingIDs {
				t.Run(name+"_with_id: "+id, func(t *testing.T) {
					assert.False(t, srcIdentifier.MatchesInput(id))
				})
			}
		})
	}
}

func TestSourceIdentifierNoAccidentalMatches(t *testing.T) {
	noIDIdentifier, err := NewSourceIdentifier(testPluginName, "")
	if err != nil {
		t.Fatalf("cannot create identifier: %v", err)
	}
	withIDIdentifier, err := NewSourceIdentifier(testPluginName, "id")
	if err != nil {
		t.Fatalf("cannot create identifier: %v", err)
	}

	src := &testSource{"test"}
	assert.NotEqual(t, noIDIdentifier.ID(src), withIDIdentifier.ID(src))
	assert.False(t, noIDIdentifier.MatchesInput(withIDIdentifier.ID(src)))
	assert.False(t, withIDIdentifier.MatchesInput(noIDIdentifier.ID(src)))
}

func TestInputManager_Create(t *testing.T) {
	t.Run("Checking config does not print duplicated id warning",
		func(t *testing.T) {
			storeReg := statestore.NewRegistry(storetest.NewMemoryStoreBackend())
			testStore, err := storeReg.Get("test")
			require.NoError(t, err)

			log, buff := newBufferLogger()

			cim := &InputManager{
				Logger:     log,
				StateStore: testStateStore{Store: testStore},
				Configure: func(_ *config.C, _ *logp.Logger, _ *SourceIdentifier) (Prospector, Harvester, error) {
					return nil, nil, nil
				}}
			cfg, err := config.NewConfigFrom("id: my-id")
			require.NoError(t, err)
			initInputManager(t, cim)

			_, err = cim.Create(cfg)
			require.ErrorIs(t, err, errNoInputRunner)
			err = cim.Delete(cfg)
			require.NoError(t, err)

			// Create again to ensure now warning regarding duplicated ID will
			// be logged.
			_, err = cim.Create(cfg)
			require.ErrorIs(t, err, errNoInputRunner)
			err = cim.Delete(cfg)
			require.NoError(t, err)

			assert.NotContains(t, buff.String(),
				"filestream input with ID")
			assert.NotContains(t, buff.String(),
				"already exists")
		})

	t.Run("does not start an input with duplicated ID", func(t *testing.T) {
		tcs := []struct {
			name string
			id   string
		}{
			{name: "ID is empty", id: ""},
			{name: "non-empty ID", id: "non-empty-ID"},
		}

		for _, tc := range tcs {
			t.Run(tc.name, func(t *testing.T) {
				storeReg := statestore.NewRegistry(storetest.NewMemoryStoreBackend())
				testStore, err := storeReg.Get("test")
				require.NoError(t, err)

				log, buff := newBufferLogger()

				cim := &InputManager{
					Logger:     log,
					StateStore: testStateStore{Store: testStore},
					Configure: func(_ *config.C, _ *logp.Logger, _ *SourceIdentifier) (Prospector, Harvester, error) {
						var wg sync.WaitGroup

						return &noopProspector{}, &mockHarvester{onRun: correctOnRun, wg: &wg}, nil
					}}
				cfg1 := config.MustNewConfigFrom(fmt.Sprintf(`
type: filestream
id: %s
paths:
  - /var/log/foo
`, tc.id))

				// Create a different 2nd config with duplicated ID to ensure
				// the ID itself is the only requirement to prevent the 2nd input
				// from being created.
				cfg2 := config.MustNewConfigFrom(fmt.Sprintf(`
type: filestream
id: %s
paths:
  - /var/log/bar
`, tc.id))
				initInputManager(t, cim)

				_, err = cim.Create(cfg1)
				require.NoError(t, err, "1st input should have been created")

				// Attempt to create an input with a duplicated ID
				_, err = cim.Create(cfg2)
				require.Error(t, err, "filestream should not have created an input with a duplicated ID")

				logs := buff.String()
				// Assert the logs contain the correct log message
				assert.Contains(t, logs,
					fmt.Sprintf("filestream input ID '%s' is duplicated:", tc.id))

				// Assert the error contains the correct text
				assert.Contains(t, err.Error(),
					fmt.Sprintf("filestream input with ID '%s' already exists", tc.id))
			})
		}
	})

	t.Run("failed input has its ID removed from the IDs list", func(t *testing.T) {
		storeReg := statestore.NewRegistry(storetest.NewMemoryStoreBackend())
		testStore, err := storeReg.Get("test")
		require.NoError(t, err)

		log, _ := newBufferLogger()

		cim := &InputManager{
			Logger:     log,
			StateStore: testStateStore{Store: testStore},
			Configure: func(cfg *config.C, _ *logp.Logger, _ *SourceIdentifier) (Prospector, Harvester, error) {
				var wg sync.WaitGroup

				settings := struct {
					ID    string   `config:"id"`
					Paths []string `config:"paths"`
				}{}

				if err := cfg.Unpack(&settings); err != nil {
					return nil, nil, err
				}

				for _, path := range settings.Paths {
					if strings.Contains(path, "**/**") {
						return nil, nil, errors.New("double ** is not allowed in a glob")
					}
				}

				return &noopProspector{}, &mockHarvester{onRun: correctOnRun, wg: &wg}, nil
			}}
		invalidCfg := config.MustNewConfigFrom(`
type: filestream
id: t-wing
paths:
  - "/**/**/foo" # double ** is invalid for Filestream
`)

		// Create a valid config with the same ID
		validCfg := config.MustNewConfigFrom(`
type: filestream
id: t-wing
paths:
  - /var/log/bar
`)
		initInputManager(t, cim)

		// Happy path, if an input fails to start, it's ID is removed from cim.ids list and
		// can be re-used.
		t.Run("happy path", func(t *testing.T) {
			// Attempt to create the first input with the invalid configuration
			_, err = cim.Create(invalidCfg)
			require.Error(
				t,
				err,
				"'/**/**' is not supported, input creation must fail")

			require.Empty(t, cim.ids, "no ID must be present in cim.ids")
			// Attempt to create the second input with the valid configuration
			_, err = cim.Create(validCfg)
			require.NoError(
				t,
				err,
				"The same ID can be re-used after an input fails to start")
			require.Equal(
				t,
				map[string]struct{}{"t-wing": {}},
				cim.ids,
				"only 't-wing' must be present in cim.ids")

			// "Stop" the input to have the manager in a consistent state
			// using the same flow as an actually running input would
			cim.StopInput("t-wing")
		})

		// Failure scenario: an input with ID X is already running, then an invalid
		// input configuration with the same ID is used while
		// 'allow_deprecated_id_duplication: true'. In this case, the invalid input
		// must fail to start, but the ID from the valid one must stay in cim.ids
		t.Run("running input with the same ID as invalid one", func(t *testing.T) {
			// Attempt to create the input with the valid configuration
			_, err = cim.Create(validCfg)
			require.NoError(t, err, "This input must start")

			require.NoError(t,
				invalidCfg.SetBool("allow_deprecated_id_duplication", -1, true),
				"setting config must not fail")

			// Attempt to create an invalid input with the same ID
			_, err = cim.Create(invalidCfg)
			require.Error(t, err, "'/**/**' is not supported, input creation must fail")
			// The ID of the valid input must still be in the ids list
			require.Equal(
				t,
				map[string]struct{}{"t-wing": {}},
				cim.ids,
				"only 't-wing' must be present in cim.ids")
		})
	})

	t.Run("allow duplicated IDs setting", func(t *testing.T) {
		storeReg := statestore.NewRegistry(storetest.NewMemoryStoreBackend())
		testStore, err := storeReg.Get("test")
		require.NoError(t, err)

		log, buff := newBufferLogger()

		cim := &InputManager{
			Logger:     log,
			StateStore: testStateStore{Store: testStore},
			Configure: func(_ *config.C, _ *logp.Logger, _ *SourceIdentifier) (Prospector, Harvester, error) {
				var wg sync.WaitGroup

				return &noopProspector{}, &mockHarvester{onRun: correctOnRun, wg: &wg}, nil
			}}
		cfg1 := config.MustNewConfigFrom(`
type: filestream
id: duplicated-id
allow_deprecated_id_duplication: true
paths:
  - /var/log/foo
`)

		// Create a different 2nd config with duplicated ID to ensure
		// the ID itself is the only requirement to prevent the 2nd input
		// from being created.
		cfg2 := config.MustNewConfigFrom(`
type: filestream
id: duplicated-id
allow_deprecated_id_duplication: true
paths:
  - /var/log/bar
`)
		initInputManager(t, cim)
		_, err = cim.Create(cfg1)
		require.NoError(t, err, "1st input should have been created")
		// Create an input with a duplicated ID
		_, err = cim.Create(cfg2)
		require.NoError(t, err, "filestream should not have created an input with a duplicated ID")

		logs := buff.String()
		// Assert the logs contain the correct log message
		assert.Contains(t, logs,
			"filestream input with ID 'duplicated-id' already exists, this "+
				"will lead to data duplication, please use a different ID. Metrics "+
				"collection has been disabled on this input.",
			"did not find the expected message about the duplicated input ID")
	})
}

func TestInputManager_ShutdownKeepsSharedStoreForOtherManager(t *testing.T) {
	setupCacheForTest(t)

	states := createSampleStore(t, nil).WithGCPeriod(time.Minute)
	newManager := func() *InputManager {
		return &InputManager{
			Logger:     logp.NewNopLogger(),
			StateStore: states,
			Type:       "filestream",
			Configure: func(_ *config.C, _ *logp.Logger, _ *SourceIdentifier) (Prospector, Harvester, error) {
				return nil, nil, errNoInputRunner
			},
		}
	}
	first, second := newManager(), newManager()
	t.Cleanup(first.Close)
	t.Cleanup(second.Close)

	// Trigger setup on both managers by calling Create. setup() acquires the
	// store before Configure is called, so entry is set even on Create error.
	_, err := first.Create(config.MustNewConfigFrom(map[string]any{"id": "first-input"}))
	require.ErrorIs(t, err, errNoInputRunner)
	_, err = second.Create(config.MustNewConfigFrom(map[string]any{"id": "second-input"}))
	require.ErrorIs(t, err, errNoInputRunner)

	require.Same(t, first.entry.store, second.entry.store)
	require.Same(t, first.entry.ackCH, second.entry.ackCH)
	require.Equal(t, 1, globalCache.Len(), "both managers must share one cache entry")

	first.Close()
	require.Equal(t, 1, globalCache.Len(), "one manager closed; entry still in use by second")
	require.NotNil(t, second.entry)

	second.Close()
}

func TestInputManager_CreateOnlyAcquiresOneStoreReference(t *testing.T) {
	setupCacheForTest(t)

	states := createSampleStore(t, nil).WithGCPeriod(time.Minute)
	manager := &InputManager{
		Logger:     logp.NewNopLogger(),
		StateStore: states,
		Type:       "filestream",
		Configure: func(_ *config.C, _ *logp.Logger, _ *SourceIdentifier) (Prospector, Harvester, error) {
			return nil, nil, errNoInputRunner
		},
	}
	t.Cleanup(manager.Close)

	const workers = 10
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			_, _ = manager.Create(config.MustNewConfigFrom(map[string]any{
				"id": fmt.Sprintf("input-%d", i),
			}))
		})
	}
	wg.Wait()

	require.NotNil(t, manager.entry)
	require.Equal(t, 1, globalCache.Len(), "concurrent Creates must share one cache entry")

	manager.Close()
}

// limitingProspector is a HarvesterLimiter that only knows its limit after Init.
type limitingProspector struct {
	noopProspector
	resolved uint64
	limit    uint64
}

func (p *limitingProspector) Init(_, _ StoreUpdater, _ func(Source) string) error {
	p.limit = p.resolved
	return nil
}

func (p *limitingProspector) HarvesterLimit() uint64 { return p.limit }

func TestInputManager_CreateHarvesterLimit(t *testing.T) {
	cases := []struct {
		name       string
		prospector Prospector
		configured uint64
		want       uint64
	}{
		{
			name:       "a HarvesterLimiter limit wins over the configured one",
			prospector: &limitingProspector{resolved: 500},
			configured: 3,
			want:       500,
		},
		{
			name:       "without HarvesterLimiter the configured limit applies",
			prospector: &noopProspector{},
			configured: 7,
			want:       7,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupCacheForTest(t)

			manager := &InputManager{
				Logger:     logp.NewNopLogger(),
				StateStore: createSampleStore(t, nil).WithGCPeriod(time.Minute),
				Type:       "filestream",
				Configure: func(_ *config.C, _ *logp.Logger, _ *SourceIdentifier) (Prospector, Harvester, error) {
					return tc.prospector, &mockHarvester{}, nil
				},
			}
			t.Cleanup(manager.Close)

			inp, err := manager.Create(config.MustNewConfigFrom(map[string]any{
				"id":              "test",
				"harvester_limit": tc.configured,
			}))
			require.NoError(t, err, "Create must succeed")
			mi, ok := inp.(*managedInput)
			require.True(t, ok, "expected *managedInput, got %T", inp)

			assert.Equal(t, tc.want, mi.harvesterLimit, "unexpected harvester limit")
		})
	}
}

func initInputManager(t *testing.T, cim *InputManager) {
	t.Helper()
	if cim.StateStore.CleanupInterval() <= 0 {
		if ts, ok := cim.StateStore.(testStateStore); ok {
			cim.StateStore = ts.WithGCPeriod(time.Minute)
		}
	}
	t.Cleanup(cim.Close)
}

// TestInputManager_Create_BackoffConfig asserts InputManager.Create wires the
// filestream input's backoff config (independently parsed here, like
// read_until_eof and harvester_limit) into the harvesterRunner it builds:
// defaulted when absent, and taken from the config when set.
func TestInputManager_Create_BackoffConfig(t *testing.T) {
	newManager := func(t *testing.T) *InputManager {
		t.Helper()
		storeReg := statestore.NewRegistry(storetest.NewMemoryStoreBackend())
		testStore, err := storeReg.Get("test")
		require.NoError(t, err)
		log, _ := newBufferLogger()
		manager := &InputManager{
			Logger:     log,
			StateStore: testStateStore{Store: testStore},
			Configure: func(_ *config.C, _ *logp.Logger, _ *SourceIdentifier) (Prospector, Harvester, error) {
				var wg sync.WaitGroup
				return &noopProspector{}, &mockHarvester{onRun: correctOnRun, wg: &wg}, nil
			},
		}
		initInputManager(t, manager)
		return manager
	}

	t.Run("defaulted when absent from config", func(t *testing.T) {
		cim := newManager(t)
		cfg := config.MustNewConfigFrom(`
type: filestream
id: backoff-default
paths:
  - /var/log/foo
`)
		inp, err := cim.Create(cfg)
		require.NoError(t, err)

		mi, ok := inp.(*managedInput)
		require.True(t, ok)
		assert.Equal(t, DefaultBackoffConfig(), mi.backoff)
	})

	t.Run("taken from config when set", func(t *testing.T) {
		cim := newManager(t)
		cfg := config.MustNewConfigFrom(`
type: filestream
id: backoff-custom
paths:
  - /var/log/foo
backoff:
  init: 5s
  max: 30s
`)
		inp, err := cim.Create(cfg)
		require.NoError(t, err)

		mi, ok := inp.(*managedInput)
		require.True(t, ok)
		assert.Equal(t, BackoffConfig{Init: 5 * time.Second, Max: 30 * time.Second}, mi.backoff)
	})
}

// TestInputManager_Create_StateCheckInterval asserts InputManager.Create wires
// close.on_state_change.check_interval (independently parsed here, like
// backoff and read_until_eof) into the harvesterRunner it builds: defaulted
// when absent, taken from the config when set, and rejected unless positive.
func TestInputManager_Create_StateCheckInterval(t *testing.T) {
	newManager := func(t *testing.T) *InputManager {
		t.Helper()
		storeReg := statestore.NewRegistry(storetest.NewMemoryStoreBackend())
		testStore, err := storeReg.Get("test")
		require.NoError(t, err)
		log, _ := newBufferLogger()
		manager := &InputManager{
			Logger:     log,
			StateStore: testStateStore{Store: testStore},
			Configure: func(_ *config.C, _ *logp.Logger, _ *SourceIdentifier) (Prospector, Harvester, error) {
				var wg sync.WaitGroup
				return &noopProspector{}, &mockHarvester{onRun: correctOnRun, wg: &wg}, nil
			},
		}
		initInputManager(t, manager)
		return manager
	}

	t.Run("defaulted when absent from config", func(t *testing.T) {
		cim := newManager(t)
		cfg := config.MustNewConfigFrom(`
type: filestream
id: check-interval-default
paths:
  - /var/log/foo
`)
		inp, err := cim.Create(cfg)
		require.NoError(t, err)

		mi, ok := inp.(*managedInput)
		require.True(t, ok)
		assert.Equal(t, DefaultStateCheckInterval, mi.stateCheckInterval)
	})

	t.Run("taken from config when set", func(t *testing.T) {
		cim := newManager(t)
		cfg := config.MustNewConfigFrom(`
type: filestream
id: check-interval-custom
paths:
  - /var/log/foo
close.on_state_change.check_interval: 20s
`)
		inp, err := cim.Create(cfg)
		require.NoError(t, err)

		mi, ok := inp.(*managedInput)
		require.True(t, ok)
		assert.Equal(t, 20*time.Second, mi.stateCheckInterval)
	})

	for name, interval := range map[string]string{"zero": "0", "negative": "-1s"} {
		t.Run("rejected when "+name, func(t *testing.T) {
			cim := newManager(t)
			cfg := config.MustNewConfigFrom(`
type: filestream
id: check-interval-` + name + `
paths:
  - /var/log/foo
close.on_state_change.check_interval: ` + interval + `
`)
			_, err := cim.Create(cfg)
			assert.ErrorContains(t, err, "accessing 'close.on_state_change.check_interval'")
		})
	}
}

func newBufferLogger() (*logp.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	encoderConfig := zap.NewProductionEncoderConfig()
	encoder := zapcore.NewJSONEncoder(encoderConfig)
	writeSyncer := zapcore.Lock(zapcore.AddSync(buf))
	log := logp.NewLogger("", zap.WrapCore(func(_ zapcore.Core) zapcore.Core { //nolint:forbidigo // test helper builds a buffer-backed logger to assert on emitted logs
		return zapcore.NewCore(encoder, writeSyncer, zapcore.DebugLevel)
	}))
	return log, buf
}

func TestTakeOverConfigUnpack(t *testing.T) {
	testCases := map[string]struct {
		cfgYAML   string
		expected  TakeOverConfig
		expectErr bool
	}{
		"legacy mode enabled": {
			cfgYAML: `take_over: true`,
			expected: TakeOverConfig{
				Enabled:      true,
				legacyFormat: true,
			},
		},
		"legacy mode disabled": {
			cfgYAML: `take_over: false`,
			expected: TakeOverConfig{
				Enabled:      false,
				legacyFormat: true,
			},
		},
		"new mode enabled": {
			cfgYAML: `
take_over:
  enabled: true`,
			expected: TakeOverConfig{
				Enabled: true,
			},
		},
		"new mode disabled": {
			cfgYAML: `
take_over:
  enabled: false`,
			expected: TakeOverConfig{
				Enabled: false,
			},
		},
		"new mode with IDs": {
			cfgYAML: `
take_over:
  enabled: true
  from_ids: ["foo", "bar"]`,
			expected: TakeOverConfig{
				Enabled: true,
				FromIDs: []string{"foo", "bar"},
			},
		},
		"stream set": {
			cfgYAML: `
take_over:
  enabled: true
  stream: foo`,
			expected: TakeOverConfig{
				Enabled: true,
				Stream:  "foo",
			},
		},
		"take_over not defined": {
			cfgYAML:   "",
			expectErr: false,
		},
		"invalid new config": {
			cfgYAML:   "take_over.enabled: 42",
			expectErr: true,
		},
		"invalid from_ids elements ": {
			cfgYAML:   "take_over.from_ids: [\"foo\", 42]",
			expectErr: true,
		},
		"invalid from_ids type ": {
			cfgYAML:   "take_over.from_ids: false",
			expectErr: true,
		},
		"invalid legacy config": {
			cfgYAML:   "take_over: 42",
			expectErr: true,
		},
		"from_any_id enabled": {
			cfgYAML: `
take_over:
  enabled: true
  from_any_id: true`,
			expected: TakeOverConfig{
				Enabled:   true,
				FromAnyID: true,
			},
		},
		"from_any_id disabled": {
			cfgYAML: `
take_over:
  enabled: true
  from_any_id: false`,
			expected: TakeOverConfig{
				Enabled:   true,
				FromAnyID: false,
			},
		},
		"from_any_id invalid type": {
			cfgYAML:   `take_over.from_any_id: "yes"`,
			expectErr: true,
		},
		"from_any_id and from_ids are mutually exclusive": {
			cfgYAML: `
take_over:
  enabled: true
  from_any_id: true
  from_ids: ["foo"]`,
			expectErr: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cfg := config.MustNewConfigFrom(tc.cfgYAML)
			outer := struct {
				TakeOver TakeOverConfig `config:"take_over"`
			}{}
			err := cfg.Unpack(&outer)
			if tc.expectErr {
				require.Error(t, err, "Unpack must fail")
			} else {
				require.NoError(t, err, "Unpack must succeed")
			}

			assert.Equal(t, tc.expected, outer.TakeOver, "TakeOverConfig was not parsed correctly")
		})
	}
}

// mockHarvester is a minimal Harvester used by manager tests that only need a
// Harvester value to construct an input; its sessions are never driven, so
// OpenSession returns a nil session. Runner behaviour is tested with the
// controllable fakes in harvester_runner_test.go.
type mockHarvester struct {
	wg    *sync.WaitGroup
	onRun func(v2.Context, Source, Cursor, Publisher) error
}

func (m *mockHarvester) Name() string { return "mock" }

func (m *mockHarvester) Test(_ Source, _ v2.TestContext) error { return nil }

func (m *mockHarvester) OpenSession(
	_ v2.Context, _ Source, _ string, _ Cursor, _ *Metrics,
) (HarvesterSession, error) {
	return nil, nil
}

func correctOnRun(_ v2.Context, _ Source, _ Cursor, _ Publisher) error {
	return nil
}
