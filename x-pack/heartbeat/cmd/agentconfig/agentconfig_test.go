// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package agentconfig

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/elastic/beats/v7/libbeat/common/reload"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"
	"github.com/elastic/elastic-agent-client/v7/pkg/proto"
)

func TestTransform(t *testing.T) {
	matches, err := filepath.Glob("testdata/*.in.json")
	require.NoError(t, err)

	for _, match := range matches {
		dir := filepath.Dir(match)
		key := strings.TrimSuffix(filepath.Base(match), `.in.json`)

		out := filepath.Join(dir, key+".out.json")
		t.Run(key, func(in, out string) func(t *testing.T) {
			return func(t *testing.T) {
				var rawIn proto.UnitExpectedConfig
				err := readRawIn(in, &rawIn)
				require.NoError(t, err)

				want, err := readOut(out)
				require.NoError(t, err)

				cfg, err := Transform(&rawIn, &client.AgentInfo{ID: "abc7d0a8-ce04-4663-95da-ff6d537c268f", Version: "8.13.1"})
				require.NoError(t, err)
				got, err := cfgToArrMap(cfg)
				require.NoError(t, err)

				diff := cmp.Diff(want, got)
				assert.Empty(t, diff)
			}
		}(match, out))
	}
}

func readRawIn(filename string, rawIn *proto.UnitExpectedConfig) error {
	b, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	err = json.Unmarshal(b, rawIn)
	return err
}

func readOut(filename string) (cfg []map[string]any, err error) {
	b, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(b, &cfg)
	if err != nil {
		return nil, err
	}
	return cfg, err
}

// TestTransform_BrowserParamsDottedKeys verifies that dotted keys in browser
// "params" are kept literal, while dotted keys elsewhere in the monitor config
// still expand into nested structure (see https://github.com/elastic/beats/issues/51685).
func TestTransform_BrowserParamsDottedKeys(t *testing.T) {
	tests := []struct {
		name         string
		streamFields map[string]any
		assert       func(t *testing.T, monitor map[string]any)
	}{
		{
			name: "dotted param keys are preserved literally",
			streamFields: map[string]any{
				"params": map[string]any{
					"subdomain":             "value1",
					"subdomain.example.com": "value2",
				},
			},
			assert: func(t *testing.T, monitor map[string]any) {
				params, ok := monitor["params"].(map[string]any)
				require.True(t, ok, "expected browser params map in monitor config")
				assert.Equal(t, "value1", params["subdomain"], "expected non-dotted param key to be preserved")
				assert.Equal(t, "value2", params["subdomain.example.com"], "expected dotted param key to be preserved literally")
			},
		},
		{
			name: "dotted param keys are preserved literally for api monitors",
			streamFields: map[string]any{
				"type":   "api",
				"params": map[string]any{"api.key": "x"},
			},
			assert: func(t *testing.T, monitor map[string]any) {
				params, ok := monitor["params"].(map[string]any)
				require.True(t, ok, "expected api params map in monitor config")
				assert.Equal(t, "x", params["api.key"], "expected dotted param key to be preserved literally")
				assert.NotContains(t, params, "api", "param dotted key must not expand")
			},
		},
		{
			name: "dotted keys outside params still expand",
			streamFields: map[string]any{
				// A dotted key that is NOT a param must still expand to nested structure.
				"a.b.c": "nested",
				"params": map[string]any{
					"subdomain.example.com": "literal",
				},
			},
			assert: func(t *testing.T, monitor map[string]any) {
				// The non-param dotted key expands into nested maps.
				a, ok := monitor["a"].(map[string]any)
				require.True(t, ok, "expected dotted key 'a.b.c' to expand into nested maps")
				b, ok := a["b"].(map[string]any)
				require.True(t, ok, "expected 'a.b' to be a nested map")
				assert.Equal(t, "nested", b["c"], "expected 'a.b.c' to expand")

				// The param dotted key stays literal.
				params, ok := monitor["params"].(map[string]any)
				require.True(t, ok, "expected browser params map in monitor config")
				assert.Equal(t, "literal", params["subdomain.example.com"], "expected param dotted key to stay literal")
				assert.NotContains(t, params, "subdomain", "param dotted key must not expand")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runBrowserCfg(t, tc.streamFields)
			tc.assert(t, got[0])
		})
	}
}

// TestTransform_PlaywrightExtraHTTPHeadersDottedKeys verifies that dotted header
// names in playwright_options.extraHTTPHeaders stay literal
// (see https://github.com/elastic/beats/issues/55418).
func TestTransform_PlaywrightExtraHTTPHeadersDottedKeys(t *testing.T) {
	for _, kind := range []string{"browser", "api"} {
		t.Run(kind, func(t *testing.T) {
			got := runBrowserCfg(t, map[string]any{
				"type": kind,
				"playwright_options": map[string]any{
					"ignoreHTTPSErrors": true,
					"extraHTTPHeaders": map[string]any{
						"X":      "plain",
						"X.Test": "dummy",
					},
				},
			})
			opts, ok := got[0]["playwright_options"].(map[string]any)
			require.True(t, ok, "expected playwright_options map in monitor config")
			assert.Equal(t, true, opts["ignoreHTTPSErrors"], "expected sibling playwright option to be preserved")
			assert.Equal(t, map[string]any{"X": "plain", "X.Test": "dummy"}, opts["extraHTTPHeaders"],
				"expected dotted header names to stay literal")
		})
	}
}

// runBrowserCfg loads the browser test fixture, merges the given fields into its
// first (browser) stream, runs it through Transform, and returns the
// resulting monitor configs as maps.
func runBrowserCfg(t *testing.T, streamFields map[string]any) []map[string]any {
	t.Helper()

	var rawIn proto.UnitExpectedConfig
	err := readRawIn("testdata/simple-browser.in.json", &rawIn)
	require.NoError(t, err, "failed to read browser test fixture")

	sourceMap := rawIn.GetSource().AsMap()
	streams, ok := sourceMap["streams"].([]any)
	require.True(t, ok, "expected streams to be a slice")
	require.NotEmpty(t, streams, "expected at least one stream")

	browserStream, ok := streams[0].(map[string]any)
	require.True(t, ok, "expected browser stream to be an object")
	maps.Copy(browserStream, streamFields)

	rawIn.Source, err = structpb.NewStruct(sourceMap)
	require.NoError(t, err, "failed to rebuild proto source")

	cfg, err := Transform(&rawIn, &client.AgentInfo{ID: "abc7d0a8-ce04-4663-95da-ff6d537c268f", Version: "8.13.1"})
	require.NoError(t, err, "Transform returned an error")

	got, err := cfgToArrMap(cfg)
	require.NoError(t, err, "failed to convert configs to maps")
	require.NotEmpty(t, got, "expected at least one monitor config")

	return got
}

func cfgToArrMap(cfg []*reload.ConfigWithMeta) ([]map[string]any, error) {
	res := make([]map[string]any, 0, len(cfg))
	for _, c := range cfg {
		var m mapstr.M
		err := c.Config.Unpack(&m)
		if err != nil {
			return nil, err
		}
		res = append(res, map[string]any(m))
	}
	return res, nil
}
