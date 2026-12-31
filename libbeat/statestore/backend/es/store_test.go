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

package es

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

func TestStoreWaitReady(t *testing.T) {
	healthy := newHealthyES(t)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)

	tests := []struct {
		name    string
		host    string // The output host to configure, or "" for none.
		close   bool   // Close the store before waiting.
		timeout time.Duration
		wantErr bool
		wantIs  error
	}{
		{name: "ready", host: healthy, timeout: 10 * time.Second},
		{name: "connect_failed", host: failing.URL, timeout: 10 * time.Second, wantErr: true},
		{name: "no_config", timeout: 50 * time.Millisecond, wantErr: true, wantIs: context.DeadlineExceeded},
		{name: "closed", close: true, timeout: 10 * time.Second, wantErr: true, wantIs: context.Canceled},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			notifier := NewNotifier()
			// The store's goroutine can log after the test ends, so it
			// must not log to t.
			s, err := openStore(t.Context(), logp.NewNopLogger(), "test", notifier, beat.Info{})
			require.NoError(t, err, "openStore")
			t.Cleanup(func() { _ = s.Close() })

			if test.host != "" {
				cfg, err := conf.NewConfigFrom(map[string]any{"hosts": []string{test.host}})
				require.NoError(t, err, "making output config")
				notifier.Notify(cfg)
			}
			if test.close {
				require.NoError(t, s.Close(), "closing store")
			}

			ctx, cancel := context.WithTimeout(t.Context(), test.timeout)
			defer cancel()
			err = s.WaitReady(ctx)
			if !test.wantErr {
				assert.NoError(t, err, "WaitReady")
				return
			}
			assert.Error(t, err, "WaitReady")
			if test.wantIs != nil {
				assert.ErrorIs(t, err, test.wantIs, "WaitReady")
			} else {
				assert.NotErrorIs(t, err, context.DeadlineExceeded, "WaitReady should fail with the connection error, not time out")
			}
		})
	}
}

func TestStoreWaitReadyReconfigure(t *testing.T) {
	notifier := NewNotifier()
	// The store's goroutine can log after the test ends, so it must not
	// log to t.
	s, err := openStore(t.Context(), logp.NewNopLogger(), "test", notifier, beat.Info{})
	require.NoError(t, err, "openStore")
	t.Cleanup(func() { _ = s.Close() })

	cfg, err := conf.NewConfigFrom(map[string]any{"hosts": []string{newHealthyES(t)}})
	require.NoError(t, err, "making output config")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Each new output configuration reconfigures the store while
	// WaitReady may be running.
	for range 10 {
		notifier.Notify(cfg)
		assert.NoError(t, s.WaitReady(ctx), "WaitReady")
	}
}

func TestStoreCloseWhileConnecting(t *testing.T) {
	connecting := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(connecting) })
		// Do not answer until the request ends, like an Elasticsearch
		// that is slow to respond.
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	notifier := NewNotifier()
	// The store's goroutine can log after the test ends, so it must not
	// log to t.
	s, err := openStore(t.Context(), logp.NewNopLogger(), "test", notifier, beat.Info{})
	require.NoError(t, err, "openStore")

	// The timeout is well beyond the wait for Close below, so that only
	// cancellation can end the connection attempt.
	cfg, err := conf.NewConfigFrom(map[string]any{"hosts": []string{srv.URL}, "timeout": "1m"})
	require.NoError(t, err, "making output config")
	notifier.Notify(cfg)
	select {
	case <-connecting:
	case <-time.After(10 * time.Second):
		t.Fatal("the store did not try to connect")
	}

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		assert.NoError(t, err, "Close")
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for the connection attempt instead of ending it")
	}
	assert.ErrorIs(t, s.WaitReady(t.Context()), context.Canceled, "WaitReady after Close")
}

// newHealthyES returns the URL of a fake Elasticsearch that the store can
// connect to.
func newHealthyES(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":{"number":"9.0.0","build_flavor":"default"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
