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

// This file was contributed to by generative AI

package cursor

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	input "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	pubtest "github.com/elastic/beats/v7/libbeat/publisher/testing"
	"github.com/elastic/beats/v7/libbeat/statestore"
	"github.com/elastic/beats/v7/libbeat/tests/resources"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

type fakeTestInput struct {
	OnTest func(Source, input.TestContext) error
	OnRun  func(input.Context, Source, Cursor, Publisher) error
}

type stringSource string

func TestManager_Init(t *testing.T) {
	// Integration style tests for the InputManager and the state garbage collector

	// The store is opened lazily on Create so that registered-but-never-configured
	// input types do not pay a startup cost.
	t.Run("no store is opened and no goroutine started until an input is created", func(t *testing.T) {
		goroutines := resources.NewGoroutinesChecker()

		manager := cleanerManager(t, createSampleStore(t, nil))

		require.Empty(t, manager.releases, "store must not be opened before Create")
		_, err := goroutines.WaitUntilOriginalCount()
		require.NoError(t, err, "no goroutine must be started before Create")

		_, err = manager.Create(conf.MustNewConfigFrom(map[string]any{"id": "my-input-id"}))
		require.NoError(t, err)
		require.Len(t, manager.releases, 1, "Create must open the registry store")
	})

	// The store is opened with the input ID, which is only known once a config
	// has been unpacked in Create.
	t.Run("the store is opened with the created input's ID", func(t *testing.T) {
		stateStore := createSampleStore(t, map[string]state{
			"test::mykey": {Cursor: "value1"},
		})

		manager := cleanerManager(t, stateStore)

		_, err := manager.Create(conf.MustNewConfigFrom(map[string]any{"id": "my-input-id"}))
		require.NoError(t, err)

		snap := storeMemorySnapshot(leasedStore(t, manager, "my-input-id"))
		assert.Contains(t, snap, "test::mykey")
		assert.Equal(t, "value1", snap["test::mykey"].Cursor)
	})

	t.Run("calling Close kills the cleaner goroutine", func(t *testing.T) {
		numRoutines := runtime.NumGoroutine()

		manager := cleanerManager(t, createSampleStore(t, nil))
		_, err := manager.Create(conf.MustNewConfigFrom(map[string]any{}))
		require.NoError(t, err)

		time.Sleep(200 * time.Millisecond)
		manager.Close()

		for numRoutines < runtime.NumGoroutine() {
			time.Sleep(1 * time.Millisecond)
		}
	})

	t.Run("collect old entries after startup", func(t *testing.T) {
		store := createSampleStore(t, map[string]state{
			"test::key": {
				TTL:     1 * time.Millisecond,
				Updated: time.Now().Add(-24 * time.Hour),
			},
		})
		store.GCPeriod = 10 * time.Millisecond

		manager := cleanerManager(t, store)

		_, err := manager.Create(conf.MustNewConfigFrom(map[string]any{}))
		require.NoError(t, err)

		for len(store.snapshot()) > 0 {
			time.Sleep(1 * time.Millisecond)
		}
	})

	// Configuration reloads can create inputs of one type concurrently.
	// With file storage, all input IDs use the same key and must share one store.
	t.Run("concurrent Create opens one store and starts one cleaner", func(t *testing.T) {
		manager := cleanerManager(t, createSampleStore(t, nil))

		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				_, err := manager.Create(conf.MustNewConfigFrom(map[string]any{
					"id": fmt.Sprintf("input-%d", i),
				}))
				assert.NoError(t, err)
			})
		}
		wg.Wait()

		require.Len(t, manager.releases, 1)
	})
}

// leasedStore returns the store for inputID and keeps it open until the test ends.
func leasedStore(t *testing.T, manager *InputManager, inputID string) *store {
	t.Helper()

	s, release, ok := globalCache.Lease(manager.cacheKey(inputID))
	require.True(t, ok, "no active store for input id %q", inputID)
	t.Cleanup(release)
	return s
}

// cleanerManager builds an InputManager whose Create succeeds, with a clean
// timeout short enough for the garbage collector to act within a test.
func cleanerManager(t *testing.T, store statestore.States) *InputManager {
	t.Helper()

	manager := &InputManager{
		Logger:              logptest.NewTestingLogger(t, "test"),
		StateStore:          store,
		Type:                "test",
		DefaultCleanTimeout: 10 * time.Millisecond,
		Configure: func(cfg *conf.C, log *logp.Logger) ([]Source, Input, error) {
			return sourceList("mykey"), &fakeTestInput{}, nil
		},
	}
	t.Cleanup(manager.Close)
	return manager
}

// Elasticsearch inputs with different IDs must use separate cursor stores,
// even when they have the same input type.
func TestManager_ESStorePerInputID(t *testing.T) {
	t.Run("one manager keeps a store per input id", func(t *testing.T) {
		stateStore := createESStore(t)
		manager := cleanerManager(t, stateStore)

		for _, id := range []string{"input-a", "input-b"} {
			_, err := manager.Create(conf.MustNewConfigFrom(map[string]any{"id": id}))
			require.NoError(t, err)
		}
		require.Len(t, manager.releases, 2)

		// State written to one input's store must not appear in the other store.
		storeA := leasedStore(t, manager, "input-a")
		storeA.UpdateTTL(storeA.Get("test::input-a::mykey"), time.Minute)

		assert.Contains(t, stateStore.snapshotFor(t, "input-a"), "test::input-a::mykey")
		assert.Empty(t, stateStore.snapshotFor(t, "input-b"))
	})

	t.Run("managers sharing an input id share one store", func(t *testing.T) {
		stateStore := createESStore(t)
		first := cleanerManager(t, stateStore)
		second := cleanerManager(t, stateStore)

		for _, manager := range []*InputManager{first, second} {
			_, err := manager.Create(conf.MustNewConfigFrom(map[string]any{"id": "shared"}))
			require.NoError(t, err)
		}

		assert.Same(t, leasedStore(t, first, "shared"), leasedStore(t, second, "shared"))
	})

	t.Run("Close releases every store the manager opened", func(t *testing.T) {
		before := globalCache.Len()
		manager := cleanerManager(t, createESStore(t))

		for _, id := range []string{"input-a", "input-b"} {
			_, err := manager.Create(conf.MustNewConfigFrom(map[string]any{"id": id}))
			require.NoError(t, err)
		}
		require.Equal(t, before+2, globalCache.Len())

		manager.Close()
		assert.Equal(t, before, globalCache.Len())
	})
}

func TestManager_Create(t *testing.T) {
	t.Run("fail if no source is configured", func(t *testing.T) {
		manager := constInput(t, nil, &fakeTestInput{})
		_, err := manager.Create(conf.NewConfig())
		require.Error(t, err)
	})

	t.Run("fail if config error", func(t *testing.T) {
		manager := failingManager(t, errors.New("oops"))
		_, err := manager.Create(conf.NewConfig())
		require.Error(t, err)
	})

	t.Run("fail if no input runner is returned", func(t *testing.T) {
		manager := constInput(t, sourceList("test"), nil)
		_, err := manager.Create(conf.NewConfig())
		require.Error(t, err)
	})

	t.Run("configure ok", func(t *testing.T) {
		manager := constInput(t, sourceList("test"), &fakeTestInput{})
		_, err := manager.Create(conf.NewConfig())
		require.NoError(t, err)
	})

	t.Run("configuring inputs with overlapping sources is allowed", func(t *testing.T) {
		manager := simpleManagerWithConfigure(t, func(cfg *conf.C, log *logp.Logger) ([]Source, Input, error) {
			config := struct{ Sources []string }{}
			err := cfg.Unpack(&config)
			return sourceList(config.Sources...), &fakeTestInput{}, err
		})

		_, err := manager.Create(conf.MustNewConfigFrom(map[string]any{
			"sources": []string{"a"},
		}))
		require.NoError(t, err)

		_, err = manager.Create(conf.MustNewConfigFrom(map[string]any{
			"sources": []string{"a"},
		}))
		require.NoError(t, err)
	})
}

func TestManager_DefaultCleanTimeout(t *testing.T) {
	cases := []struct {
		name       string
		configured time.Duration
		want       time.Duration
	}{
		{name: "unset falls back", configured: 0, want: 30 * time.Minute},
		{name: "negative falls back", configured: -1, want: 30 * time.Minute},
		{name: "configured is kept", configured: time.Second, want: time.Second},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager := &InputManager{DefaultCleanTimeout: tc.configured}
			assert.Equal(t, tc.want, manager.defaultCleanTimeout())
			assert.Equal(t, tc.configured, manager.DefaultCleanTimeout, "defaultCleanTimeout must not mutate the field")
		})
	}
}

func TestManager_CreateConcurrentCleanTimeout(t *testing.T) {
	manager := constInput(t, sourceList("test"), &fakeTestInput{})
	require.Zero(t, manager.DefaultCleanTimeout, "test needs an unset timeout")

	const goroutines = 8
	timeouts := make([]time.Duration, goroutines)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Go(func() {
			<-start
			inp, err := manager.Create(conf.NewConfig())
			if !assert.NoError(t, err) {
				return
			}
			managed, ok := inp.(*managedInput)
			require.True(t, ok, "Create must return a *managedInput, got %T", inp)
			timeouts[i] = managed.cleanTimeout
		})
	}
	close(start)
	wg.Wait()

	want := make([]time.Duration, goroutines)
	for i := range want {
		want[i] = 30 * time.Minute
	}
	assert.Equal(t, want, timeouts)
}

func TestManager_InputsTest(t *testing.T) {
	var mu sync.Mutex
	var seen []string

	sources := sourceList("source1", "source2")

	t.Run("test is run for each source", func(t *testing.T) {
		goroutines := resources.NewGoroutinesChecker()
		t.Cleanup(func() { goroutines.Check(t) })

		manager := constInput(t, sources, &fakeTestInput{
			OnTest: func(source Source, _ input.TestContext) error {
				mu.Lock()
				defer mu.Unlock()
				seen = append(seen, source.Name())
				return nil
			},
		})

		inp, err := manager.Create(conf.NewConfig())
		require.NoError(t, err)

		err = inp.Test(input.TestContext{})
		require.NoError(t, err)

		sort.Strings(seen)
		require.Equal(t, []string{"source1", "source2"}, seen)
	})

	t.Run("cancel gets distributed to all source tests", func(t *testing.T) {
		goroutines := resources.NewGoroutinesChecker()
		t.Cleanup(func() { goroutines.Check(t) })

		manager := constInput(t, sources, &fakeTestInput{
			OnTest: func(_ Source, ctx input.TestContext) error {
				<-ctx.Cancelation.Done()
				return nil
			},
		})

		inp, err := manager.Create(conf.NewConfig())
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.TODO())

		var wg sync.WaitGroup
		wg.Go(func() {
			err = inp.Test(input.TestContext{Cancelation: ctx})
		})

		cancel()
		wg.Wait()
		require.NoError(t, err)
	})

	t.Run("fail if test for one source fails", func(t *testing.T) {
		goroutines := resources.NewGoroutinesChecker()
		t.Cleanup(func() { goroutines.Check(t) })

		failing := Source(stringSource("source1"))
		sources := []Source{failing, stringSource("source2")}

		manager := constInput(t, sources, &fakeTestInput{
			OnTest: func(source Source, _ input.TestContext) error {
				if source == failing {
					t.Log("return error")
					return errors.New("oops")
				}
				t.Log("return ok")
				return nil
			},
		})

		inp, err := manager.Create(conf.NewConfig())
		require.NoError(t, err)

		var wg sync.WaitGroup
		wg.Go(func() {
			err = inp.Test(input.TestContext{})
			t.Logf("Test returned: %v", err)
		})

		wg.Wait()
		require.Error(t, err)
	})

	t.Run("panic is captured", func(t *testing.T) {
		goroutines := resources.NewGoroutinesChecker()
		t.Cleanup(func() { goroutines.Check(t) })

		manager := constInput(t, sources, &fakeTestInput{
			OnTest: func(source Source, _ input.TestContext) error {
				panic("oops")
			},
		})

		inp, err := manager.Create(conf.NewConfig())
		require.NoError(t, err)

		var wg sync.WaitGroup
		wg.Go(func() {
			err = inp.Test(input.TestContext{Logger: logptest.NewTestingLogger(t, "test")})
			t.Logf("Test returned: %v", err)
		})

		wg.Wait()
		require.Error(t, err)
	})
}

func TestManager_InputsRun(t *testing.T) {
	// Integration style tests for the InputManager and Input.Run

	t.Run("input returned with error", func(t *testing.T) {
		goroutines := resources.NewGoroutinesChecker()
		t.Cleanup(func() { goroutines.Check(t) })

		manager := constInput(t, sourceList("test"), &fakeTestInput{
			OnRun: func(_ input.Context, _ Source, _ Cursor, _ Publisher) error {
				return errors.New("oops")
			},
		})

		inp, err := manager.Create(conf.NewConfig())
		require.NoError(t, err)

		cancelCtx := t.Context()

		var clientCounters pubtest.ClientCounter
		id := uuid.NewV4().String()
		ctx := input.Context{
			ID:              id,
			IDWithoutName:   id,
			Name:            inp.Name(),
			Cancelation:     cancelCtx,
			MetricsRegistry: monitoring.NewRegistry(),
			Logger:          manager.Logger,
		}
		err = inp.Run(ctx, clientCounters.BuildConnector())
		require.Error(t, err)
		require.Equal(t, 0, clientCounters.Active())
	})

	t.Run("panic is captured", func(t *testing.T) {
		goroutines := resources.NewGoroutinesChecker()
		t.Cleanup(func() { goroutines.Check(t) })

		manager := constInput(t, sourceList("test"), &fakeTestInput{
			OnRun: func(_ input.Context, _ Source, _ Cursor, _ Publisher) error {
				panic("oops")
			},
		})

		inp, err := manager.Create(conf.NewConfig())
		require.NoError(t, err)

		cancelCtx := t.Context()

		var clientCounters pubtest.ClientCounter
		id := uuid.NewV4().String()
		ctx := input.Context{
			ID:              id,
			IDWithoutName:   id,
			Name:            inp.Name(),
			Cancelation:     cancelCtx,
			MetricsRegistry: monitoring.NewRegistry(),
			Logger:          manager.Logger,
		}
		err = inp.Run(ctx, clientCounters.BuildConnector())
		require.Error(t, err)
		require.Equal(t, 0, clientCounters.Active())
	})

	t.Run("shutdown on signal", func(t *testing.T) {
		goroutines := resources.NewGoroutinesChecker()
		t.Cleanup(func() { goroutines.Check(t) })

		manager := constInput(t, sourceList("test"), &fakeTestInput{
			OnRun: func(ctx input.Context, _ Source, _ Cursor, _ Publisher) error {
				<-ctx.Cancelation.Done()
				return nil
			},
		})

		inp, err := manager.Create(conf.NewConfig())
		require.NoError(t, err)

		cancelCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var clientCounters pubtest.ClientCounter
		var wg sync.WaitGroup
		wg.Go(func() {
			id := uuid.NewV4().String()
			ctx := input.Context{
				ID:              id,
				IDWithoutName:   id,
				Name:            inp.Name(),
				Cancelation:     cancelCtx,
				MetricsRegistry: monitoring.NewRegistry(),
				Logger:          manager.Logger,
			}
			err = inp.Run(ctx, clientCounters.BuildConnector())
		})

		cancel()
		wg.Wait()
		require.NoError(t, err)
		require.Equal(t, 0, clientCounters.Active())
	})

	t.Run("continue sending from last known position", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "test")

		type runConfig struct{ Max int }

		store := testOpenStore(t, "test", createSampleStore(t, nil))
		defer store.Release()

		manager := simpleManagerWithConfigure(t, func(cfg *conf.C, _ *logp.Logger) ([]Source, Input, error) {
			config := runConfig{}
			if err := cfg.Unpack(&config); err != nil {
				return nil, nil, err
			}

			inp := &fakeTestInput{
				OnRun: func(_ input.Context, _ Source, cursor Cursor, pub Publisher) error {
					state := struct{ N int }{}
					if !cursor.IsNew() {
						if err := cursor.Unpack(&state); err != nil {
							return fmt.Errorf("failed to unpack cursor: %w", err)
						}
					}

					for i := 0; i < config.Max; i++ {
						event := beat.Event{Fields: mapstr.M{"n": state.N}}
						state.N++
						_ = pub.Publish(event, state)
					}
					return nil
				},
			}

			return sourceList("test"), inp, nil
		})

		var ids []int
		pipeline := pubtest.ConstClient(&pubtest.FakeClient{
			PublishFunc: func(event beat.Event) {
				id, _ := event.Fields["n"].(int)
				ids = append(ids, id)
			},
		})

		// create and run first instance
		inp, err := manager.Create(conf.MustNewConfigFrom(runConfig{Max: 3}))
		require.NoError(t, err)
		id := uuid.NewV4().String()
		ctx := input.Context{
			ID:              id,
			IDWithoutName:   id,
			Name:            inp.Name(),
			Cancelation:     context.Background(),
			MetricsRegistry: monitoring.NewRegistry(),
			Logger:          log,
		}
		require.NoError(t, inp.Run(ctx, pipeline))

		// create and run second instance
		inp, err = manager.Create(conf.MustNewConfigFrom(runConfig{Max: 3}))
		require.NoError(t, err)
		id = uuid.NewV4().String()
		ctx = input.Context{
			ID:              id,
			IDWithoutName:   id,
			Name:            inp.Name(),
			Cancelation:     context.Background(),
			MetricsRegistry: monitoring.NewRegistry(),
			Logger:          log,
		}
		_ = inp.Run(ctx, pipeline)

		// verify
		assert.Equal(t, []int{0, 1, 2, 3, 4, 5}, ids)
	})

	t.Run("event ACK triggers execution of update operations", func(t *testing.T) {
		goroutines := resources.NewGoroutinesChecker()
		t.Cleanup(func() { goroutines.Check(t) })

		store := createSampleStore(t, nil)
		var wgSend sync.WaitGroup
		wgSend.Add(1)
		manager := constInput(t, sourceList("key"), &fakeTestInput{
			OnRun: func(ctx input.Context, _ Source, _ Cursor, pub Publisher) error {
				defer wgSend.Done()
				fields := mapstr.M{"hello": "world"}
				_ = pub.Publish(beat.Event{Fields: fields}, "test-cursor-state1")
				_ = pub.Publish(beat.Event{Fields: fields}, "test-cursor-state2")
				_ = pub.Publish(beat.Event{Fields: fields}, "test-cursor-state3")
				_ = pub.Publish(beat.Event{Fields: fields}, nil)
				_ = pub.Publish(beat.Event{Fields: fields}, "test-cursor-state4")
				_ = pub.Publish(beat.Event{Fields: fields}, "test-cursor-state5")
				_ = pub.Publish(beat.Event{Fields: fields}, "test-cursor-state6")
				return nil
			},
		})
		manager.StateStore = store

		inp, err := manager.Create(conf.NewConfig())
		require.NoError(t, err)

		cancelCtx := t.Context()

		// setup publishing pipeline and capture ACKer, so we can simulate progress in the Output
		var acker beat.EventListener
		var wgACKer sync.WaitGroup
		wgACKer.Add(1)
		pipeline := &pubtest.FakeConnector{
			ConnectFunc: func(cfg beat.ClientConfig) (beat.Client, error) {
				defer wgACKer.Done()
				acker = cfg.EventListener
				return &pubtest.FakeClient{
					PublishFunc: func(event beat.Event) {
						acker.AddEvent(event, true)
					},
				}, nil
			},
		}

		// start the input
		var wg sync.WaitGroup
		wg.Go(func() {
			id := uuid.NewV4().String()
			ctx := input.Context{
				ID:              id,
				IDWithoutName:   id,
				Name:            inp.Name(),
				Cancelation:     cancelCtx,
				MetricsRegistry: monitoring.NewRegistry(),
				Logger:          manager.Logger,
			}
			err = inp.Run(ctx, pipeline)
		})
		// wait for test setup to shut down
		defer wg.Wait()

		// wait for setup complete and events being sent (pending operations in the pipeline)
		wgACKer.Wait()
		wgSend.Wait()

		// 1. No cursor state in store yet, all operations are still pending
		require.Nil(t, store.snapshot()["test::key"].Cursor)

		// ACK first 2 events and check snapshot state
		acker.ACKEvents(2)
		require.Equal(t, "test-cursor-state2", store.snapshot()["test::key"].Cursor)

		// ACK 1 events and check snapshot state (3 events published)
		acker.ACKEvents(1)
		require.Equal(t, "test-cursor-state3", store.snapshot()["test::key"].Cursor)

		// ACK event without cursor update and check snapshot state not modified
		acker.ACKEvents(1)
		require.Equal(t, "test-cursor-state3", store.snapshot()["test::key"].Cursor)

		// ACK rest
		acker.ACKEvents(3)
		require.Equal(t, "test-cursor-state6", store.snapshot()["test::key"].Cursor)
	})
}

func TestManager_RunHoldsLeaseUntilDone(t *testing.T) {
	// Verify that calling InputManager.Close() while inp.Run() is still
	// executing does not prematurely drain the shared store. Without the lease
	// acquired in Run(), the cache user count would drop to zero on Close(),
	// triggering the closeFn while source goroutines still hold store references
	// and have cursor updates pending in the ACK pipeline.

	store := createSampleStore(t, nil)

	inputRunning := make(chan struct{})
	inputProceed := make(chan struct{})

	var capturedAcker beat.EventListener
	ackSet := make(chan struct{})
	var ackOnce sync.Once

	manager := &InputManager{
		Logger:              logptest.NewTestingLogger(t, "test"),
		StateStore:          store,
		Type:                "test",
		DefaultCleanTimeout: time.Minute,
		Configure: func(_ *conf.C, _ *logp.Logger) ([]Source, Input, error) {
			return sourceList("key"), &fakeTestInput{
				OnRun: func(_ input.Context, _ Source, _ Cursor, pub Publisher) error {
					// Publish before signalling so the test knows AddEvent
					// has already been called when it proceeds.
					_ = pub.Publish(beat.Event{Fields: mapstr.M{"hello": "world"}}, "cursor-while-closing")
					close(inputRunning)
					<-inputProceed
					return nil
				},
			}, nil
		},
	}

	pipeline := &pubtest.FakeConnector{
		ConnectFunc: func(cfg beat.ClientConfig) (beat.Client, error) {
			ackOnce.Do(func() {
				capturedAcker = cfg.EventListener
				close(ackSet)
			})
			return &pubtest.FakeClient{
				PublishFunc: func(event beat.Event) {
					capturedAcker.AddEvent(event, true)
				},
			}, nil
		},
	}

	inp, err := manager.Create(conf.NewConfig())
	require.NoError(t, err)

	var runErr error
	var runWg sync.WaitGroup
	runWg.Go(func() {
		id := uuid.NewV4().String()
		inpCtx := input.Context{
			ID:              id,
			IDWithoutName:   id,
			Name:            inp.Name(),
			Cancelation:     t.Context(),
			MetricsRegistry: monitoring.NewRegistry(),
			Logger:          manager.Logger,
		}
		runErr = inp.Run(inpCtx, pipeline)
	})

	// Wait for the input goroutine to be running and the ACK handler to be wired.
	<-inputRunning
	<-ackSet

	// Close manager while the input goroutine is still executing. Without the
	// lease, this would drop e.users to 0, trigger cache drain, and close the
	// persistent store before the ACK handler runs.
	manager.Close()

	// ACK the event. The cursor updateOp writes to the store; with the lease
	// fix the store is still alive here because leaseRelease() has not been
	// called yet (the goroutine is still blocked on inputProceed).
	capturedAcker.ACKEvents(1)

	// The cursor state must have been written successfully.
	require.Equal(t, "cursor-while-closing", store.snapshot()["test::key"].Cursor)

	// Let the goroutine finish, which releases the lease and allows the drain.
	close(inputProceed)
	runWg.Wait()
	require.NoError(t, runErr)
}

func TestLockResource(t *testing.T) {
	t.Run("can lock unused resource", func(t *testing.T) {
		store := testOpenStore(t, "test", createSampleStore(t, nil))
		defer store.Release()

		res := store.Get("test::key")
		err := lockResource(logptest.NewTestingLogger(t, "test"), res, context.TODO())
		require.NoError(t, err)
	})

	t.Run("fail to lock resource in use when context is cancelled", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "test")

		store := testOpenStore(t, "test", createSampleStore(t, nil))
		defer store.Release()

		resUsed := store.Get("test::key")
		err := lockResource(log, resUsed, context.TODO())
		require.NoError(t, err)

		// fail to lock resource in use
		ctx, cancel := context.WithCancel(context.TODO())
		cancel()
		resFail := store.Get("test::key")
		err = lockResource(log, resFail, ctx)
		require.Error(t, err)
		resFail.Release()

		// unlock and release resource in use -> it should be marked finished now
		releaseResource(resUsed)
		require.True(t, resUsed.Finished())
	})

	t.Run("succeed to lock resource after it has been released", func(t *testing.T) {
		log := logptest.NewTestingLogger(t, "test")

		store := testOpenStore(t, "test", createSampleStore(t, nil))
		defer store.Release()

		resUsed := store.Get("test::key")
		err := lockResource(log, resUsed, context.TODO())
		require.NoError(t, err)

		var wg sync.WaitGroup
		wg.Go(func() {
			resOther := store.Get("test::key")
			err := lockResource(log, resOther, context.TODO())
			if err == nil {
				releaseResource(resOther)
			}
		})

		go func() {
			time.Sleep(100 * time.Millisecond)
			releaseResource(resUsed)
		}()

		wg.Wait() // <- block forever if waiting go-routine can not acquire lock
	})
}

func (s stringSource) Name() string { return string(s) }

func simpleManagerWithConfigure(t *testing.T, configure func(*conf.C, *logp.Logger) ([]Source, Input, error)) *InputManager {
	m := &InputManager{
		Logger:     logptest.NewTestingLogger(t, "test"),
		StateStore: createSampleStore(t, nil),
		Type:       "test",
		Configure:  configure,
	}
	t.Cleanup(m.Close)
	return m
}

func constConfigureResult(t *testing.T, sources []Source, inp Input, err error) *InputManager {
	return simpleManagerWithConfigure(t, func(cfg *conf.C, _ *logp.Logger) ([]Source, Input, error) {
		return sources, inp, err
	})
}

func failingManager(t *testing.T, err error) *InputManager {
	return constConfigureResult(t, nil, nil, err)
}

func constInput(t *testing.T, sources []Source, inp Input) *InputManager {
	return constConfigureResult(t, sources, inp, nil)
}

func (f *fakeTestInput) Name() string { return "test" }

func (f *fakeTestInput) Test(source Source, ctx input.TestContext) error {
	if f.OnTest != nil {
		return f.OnTest(source, ctx)
	}
	return nil
}

func (f *fakeTestInput) Run(ctx input.Context, source Source, cursor Cursor, pub Publisher) error {
	if f.OnRun != nil {
		return f.OnRun(ctx, source, cursor, pub)
	}
	return nil
}

func sourceList(names ...string) []Source {
	tmp := make([]Source, len(names))
	for i, name := range names {
		tmp[i] = stringSource(name)
	}
	return tmp
}

func TestManager_InputsRunOnTheInputsScheduler(t *testing.T) {
	once := input.NewOnce(time.Time{})
	manager := constInput(t, sourceList("a", "b"), &fakeTestInput{
		OnRun: func(ctx input.Context, source Source, _ Cursor, _ Publisher) error {
			return ctx.Schedule(ctx.Cancelation, time.Hour, func(context.Context, input.Budget) (input.RunResult, error) {
				if source.Name() == "a" {
					return input.RunResult{Outcome: input.OutcomeMore, Reason: "budget spent"}, nil
				}
				return input.RunResult{Outcome: input.OutcomeExhausted}, nil
			})
		},
	})

	inp, err := manager.Create(conf.NewConfig())
	require.NoError(t, err)

	var clientCounters pubtest.ClientCounter
	id := uuid.NewV4().String()
	ctx := input.Context{
		ID:              id,
		IDWithoutName:   id,
		Name:            inp.Name(),
		Cancelation:     t.Context(),
		MetricsRegistry: monitoring.NewRegistry(),
		Logger:          manager.Logger,
		Scheduler:       once,
	}
	// Under Once each source runs one cycle and the input returns.
	require.NoError(t, inp.Run(ctx, clientCounters.BuildConnector()))

	res, ran := once.Result()
	require.True(t, ran)
	assert.Equal(t, input.OutcomeMore, res.Outcome, "the result merges both sources")
	assert.Equal(t, "budget spent", res.Reason)
}
