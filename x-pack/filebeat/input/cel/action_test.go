// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package cel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/management"
	"github.com/elastic/beats/v7/pkg/logp"
)

const (
	testInputID = "cel-github-pp1"
	testUnitID  = "cel-default-" + testInputID
)

type recordedRequest struct {
	method, path, auth, body string
}

func newActionServer(t *testing.T, status int, response string) (*httptest.Server, *recordedRequest) {
	t.Helper()
	got := &recordedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = recordedRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), body: string(b)}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func testActionConfig(t *testing.T, base string, actions ...actionConfig) config {
	t.Helper()
	u, err := url.Parse(base)
	require.NoError(t, err)
	return config{
		Resource:    &ResourceConfig{URL: &urlConfig{URL: u}},
		State:       map[string]any{"owner": "elastic"},
		SecretState: secretState{m: map[string]any{"api_key": "s3cret"}},
		Actions:     actions,
	}
}

var createIssue = actionConfig{
	Name: "create_issue",
	Request: actionRequestConfig{
		Method:  "post",
		URL:     "[[ .url ]]/repos/[[ .state.owner ]]/[[ pathEscape .params.repo ]]/issues",
		Headers: map[string]string{"Authorization": "Bearer [[ .state.secret.api_key ]]"},
		Body:    `{"title": [[ json .params.title ]]}`,
	},
}

func newTestRegistry(t *testing.T, targets map[string]config) *actionRegistry {
	t.Helper()
	r := newActionRegistry()
	for id, cfg := range targets {
		target, err := newActionTarget(cfg, http.DefaultClient, logp.NewNopLogger())
		require.NoError(t, err)
		r.add(id, target)
	}
	return r
}

func actionRequest(action string, params map[string]any) map[string]any {
	return map[string]any{
		"id": "action-1",
		"data": map[string]any{
			"input_id": testInputID,
			"action":   action,
			"params":   params,
		},
	}
}

func unitContext(streamIDs ...string) context.Context {
	return management.WithActionTarget(context.Background(), management.ActionTarget{UnitID: testUnitID, StreamIDs: streamIDs})
}

func TestActionExecute(t *testing.T) {
	srv, got := newActionServer(t, http.StatusCreated, `{"number": 42}`)
	r := newTestRegistry(t, map[string]config{"stream-issues": testActionConfig(t, srv.URL, createIssue)})

	res, err := r.Execute(unitContext("stream-other", "stream-issues"), actionRequest("create_issue", map[string]any{"repo": "beats", "title": `say "hi"`}))
	require.NoError(t, err)

	require.NotContains(t, res, "error")
	result, ok := res["result"].(map[string]any)
	require.True(t, ok, "result missing: %v", res)
	assert.Equal(t, http.StatusCreated, result["status_code"])
	assert.Equal(t, false, result["truncated"])
	assert.Equal(t, `{"number": 42}`, result["body"])
	assert.Equal(t, "14", resultHeader(t, result, "content-length"))
	assert.Contains(t, res, "started_at")
	assert.Contains(t, res, "completed_at")
	assert.Equal(t, recordedRequest{
		method: http.MethodPost,
		path:   "/repos/elastic/beats/issues",
		auth:   "Bearer s3cret",
		body:   `{"title": "say \"hi\""}`,
	}, *got)
}

func TestActionExecuteNonJSONAndTruncatedResponse(t *testing.T) {
	srv, _ := newActionServer(t, http.StatusOK, strings.Repeat("x", maxActionResponseBytes+10))
	get := actionConfig{Name: "get", Request: actionRequestConfig{URL: "[[ .url ]]/x"}}
	r := newTestRegistry(t, map[string]config{"stream": testActionConfig(t, srv.URL, get)})

	res, err := r.Execute(unitContext("stream"), actionRequest("get", nil))
	require.NoError(t, err)
	result, ok := res["result"].(map[string]any)
	require.True(t, ok, "result missing: %v", res)
	assert.Equal(t, true, result["truncated"])
	assert.Len(t, result["body"], maxActionResponseBytes)
}

func TestActionExecuteErrors(t *testing.T) {
	srv, _ := newActionServer(t, http.StatusOK, `{}`)
	otherHost := actionConfig{Name: "leak", Request: actionRequestConfig{URL: "http://example.com/[[ .state.secret.api_key ]]"}}
	missingParam := actionConfig{Name: "missing", Request: actionRequestConfig{URL: "[[ .url ]]/[[ .params.nope ]]"}}
	r := newTestRegistry(t, map[string]config{
		"stream-a": testActionConfig(t, srv.URL, createIssue, otherHost, missingParam),
		"stream-b": testActionConfig(t, srv.URL, createIssue),
	})

	tests := []struct {
		name string
		ctx  context.Context
		req  map[string]any
		want string
	}{
		{"ambiguous without target unit", context.Background(), actionRequest("create_issue", nil), "more than one stream"},
		{"no action name", unitContext("stream-a"), actionRequest("", nil), "no action name"},
		{"input of another unit", unitContext("stream-a"), map[string]any{"data": map[string]any{"input_id": "cel-other", "action": "leak"}}, "was delivered to unit"},
		{"undeclared action", unitContext("stream-a"), actionRequest("unknown", nil), `no running stream declares action "unknown"`},
		{"stream of another unit", unitContext("stream-c"), actionRequest("create_issue", nil), "no running stream declares action"},
		{"ambiguous", unitContext("stream-a", "stream-b"), actionRequest("create_issue", nil), "more than one stream"},
		{"other host", unitContext("stream-a"), actionRequest("leak", nil), "scheme and host of resource.url"},
		{"missing param", unitContext("stream-a"), actionRequest("missing", map[string]any{}), "rendering url"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := r.Execute(tc.ctx, tc.req)
			require.NoError(t, err)
			assert.NotContains(t, res, "result")
			assert.Contains(t, res["error"], tc.want)
			assert.NotContains(t, res["error"], "s3cret")
		})
	}
}

func requestConfig(t *testing.T, base string) config {
	cfg := testActionConfig(t, base)
	cfg.SecretState = secretState{}
	cfg.ActionRequests = true
	cfg.Auth = authConfig{Token: &tokenAuthConfig{Type: "Bearer", Value: "policy-token"}}
	return cfg
}

func TestActionRequest(t *testing.T) {
	srv, got := newActionServer(t, http.StatusOK, `{"items": []}`)
	r := newTestRegistry(t, map[string]config{"stream": requestConfig(t, srv.URL)})

	res, err := r.Execute(unitContext("stream"), actionRequest(requestAction, map[string]any{
		"method":  "post",
		"url":     srv.URL + "/api/v1/applications/demo/sync",
		"headers": map[string]string{"Content-Type": "application/json", "Authorization": "Bearer from-kibana", "Cookie": "a=b"},
		"body":    `{"prune": true}`,
	}))
	require.NoError(t, err)
	require.NotContains(t, res, "error")
	result, ok := res["result"].(map[string]any)
	require.True(t, ok, "result missing: %v", res)
	assert.Equal(t, http.StatusOK, result["status_code"])
	assert.Equal(t, `{"items": []}`, result["body"]) //nolint:testifylint // The body must be passed on byte for byte.
	assert.Equal(t, recordedRequest{
		method: http.MethodPost,
		path:   "/api/v1/applications/demo/sync",
		auth:   "Bearer policy-token",
		body:   `{"prune": true}`,
	}, *got)
}

func TestActionRequestNoRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/elsewhere", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	r := newTestRegistry(t, map[string]config{"stream": requestConfig(t, srv.URL)})

	res, err := r.Execute(unitContext("stream"), actionRequest(requestAction, map[string]any{"method": "GET", "url": srv.URL + "/x"}))
	require.NoError(t, err)
	result, ok := res["result"].(map[string]any)
	require.True(t, ok, "result missing: %v", res)
	assert.Equal(t, http.StatusFound, result["status_code"])
	assert.Equal(t, "http://example.com/elsewhere", resultHeader(t, result, "location"))
}

// The result is dynamically mapped in .fleet-actions-results, so JSON and
// non-JSON responses must produce the same field types.
func TestActionRequestResultShape(t *testing.T) {
	for _, body := range []string{`{"a": {"b": 1}}`, `[1, 2]`, `plain text`, ``} {
		srv, _ := newActionServer(t, http.StatusCreated, body)
		r := newTestRegistry(t, map[string]config{"stream": requestConfig(t, srv.URL)})

		res, err := r.Execute(unitContext("stream"), actionRequest(requestAction, map[string]any{"method": "POST", "url": srv.URL + "/x"}))
		require.NoError(t, err)
		result, ok := res["result"].(map[string]any)
		require.True(t, ok, "result missing: %v", res)
		assert.Equal(t, body, result["body"])
		assert.IsType(t, []map[string]string{}, result["headers"])
	}
}

func resultHeader(t *testing.T, result map[string]any, name string) string {
	t.Helper()
	headers, ok := result["headers"].([]map[string]string)
	require.True(t, ok, "headers have type %T", result["headers"])
	for _, h := range headers {
		if h["name"] == name {
			return h["value"]
		}
	}
	t.Fatalf("header %q not in %v", name, headers)
	return ""
}

func TestActionRequestErrors(t *testing.T) {
	srv, _ := newActionServer(t, http.StatusOK, `{}`)
	r := newTestRegistry(t, map[string]config{
		"requests":  requestConfig(t, srv.URL),
		"templates": testActionConfig(t, srv.URL, createIssue),
	})

	tests := []struct {
		name   string
		stream string
		params map[string]any
		want   string
	}{
		{"not enabled", "templates", map[string]any{"method": "GET", "url": srv.URL}, `no running stream declares action "request"`},
		{"other host", "requests", map[string]any{"method": "GET", "url": "http://example.com/x"}, "scheme and host of resource.url"},
		{"userinfo", "requests", map[string]any{"method": "GET", "url": strings.Replace(srv.URL, "http://", "http://u:p@", 1)}, "scheme and host of resource.url"},
		{"bad method", "requests", map[string]any{"method": "CONNECT", "url": srv.URL}, "unsupported request method"},
		{"bad params", "requests", map[string]any{"method": "GET", "url": srv.URL, "headers": "nope"}, "invalid request"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := r.Execute(unitContext(tc.stream), actionRequest(requestAction, tc.params))
			require.NoError(t, err)
			assert.NotContains(t, res, "result")
			assert.Contains(t, res["error"], tc.want)
		})
	}
}

func TestCompileActionsReservedRequest(t *testing.T) {
	_, err := compileActions([]actionConfig{{Name: requestAction, Request: actionRequestConfig{URL: "[[ .url ]]"}}}, true)
	assert.ErrorContains(t, err, "reserved")
}

func TestActionRequestErrorOmitsURL(t *testing.T) {
	srv, _ := newActionServer(t, http.StatusOK, `{}`)
	base := srv.URL
	srv.Close()
	get := actionConfig{Name: "get", Request: actionRequestConfig{URL: "[[ .url ]]/x?token=[[ .state.secret.api_key ]]"}}
	r := newTestRegistry(t, map[string]config{"stream": testActionConfig(t, base, get)})

	res, err := r.Execute(unitContext("stream"), actionRequest("get", nil))
	require.NoError(t, err)
	assert.Contains(t, res["error"], "GET request failed")
	assert.NotContains(t, res["error"], "s3cret")
}

func TestCompileActionsErrors(t *testing.T) {
	tests := []struct {
		name    string
		actions []actionConfig
		want    string
	}{
		{"duplicate", []actionConfig{{Name: "a", Request: actionRequestConfig{URL: "x"}}, {Name: "a", Request: actionRequestConfig{URL: "y"}}}, "duplicate action"},
		{"method", []actionConfig{{Name: "a", Request: actionRequestConfig{Method: "TRACE", URL: "x"}}}, "unsupported method"},
		{"template", []actionConfig{{Name: "a", Request: actionRequestConfig{URL: "[[ .url "}}}, "url"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compileActions(tc.actions, false)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

// A Filebeat receiver gets no target unit, and serves only its own inputs.
func TestActionExecuteWithoutTargetUnit(t *testing.T) {
	srv, got := newActionServer(t, http.StatusOK, `{}`)
	r := newTestRegistry(t, map[string]config{"stream": requestConfig(t, srv.URL)})

	res, err := r.Execute(context.Background(), actionRequest(requestAction, map[string]any{"method": "GET", "url": srv.URL + "/x"}))
	require.NoError(t, err)
	assert.NotContains(t, res, "error")
	assert.Equal(t, "/x", got.path)
}

type fakeRegistrar struct{ registered, unregistered []string }

func (f *fakeRegistrar) RegisterAction(a management.Action) {
	f.registered = append(f.registered, a.Name())
}

func (f *fakeRegistrar) UnregisterAction(a management.Action) {
	f.unregistered = append(f.unregistered, a.Name())
}

func TestActionRegisteredOnFirstUse(t *testing.T) {
	unused := &fakeRegistrar{}
	newActionRegistry().start(unused)()
	assert.Empty(t, unused.registered)
	assert.Empty(t, unused.unregistered)

	used := &fakeRegistrar{}
	r := newActionRegistry()
	stop := r.start(used)
	assert.Empty(t, used.registered)
	r.add("stream-a", &actionTarget{})
	r.add("stream-b", &actionTarget{})
	assert.Equal(t, []string{"cel"}, used.registered)
	stop()
	assert.Equal(t, []string{"cel"}, used.unregistered)
}

func TestActionRegistryRemove(t *testing.T) {
	r := newActionRegistry()
	first := &actionTarget{}
	removeFirst := r.add("stream", first)
	second := &actionTarget{}
	r.add("stream", second)

	// A restarted input registers before the old one removes itself.
	removeFirst()
	assert.Same(t, second, r.targets["stream"])
}
