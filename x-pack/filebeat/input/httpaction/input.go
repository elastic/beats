// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package httpaction provides an input that collects no data. It sends HTTP
// requests on demand, when Elastic Agent receives a Fleet action for it, and
// adds the credentials from its own config to them.
package httpaction

import (
	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/feature"
	"github.com/elastic/beats/v7/libbeat/management/status"
	conf "github.com/elastic/beats/v7/pkg/config"
)

const inputName = "http_action"

// Plugin returns the http_action input plugin.
func Plugin() v2.Plugin {
	return v2.Plugin{
		Name:       inputName,
		Stability:  feature.Experimental,
		Deprecated: false,
		Info:       "Sends HTTP requests on demand for Elastic Agent",
		Manager:    &inputManager{actions: newActionRegistry()},
	}
}

type inputManager struct {
	actions *actionRegistry
}

var (
	_ v2.InputManager   = (*inputManager)(nil)
	_ v2.ActionProvider = (*inputManager)(nil)
)

func (m *inputManager) Create(cfg *conf.C) (v2.Input, error) {
	c := defaultConfig()
	if err := cfg.Unpack(&c); err != nil {
		return nil, err
	}
	return &input{cfg: c, actions: m.actions}, nil
}

// Close is a no-op: the action is unregistered by the function that
// ServeActions returns.
func (m *inputManager) Close() {}

// ServeActions implements v2.ActionProvider.
func (m *inputManager) ServeActions(registrar v2.ActionRegistrar) (stop func()) {
	return m.actions.start(registrar)
}

type input struct {
	cfg     config
	actions *actionRegistry
}

func (*input) Name() string { return inputName }

// Test does nothing: the API may only be reachable or accept requests when an
// action needs it, and any request could have side effects.
func (*input) Test(v2.TestContext) error { return nil }

// Run serves actions until the input is stopped. It publishes no events.
func (i *input) Run(ctx v2.Context, _ beat.PipelineConnector) error {
	ctx.UpdateStatus(status.Starting, "")
	target, err := newActionTarget(i.cfg, ctx.Agent.UserAgent, ctx.Logger)
	if err != nil {
		return err
	}
	defer i.actions.add(ctx.IDWithoutName, target)()
	ctx.UpdateStatus(status.Running, "")
	<-ctx.Cancelation.Done()
	return nil
}
