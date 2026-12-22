// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package jobruntime is Filebeat's adapter to the job runtime in
// x-pack/libbeat/jobruntime. It runs a Filebeat v2 input, unchanged, as a
// bounded job: it creates the input from its plugin with the job's scheduler,
// applies the input settings Filebeat applies to every input, and runs it.
package jobruntime

import (
	"context"
	"fmt"
	"sync"

	"github.com/elastic/beats/v7/filebeat/channel"
	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/processors"
	_ "github.com/elastic/beats/v7/libbeat/processors/include" // the processors a Beat offers
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/x-pack/filebeat/processors/aws_vpcflow"
	"github.com/elastic/beats/v7/x-pack/filebeat/processors/decode_cef"
	"github.com/elastic/beats/v7/x-pack/libbeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// registerProcessors registers the processors only Filebeat offers. Like
// Filebeat, which calls them through include.InitializeModule, they register
// when called, not on import. Registering one again is harmless.
var registerProcessors = sync.OnceFunc(func() {
	aws_vpcflow.InitializeModule()
	decode_cef.InitializeModule()
})

// PluginFactory returns the plugin of the input a job runs, with its
// collection cycles run by scheduler, such as awss3.Plugin over the job's
// cursor store. Only inputs that collect through a schedule.Scheduler end on
// their own; any other runs until its job's shutdown timeout cancels it.
type PluginFactory func(log *logp.Logger, scheduler schedule.Scheduler) v2.Plugin

// NewInput returns the jobruntime.Input that runs the Filebeat input
// configured by cfg, created through plugin. info is the Beat the input runs
// as, for its common input settings and v2.Context.Agent.
//
// cfg is the input's configuration as Filebeat reads it, with its
// processors, fields, tags, index, pipeline, keep_null and
// publisher_pipeline.disable_host settings. Its type, if set, must be the
// job's input type. The input is created again for every run.
//
// NewInput creates the input once and builds its processors, and returns
// the error if either fails, so that a host can refuse a configuration that
// could never run rather than fail every run of it. The plugin's
// resources, such as its cursor store, belong to the caller, which must keep
// them open until jobruntime.Run returns: the job's acknowledgements write to
// them.
func NewInput(info beat.Info, plugin PluginFactory, cfg *conf.C) (jobruntime.Input, error) {
	if plugin == nil {
		return nil, fmt.Errorf("a Filebeat job needs an input plugin")
	}
	if cfg == nil {
		return nil, fmt.Errorf("a Filebeat job needs an input configuration")
	}
	registerProcessors()
	if err := check(info, plugin, cfg); err != nil {
		return nil, err
	}
	return func(ctx context.Context, env jobruntime.Env) error {
		cfg, err := withType(cfg, env.InputType)
		if err != nil {
			return err
		}
		p := plugin(env.Logger, env.Scheduler)
		in, err := p.Manager.Create(cfg)
		if err != nil {
			return fmt.Errorf("configure %s input: %w", env.InputType, err)
		}

		info := info
		info.Logger = env.Logger
		pipeline, err := channel.WithCommonInputSettings(info, env.Pipeline, cfg)
		if err != nil {
			return fmt.Errorf("%s input settings: %w", env.InputType, err)
		}

		inputCtx := v2.Context{
			Logger:          env.Logger,
			ID:              env.ID,
			IDWithoutName:   env.ID,
			Name:            in.Name(),
			Agent:           info,
			Cancelation:     ctx,
			MetricsRegistry: monitoring.NewRegistry(),
		}.WithStatusReporter(env.Status)
		return in.Run(inputCtx, pipeline)
	}, nil
}

// withType returns cfg with its type set to inputType, as Filebeat reads an
// input's type from its configuration and sets input.type from it.
// check creates the input configured by cfg and builds its processors,
// then drops both. Creating an input only reads its configuration; it does
// not start the input.
func check(info beat.Info, plugin PluginFactory, cfg *conf.C) error {
	log := info.Logger
	if log == nil {
		log = logp.NewNopLogger()
	}
	if _, err := plugin(log, nil).Manager.Create(cfg); err != nil {
		return fmt.Errorf("configure input: %w", err)
	}
	var settings struct {
		Processors processors.PluginConfig `config:"processors"`
	}
	if err := cfg.Unpack(&settings); err != nil {
		return fmt.Errorf("input processors: %w", err)
	}
	procs, err := processors.New(settings.Processors, log)
	if err != nil {
		return fmt.Errorf("input processors: %w", err)
	}
	_ = processors.Close(procs)
	return nil
}

func withType(cfg *conf.C, inputType string) (*conf.C, error) {
	if cfg.HasField("type") {
		have, err := cfg.String("type", -1)
		if err != nil {
			return nil, fmt.Errorf("input type: %w", err)
		}
		if have != inputType {
			return nil, fmt.Errorf("the input configuration is for type %q, not the job's %q", have, inputType)
		}
		return cfg, nil
	}
	out, err := conf.NewConfigFrom(cfg)
	if err != nil {
		return nil, err
	}
	if err := out.SetString("type", -1, inputType); err != nil {
		return nil, err
	}
	return out, nil
}
