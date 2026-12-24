// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package cel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/management"
	"github.com/elastic/beats/v7/pkg/logp"
)

const (
	actionTimeout          = 30 * time.Second
	maxActionResponseBytes = 256 << 10

	// requestAction is the action served when action_requests is enabled.
	requestAction = "request"
)

// actionTarget is a running cel input with action_requests enabled.
type actionTarget struct {
	log     *logp.Logger
	client  *http.Client
	base    *url.URL
	headers http.Header
	auth    authConfig
}

func newActionTarget(cfg config, client *http.Client, log *logp.Logger) *actionTarget {
	// Redirects are returned to the caller rather than followed, so the caller
	// can apply its own host checks to the next request.
	noRedirects := *client
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &actionTarget{
		log:     log,
		client:  &noRedirects,
		base:    cfg.Resource.URL.URL,
		headers: cfg.Resource.Headers,
		auth:    cfg.Auth,
	}
}

// serve lets Elastic Agent send requests through the input until remove is
// called.
func (r *actionRegistry) serve(ctx context.Context, cfg config, log *logp.Logger, env v2.Context, tp *sdktrace.TracerProvider) (remove func(), err error) {
	// Actions can have side effects, so a failed request is never retried,
	// and request tracing is left to the polling client.
	res := *cfg.Resource
	once := 1
	res.Retry.MaxAttempts = &once
	res.Tracer = nil
	actionCfg := cfg
	actionCfg.Resource = &res
	actionCfg.FailureDump = nil
	client, _, otelMetrics, _, err := newClient(ctx, actionCfg, log, nil, env, tp)
	if err != nil {
		return nil, fmt.Errorf("creating action client: %w", err)
	}
	removeTarget := r.add(env.IDWithoutName, newActionTarget(cfg, client, log))
	return func() {
		removeTarget()
		otelMetrics.Shutdown(ctx)
	}, nil
}

// actionRegistry dispatches the "cel" action of one Filebeat instance to the
// input that serves it. Inputs are keyed by their ID, which under Elastic
// Agent is the ID of the stream they run.
type actionRegistry struct {
	mu      sync.Mutex
	targets map[string]*actionTarget

	// registrarMu is separate from mu, so that registering, which takes the
	// manager's locks, can't block a running action.
	registrarMu sync.Mutex
	registrar   v2.ActionRegistrar
	registered  bool
}

func newActionRegistry() *actionRegistry {
	return &actionRegistry{targets: make(map[string]*actionTarget)}
}

// start sets where the action is registered once an input serves it.
func (r *actionRegistry) start(registrar v2.ActionRegistrar) (stop func()) {
	r.registrarMu.Lock()
	defer r.registrarMu.Unlock()
	r.registrar = registrar
	return func() {
		r.registrarMu.Lock()
		defer r.registrarMu.Unlock()
		if r.registered {
			r.registrar.UnregisterAction(r)
		}
		r.registrar, r.registered = nil, false
	}
}

// register registers the action on first use. Filebeat instances without an
// input that serves actions never register it: under the OTel runtime each
// receiver registers on its own, and a component with several registered
// receivers is reported as ambiguous.
func (r *actionRegistry) register() {
	r.registrarMu.Lock()
	defer r.registrarMu.Unlock()
	if r.registrar != nil && !r.registered {
		r.registrar.RegisterAction(r)
		r.registered = true
	}
}

func (r *actionRegistry) add(id string, t *actionTarget) (remove func()) {
	defer r.register()
	r.mu.Lock()
	r.targets[id] = t
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if r.targets[id] == t {
			delete(r.targets, id)
		}
		r.mu.Unlock()
	}
}

func (*actionRegistry) Name() string { return inputName }

// actionData is the data of a Fleet INPUT_ACTION for the cel input.
type actionData struct {
	InputID string         `json:"input_id"`
	Action  string         `json:"action"`
	Params  map[string]any `json:"params"`
}

// Execute sends the request of an action. Errors are reported in the result so that
// Elastic Agent records them on the action.
func (r *actionRegistry) Execute(ctx context.Context, req map[string]any) (map[string]any, error) {
	start := time.Now().UTC()
	result, err := r.execute(ctx, req)
	res := map[string]any{
		"started_at":   start.Format(time.RFC3339Nano),
		"completed_at": time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err != nil {
		res["error"] = err.Error()
	} else {
		res["result"] = result
	}
	return res, nil
}

func (r *actionRegistry) execute(ctx context.Context, req map[string]any) (map[string]any, error) {
	var data actionData
	raw, err := json.Marshal(req["data"])
	if err != nil {
		return nil, fmt.Errorf("invalid action data: %w", err)
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("invalid action data: %w", err)
	}
	if data.Action != requestAction {
		return nil, fmt.Errorf("unsupported action %q", data.Action)
	}

	// A Filebeat process runs the inputs of many units, and the manager says
	// which of them the action is for. A Filebeat receiver isn't told: Elastic
	// Agent picks the receiver, and only that receiver's inputs are in r.
	var streamIDs []string
	if unit, ok := management.ActionTargetFromContext(ctx); ok {
		if data.InputID != "" && !strings.HasSuffix(unit.UnitID, "-"+data.InputID) {
			return nil, fmt.Errorf("action for input %q was delivered to unit %q", data.InputID, unit.UnitID)
		}
		streamIDs = unit.StreamIDs
	} else {
		streamIDs = r.inputIDs()
	}

	target, err := r.find(streamIDs)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	return target.run(ctx, data.Params)
}

func (r *actionRegistry) inputIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Collect(maps.Keys(r.targets))
}

func (r *actionRegistry) find(streamIDs []string) (*actionTarget, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found *actionTarget
	for _, id := range streamIDs {
		t, ok := r.targets[id]
		if !ok {
			continue
		}
		if found != nil {
			return nil, errors.New("more than one stream has action_requests enabled")
		}
		found = t
	}
	if found == nil {
		return nil, errors.New("no running stream has action_requests enabled")
	}
	return found, nil
}

func (t *actionTarget) run(ctx context.Context, params map[string]any) (map[string]any, error) {
	req, err := t.newRequest(ctx, params)
	if err != nil {
		return nil, err
	}
	return t.do(req)
}

// requestParams is a request sent with the action, already built by the caller
// except for credentials, which come from the input's auth config.
type requestParams struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    *string           `json:"body"`
}

// credentialHeaders are dropped from requests sent with an action: the input's
// auth config is the only source of credentials.
var credentialHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie"}

func (t *actionTarget) newRequest(ctx context.Context, params map[string]any) (*http.Request, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("invalid request: %w", err)
	}
	var p requestParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("invalid request: %w", err)
	}
	method := strings.ToUpper(p.Method)
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return nil, fmt.Errorf("unsupported request method %q", p.Method)
	}
	target, err := t.checkURL(p.URL)
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if p.Body != nil {
		body = strings.NewReader(*p.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, t.headers)
	for k, v := range p.Headers {
		if strings.EqualFold(k, "Host") {
			continue
		}
		req.Header.Set(k, v)
	}
	for _, h := range credentialHeaders {
		req.Header.Del(h)
	}
	return req, nil
}

// checkURL parses rawURL and rejects it unless it is on the configured API:
// credentials in the input's config are only for resource.url.
func (t *actionTarget) checkURL(rawURL string) (*url.URL, error) {
	target, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	if target.Scheme != t.base.Scheme || target.Host != t.base.Host || target.User != nil {
		return nil, errors.New("action url must use the scheme and host of resource.url")
	}
	return target, nil
}

func (t *actionTarget) do(req *http.Request) (map[string]any, error) {
	if t.auth.Basic.isEnabled() {
		req.SetBasicAuth(t.auth.Basic.User, t.auth.Basic.Password)
	}
	if t.auth.Token.isEnabled() {
		req.Header.Set("Authorization", t.auth.Token.Type+" "+t.auth.Token.Value)
	}

	resp, err := t.client.Do(req)
	if err != nil {
		if uerr, ok := errors.AsType[*url.Error](err); ok {
			// The URL can carry credentials or parameters in its query.
			return nil, fmt.Errorf("%s request failed: %w", req.Method, uerr.Err)
		}
		return nil, fmt.Errorf("%s request failed: %w", req.Method, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxActionResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	truncated := len(b) > maxActionResponseBytes
	if truncated {
		b = b[:maxActionResponseBytes]
	}
	headers := make([]map[string]string, 0, len(resp.Header))
	for k, v := range resp.Header {
		if k == "Set-Cookie" {
			continue
		}
		headers = append(headers, map[string]string{"name": strings.ToLower(k), "value": strings.Join(v, ", ")})
	}
	slices.SortFunc(headers, func(a, b map[string]string) int { return strings.Compare(a["name"], b["name"]) })
	// The result is indexed into .fleet-actions-results, where action_response
	// is dynamically mapped, so its shape must not depend on the response:
	// header names and JSON bodies would otherwise become fields, and their
	// mappings would conflict across actions.
	result := map[string]any{"status_code": resp.StatusCode, "headers": headers, "truncated": truncated, "body": string(b)}
	t.log.Debugw("cel action request completed", "method", req.Method, "status_code", resp.StatusCode)
	return result, nil
}
