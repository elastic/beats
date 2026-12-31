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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func TestCreateProspector(t *testing.T) {
	t.Run("the scanner reuses fingerprints from the input's state table", func(t *testing.T) {
		tbl := newFileStateTable()
		p, err := newProspector(defaultConfig(), logptest.NewTestingLogger(t, ""), mustSourceIdentifier("foo-id"), nil, tbl)
		require.NoError(t, err, "newProspector")

		fp, ok := p.(*fileProspector)
		require.True(t, ok, "the default config must create a *fileProspector")
		assert.Same(t, tbl, fp.harvesterState, "the prospector must update the input's state table")
		w, ok := fp.filewatcher.(*fileWatcher)
		require.True(t, ok, "the prospector must use a *fileWatcher")
		s, ok := w.scanner.(*fileScanner)
		require.True(t, ok, "the watcher must use a *fileScanner")
		assert.Same(t, tbl, s.harvesterState, "the harvesters fill the table the scanner reads")
	})
	t.Run("SetIgnoreInactiveSince", func(t *testing.T) {
		testCases := map[string]struct {
			ignore_inactive_since string
		}{
			"ignore_inactive_since set to since_last_start": {
				ignore_inactive_since: "since_last_start",
			},
			"ignore_inactive_since set to since_first_start": {
				ignore_inactive_since: "since_first_start",
			},
			"ignore_inactive_since not set": {
				ignore_inactive_since: "",
			},
		}
		for name, test := range testCases {
			t.Run(name, func(t *testing.T) {
				c := defaultConfig()
				c.IgnoreInactive = ignoreInactiveSettings[test.ignore_inactive_since]
				p, _, err := newProspector(c, logptest.NewTestingLogger(t, ""), mustSourceIdentifier("foo-id"), nil, nil)
				require.NoError(t, err)
				fileProspector := p.(*fileProspector) //nolint:errcheck // we know the type
				assert.Equal(t, fileProspector.ignoreInactiveSince, ignoreInactiveSettings[test.ignore_inactive_since])
			})
		}
	})
	t.Run("accepts every scanner fingerprint and file identity combination", func(t *testing.T) {
		cases := []struct {
			name   string
			cfgStr string
		}{
			{
				name: "returns no error for a fully default config",
				cfgStr: `
paths: ['some']
`,
			},
			{
				name: "returns no error when fingerprint and identity is configured",
				cfgStr: `
paths: ['some']
file_identity.fingerprint: ~
prospector.scanner.fingerprint.enabled: true
`,
			},
			{
				name: "returns no error when deprecated scanner fingerprint contradicts the identity",
				cfgStr: `
paths: ['some']
file_identity.path: ~
prospector.scanner.fingerprint.enabled: true
`,
			},
			{
				name: "returns no error when the scanner fingerprint is disabled with fingerprint identity",
				cfgStr: `
paths: ['some']
file_identity.fingerprint: ~
prospector.scanner.fingerprint.enabled: false
`,
			},
			{
				name: "returns no error when the scanner fingerprint is disabled with omitted file identity",
				cfgStr: `
paths: ['some']
prospector.scanner.fingerprint.enabled: false
`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logger := logptest.NewTestingLogger(t, "")
				c, err := conf.NewConfigWithYAML([]byte(tc.cfgStr), tc.cfgStr)
				require.NoError(t, err)

				cfg := defaultConfig()
				err = c.Unpack(&cfg)
				require.NoError(t, err)
				require.NoError(t, normalizeConfig(c, &cfg, logger))

				_, _, err = newProspector(cfg, logger, mustSourceIdentifier("foo-id"), nil, nil)
				require.NoError(t, err)
			})
		}
	})

	t.Run("copytruncate rotation and fingerprint file identity", func(t *testing.T) {
		cases := []struct {
			name             string
			fileIdentity     string
			wantCopyTruncate bool
		}{
			{
				name:             "growing fingerprint ignores copytruncate and uses the standard prospector",
				fileIdentity:     "file_identity.fingerprint: ~",
				wantCopyTruncate: false,
			},
			{
				name:             "opting out of growing fingerprint keeps the copytruncate prospector",
				fileIdentity:     "file_identity.fingerprint.growing: false",
				wantCopyTruncate: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logger := logptest.NewTestingLogger(t, "")
				cfgStr := fmt.Sprintf(`
paths: ['some']
%s
rotation.external.strategy.copytruncate:
  suffix_regex: '\.\d$'
`, tc.fileIdentity)

				c, err := conf.NewConfigWithYAML([]byte(cfgStr), cfgStr)
				require.NoError(t, err, "test config must be valid YAML")

				cfg := defaultConfig()
				require.NoError(t, c.Unpack(&cfg), "test config must unpack into filestream config")
				require.NoError(t, normalizeConfig(c, &cfg, logger), "normalizeConfig must succeed")

				p, _, err := newProspector(cfg, logger, mustSourceIdentifier("foo-id"), nil, nil)
				require.NoError(t, err, "creating the prospector must succeed")

				if tc.wantCopyTruncate {
					assert.IsType(t, &copyTruncateFileProspector{}, p)
					return
				}

				fp, ok := p.(*fileProspector)
				require.True(t, ok, "expected the standard file prospector, got %T", p)
				assert.True(t, fp.growingFingerprint,
					"growing fingerprint must stay enabled when copytruncate is ignored")
			})
		}
	})
}
