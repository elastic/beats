// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package entityanalytics

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/libbeat/statestore"
	"github.com/elastic/beats/v7/libbeat/statestore/backend/es"
	"github.com/elastic/beats/v7/libbeat/statestore/storetest"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/pkg/paths"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/kvstore"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider"
	"github.com/elastic/entcollect"
)

// fakeProvider is an in-memory entcollect.Provider for testing.
type fakeProvider struct {
	mu       sync.Mutex
	fullFunc func(ctx context.Context, store entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error
	incrFunc func(ctx context.Context, store entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error
}

func (p *fakeProvider) FullSync(ctx context.Context, store entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
	p.mu.Lock()
	fn := p.fullFunc
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, store, pub, log)
	}
	return nil
}

func (p *fakeProvider) IncrementalSync(ctx context.Context, store entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
	p.mu.Lock()
	fn := p.incrFunc
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, store, pub, log)
	}
	return nil
}

type fakeClient struct {
	mu     sync.Mutex
	events []beat.Event
}

func (c *fakeClient) Publish(event beat.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, event)
}

func (c *fakeClient) PublishAll(events []beat.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, events...)
}

func (c *fakeClient) Close() error { return nil }

func (c *fakeClient) Events() []beat.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	dst := make([]beat.Event, len(c.events))
	copy(dst, c.events)
	return dst
}

type fakeConnector struct {
	client beat.Client
}

func (f *fakeConnector) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	return f.client, nil
}

func (f *fakeConnector) Connect() (beat.Client, error) {
	return f.client, nil
}

func (f *fakeConnector) Disconnect(ctx context.Context) error {
	return f.client.Close()
}
func TestMinimalInput_RunSync_FullCycle(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbFile := filepath.Join(tmpDir, "test.db")

	log := logptest.NewTestingLogger(t, "test")
	store, err := kvstore.NewStore(t.Context(), log, dbFile, 0o600)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	client := &fakeClient{}
	bucketName := "entcollect.testprov"
	slogger := slogLogger(log)

	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			if err := s.Set("cursor", "page-2"); err != nil {
				return err
			}
			return pub(ctx, entcollect.Document{
				ID:        "user-1",
				Kind:      entcollect.KindUser,
				Action:    entcollect.ActionDiscovered,
				Timestamp: time.Now(),
				Fields:    map[string]any{"user.name": "alice"},
			})
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ackClient := &ackingClient{inner: client}
	s := &bboltSyncer{store: store, bucketName: bucketName}

	err = s.runSync(
		v2.Context{
			Logger:      log,
			ID:          "test-input-1",
			Cancelation: v2.GoContextFromCanceler(ctx),
		},
		prov,
		ackClient,
		slogger,
		true,
	)
	if err != nil {
		t.Fatalf("runSync: %v", err)
	}

	events := client.Events()
	if got := len(events); got != 1 {
		t.Fatalf("len(events) = %d; want 1", got)
	}

	action, _ := events[0].Fields.GetValue("event.action")
	if action != "user-discovered" {
		t.Errorf("event.action = %v; want user-discovered", action)
	}

	var cursor string
	err = store.RunTransaction(false, func(tx *kvstore.Transaction) error {
		return tx.Get([]byte(bucketName), []byte("cursor"), &cursor)
	})
	if err != nil {
		t.Fatalf("reading cursor: %v", err)
	}
	if cursor != "page-2" {
		t.Errorf("cursor = %q; want %q", cursor, "page-2")
	}
}

func TestMinimalInput_RunSync_ErrorDiscardsBuffer(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dbFile := filepath.Join(tmpDir, "test-err.db")

	log := logptest.NewTestingLogger(t, "test")
	store, err := kvstore.NewStore(t.Context(), log, dbFile, 0o600)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	client := &fakeClient{}
	ackClient := &ackingClient{inner: client}
	bucketName := "entcollect.testprov"
	slogger := slogLogger(log)

	syncErr := errors.New("provider failure")
	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			if err := s.Set("cursor", "bad"); err != nil {
				return err
			}
			_ = pub(ctx, entcollect.Document{
				ID:        "user-1",
				Kind:      entcollect.KindUser,
				Action:    entcollect.ActionDiscovered,
				Timestamp: time.Now(),
			})
			return syncErr
		},
	}

	ctx := context.Background()
	s := &bboltSyncer{store: store, bucketName: bucketName}

	err = s.runSync(
		v2.Context{
			Logger:      log,
			ID:          "test-input-err",
			Cancelation: v2.GoContextFromCanceler(ctx),
		},
		prov,
		ackClient,
		slogger,
		true,
	)
	if !errors.Is(err, syncErr) {
		t.Fatalf("runSync = %v; want %v", err, syncErr)
	}

	// The cursor must NOT be committed (buffer was discarded, tx rolled back).
	var cursor string
	txErr := store.RunTransaction(false, func(tx *kvstore.Transaction) error {
		return tx.Get([]byte(bucketName), []byte("cursor"), &cursor)
	})
	if txErr == nil {
		t.Fatal("cursor should not exist after failed sync, but Get succeeded")
	}
}

// TestMinimalInput_RunSync_WaitsForLastACK checks that state is not
// committed while an event is unacknowledged, even when every event
// published earlier in the sync has already been acknowledged.
func TestMinimalInput_RunSync_WaitsForLastACK(t *testing.T) {
	t.Parallel()

	log := logptest.NewTestingLogger(t, "test")
	store, err := kvstore.NewStore(t.Context(), log, filepath.Join(t.TempDir(), "test.db"), 0o600)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	client := &holdingClient{}
	bucketName := "entcollect.testprov"

	// Start from the state an earlier sync left behind.
	err = store.RunTransaction(true, func(tx *kvstore.Transaction) error {
		return kvstore.NewEntcollectStore(tx, bucketName).Set("cursor", "page-1")
	})
	if err != nil {
		t.Fatalf("seeding cursor: %v", err)
	}

	user := func(id string) entcollect.Document {
		return entcollect.Document{
			ID:        id,
			Kind:      entcollect.KindUser,
			Action:    entcollect.ActionDiscovered,
			Timestamp: time.Now(),
		}
	}
	published := make(chan struct{})
	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			if err := pub(ctx, user("user-1")); err != nil {
				return err
			}
			// The output acknowledges everything published so far
			// while the sync is still running.
			client.ackAll()
			if err := s.Set("cursor", "page-2"); err != nil {
				return err
			}
			defer close(published)
			return pub(ctx, user("user-2"))
		},
	}

	s := &bboltSyncer{store: store, bucketName: bucketName}
	done := make(chan error, 1)
	go func() {
		done <- s.runSync(
			v2.Context{
				Logger:      log,
				ID:          "test-input-late-ack",
				Cancelation: t.Context(),
			},
			prov,
			client,
			slogLogger(log),
			true,
		)
	}()

	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Fatal("sync did not publish its last event")
	}
	// Give runSync time to commit, which it must not do yet.
	select {
	case err := <-done:
		t.Fatalf("runSync returned %v before the last event was acknowledged", err)
	case <-time.After(100 * time.Millisecond):
	}
	readCursor := func() (string, error) {
		var cursor string
		err := store.RunTransaction(false, func(tx *kvstore.Transaction) error {
			return tx.Get([]byte(bucketName), []byte("cursor"), &cursor)
		})
		return cursor, err
	}
	cursor, err := readCursor()
	if err != nil {
		t.Fatalf("reading cursor: %v", err)
	}
	if cursor != "page-1" {
		t.Errorf("cursor = %q before the last event was acknowledged; want %q", cursor, "page-1")
	}

	client.ackAll()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSync: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runSync did not return after the last event was acknowledged")
	}
	cursor, err = readCursor()
	if err != nil {
		t.Fatalf("reading cursor: %v", err)
	}
	if cursor != "page-2" {
		t.Errorf("cursor = %q; want %q", cursor, "page-2")
	}
}

// TestMinimalInput_RunSync_IncompleteCommits checks that both syncers
// commit an incomplete sync and return its error.
func TestMinimalInput_RunSync_IncompleteCommits(t *testing.T) {
	t.Parallel()

	syncErr := &entcollect.IncompleteError{Err: errors.New("enrichment skipped")}
	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			if err := s.Set("cursor", "page-2"); err != nil {
				return err
			}
			return syncErr
		},
	}

	// Each newSyncer returns a syncer and a function that reads a
	// committed key from its store.
	tests := []struct {
		name      string
		newSyncer func(t *testing.T) (syncer, func(key string, dst any) error)
	}{
		{
			name: "bbolt",
			newSyncer: func(t *testing.T) (syncer, func(string, any) error) {
				store, err := kvstore.NewStore(t.Context(), logptest.NewTestingLogger(t, "test"), filepath.Join(t.TempDir(), "test.db"), 0o600)
				if err != nil {
					t.Fatalf("NewStore: %v", err)
				}
				t.Cleanup(func() { store.Close() })
				const bucket = "entcollect.testprov"
				get := func(key string, dst any) error {
					return store.RunTransaction(false, func(tx *kvstore.Transaction) error {
						return tx.Get([]byte(bucket), []byte(key), dst)
					})
				}
				return &bboltSyncer{store: store, bucketName: bucket}, get
			},
		},
		{
			name: "es",
			newSyncer: func(t *testing.T) (syncer, func(string, any) error) {
				reg := statestore.NewRegistry(storetest.NewMemoryStoreBackend())
				t.Cleanup(func() { reg.Close() })
				store, err := reg.Get("test")
				if err != nil {
					t.Fatalf("registry Get: %v", err)
				}
				t.Cleanup(func() { store.Close() })
				return &esSyncer{store: store}, kvstore.NewStateStoreAdapter(store).Get
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, get := test.newSyncer(t)
			log := logptest.NewTestingLogger(t, "test")
			err := s.runSync(
				v2.Context{
					Logger:      log,
					ID:          "test-incomplete",
					Cancelation: t.Context(),
				},
				prov,
				&ackingClient{inner: &fakeClient{}},
				slogLogger(log),
				true,
			)
			if !errors.Is(err, syncErr) {
				t.Errorf("runSync = %v; want %v", err, syncErr)
			}
			var cursor string
			if err := get("cursor", &cursor); err != nil {
				t.Fatalf("reading cursor after incomplete sync: %v", err)
			}
			if cursor != "page-2" {
				t.Errorf("cursor = %q; want %q", cursor, "page-2")
			}
		})
	}
}

// notReadyMsg is the error from waitStoreReady when the store is not ready
// after 50ms.
const notReadyMsg = "elasticsearch state store not ready after 50ms: it has not received an Elasticsearch output configuration or has not finished connecting"

func TestWaitStoreReady(t *testing.T) {
	t.Parallel()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name    string
		ctx     context.Context
		timeout time.Duration
		wantIs  error  // The error the result must match, if any.
		wantMsg string // Text the error must contain, if any.
	}{
		{name: "timeout", ctx: t.Context(), timeout: 50 * time.Millisecond, wantMsg: notReadyMsg},
		{name: "canceled", ctx: canceled, timeout: time.Hour, wantIs: context.Canceled},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := waitStoreReady(test.ctx, newUnreadyESStore(t), test.timeout)
			if err == nil {
				t.Fatal("waitStoreReady = nil; want error")
			}
			if test.wantIs != nil && !errors.Is(err, test.wantIs) {
				t.Errorf("waitStoreReady = %v; want %v", err, test.wantIs)
			}
			if !strings.Contains(err.Error(), test.wantMsg) {
				t.Errorf("waitStoreReady = %v; want message containing %q", err, test.wantMsg)
			}
		})
	}
}

func TestESSyncer_RunSyncStoreNotReady(t *testing.T) {
	t.Parallel()

	var called atomic.Bool
	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			called.Store(true)
			var cursor string
			return s.Get("cursor", &cursor)
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	log := logptest.NewTestingLogger(t, "test")
	runCtx := v2.Context{
		Logger:      log,
		ID:          "test-not-ready",
		Cancelation: ctx,
	}
	s := &esSyncer{store: newUnreadyESStore(t)}

	done := make(chan error, 1)
	go func() {
		done <- s.runSync(runCtx, prov, &ackingClient{inner: &fakeClient{}}, slogLogger(log), true)
	}()
	select {
	case err := <-done:
		if !provider.SyncInterrupted(runCtx, err) {
			t.Errorf("runSync = %v; want an interrupted sync", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runSync did not return after the input was stopped")
	}
	if called.Load() {
		t.Error("the provider was called before the store was ready")
	}
}

func TestMinimalInput_RunStoreNotReady(t *testing.T) {
	t.Parallel()

	var called atomic.Bool
	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			called.Store(true)
			return nil
		},
	}
	mi := newTestMinimalInput(t, prov, time.Hour, time.Hour)
	mi.useESStore = true
	mi.store = singleStates{store: newUnreadyESStore(t)}
	mi.storeReadyTimeout = 50 * time.Millisecond

	want := statusUpdate{status: status.Degraded, msg: "Error running full sync: " + notReadyMsg}
	updates := runUntil(t, mi, func(updates []statusUpdate) bool {
		return slices.Contains(updates, want)
	})
	if !slices.Contains(updates, want) {
		t.Errorf("status updates = %v; want %v", updates, want)
	}
	if called.Load() {
		t.Error("the provider was called before the store was ready")
	}
}

// singleStates is a statestore.States that provides one store for every
// input.
type singleStates struct {
	store *statestore.Store
}

func (s singleStates) StoreKey(string, string) string                     { return "test" }
func (s singleStates) StoreFor(string, string) (*statestore.Store, error) { return s.store, nil }
func (s singleStates) CleanupInterval() time.Duration                     { return 0 }

// newUnreadyESStore returns a store on the Elasticsearch backend that never
// becomes ready, because it never receives an output configuration.
func newUnreadyESStore(t *testing.T) *statestore.Store {
	t.Helper()
	// The store's goroutine can log after the test ends, so it must not
	// log to t.
	reg := statestore.NewRegistry(es.New(t.Context(), logp.NewNopLogger(), es.NewNotifier(), beat.Info{}))
	t.Cleanup(func() { reg.Close() })
	store, err := reg.Get("test")
	if err != nil {
		t.Fatalf("registry Get: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestMinimalInput_RunCancelation(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()

	prov := &fakeProvider{}
	mi := &minimalStateInput{
		provider:         prov,
		providerName:     "testprov",
		fullSyncInterval: time.Hour,
		incrSyncInterval: time.Hour,
		logger:           logptest.NewTestingLogger(t, "test"),
		path:             &paths.Path{Data: tmpDir},
	}

	ctx, cancel := context.WithCancel(context.Background())

	client := &fakeClient{}
	connector := &fakeConnector{client: client}

	done := make(chan error, 1)
	go func() {
		done <- mi.Run(
			v2.Context{
				Logger:      logptest.NewTestingLogger(t, "test"),
				ID:          "test-cancel",
				Cancelation: v2.GoContextFromCanceler(ctx),
			},
			connector,
		)
	}()

	// Let the first sync fire (timer starts at 0).
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v; want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// TestMinimalInput_RunLockedStore checks that Run stops cleanly, without
// syncing, when it is cancelled while another input holds its store.
func TestMinimalInput_RunLockedStore(t *testing.T) {
	t.Parallel()

	var syncs atomic.Int32
	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			syncs.Add(1)
			return nil
		},
	}
	mi := newTestMinimalInput(t, prov, time.Hour, time.Hour)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runCtx := v2.Context{
		Logger:      logptest.NewTestingLogger(t, "test"),
		ID:          "test-locked",
		Cancelation: ctx,
	}
	// Another input with the same ID holds the store.
	holder, err := kvstore.OpenInputStore(runCtx, mi.path, runCtx.Logger)
	if err != nil {
		t.Fatalf("failed to open the store: %v", err)
	}
	defer holder.Close()

	done := make(chan error, 1)
	go func() {
		done <- mi.Run(runCtx, &fakeConnector{client: &fakeClient{}})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v; want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel while waiting for the store")
	}
	if got := syncs.Load(); got != 0 {
		t.Errorf("got %d syncs; want 0 without the store", got)
	}
}

// TestMinimalInput_RunFullSyncRetry checks that a failed or panicking full
// sync is retried well before the full sync interval, and that the input
// is reported degraded until a full sync succeeds.
func TestMinimalInput_RunFullSyncRetry(t *testing.T) {
	t.Parallel()

	syncErr := errors.New("provider failure")
	var calls atomic.Int32
	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			switch calls.Add(1) {
			case 1:
				panic("bad response")
			case 2:
				return syncErr
			}
			return nil
		},
	}
	mi := newTestMinimalInput(t, prov, time.Hour, 20*time.Millisecond)

	recovered := statusUpdate{status.Running, "Successful full sync"}
	updates := runUntil(t, mi, func(u []statusUpdate) bool {
		return slices.Contains(u, recovered)
	})

	start := []statusUpdate{{status.Starting, ""}, {status.Running, ""}}
	if len(updates) < 2 || !slices.Equal(updates[:2], start) {
		t.Errorf("first updates = %v; want %v", updates[:min(2, len(updates))], start)
	}
	var (
		sawPanic, sawErr bool
		failed           = -1
		success          = slices.Index(updates, recovered)
	)
	for i, u := range updates {
		switch {
		case u.status == status.Degraded && strings.Contains(u.msg, "sync panic: bad response"):
			sawPanic = true
		case u.status == status.Degraded && strings.Contains(u.msg, syncErr.Error()):
			sawErr = true
		}
		if u.status == status.Degraded && failed < 0 {
			failed = i
		}
	}
	if !sawPanic {
		t.Error("no degraded status for the panicking full sync")
	}
	if !sawErr {
		t.Error("no degraded status for the failed full sync")
	}
	if failed < 0 || success < failed {
		t.Fatalf("want degraded then running after a successful full sync; got %v", updates)
	}
	for _, u := range updates[failed:success] {
		if u.status != status.Degraded {
			t.Errorf("status %v %q reported before a full sync succeeded; want degraded", u.status, u.msg)
		}
	}
}

// TestMinimalInput_RunFullSyncBackoff checks that the wait between full
// sync retries grows, and that it starts again from the incremental sync
// interval after a successful full sync.
func TestMinimalInput_RunFullSyncBackoff(t *testing.T) {
	t.Parallel()

	// Full syncs 1 to 6 fail, 7 succeeds, 8 fails and 9 succeeds.
	var (
		mu    sync.Mutex
		times []time.Time
	)
	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			mu.Lock()
			defer mu.Unlock()
			times = append(times, time.Now())
			switch len(times) {
			case 7, 9:
				return nil
			}
			return errors.New("provider failure")
		},
	}
	const incr = 10 * time.Millisecond
	mi := newTestMinimalInput(t, prov, 700*time.Millisecond, incr)

	success := statusUpdate{status.Running, "Successful full sync"}
	runUntil(t, mi, func(u []statusUpdate) bool {
		n := 0
		for _, v := range u {
			if v == success {
				n++
			}
		}
		return n == 2
	})

	mu.Lock()
	defer mu.Unlock()
	if len(times) < 9 {
		t.Fatalf("got %d full syncs; want 9", len(times))
	}
	var gaps []time.Duration
	for i := 1; i < len(times); i++ {
		gaps = append(gaps, times[i].Sub(times[i-1]))
	}
	// A timer never fires early, so each retry waits at least its nominal
	// wait: 10, 20, 40, 80, 160 and 320ms.
	for i, want := 0, incr; i < 6; i, want = i+1, 2*want {
		if gaps[i] < want {
			t.Errorf("retry %d waited %v; want at least %v (gaps %v)", i+1, gaps[i], want, gaps)
		}
	}
	// After the success the backoff starts again, so the retry after the
	// next failure waits a nominal 10ms, not 640ms.
	if gaps[7] >= gaps[5] {
		t.Errorf("retry after a success waited %v, no shorter than the last retry before it %v; want reset (gaps %v)", gaps[7], gaps[5], gaps)
	}
}

// TestMinimalInput_RunIncrementalSyncStatus checks that a failed incremental
// sync is reported as degraded, and that the next successful one reports
// running.
func TestMinimalInput_RunIncrementalSyncStatus(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	prov := &fakeProvider{
		incrFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			if calls.Add(1) == 1 {
				return errors.New("incremental failure")
			}
			return nil
		},
	}
	mi := newTestMinimalInput(t, prov, time.Hour, 20*time.Millisecond)

	failed := statusUpdate{status.Degraded, "Error running incremental sync: incremental failure"}
	recovered := statusUpdate{status.Running, "Successful incremental sync"}
	updates := runUntil(t, mi, func(u []statusUpdate) bool {
		i := slices.Index(u, failed)
		return i >= 0 && slices.Contains(u[i:], recovered)
	})
	for _, u := range updates[slices.Index(updates, failed):slices.Index(updates, recovered)] {
		if u.status != status.Degraded {
			t.Errorf("status %v %q reported before an incremental sync succeeded; want degraded", u.status, u.msg)
		}
	}
}

// TestMinimalInput_RunIncompleteIncrementalSync checks that an incomplete
// incremental sync is reported as degraded until the next full sync, even
// when a later incremental sync fails and the ones after it succeed.
func TestMinimalInput_RunIncompleteIncrementalSync(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	prov := &fakeProvider{
		incrFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			switch calls.Add(1) {
			case 1:
				return &entcollect.IncompleteError{Err: errors.New("enrichment skipped")}
			case 2:
				return errors.New("incremental failure")
			default:
				return nil
			}
		},
	}
	mi := newTestMinimalInput(t, prov, time.Hour, 10*time.Millisecond)

	incomplete := statusUpdate{status.Degraded, "Incomplete incremental sync: enrichment skipped"}
	failed := statusUpdate{status.Degraded, "Error running incremental sync: incremental failure"}
	updates := runUntil(t, mi, func(u []statusUpdate) bool {
		i := slices.Index(u, failed)
		return i >= 0 && len(u)-i >= 4
	})

	i := slices.Index(updates, incomplete)
	if i < 0 || i > slices.Index(updates, failed) {
		t.Fatalf("got updates %v; want %v before %v", updates, incomplete, failed)
	}
	for _, u := range updates[i:] {
		if u != incomplete && u != failed {
			t.Errorf("status %v %q reported after an incomplete incremental sync; want %v", u.status, u.msg, incomplete)
		}
	}
	if got := updates[len(updates)-1]; got != incomplete {
		t.Errorf("last status = %v %q; want %v", got.status, got.msg, incomplete)
	}
}

// TestMinimalInput_RunIncompleteFullSync checks that an incomplete full
// sync is not retried early, and is reported as degraded until the next
// full sync, even when incremental syncs succeed in between.
func TestMinimalInput_RunIncompleteFullSync(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	prov := &fakeProvider{
		fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
			calls.Add(1)
			return &entcollect.IncompleteError{Err: errors.New("enrichment skipped")}
		},
	}
	// A failed full sync would be retried after the 10ms incremental
	// interval, well before the next full sync is due.
	mi := newTestMinimalInput(t, prov, time.Hour, 10*time.Millisecond)

	incomplete := statusUpdate{status.Degraded, "Incomplete full sync: enrichment skipped"}
	updates := runUntil(t, mi, func(u []statusUpdate) bool {
		i := slices.Index(u, incomplete)
		return i >= 0 && len(u)-i >= 4
	})

	if got := calls.Load(); got != 1 {
		t.Errorf("got %d full syncs; want 1 (no early retry of an incomplete full sync)", got)
	}
	for _, u := range updates[slices.Index(updates, incomplete):] {
		if u != incomplete {
			t.Errorf("status %v %q reported after an incomplete full sync; want %v", u.status, u.msg, incomplete)
		}
	}
}

// TestMinimalInput_RunFullSyncClearsIncrementalError checks that a
// successful full sync reports running even if the last incremental sync
// failed or was incomplete.
func TestMinimalInput_RunFullSyncClearsIncrementalError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "failed",
			err:  errors.New("incremental failure"),
			want: "Error running incremental sync: incremental failure",
		},
		{
			name: "incomplete",
			err:  &entcollect.IncompleteError{Err: errors.New("enrichment skipped")},
			want: "Incomplete incremental sync: enrichment skipped",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			prov := &fakeProvider{
				incrFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
					return test.err
				},
			}
			mi := newTestMinimalInput(t, prov, 100*time.Millisecond, 20*time.Millisecond)

			failed := statusUpdate{status.Degraded, test.want}
			recovered := statusUpdate{status.Running, "Successful full sync"}
			runUntil(t, mi, func(u []statusUpdate) bool {
				i := slices.Index(u, failed)
				return i >= 0 && slices.Contains(u[i:], recovered)
			})
		})
	}
}

// TestMinimalInput_RunMetrics checks that full and incremental syncs are
// counted, that failed and incomplete syncs are counted as errors, and
// that each sync's time is recorded.
func TestMinimalInput_RunMetrics(t *testing.T) {
	t.Parallel()

	// Each sync takes at least this long.
	const minSyncTime = 2 * time.Millisecond

	for _, test := range []struct {
		name string
		// full holds the results of the full syncs. The last must not
		// be a plain error, so that no full sync is retried before the
		// test stops the input.
		full          []error
		incr          error
		wantSyncError int64
	}{
		{name: "success", full: []error{nil}, wantSyncError: 0},
		{name: "failed_then_incomplete", full: []error{errors.New("provider failure"), &entcollect.IncompleteError{Err: errors.New("skipped")}}, incr: errors.New("incremental failure"), wantSyncError: 2},
		{name: "incomplete_incremental", full: []error{nil}, incr: &entcollect.IncompleteError{Err: errors.New("skipped")}, wantSyncError: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var calls, incrCalls atomic.Int32
			prov := &fakeProvider{
				fullFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
					time.Sleep(minSyncTime)
					return test.full[calls.Add(1)-1]
				},
				incrFunc: func(ctx context.Context, s entcollect.Store, pub entcollect.Publisher, log *slog.Logger) error {
					time.Sleep(minSyncTime)
					incrCalls.Add(1)
					return test.incr
				},
			}
			mi := newTestMinimalInput(t, prov, time.Hour, 20*time.Millisecond)
			reg := monitoring.NewRegistry()

			// Each sync reports a status after its metrics are updated.
			runWithMetrics(t, mi, reg, func([]statusUpdate) bool {
				return int(calls.Load()) == len(test.full) && incrCalls.Load() > 0
			})

			snap := monitoring.CollectFlatSnapshot(reg, monitoring.Full, false).Ints
			for _, name := range []string{"sync_processing_time", "update_processing_time"} {
				if got := snap[name+".histogram.min"]; got < minSyncTime.Nanoseconds() {
					t.Errorf("%s min = %d; want at least %d, the shortest sync in nanoseconds", name, got, minSyncTime.Nanoseconds())
				}
			}
			wants := map[string]int64{
				"sync_total":                           int64(len(test.full)),
				"sync_error":                           test.wantSyncError,
				"sync_processing_time.histogram.count": int64(len(test.full)),
			}
			for name, want := range wants {
				if got := snap[name]; got != want {
					t.Errorf("%s = %d; want %d", name, got, want)
				}
			}
			// Every incremental sync fails or is incomplete, or every one
			// succeeds.
			updates := snap["update_total"]
			if updates < 1 {
				t.Errorf("update_total = %d; want at least 1", updates)
			}
			wantUpdateErr := int64(0)
			if test.incr != nil {
				wantUpdateErr = updates
			}
			if got := snap["update_error"]; got != wantUpdateErr {
				t.Errorf("update_error = %d; want %d", got, wantUpdateErr)
			}
			if got := snap["update_processing_time.histogram.count"]; got != updates {
				t.Errorf("update_processing_time count = %d; want update_total, %d", got, updates)
			}
		})
	}
}

// TestMinimalInput_Name checks that minimal-state inputs are named as the
// legacy inputs are for the same configuration. Filebeat labels an input's
// metrics with its name, and dashboards select the inputs by that label.
func TestMinimalInput_Name(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		provider string
		cfg      string // The provider's required settings.
	}{
		{provider: "okta", cfg: "okta_domain: example.okta.com\nokta_token: token"},
		{provider: "jamf", cfg: "jamf_tenant: example.jamfcloud.com\njamf_username: user\njamf_password: pass"},
		{provider: "azure-ad", cfg: "tenant_id: tenant\nclient_id: client\nsecret: secret"},
		{provider: "activedirectory", cfg: "ad_url: ldaps://example.com\nad_base_dn: DC=example,DC=com\nad_user: user\nad_password: pass"},
	} {
		t.Run(test.provider, func(t *testing.T) {
			t.Parallel()

			names := make(map[bool]string)
			for _, minimal := range []bool{false, true} {
				yaml := fmt.Sprintf("id: test\nprovider: %s\nuse_minimal_state: %t\n%s", test.provider, minimal, test.cfg)
				c, err := config.NewConfigWithYAML([]byte(yaml), "")
				if err != nil {
					t.Fatalf("making config: %v", err)
				}
				inp, err := Plugin(logptest.NewTestingLogger(t, "test"), nil, paths.New()).Manager.Create(c)
				if err != nil {
					t.Fatalf("Create(use_minimal_state: %t): %v", minimal, err)
				}
				names[minimal] = inp.Name()
			}
			if names[true] != names[false] {
				t.Errorf("minimal-state input name = %q; want %q, the legacy name", names[true], names[false])
			}
		})
	}
}

func TestDegradedMsg(t *testing.T) {
	t.Parallel()

	cause := errors.New("enrichment skipped")
	tests := []struct {
		kind string
		err  error
		want string
	}{
		{kind: "full", err: errors.New("provider failure"), want: "Error running full sync: provider failure"},
		{kind: "full", err: &entcollect.IncompleteError{Err: cause}, want: "Incomplete full sync: enrichment skipped"},
		{kind: "incremental", err: &entcollect.IncompleteError{}, want: "Incomplete incremental sync"},
		{kind: "full", err: fmt.Errorf("wrapped: %w", &entcollect.IncompleteError{Err: cause}), want: "Incomplete full sync: enrichment skipped"},
	}
	for _, test := range tests {
		if got := degradedMsg(test.kind, test.err); got != test.want {
			t.Errorf("degradedMsg(%q, %v) = %q; want %q", test.kind, test.err, got, test.want)
		}
	}
}

// newTestMinimalInput returns a minimal-state input using prov with a
// bbolt store in a temporary directory.
func newTestMinimalInput(t *testing.T, prov entcollect.Provider, full, incr time.Duration) *minimalStateInput {
	return &minimalStateInput{
		provider:         prov,
		providerName:     "testprov",
		fullSyncInterval: full,
		incrSyncInterval: incr,
		logger:           logptest.NewTestingLogger(t, "test"),
		path:             &paths.Path{Data: t.TempDir()},
	}
}

// runUntil runs mi until the status updates it reports satisfy done, then
// stops it and returns the updates.
func runUntil(t *testing.T, mi *minimalStateInput, done func([]statusUpdate) bool) []statusUpdate {
	t.Helper()
	return runWithMetrics(t, mi, monitoring.NewRegistry(), done)
}

// runWithMetrics is runUntil, with reg as the input's metrics registry.
func runWithMetrics(t *testing.T, mi *minimalStateInput, reg *monitoring.Registry, done func([]statusUpdate) bool) []statusUpdate {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reporter := &statusRecorder{done: done, seen: make(chan struct{})}
	runErr := make(chan error, 1)
	go func() {
		runErr <- mi.Run(
			v2.Context{
				Logger: logptest.NewTestingLogger(t, "test"),
				// The ID names the store file, so it can't contain a slash.
				ID:              "test-" + strings.ReplaceAll(t.Name(), "/", "_"),
				Cancelation:     v2.GoContextFromCanceler(ctx),
				MetricsRegistry: reg,
			}.WithStatusReporter(reporter),
			&fakeConnector{client: &ackingClient{inner: &fakeClient{}}},
		)
	}()

	timedOut := false
	select {
	case <-reporter.seen:
	case err := <-runErr:
		t.Fatalf("Run returned %v early; updates: %v", err, reporter.updates())
	case <-time.After(5 * time.Second):
		timedOut = true
	}
	// Stop Run before failing, so it does not log after the test ends.
	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Errorf("Run = %v; want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if timedOut {
		t.Fatalf("timed out waiting for status updates; got %v", reporter.updates())
	}
	return reporter.updates()
}

// statusRecorder records status updates. It closes seen the first time
// the recorded updates satisfy done.
type statusRecorder struct {
	done func([]statusUpdate) bool
	seen chan struct{}

	mu     sync.Mutex
	upds   []statusUpdate
	closed bool
}

type statusUpdate struct {
	status status.Status
	msg    string
}

func (r *statusRecorder) UpdateStatus(s status.Status, msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upds = append(r.upds, statusUpdate{s, msg})
	if !r.closed && r.done(r.upds) {
		close(r.seen)
		r.closed = true
	}
}

func (r *statusRecorder) updates() []statusUpdate {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]statusUpdate(nil), r.upds...)
}

// ackingClient wraps a fakeClient and immediately ACKs each event by
// calling tracker.Ack() after delegating to the inner client.
type ackingClient struct {
	inner *fakeClient
}

func (c *ackingClient) Publish(event beat.Event) {
	c.inner.Publish(event)
	if t, ok := event.Private.(*kvstore.TxTracker); ok {
		t.Ack()
	}
}

func (c *ackingClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}

func (c *ackingClient) Close() error { return nil }

// TestMinimalInput_RequestTracer creates minimal-state inputs from
// configurations like those users and the Fleet integrations send, runs
// each against test TLS servers that need ssl.verification_mode: none,
// and checks that the configured client is used, that requests are
// written to the input's trace file in the logs directory, and that
// credentials are not.
func TestMinimalInput_RequestTracer(t *testing.T) {
	t.Run("jamf", func(t *testing.T) {
		fixture := newAtomicFixture(makeComputersJSON(t,
			testComputer{Name: "laptop", UDID: "TRACE-1", Managed: true},
		))
		srv := startJamfIntegServer(t, fixture)
		cfg := fmt.Sprintf(`
provider: jamf
use_minimal_state: true
jamf_tenant: %s
jamf_username: testuser
jamf_password: testpass
request.ssl.verification_mode: none
tracer.filename: "../../logs/jamf/http-request-trace-*.ndjson"
`, hostFromURL(t, srv.URL))
		// The input may be run again after a restart of its runner;
		// each run must trace each request once.
		trace := runTracedInput(t, cfg, "jamf", "/api/preview/computers", 2)
		// Jamf sends the credentials as HTTP basic auth.
		creds := base64.StdEncoding.EncodeToString([]byte("testuser:testpass"))
		if bytes.Contains(trace, []byte(creds)) {
			t.Errorf("trace records the credentials:\n%s", trace)
		}
	})

	t.Run("azure-ad", func(t *testing.T) {
		login := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ACCESS-TOKEN-VALUE", "token_type": "Bearer", "expires_in": 3600})
		}))
		defer login.Close()
		var graphURL string
		graph := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			resp := map[string]any{"value": []any{}}
			if strings.HasSuffix(r.URL.Path, "/delta") {
				resp["@odata.deltaLink"] = graphURL + r.URL.Path + "?$deltatoken=x"
			}
			_ = json.NewEncoder(w).Encode(resp)
		}))
		defer graph.Close()
		graphURL = graph.URL
		// Rendered from the entityanalytics_entra_id template with
		// minimal state, the request tracer, an ssl block and the
		// direct reports option enabled.
		cfg := fmt.Sprintf(`
provider: azure-ad
use_minimal_state: true
tracer.filename: "../../logs/azure-ad/http-request-trace-*.ndjson"
tracer.maxbackups: 5
tracer.maxsize: 1
client_id: test-client
tenant_id: test-tenant
secret: SUPER-SECRET-VALUE
login_endpoint: %s
api_endpoint: %s/v1.0
dataset: all
login_scopes:
  - https://graph.microsoft.com/.default
expand.users:
  - directReports
ssl:
  verification_mode: none
timeout: 30s
`, login.URL, graph.URL)
		trace := runTracedInput(t, cfg, "azure-ad", "/v1.0/users/delta", 1)
		for _, secret := range []string{"SUPER-SECRET-VALUE", "ACCESS-TOKEN-VALUE"} {
			if bytes.Contains(trace, []byte(secret)) {
				t.Errorf("trace records %s:\n%s", secret, trace)
			}
		}
	})

	t.Run("okta", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("[]"))
		}))
		defer srv.Close()
		// Rendered from the entityanalytics_okta template with minimal
		// state, the request tracer and an ssl block.
		cfg := fmt.Sprintf(`
provider: okta
use_minimal_state: true
tracer.enabled: true
tracer.filename: "../../logs/okta/http-request-trace-*.ndjson"
tracer.maxbackups: 5
okta_domain: %s
okta_token: SUPER-SECRET-TOKEN
dataset: users
enrich_with:
  - groups
request.ssl.verification_mode: none
`, hostFromURL(t, srv.URL))
		trace := runTracedInput(t, cfg, "okta", "/api/v1/users", 1)
		if bytes.Contains(trace, []byte("SUPER-SECRET-TOKEN")) {
			t.Errorf("trace records the API token:\n%s", trace)
		}
	})
}

// runTracedInput creates an input from the YAML configuration cfg and runs
// it n times. Each run waits until the trace file for the named provider
// records one more successful response to a request whose path starts
// with want, and checks that no sync failed. It returns the trace file
// contents.
func runTracedInput(t *testing.T, cfg, name, want string, n int) []byte {
	t.Helper()
	c, err := config.NewConfigWithYAML([]byte(cfg), "test")
	if err != nil {
		t.Fatalf("parsing config: %v", err)
	}
	home := t.TempDir()
	logs := filepath.Join(home, "logs")
	log, obs := logptest.NewTestingLoggerWithObserver(t, "")
	plugin := Plugin(log, nil, &paths.Path{Home: home, Data: filepath.Join(home, "data"), Logs: logs})
	inp, err := plugin.Manager.Create(c)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	const id = "trace-test"
	trace := filepath.Join(logs, name, "http-request-trace-"+id+".ndjson")
	var b []byte
	for run := 1; run <= n; run++ {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- inp.Run(
				v2.Context{
					Logger:        log,
					ID:            id,
					IDWithoutName: id,
					Agent:         beat.Info{Paths: &paths.Path{Logs: logs}},
					Cancelation:   v2.GoContextFromCanceler(ctx),
				},
				&fakeConnector{client: &fakeClient{}},
			)
		}()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			b, _ = os.ReadFile(trace)
			if tracedRequests(b, want) >= run {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run %d: Run = %v; want nil", run, err)
		}
		if errs := obs.FilterMessageSnippet("Error running").All(); len(errs) != 0 {
			t.Fatalf("run %d: sync failed: %v", run, errs)
		}
		if got := tracedRequests(b, want); got != run {
			t.Fatalf("run %d: trace %s records %d requests to %s; want %d\n%s", run, trace, got, want, run, b)
		}
	}
	return b
}

// tracedRequests returns the number of 200 responses in trace to requests
// whose path starts with path. The tracer logs each response after the
// round trip completes, so a request that failed, for example on a TLS
// error, is not counted. Responses are matched to their requests by
// transaction ID.
func tracedRequests(trace []byte, path string) int {
	type entry struct {
		Message string `json:"message"`
		TxID    string `json:"transaction.id"`
		Path    string `json:"url.path"`
		Status  int    `json:"http.response.status_code"`
	}
	wanted := make(map[string]bool)
	var n int
	for line := range bytes.Lines(trace) {
		var e entry
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Message {
		case "HTTP request":
			wanted[e.TxID] = strings.HasPrefix(e.Path, path)
		case "HTTP response":
			if wanted[e.TxID] && e.Status == http.StatusOK {
				n++
			}
		}
	}
	return n
}

// holdingClient holds published events until ackAll is called, as an
// output with events in flight does.
type holdingClient struct {
	mu      sync.Mutex
	pending []beat.Event
}

func (c *holdingClient) Publish(event beat.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = append(c.pending, event)
}

func (c *holdingClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}

func (c *holdingClient) Close() error { return nil }

// ackAll acknowledges every event published since the last call.
func (c *holdingClient) ackAll() {
	c.mu.Lock()
	events := c.pending
	c.pending = nil
	c.mu.Unlock()
	for _, e := range events {
		if t, ok := e.Private.(*kvstore.TxTracker); ok {
			t.Ack()
		}
	}
}
