// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package cel

import (
	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	inputcursor "github.com/elastic/beats/v7/filebeat/input/v2/input-cursor"
	"github.com/elastic/beats/v7/libbeat/statestore"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

// inputManager wraps one stateless input manager
// and one cursor input manager. It will create one or the other
// based on the config that is passed.
type InputManager struct {
	cursor  *inputcursor.InputManager
	actions *actionRegistry
}

var (
	_ v2.InputManager   = InputManager{}
	_ v2.ActionProvider = InputManager{}
)

func NewInputManager(log *logp.Logger, store statestore.States) InputManager {
	actions := newActionRegistry()
	return InputManager{
		cursor: &inputcursor.InputManager{
			Logger:     log,
			StateStore: store,
			Type:       inputName,
			Configure: func(cfg *conf.C, logger *logp.Logger) ([]inputcursor.Source, inputcursor.Input, error) {
				return cursorConfigure(cfg, logger, actions)
			},
		},
		actions: actions,
	}
}

// ServeActions implements v2.ActionProvider.
func (m InputManager) ServeActions(registrar v2.ActionRegistrar) (stop func()) {
	return m.actions.start(registrar)
}

func cursorConfigure(cfg *conf.C, logger *logp.Logger, actions *actionRegistry) ([]inputcursor.Source, inputcursor.Input, error) {
	src := &source{cfg: defaultConfig()}
	if err := cfg.Unpack(&src.cfg); err != nil {
		return nil, nil, err
	}
	src.cfg.DataStream = dataStreamName(cfg)
	src.cfg.checkUnsupportedParams(logger)
	return []inputcursor.Source{src}, input{actions: actions}, nil
}

// checkUnsupportedParams checks if unsupported/deprecated/discouraged paramaters are set and logs a warning
func (c config) checkUnsupportedParams(logger *logp.Logger) {
	if c.RecordCoverage {
		logger.Named("cel").Warn("execution coverage enabled: " +
			"see documentation for details: https://www.elastic.co/guide/en/beats/filebeat/current/filebeat-input-cel.html#cel-record-coverage")
	}
	if c.Redact == nil {
		if len(c.SecretState.m) > 0 {
			logger.Named("cel").Warn("state.secret is automatically redacted, but 'redact' configuration is recommended if other state fields contain sensitive values: " +
				"see documentation for details: https://www.elastic.co/guide/en/beats/filebeat/current/filebeat-input-cel.html#cel-state-redact")
		} else {
			logger.Named("cel").Warn("missing recommended 'redact' configuration: " +
				"see documentation for details: https://www.elastic.co/guide/en/beats/filebeat/current/filebeat-input-cel.html#cel-state-redact")
		}
	}
}

type source struct{ cfg config }

func (s *source) Name() string { return s.cfg.Resource.URL.String() }

// Create creates a cursor input manager.
func (m InputManager) Create(cfg *conf.C) (v2.Input, error) {
	config := defaultConfig()
	if err := cfg.Unpack(&config); err != nil {
		return nil, err
	}
	config.DataStream = dataStreamName(cfg)
	return m.cursor.Create(cfg)
}

// Close releases resources held by the underlying cursor input manager.
func (m InputManager) Close() { m.cursor.Close() }

func dataStreamName(cfg *conf.C) string {
	var probe struct {
		DataStream struct {
			Dataset string `config:"dataset"`
		} `config:"data_stream"`
	}
	err := cfg.Unpack(&probe)
	if err != nil {
		return ""
	}
	return probe.DataStream.Dataset
}
