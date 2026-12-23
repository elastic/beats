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
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest/observer"

	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func TestConfigValidate(t *testing.T) {
	t.Run("paths cannot be empty", func(t *testing.T) {
		c := config{Paths: []string{}}
		err := c.Validate()
		assert.Error(t, err)
	})

	t.Run("take_over requires ID", func(t *testing.T) {
		c := config{
			Paths:    []string{"/foo/bar"},
			TakeOver: loginp.TakeOverConfig{Enabled: true},
		}
		err := c.Validate()
		assert.Error(t, err, "take_over.enabled can only be true if ID is set")
	})

	t.Run("take_over works with ID set", func(t *testing.T) {
		c := config{
			Paths:    []string{"/foo/bar"},
			ID:       "some id",
			TakeOver: loginp.TakeOverConfig{Enabled: true},
		}
		err := c.Validate()
		assert.NoError(t, err)
	})

	t.Run("take_over does works with AllowIDDuplication", func(t *testing.T) {
		c := config{
			Paths:              []string{"/foo/bar"},
			ID:                 "some id",
			AllowIDDuplication: true,
			TakeOver:           loginp.TakeOverConfig{Enabled: true},
		}
		err := c.Validate()
		assert.Error(t, err)
	})

	t.Run("compression validation", func(t *testing.T) {
		tcs := []struct {
			name        string
			compression string
			wantErr     string
		}{
			{name: "none is valid", compression: CompressionNone},
			{name: "gzip is valid", compression: CompressionGZIP},
			{name: "auto is valid", compression: CompressionAuto},
			{name: "invalid value returns error", compression: "invalid", wantErr: `invalid compression value "invalid"`},
		}

		for _, tc := range tcs {
			t.Run(tc.name, func(t *testing.T) {
				c := config{
					Paths:       []string{"/foo/bar"},
					Compression: tc.compression,
				}
				err := c.Validate()
				if tc.wantErr == "" {
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, tc.wantErr)
				}
			})
		}
	})

	t.Run("compression requires fingerprint file_identity", func(t *testing.T) {
		makeFileIdentity := func(t *testing.T, name string) *conf.Namespace {
			cfg := conf.MustNewConfigFrom(map[string]any{
				name: nil,
			})
			ns := &conf.Namespace{}
			err := cfg.Unpack(ns)
			require.NoError(t, err, "failed to unpack config into conf.Namespace")
			return ns
		}

		tcs := []struct {
			name         string
			compression  string
			fileIdentity string
			wantErr      string
		}{
			// gzip compression + file_identity combinations
			{
				name:         "gzip with fingerprint is valid",
				compression:  CompressionGZIP,
				fileIdentity: fingerprintName,
			},
			{
				name:         "gzip with native errors",
				compression:  CompressionGZIP,
				fileIdentity: nativeName,
				wantErr:      "compression='gzip' requires 'file_identity' to be 'fingerprint'",
			},
			{
				name:         "gzip with path errors",
				compression:  CompressionGZIP,
				fileIdentity: pathName,
				wantErr:      "compression='gzip' requires 'file_identity' to be 'fingerprint'",
			},
			// auto compression + file_identity combinations
			{
				name:         "auto with fingerprint is valid",
				compression:  CompressionAuto,
				fileIdentity: fingerprintName,
			},
			{
				name:         "auto with native errors",
				compression:  CompressionAuto,
				fileIdentity: nativeName,
				wantErr:      "compression='auto' requires 'file_identity' to be 'fingerprint'",
			},
			{
				name:         "auto with path errors",
				compression:  CompressionAuto,
				fileIdentity: pathName,
				wantErr:      "compression='auto' requires 'file_identity' to be 'fingerprint'",
			},
			// no compression allows any file_identity
			{
				name:         "none with native is valid",
				compression:  CompressionNone,
				fileIdentity: nativeName,
			},
			{
				name:         "none with path is valid",
				compression:  CompressionNone,
				fileIdentity: pathName,
			},
			{
				name:         "none with fingerprint is valid",
				compression:  CompressionNone,
				fileIdentity: fingerprintName,
			},
		}

		for _, tc := range tcs {
			t.Run(tc.name, func(t *testing.T) {
				c := config{
					Paths:        []string{"/foo/bar"},
					Compression:  tc.compression,
					FileIdentity: makeFileIdentity(t, tc.fileIdentity),
				}
				err := c.Validate()
				if tc.wantErr == "" {
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, tc.wantErr)
				}
			})
		}
	})

	t.Run("read_until_eof", func(t *testing.T) {
		t.Run("valid config", func(t *testing.T) {
			c, err := conf.NewConfigFrom(`
id: 'some id'
paths: [/foo/bar*]
read_until_eof.enabled: true
read_until_eof.timeout: 1m
close.reader.on_eof: true
close.on_state_change.removed: false
close.on_state_change.renamed: false
`)
			require.NoError(t, err, "could not create config from string")

			got := defaultConfig()
			err = c.Unpack(&got)
			assert.NoError(t, err)
		})

		t.Run("invalid timeout", func(t *testing.T) {
			tcs := map[string]string{
				"is zero":           `0`,
				"smaller than zero": `-1m`,
			}
			for name, cfg := range tcs {
				t.Run(name, func(t *testing.T) {
					c, err := conf.NewConfigFrom(
						fmt.Sprintf(`
id: 'some id'
paths: [/foo/bar*]
read_until_eof.enabled: true
read_until_eof.timeout: %s
`, cfg))
					require.NoError(t, err, "could not create config from string")

					got := defaultConfig()
					err = c.Unpack(&got)
					assert.ErrorContains(t, err, "requires duration >= 1 accessing 'read_until_eof.timeout'")
				})
			}
		})
		t.Run("is compatible with close settings", func(t *testing.T) {
			tcs := map[string]string{
				"close.reader.after_interval":   `close.reader.after_interval: 1m`,
				"close.on_state_change.removed": `close.on_state_change.removed: true`,
				"close.on_state_change.renamed": `close.on_state_change.renamed: true`,
			}
			for name, cfg := range tcs {
				t.Run(name, func(t *testing.T) {
					c, err := conf.NewConfigFrom(
						fmt.Sprintf(`
id: 'some id'
paths: [/foo/bar*]
read_until_eof.enabled: true
%s
`, cfg))
					require.NoError(t, err, "could not create config from string")

					got := defaultConfig()
					err = c.Unpack(&got)
					assert.NoError(t, err,
						"read_until_eof must be compatible with %s", name)
				})
			}
		})
		t.Run("works without close.reader.on_eof", func(t *testing.T) {
			c, err := conf.NewConfigFrom(`
id: 'some id'
paths: [/foo/bar*]
read_until_eof.enabled: true
`)
			require.NoError(t, err, "could not create config from string")

			got := defaultConfig()
			err = c.Unpack(&got)
			assert.NoError(t, err, "read_until_eof should not require close.reader.on_eof")
		})

		t.Run("default is enabled", func(t *testing.T) {
			c, err := conf.NewConfigFrom(`
id: 'some id'
paths: [/foo/bar*]
`)
			require.NoError(t, err, "could not create config from string")

			got := defaultConfig()
			err = c.Unpack(&got)
			require.NoError(t, err)
			assert.True(t, got.ReadUntilEOF.Enabled,
				"read_until_eof.enabled must default to true")
			assert.Equal(t, time.Minute, got.ReadUntilEOF.Timeout,
				"read_until_eof.timeout must default to 1m")
		})

		t.Run("can be disabled", func(t *testing.T) {
			c, err := conf.NewConfigFrom(`
id: 'some id'
paths: [/foo/bar*]
read_until_eof.enabled: false
`)
			require.NoError(t, err, "could not create config from string")

			got := defaultConfig()
			err = c.Unpack(&got)
			require.NoError(t, err)
			assert.False(t, got.ReadUntilEOF.Enabled,
				"read_until_eof.enabled should be false")
		})
	})
<<<<<<< HEAD
=======

	t.Run("buffer_size must be positive", func(t *testing.T) {
		tcs := map[string]string{
			"zero":     `0`,
			"negative": `-1`,
		}
		for name, size := range tcs {
			t.Run(name, func(t *testing.T) {
				c, err := conf.NewConfigFrom(fmt.Sprintf(`
id: 'some id'
paths: [/foo/bar*]
buffer_size: %s
`, size))
				require.NoError(t, err, "could not create config from string")

				got := defaultConfig()
				err = c.Unpack(&got)
				assert.ErrorContains(t, err, "accessing 'buffer_size'")
			})
		}
	})

	t.Run("close.on_state_change.check_interval must be positive", func(t *testing.T) {
		tcs := map[string]string{
			"zero":     `0`,
			"negative": `-1s`,
		}
		for name, interval := range tcs {
			t.Run(name, func(t *testing.T) {
				c, err := conf.NewConfigFrom(fmt.Sprintf(`
id: 'some id'
paths: [/foo/bar*]
close.on_state_change.check_interval: %s
`, interval))
				require.NoError(t, err, "could not create config from string")

				got := defaultConfig()
				err = c.Unpack(&got)
				assert.ErrorContains(t, err, "accessing 'close.on_state_change.check_interval'")
			})
		}
	})
>>>>>>> 9673e4c (filestream: resume harvesters whose read slice ran out of time (#55332))
}

func TestNormalizeConfig(t *testing.T) {
	tcs := []struct {
		name        string
		cfg         map[string]any
		wantErr     string
		wantEnabled bool
		wantGrowing bool
		wantWarn    bool
	}{
		{
			name: "path identity disables fingerprint",
			cfg: map[string]any{
				"file_identity": map[string]any{"path": nil},
			},
			wantEnabled: false,
		},
		{
			name: "native identity disables fingerprint",
			cfg: map[string]any{
				"file_identity": map[string]any{"native": nil},
			},
			wantEnabled: false,
		},
		{
			name: "explicit scanner enabled=true is ignored for path identity",
			cfg: map[string]any{
				"file_identity": map[string]any{"path": nil},
				"prospector": map[string]any{
					"scanner": map[string]any{
						"fingerprint": map[string]any{"enabled": true},
					},
				},
			},
			wantEnabled: false,
			wantWarn:    true,
		},
		{
			name: "explicit scanner enabled=false is ignored for fingerprint identity",
			cfg: map[string]any{
				"file_identity": map[string]any{"fingerprint": nil},
				"prospector": map[string]any{
					"scanner": map[string]any{
						"fingerprint": map[string]any{"enabled": false},
					},
				},
			},
			wantEnabled: true,
			wantGrowing: true,
			wantWarn:    true,
		},
		{
			name: "explicit scanner enabled=false is ignored for default identity",
			cfg: map[string]any{
				"prospector": map[string]any{
					"scanner": map[string]any{
						"fingerprint": map[string]any{"enabled": false},
					},
				},
			},
			wantEnabled: true,
			wantGrowing: true,
			wantWarn:    true,
		},
		{
			name: "explicit scanner enabled=false matching native identity does not warn",
			cfg: map[string]any{
				"file_identity": map[string]any{"native": nil},
				"prospector": map[string]any{
					"scanner": map[string]any{
						"fingerprint": map[string]any{"enabled": false},
					},
				},
			},
			wantEnabled: false,
		},
		{
			name: "explicit scanner enabled=true matching fingerprint identity does not warn",
			cfg: map[string]any{
				"file_identity": map[string]any{"fingerprint": nil},
				"prospector": map[string]any{
					"scanner": map[string]any{
						"fingerprint": map[string]any{"enabled": true},
					},
				},
			},
			wantEnabled: true,
			wantGrowing: true,
		},
		{
			name: "fingerprint identity enables growing",
			cfg: map[string]any{
				"file_identity": map[string]any{"fingerprint": nil},
			},
			wantEnabled: true,
			wantGrowing: true,
		},
		{
			name: "inode_marker identity disables fingerprint",
			cfg: map[string]any{
				"file_identity": map[string]any{
					"inode_marker": map[string]any{"path": "/logs/.filebeat-marker"},
				},
			},
			wantEnabled: false,
		},
		{
			name:        "default identity enables growing",
			cfg:         map[string]any{},
			wantEnabled: true,
			wantGrowing: true,
		},
		{
			name: "growing=true enables scanner growing",
			cfg: map[string]any{
				"file_identity": map[string]any{
					"fingerprint": map[string]any{"growing": true},
				},
			},
			wantEnabled: true,
			wantGrowing: true,
		},
		{
			name: "growing=false disables scanner growing",
			cfg: map[string]any{
				"file_identity": map[string]any{
					"fingerprint": map[string]any{"growing": false},
				},
			},
			wantEnabled: true,
			wantGrowing: false,
		},
		{
			name: "scanner-level growing is ignored",
			cfg: map[string]any{
				"file_identity": map[string]any{"fingerprint": nil},
				"prospector": map[string]any{
					"scanner": map[string]any{
						"fingerprint": map[string]any{"growing": false},
					},
				},
			},
			wantEnabled: true,
			wantGrowing: true,
		},
		{
			name: "identity growing overrides scanner-level growing",
			cfg: map[string]any{
				"file_identity": map[string]any{
					"fingerprint": map[string]any{"growing": false},
				},
				"prospector": map[string]any{
					"scanner": map[string]any{
						"fingerprint": map[string]any{"growing": true},
					},
				},
			},
			wantEnabled: true,
			wantGrowing: false,
		},
		{
			name: "invalid growing is rejected",
			cfg: map[string]any{
				"file_identity": map[string]any{
					"fingerprint": map[string]any{"growing": "not-a-bool"},
				},
			},
			wantErr: "cannot read 'file_identity.fingerprint' config",
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			c := defaultConfig()
			cfg := map[string]any{
				"paths": []string{"/tmp/logs/*.log"},
			}
			maps.Copy(cfg, tc.cfg)
			raw := conf.MustNewConfigFrom(cfg)
			require.NoError(t, raw.Unpack(&c),
				"unpack should succeed; rejection happens in normalizeConfig")

			logger, obs := logptest.NewTestingLoggerWithObserver(t, "")
			err := normalizeConfig(raw, &c, logger)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			assert.Equal(t,
				tc.wantEnabled, c.FileWatcher.Scanner.Fingerprint.Enabled,
				"FileWatcher.Scanner.Fingerprint.Enabled did not match")
			assert.Equal(t,
				tc.wantGrowing, c.FileWatcher.Scanner.Fingerprint.Growing,
				"FileWatcher.Scanner.Fingerprint.Growing did not match")

			wantWarnings := 0
			if tc.wantWarn {
				wantWarnings = 1
			}
			assert.Len(t, obs.FilterMessageSnippet("'prospector.scanner.fingerprint.enabled' is deprecated").All(), wantWarnings,
				"unexpected number of scanner fingerprint deprecation warnings")
		})
	}
}

func TestValidateInputIDs(t *testing.T) {
	tcs := []struct {
		name       string
		cfg        []string
		assertErr  func(t *testing.T, err error)
		assertLogs func(t *testing.T, buff *observer.ObservedLogs)
	}{
		{
			name: "empty config",
			cfg:  []string{""},
			assertErr: func(t *testing.T, err error) {
				assert.NoError(t, err, "empty config should not return an error")
			},
		},
		{
			name: "one empty ID is allowed",
			cfg: []string{`
type: filestream
`, `
type: filestream
id: some-id-1
`, `
type: filestream
id: some-id-2
`,
			},
			assertErr: func(t *testing.T, err error) {
				assert.NoError(t, err, "one empty id is allowed")
			},
		},
		{
			name: "duplicated empty ID",
			cfg: []string{`
type: filestream
paths:
  - "/tmp/empty-1"
`, `
type: filestream
paths:
  - "/tmp/empty-2"
`, `
type: filestream
id: unique-id-1
`, `
type: filestream
id: unique-id-2
`, `
type: filestream
id: unique-ID
`,
			},
			assertErr: func(t *testing.T, err error) {
				assert.ErrorContains(t, err, `filestream inputs with duplicated IDs: ""`)

			},
			assertLogs: func(t *testing.T, obs *observer.ObservedLogs) {
				want := `[{"paths":["/tmp/empty-1"],"type":"filestream"},{"paths":["/tmp/empty-2"],"type":"filestream"}]`

				logs := obs.TakeAll()
				require.Len(t, logs, 1, "there should be only one log entry")

				got, err := json.Marshal(logs[0].ContextMap()["inputs"])
				require.NoError(t, err, "could not marshal duplicated IDs inputs")
				assert.Equal(t, want, string(got))
			},
		}, {
			name: "duplicated IDs",
			cfg: []string{`
type: filestream
id: duplicated-id-1
`, `
type: filestream
id: duplicated-id-1
`, `
type: filestream
id: duplicated-id-2
`, `
type: filestream
id: duplicated-id-2
`, `
type: filestream
id: duplicated-id-2
`, `
type: filestream
id: unique-ID
`,
			},
			assertErr: func(t *testing.T, err error) {
				assert.ErrorContains(t, err, "filestream inputs with duplicated IDs")
				assert.ErrorContains(t, err, "duplicated-id-1")
				assert.ErrorContains(t, err, "duplicated-id-2")
				assert.Equal(t, 1, strings.Count(err.Error(), "duplicated-id-1"), "each IDs should appear only once")
				assert.Equal(t, 1, strings.Count(err.Error(), "duplicated-id-2"), "each IDs should appear only once")

			},
			assertLogs: func(t *testing.T, obs *observer.ObservedLogs) {
				want := `[{"id":"duplicated-id-1","type":"filestream"},{"id":"duplicated-id-1","type":"filestream"},{"id":"duplicated-id-2","type":"filestream"},{"id":"duplicated-id-2","type":"filestream"},{"id":"duplicated-id-2","type":"filestream"}]`

				logs := obs.TakeAll()
				require.Len(t, logs, 1, "there should be only one log entry")

				got, err := json.Marshal(logs[0].ContextMap()["inputs"])
				require.NoError(t, err, "could not marshal duplicated IDs inputs")
				assert.Equal(t, want, string(got))
			},
		},
		{
			name: "duplicated IDs and empty ID",
			cfg: []string{`
type: filestream
`, `
type: filestream
`, `
type: filestream
id: duplicated-id-1
`, `
type: filestream
id: duplicated-id-1
`, `
type: filestream
id: duplicated-id-2
`, `
type: filestream
id: duplicated-id-2
`, `
type: filestream
id: unique-ID
`,
			},
			assertErr: func(t *testing.T, err error) {
				assert.ErrorContains(t, err, "filestream inputs with duplicated IDs")
			},
			assertLogs: func(t *testing.T, obs *observer.ObservedLogs) {
				want := `[{"type":"filestream"},{"type":"filestream"},{"id":"duplicated-id-1","type":"filestream"},{"id":"duplicated-id-1","type":"filestream"},{"id":"duplicated-id-2","type":"filestream"},{"id":"duplicated-id-2","type":"filestream"}]`

				logs := obs.TakeAll()
				require.Len(t, logs, 1, "there should be only one log entry")

				got, err := json.Marshal(logs[0].ContextMap()["inputs"])
				require.NoError(t, err, "could not marshal duplicated IDs inputs")
				assert.Equal(t, want, string(got))

			},
		},
		{
			name: "only unique IDs",
			cfg: []string{`
type: filestream
id: unique-id-1
`, `
type: filestream
id: unique-id-2
`, `
type: filestream
id: unique-id-3
`,
			},
			assertErr: func(t *testing.T, err error) {
				assert.NoError(t, err, "only unique IDs should not return an error")
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			var inputs []*conf.C
			for _, c := range tc.cfg {
				cfg, err := conf.NewConfigFrom(c)
				require.NoError(t, err, "could not create input configuration")
				inputs = append(inputs, cfg)
			}

			logger, observedLogs := logptest.NewTestingLoggerWithObserver(t, "")
			err := ValidateInputIDs(inputs, logger)
			tc.assertErr(t, err)
			if tc.assertLogs != nil {
				tc.assertLogs(t, observedLogs)
			}
		})
	}
}
