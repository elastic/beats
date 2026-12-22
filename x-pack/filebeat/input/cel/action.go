// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package cel

import (
	"bytes"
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
	"text/template"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/management"
	"github.com/elastic/beats/v7/pkg/logp"
)

const (
	actionTimeout          = 30 * time.Second
	maxActionResponseBytes = 256 << 10

	// requestAction is served when action_requests is enabled: the request is
	// sent with the action instead of being declared in the input's config.
	requestAction = "request"
)

// actionConfig declares a request Elastic Agent can ask the input to make on
// demand, using the input's HTTP client, auth and state.
type actionConfig struct {
	Name    string              `config:"name" validate:"required"`
	Request actionRequestConfig `config:"request"`
}

// actionRequestConfig fields are text/templates with [[ ]] delimiters. The
// template data has .url (resource.url), .state (state, with secret_state at
// .state.secret) and .params (the parameters sent with the action).
type actionRequestConfig struct {
	Method  string            `config:"method"`
	URL     string            `config:"url" validate:"required"`
	Headers map[string]string `config:"headers"`
	Body    string            `config:"body"`
}

type actionTemplates struct {
	method  string
	url     *template.Template
	headers map[string]*template.Template
	body    *template.Template
}

var actionFuncs = template.FuncMap{
	"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	},
	"pathEscape":  url.PathEscape,
	"queryEscape": url.QueryEscape,
}

func parseActionTemplate(name, text string) (*template.Template, error) {
	return template.New(name).Delims("[[", "]]").Option("missingkey=error").Funcs(actionFuncs).Parse(text)
}

func compileActions(cfgs []actionConfig, requests bool) (map[string]actionTemplates, error) {
	compiled := make(map[string]actionTemplates, len(cfgs))
	for _, c := range cfgs {
		if _, dup := compiled[c.Name]; dup {
			return nil, fmt.Errorf("duplicate action %q", c.Name)
		}
		if requests && c.Name == requestAction {
			return nil, fmt.Errorf("action %q is reserved when action_requests is enabled", requestAction)
		}
		t := actionTemplates{method: strings.ToUpper(c.Request.Method)}
		if t.method == "" {
			t.method = http.MethodGet
		}
		switch t.method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			return nil, fmt.Errorf("action %q: unsupported method %q", c.Name, c.Request.Method)
		}
		var err error
		if t.url, err = parseActionTemplate("url", c.Request.URL); err != nil {
			return nil, fmt.Errorf("action %q: url: %w", c.Name, err)
		}
		if c.Request.Body != "" {
			if t.body, err = parseActionTemplate("body", c.Request.Body); err != nil {
				return nil, fmt.Errorf("action %q: body: %w", c.Name, err)
			}
		}
		t.headers = make(map[string]*template.Template, len(c.Request.Headers))
		for k, v := range c.Request.Headers {
			if t.headers[k], err = parseActionTemplate(k, v); err != nil {
				return nil, fmt.Errorf("action %q: header %s: %w", c.Name, k, err)
			}
		}
		compiled[c.Name] = t
	}
	return compiled, nil
}

// actionTarget is a running cel input that declares actions.
type actionTarget struct {
	log      *logp.Logger
	client   *http.Client
	base     *url.URL
	state    map[string]any
	headers  http.Header
	auth     authConfig
	actions  map[string]actionTemplates
	requests bool
}

func newActionTarget(cfg config, client *http.Client, log *logp.Logger) (*actionTarget, error) {
	actions, err := compileActions(cfg.Actions, cfg.ActionRequests)
	if err != nil {
		return nil, err
	}
	state := maps.Clone(cfg.State)
	if state == nil {
		state = make(map[string]any)
	}
	if len(cfg.SecretState.m) > 0 {
		state["secret"] = cfg.SecretState.m
	}
	// Redirects are returned to the caller rather than followed, so the caller
	// can apply its own host checks to the next request.
	noRedirects := *client
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &actionTarget{
		log:      log,
		client:   &noRedirects,
		base:     cfg.Resource.URL.URL,
		state:    state,
		headers:  cfg.Resource.Headers,
		auth:     cfg.Auth,
		actions:  actions,
		requests: cfg.ActionRequests,
	}, nil
}

func (t *actionTarget) serves(action string) bool {
	if action == requestAction && t.requests {
		return true
	}
	_, ok := t.actions[action]
	return ok
}

// serve makes the input's declared actions available to Elastic Agent until
// remove is called.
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
	target, err := newActionTarget(cfg, client, log)
	if err != nil {
		otelMetrics.Shutdown(ctx)
		return nil, err
	}
	removeTarget := r.add(env.IDWithoutName, target)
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

// Execute runs a declared action. Errors are reported in the result so that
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
	if data.Action == "" {
		return nil, errors.New("action data has no action name")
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

	target, err := r.find(streamIDs, data.Action)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	return target.run(ctx, data.Action, data.Params)
}

func (r *actionRegistry) inputIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Collect(maps.Keys(r.targets))
}

func (r *actionRegistry) find(streamIDs []string, action string) (*actionTarget, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found *actionTarget
	for _, id := range streamIDs {
		t, ok := r.targets[id]
		if !ok {
			continue
		}
		if !t.serves(action) {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("more than one stream declares action %q", action)
		}
		found = t
	}
	if found == nil {
		return nil, fmt.Errorf("no running stream declares action %q", action)
	}
	return found, nil
}

func (t *actionTarget) run(ctx context.Context, name string, params map[string]any) (map[string]any, error) {
	if params == nil {
		params = make(map[string]any)
	}
	var (
		req *http.Request
		err error
	)
	if name == requestAction && t.requests {
		req, err = t.newRequest(ctx, params)
	} else {
		req, err = t.newTemplateRequest(ctx, t.actions[name], params)
	}
	if err != nil {
		return nil, err
	}
	return t.do(req, name)
}

func (t *actionTarget) newTemplateRequest(ctx context.Context, a actionTemplates, params map[string]any) (*http.Request, error) {
	data := map[string]any{"url": t.base.String(), "state": t.state, "params": params}

	rawURL, err := execActionTemplate(a.url, data)
	if err != nil {
		return nil, fmt.Errorf("rendering url: %w", err)
	}
	target, err := t.checkURL(rawURL)
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if a.body != nil {
		b, err := execActionTemplate(a.body, data)
		if err != nil {
			return nil, fmt.Errorf("rendering body: %w", err)
		}
		body = strings.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, a.method, target.String(), body)
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, t.headers)
	for k, tmpl := range a.headers {
		v, err := execActionTemplate(tmpl, data)
		if err != nil {
			return nil, fmt.Errorf("rendering header %s: %w", k, err)
		}
		req.Header.Set(k, v)
	}
	return req, nil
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

func (t *actionTarget) do(req *http.Request, name string) (map[string]any, error) {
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
	t.log.Debugw("cel action completed", "action", name, "status_code", resp.StatusCode)
	return result, nil
}

func execActionTemplate(t *template.Template, data any) (string, error) {
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}
