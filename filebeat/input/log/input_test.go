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

//go:build !integration

package log

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/filebeat/channel"
	"github.com/elastic/beats/v7/filebeat/input"
	"github.com/elastic/beats/v7/filebeat/input/file"
	"github.com/elastic/beats/v7/filebeat/input/inputtest"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/match"
	"github.com/elastic/beats/v7/libbeat/management"
	"github.com/elastic/beats/v7/libbeat/tests/resources"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

func TestDeprecatedUse(t *testing.T) {
	cases := []struct {
		name     string
		yaml     string
		expected bool
	}{
		{
			name: "allow when the input configuration has the flag",
			yaml: `
type: "log"
allow_deprecated_use: true
`,
			expected: true,
		},
		{
			name: "ignore a non-boolean value",
			yaml: `
type: "log"
allow_deprecated_use: "string"
`,
			expected: false,
		},
		{
			name: "allow if the input is created by a module",
			yaml: `
type: "log"
_module_name: "module"
`,
			expected: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := conf.NewConfigFrom(tc.yaml)
			require.NoError(t, err)
			require.Equal(t, AllowDeprecatedUse(cfg), tc.expected)
		})
	}

	t.Run("allowed under the agent", func(t *testing.T) {
		currentMode := management.UnderAgent()
		t.Cleanup(func() {
			management.SetUnderAgent(currentMode)
		})
		yaml := `type: "log"`
		cfg, err := conf.NewConfigFrom(yaml)
		require.NoError(t, err)
		require.False(t, AllowDeprecatedUse(cfg), "Not in Fleet mode")
		management.SetUnderAgent(true)
		require.True(t, AllowDeprecatedUse(cfg), "Should be allowed in Fleet mode")
	})
}

func TestInputFileExclude(t *testing.T) {
	p := Input{
		config: config{
			ExcludeFiles: []match.Matcher{match.MustCompile(`\.gz$`)},
		},
	}

	assert.True(t, p.isFileExcluded("/tmp/log/logw.gz"))
	assert.False(t, p.isFileExcluded("/tmp/log/logw.log"))
}

func TestGetFiles_Symlinks(t *testing.T) {
	logger := logp.NewNopLogger()

	t.Run("directory symlink skipped when symlinks disabled", func(t *testing.T) {
		baseDir := t.TempDir()
		targetDir := t.TempDir()

		regularFile := filepath.Join(baseDir, "regular.log")
		require.NoError(t, os.WriteFile(regularFile, []byte("normal"), 0o600))

		linkedFile := filepath.Join(targetDir, "linked.log")
		require.NoError(t, os.WriteFile(linkedFile, []byte("linked"), 0o600))

		symlinkDir := filepath.Join(baseDir, "symlink")
		require.NoError(t, os.Symlink(targetDir, symlinkDir))

		p := Input{
			logger: logger,
			config: config{
				Paths:         []string{filepath.Join(baseDir, "**", "*.log")},
				RecursiveGlob: true,
				Symlinks:      false,
			},
		}
		require.NoError(t, p.config.resolveRecursiveGlobs(logger))
		require.NoError(t, p.config.normalizeGlobPatterns())

		got := p.getFiles()
		assert.Contains(
			t,
			got,
			regularFile,
			"regular file inside base directory must be returned",
		)
		assert.NotContains(
			t,
			got,
			filepath.Join(symlinkDir, "linked.log"),
			"file under symlinked directory must not be returned when symlinks are disabled",
		)
	})

	t.Run("directory symlink honours exclude_files on target path", func(t *testing.T) {
		baseDir := t.TempDir()
		regularFile := filepath.Join(baseDir, "sub", "app.log")
		require.NoError(t, os.MkdirAll(filepath.Dir(regularFile), 0o700))
		require.NoError(t, os.WriteFile(regularFile, []byte("normal"), 0o600))

		excludedTargetDir := filepath.Join(t.TempDir(), "excluded_logs")
		require.NoError(t, os.MkdirAll(excludedTargetDir, 0o700))
		targetFile := filepath.Join(excludedTargetDir, "app2.log")
		require.NoError(t, os.WriteFile(targetFile, []byte("target"), 0o600))

		symlinkDir := filepath.Join(baseDir, "symlink")
		require.NoError(t, os.Symlink(excludedTargetDir, symlinkDir))

		resolvedTargetDir, err := filepath.EvalSymlinks(excludedTargetDir)
		require.NoError(t, err)
		prefixPattern := "^" + regexp.QuoteMeta(resolvedTargetDir+string(filepath.Separator))

		p := Input{
			logger: logger,
			config: config{
				Paths:         []string{filepath.Join(baseDir, "**", "*.log")},
				RecursiveGlob: true,
				Symlinks:      true,
				ExcludeFiles: []match.Matcher{
					match.MustCompile(prefixPattern),
				},
			},
		}
		require.NoError(t, p.config.resolveRecursiveGlobs(logger))
		require.NoError(t, p.config.normalizeGlobPatterns())

		got := p.getFiles()
		assert.Contains(
			t,
			got,
			regularFile,
			"regular file inside baseDir must be returned",
		)
		assert.NotContains(
			t,
			got,
			filepath.Join(symlinkDir, "app2.log"),
			"regular leaf file under symlinked directory matching excluded target prefix must be filtered out",
		)
	})

	t.Run("symlinked ancestor above baseDir does not block regular files", func(t *testing.T) {
		realBase := t.TempDir()
		symlinkParent := t.TempDir()
		symlinkBase := filepath.Join(symlinkParent, "logs")
		require.NoError(t, os.Symlink(realBase, symlinkBase))

		subFile := filepath.Join(realBase, "sub", "app.log")
		require.NoError(t, os.MkdirAll(filepath.Dir(subFile), 0o700))
		require.NoError(t, os.WriteFile(subFile, []byte("log line"), 0o600))

		p := Input{
			logger: logger,
			config: config{
				Paths:         []string{filepath.Join(symlinkBase, "**", "*.log")},
				RecursiveGlob: true,
				Symlinks:      false,
			},
		}
		require.NoError(t, p.config.resolveRecursiveGlobs(logger))
		require.NoError(t, p.config.normalizeGlobPatterns())

		got := p.getFiles()
		assert.Contains(
			t,
			got,
			filepath.Join(symlinkBase, "sub", "app.log"),
			"regular file under symlinked baseDir ancestor must be returned when symlinks are disabled",
		)
	})
}

var cleanInactiveTests = []struct {
	cleanInactive time.Duration
	fileTime      time.Time
	result        bool
}{
	{
		cleanInactive: 0,
		fileTime:      time.Now(),
		result:        false,
	},
	{
		cleanInactive: 1 * time.Second,
		fileTime:      time.Now().Add(-5 * time.Second),
		result:        true,
	},
	{
		cleanInactive: 10 * time.Second,
		fileTime:      time.Now().Add(-5 * time.Second),
		result:        false,
	},
}

func TestIsCleanInactive(t *testing.T) {
	for _, test := range cleanInactiveTests {

		l := Input{
			config: config{
				CleanInactive: test.cleanInactive,
			},
		}
		state := file.State{
			Fileinfo: TestFileInfo{
				time: test.fileTime,
			},
		}

		assert.Equal(t, test.result, l.isCleanInactive(state))
	}
}

func TestInputLifecycle(t *testing.T) {
	cases := []struct {
		title  string
		closer func(input.Context, *Input)
	}{
		{
			title: "explicitly closed",
			closer: func(_ input.Context, input *Input) {
				input.Wait()
			},
		},
		{
			title: "context done",
			closer: func(ctx input.Context, _ *Input) {
				close(ctx.Done)
			},
		},
		{
			title: "beat context done",
			closer: func(ctx input.Context, _ *Input) {
				close(ctx.Done)
				close(ctx.BeatDone)
			},
		},
	}

	for _, c := range cases {
		t.Run(c.title, func(t *testing.T) {
			context := input.Context{
				Done:     make(chan struct{}),
				BeatDone: make(chan struct{}),
			}
			testInputLifecycle(t, context, c.closer)
		})
	}
}

// TestInputLifecycle performs blackbock testing of the log input
func testInputLifecycle(t *testing.T, context input.Context, closer func(input.Context, *Input)) {
	goroutines := resources.NewGoroutinesChecker()
	defer goroutines.Check(t)

	// Prepare a log file
	tmpdir, err := os.MkdirTemp(os.TempDir(), "input-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpdir)
	logs := []byte("some log line\nother log line\n")
	err = os.WriteFile(path.Join(tmpdir, "some.log"), logs, 0o644)
	assert.NoError(t, err)

	// Setup the input
	config, _ := conf.NewConfigFrom(mapstr.M{
		allowDeprecatedUseField: true,
		"paths":                 path.Join(tmpdir, "*.log"),
		"close_eof":             true,
	})

	events := make(chan beat.Event, 100)
	defer close(events)
	capturer := NewEventCapturer(events)
	defer capturer.Close()
	connector := channel.ConnectorFunc(func(_ *conf.C, _ beat.ClientConfig) (channel.Outleter, error) {
		return channel.SubOutlet(capturer), nil
	})

	logger := logptest.NewTestingLogger(t, "")
	input, err := NewInput(config, connector, context, logger)
	if err != nil {
		t.Error(err)
		return
	}

	// Run the input and wait for finalization
	input.Run()

	timeout := time.After(30 * time.Second)
	done := make(chan struct{})
	for {
		select {
		case event := <-events:
			if state, ok := event.Private.(file.State); ok && state.Finished {
				assert.Equal(t, len(logs), int(state.Offset), "file has not been fully read")
				go func() {
					closer(context, input.(*Input))
					close(done)
				}()
			}
		case <-done:
			return
		case <-timeout:
			t.Fatal("timeout waiting for closed state")
		}
	}
}

func TestNewInputDone(t *testing.T) {
	config := mapstr.M{
		allowDeprecatedUseField: true,
		"paths":                 path.Join(os.TempDir(), "logs", "*.log"),
	}
	inputtest.AssertNotStartedInputCanBeDone(t, NewInput, &config)
}

func TestNewInputError(t *testing.T) {
	goroutines := resources.NewGoroutinesChecker()
	defer goroutines.Check(t)

	config := conf.NewConfig()

	connector := channel.ConnectorFunc(func(_ *conf.C, _ beat.ClientConfig) (channel.Outleter, error) {
		return inputtest.Outlet{}, nil
	})

	context := input.Context{}

	logger := logptest.NewTestingLogger(t, "")
	_, err := NewInput(config, connector, context, logger)
	assert.Error(t, err)
}

func TestMatchesMeta(t *testing.T) {
	tests := []struct {
		Input  *Input
		Meta   map[string]string
		Result bool
	}{
		{
			Input: &Input{
				meta: map[string]string{
					"it": "matches",
				},
			},
			Meta: map[string]string{
				"it": "matches",
			},
			Result: true,
		},
		{
			Input: &Input{
				meta: map[string]string{
					"it":     "doesnt",
					"doesnt": "match",
				},
			},
			Meta: map[string]string{
				"it": "doesnt",
			},
			Result: false,
		},
		{
			Input: &Input{
				meta: map[string]string{
					"it": "doesnt",
				},
			},
			Meta: map[string]string{
				"it":     "doesnt",
				"doesnt": "match",
			},
			Result: false,
		},
		{
			Input: &Input{
				meta: map[string]string{},
			},
			Meta:   map[string]string{},
			Result: true,
		},
	}

	for _, test := range tests {
		assert.Equal(t, test.Result, test.Input.matchesMeta(test.Meta))
	}
}

type TestFileInfo struct {
	time time.Time
}

func (t TestFileInfo) Name() string       { return "" }
func (t TestFileInfo) Size() int64        { return 0 }
func (t TestFileInfo) Mode() os.FileMode  { return 0 }
func (t TestFileInfo) ModTime() time.Time { return t.time }
func (t TestFileInfo) IsDir() bool        { return false }
func (t TestFileInfo) Sys() any           { return nil }

type eventCapturer struct {
	closed    bool
	c         chan struct{}
	closeOnce sync.Once
	events    chan beat.Event
}

func NewEventCapturer(events chan beat.Event) channel.Outleter {
	return &eventCapturer{
		c:      make(chan struct{}),
		events: events,
	}
}

func (o *eventCapturer) OnEvent(event beat.Event) bool {
	o.events <- event
	return true
}

func (o *eventCapturer) Close() error {
	o.closeOnce.Do(func() {
		o.closed = true
		close(o.c)
	})
	return nil
}

func (o *eventCapturer) Done() <-chan struct{} {
	return o.c
}
