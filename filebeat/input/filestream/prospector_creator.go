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

package filestream

import (
	"fmt"
	"regexp"
	"sync"

	"github.com/elastic/beats/v7/filebeat/input/file"
	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	"github.com/elastic/beats/v7/libbeat/common/cfgwarn"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

const (
	externalMode = "external"
	internalMode = "internal"

	copytruncateStrategy = "copytruncate"
)

var experimentalWarning sync.Once

// getNamespaces returns a slice containing a conf.Namespace for each key
func getNamespaces(logger *logp.Logger, keys []string) []*conf.Namespace {
	ret := make([]*conf.Namespace, 0, len(keys))
	for _, fi := range keys {
		ns := &conf.Namespace{}

		// Create a yaml like:
		// fingerprint: ~
		// It will always succeed as everything is hard coded.
		cfg := conf.MustNewConfigFrom(fi + ": ~")
		if err := ns.Unpack(cfg); err != nil {
			logger.Errorf("cannot create config.Namespace for '%s': %s, skipping it", fi, err)
			continue
		}

		ret = append(ret, ns)
	}

	return ret
}

func filestreamFileIdentifiers(logger *logp.Logger, stream string) map[string]fileIdentifier {
	m := map[string]fileIdentifier{}
	for _, ns := range getNamespaces(logger, []string{"path", "native", "fingerprint"}) {
		identifier, err := newFileIdentifier(ns, stream, logger)
		if err != nil {
			logger.Errorf("cannot create %s file identifier: '%s', skipping it", ns.Name(), err)
			continue
		}

		m[ns.Name()] = identifier
	}

	return m
}

func logFileIdentifiers(logger *logp.Logger) map[string]file.StateIdentifier {
	m := map[string]file.StateIdentifier{}
	for _, ns := range getNamespaces(logger, []string{"path", "native"}) {
		identifier, err := file.NewStateIdentifier(ns, logger)
		if err != nil {
			logger.Errorf("cannot create %s file identifier: '%s', skipping it", ns.Name(), err)
			continue
		}

		m[ns.Name()] = identifier
	}

	return m
}

// newProspector creates the prospector of an input. It also returns the
// preset the prospector resolves in Init, so the input's harvester can
// share it.
func newProspector(
	config config,
	log *logp.Logger,
	srci *loginp.SourceIdentifier,
	dc *dirCache,
	harvesterState *fileStateTable) (loginp.Prospector, *resolvedPreset, error) {

	logger := log.Named("filestream").With("id", config.ID)

	identifier, err := newFileIdentifier(
		config.FileIdentity,
		config.Reader.Parsers.Suffix,
		logger)
	if err != nil {
		return nil, nil, fmt.Errorf("error while creating file identifier: %w", err)
	}
	logger.Debugf("file identity is set to %s", identifier.Name())

	filewatcher, err := newFileWatcherWithDirReader(
		logger,
		config.Paths,
		config.FileWatcher,
		config.Compression,
		config.Delete.Enabled,
		identifier,
		srci,
		dc,
		min(config.FileWatcher.Interval, maxDirCacheAge),
		harvesterState,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("error while creating filewatcher %w", err)
	}

	sel, err := config.presetSelection()
	if err != nil {
		return nil, nil, fmt.Errorf("invalid preset: %w", err)
	}
	preset := &resolvedPreset{}

	fileprospector := fileProspector{
		filewatcher:           filewatcher,
		identifier:            identifier,
		ignoreOlder:           config.IgnoreOlder,
		ignoreInactiveSince:   config.IgnoreInactive,
		cleanRemoved:          config.CleanRemoved,
		stateChangeCloser:     config.Close.OnStateChange,
		logger:                logger.Named("prospector"),
		takeOver:              config.TakeOver,
		filestreamIdentifiers: filestreamFileIdentifiers(logger, config.Reader.Parsers.Suffix),
		logIdentifiers:        logFileIdentifiers(logger),
		growingFingerprint:    config.FileWatcher.Scanner.Fingerprint.Growing,
		harvesterState:        harvesterState,
		presetInputs: presetInputs{
			selection:        sel,
			harvesterLimit:   uint64(config.HarvesterLimit),
			checkInterval:    config.FileWatcher.Interval,
			checkIntervalSet: config.checkIntervalSet,
			closeOnEOF:       config.Close.Reader.OnEOF,
		},
		preset: preset,
	}
	if config.Rotation == nil {
		return &fileprospector, preset, nil
	}

	rotationMethod := config.Rotation.Name()
	switch rotationMethod {
	case "":
		return &fileprospector, preset, nil

	case internalMode:
		return nil, nil, fmt.Errorf("not implemented: internal log rotation")

	case externalMode:
		externalConfig := config.Rotation.Config()
		cfg := rotationConfig{}
		err := externalConfig.Unpack(&cfg)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to unpack configuration of external rotation: %w", err)
		}
		strategy := cfg.Strategy.Name()
		switch strategy {
		case copytruncateStrategy:
			// The fingerprint identity already handles copytruncate rotation.
			// copyTruncateFileProspector does not support growing fingerprint, so use the regular
			// prospector.
			if config.FileWatcher.Scanner.Fingerprint.Growing {
				logger.Warn("the fingerprint file identity handles 'copytruncate' rotation automatically; " +
					"the experimental 'rotation.external.strategy.copytruncate' setting is unnecessary and is ignored for this input")
				return &fileprospector, preset, nil
			}

			if sel.explicit && sel.name != presetDefault {
				return nil, nil, fmt.Errorf(
					"'rotation.external.strategy.copytruncate' cannot be used together with 'preset.%s', "+
						"use 'preset.default' instead", sel.name)
			}

			experimentalWarning.Do(func() {
				log.Warn(cfgwarn.Experimental("rotation.external.copytruncate is used."))
			})

			cpCfg := &copyTruncateConfig{}
			err = cfg.Strategy.Config().Unpack(&cpCfg)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to unpack configuration of external copytruncate rotation: %w", err)
			}
			suffix, err := regexp.Compile(cpCfg.SuffixRegex)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid suffix regex for copytruncate rotation")
			}
			fileprospector.stateChangeCloser.Renamed = false
			// The copytruncate prospector always runs the default preset.
			fileprospector.presetInputs.forceDefault = true
			return &copyTruncateFileProspector{
				fileprospector,
				suffix,
				newRotatedFilestreams(cpCfg),
			}, preset, nil
		default:
		}
		return nil, nil, fmt.Errorf("no such external rotation strategy: %s", strategy)

	default:
	}
	return nil, nil, fmt.Errorf("no such rotation method: %s", rotationMethod)
}
