// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package agentconfig turns Elastic Agent input unit configs into Heartbeat
// monitor configs. It is shared by the Heartbeat process and the Heartbeat
// receiver.
package agentconfig

import (
	"fmt"

	"github.com/elastic/beats/v7/heartbeat/monitors/stdfields"
	"github.com/elastic/beats/v7/libbeat/common/reload"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/libbeat/management"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"
	"github.com/elastic/elastic-agent-client/v7/pkg/proto"
	ucfg "github.com/elastic/go-ucfg"
)

// Transform returns the monitor configs for an Elastic Agent input unit config.
func Transform(rawIn *proto.UnitExpectedConfig, agentInfo *client.AgentInfo) ([]*reload.ConfigWithMeta, error) {
	rawInputs := TransformRawIn(rawIn)

	// Browser "params" keys may contain literal dots (e.g. "subdomain.example.com"),
	// so extract them before the dot-expanding parse and restore them after.
	// See https://github.com/elastic/beats/issues/51685
	browserParams, err := extractBrowserParams(rawInputs)
	if err != nil {
		return nil, err
	}

	configList, err := management.CreateReloadConfigFromInputs(rawInputs)
	if err != nil {
		return nil, fmt.Errorf("error creating reloader config: %w", err)
	}

	if err := restoreBrowserParams(configList, browserParams); err != nil {
		return nil, err
	}

	processors := agentInfoRule(agentInfo)

	unnestedList := []*reload.ConfigWithMeta{}
	for _, cfg := range configList {
		unnested, err := stdfields.UnnestStream(cfg.Config, processors...)
		if err != nil {
			unnestedList = append(unnestedList, cfg)
		} else {
			unnestedList = append(unnestedList, &reload.ConfigWithMeta{Config: unnested})
		}
	}

	return unnestedList, nil
}

// streamRef locates a stream within the raw input list.
type streamRef struct{ input, stream int }

// literalKeyRef locates a map holding user-defined keys that may contain dots.
type literalKeyRef struct {
	stream streamRef
	// parent is the key of the enclosing map ("" for the stream itself).
	parent string
	key    string
}

// literalKeyTarget is a map entry to extract from its holder map.
type literalKeyTarget struct {
	parent string
	holder map[string]any
	key    string
}

// extractBrowserParams removes "params" and "playwright_options.extraHTTPHeaders"
// from every browser or api stream in rawInputs and pre-parses them with
// PathSep("") so dotted keys (param names, header names) are kept literal.
// Note: it mutates rawInputs.
func extractBrowserParams(rawInputs []map[string]any) (map[literalKeyRef]*conf.C, error) {
	extracted := map[literalKeyRef]*conf.C{}
	for i, input := range rawInputs {
		streams, _ := input["streams"].([]any)
		for j, s := range streams {
			// A stream that isn't a map is nil here, and has no type.
			stream, _ := s.(map[string]any)
			if kind, _ := stream["type"].(string); kind != "browser" && kind != "api" {
				continue
			}
			targets := []literalKeyTarget{{"", stream, "params"}}
			if opts, ok := stream["playwright_options"].(map[string]any); ok {
				targets = append(targets, literalKeyTarget{"playwright_options", opts, "extraHTTPHeaders"})
			}
			for _, tgt := range targets {
				m, ok := tgt.holder[tgt.key].(map[string]any)
				if !ok {
					continue
				}
				parsed, err := ucfg.NewFrom(m, ucfg.PathSep(""))
				if err != nil {
					return nil, fmt.Errorf("error parsing browser %s for stream %d: %w", tgt.key, j, err)
				}
				extracted[literalKeyRef{streamRef{i, j}, tgt.parent, tgt.key}] = (*conf.C)(parsed)
				delete(tgt.holder, tgt.key)
			}
		}
	}
	return extracted, nil
}

// restoreBrowserParams puts the extracted literal-key maps back into the parsed
// configs, preserving their dotted keys.
func restoreBrowserParams(configList []*reload.ConfigWithMeta, extracted map[literalKeyRef]*conf.C) error {
	for ref, p := range extracted {
		holder, err := configList[ref.stream.input].Config.Child("streams", ref.stream.stream)
		if err != nil {
			return fmt.Errorf("error restoring browser %s for stream %d: %w", ref.key, ref.stream.stream, err)
		}
		if ref.parent != "" {
			holder, err = holder.Child(ref.parent, -1)
			if err != nil {
				return fmt.Errorf("error restoring browser %s for stream %d: %w", ref.key, ref.stream.stream, err)
			}
		}
		if err := holder.SetChild(ref.key, -1, p); err != nil {
			return fmt.Errorf("error restoring browser %s for stream %d: %w", ref.key, ref.stream.stream, err)
		}
	}
	return nil
}

// TransformRawIn removes unwanted fields to keep consistent hashing on reload()
func TransformRawIn(rawIn *proto.UnitExpectedConfig) []map[string]any {
	rawInput := []map[string]any{rawIn.GetSource().AsMap()}

	for _, p := range rawInput {
		delete(p, "policy")
		// revision gets incremented even if no actual change to the monitor policy
		// happened, changing the config hash. This is particularly impactful if using
		// global parameters
		delete(p, "revision")
	}

	return rawInput
}

func agentInfoRule(agentInfo *client.AgentInfo) []any {
	// upstream API can sometimes return a nil agent info
	if agentInfo == nil {
		return []any{}
	}
	var processors []any

	processors = append(processors, generateAddFieldsProcessor(
		mapstr.M{"id": agentInfo.ID, "snapshot": agentInfo.Snapshot, "version": agentInfo.Version},
		"elastic_agent"))
	processors = append(processors, generateAddFieldsProcessor(
		mapstr.M{"id": agentInfo.ID},
		"agent"))

	return processors
}

func generateAddFieldsProcessor(fields mapstr.M, target string) mapstr.M {
	return mapstr.M{
		"add_fields": mapstr.M{
			"fields": fields,
			"target": target,
		},
	}
}
