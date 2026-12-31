// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package httpaction

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

func TestConfig(t *testing.T) {
	const base = "https://jenkins.internal"
	tests := []struct {
		name string
		cfg  map[string]any
		want string
	}{
		{"no auth", map[string]any{"resource.url": base}, ""},
		{"token", map[string]any{"resource.url": base, "auth.token": map[string]any{"type": "Bearer", "value": "v"}}, ""},
		{"basic", map[string]any{"resource.url": base, "auth.basic": map[string]any{"user": "u", "password": "p"}}, ""},
		{"no url", map[string]any{}, "missing required field"},
		{"other scheme", map[string]any{"resource.url": "file:///etc/passwd"}, "unsupported scheme"},
		{"no host", map[string]any{"resource.url": "https:///x"}, "must have a host"},
		{"url with credentials", map[string]any{"resource.url": "https://u@jenkins.internal"}, "must not contain credentials"},
		{"incomplete basic", map[string]any{"resource.url": base, "auth.basic": map[string]any{"user": "u"}}, "both user and password"},
		{"incomplete token", map[string]any{"resource.url": base, "auth.token": map[string]any{"value": "v"}}, "both type and value"},
		{"two kinds of auth", map[string]any{
			"resource.url": base,
			"auth.basic":   map[string]any{"user": "u", "password": "p"},
			"auth.token":   map[string]any{"type": "Bearer", "value": "v"},
		}, "only one kind of auth"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Plugin().Manager.Create(conf.MustNewConfigFrom(tc.cfg))
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestInputServesActionsWhileRunning(t *testing.T) {
	srv, got := newActionServer(t, http.StatusOK, `{}`)
	manager := &inputManager{actions: newActionRegistry()}
	in, err := manager.Create(conf.MustNewConfigFrom(map[string]any{
		"resource.url": srv.URL,
		"auth.basic":   map[string]any{"user": "u", "password": "p"},
	}))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- in.Run(v2.Context{ID: "stream", IDWithoutName: "stream", Cancelation: ctx, Logger: logp.NewNopLogger()}, nil)
	}()
	require.Eventually(t, func() bool { return len(manager.actions.inputIDs()) == 1 }, 10*time.Second, time.Millisecond)

	req := actionRequest(requestAction, map[string]any{"method": "GET", "url": srv.URL + "/x"})
	res, err := manager.actions.Execute(unitContext("stream"), req)
	require.NoError(t, err)
	assert.NotContains(t, res, "error")
	assert.Equal(t, "Basic dTpw", got.auth)

	cancel()
	require.NoError(t, <-done)
	res, err = manager.actions.Execute(unitContext("stream"), req)
	require.NoError(t, err)
	assert.Contains(t, res["error"], "no running http_action stream")
}
