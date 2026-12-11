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

//go:build integration

package filestream

import (
	"context"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/monitoring"
)

// keptOpenWindow is how long a kept-open file is watched for an unexpected
// close: 10 close.on_state_change.check_interval polls of the parked file.
const keptOpenWindow = 500 * time.Millisecond

// highCardinalityInputConfig returns the ID and the config of an input running
// the high_cardinality preset over glob. Scans and state checks run every
// 50ms so a scenario takes a fraction of a second per step. The inactivity
// timeout is long so that only EOF can close a file unless a test lowers it.
func highCardinalityInputConfig(env *inputTestingEnvironment, glob string) (string, map[string]any) {
	id := "high-cardinality-" + uuid.Must(uuid.NewV4()).String()
	return id, map[string]any{
		"id":                                     id,
		"paths":                                  []string{env.abspath(glob)},
		"preset.high_cardinality":                nil,
		"prospector.scanner.check_interval":      "50ms",
		"close.on_state_change.check_interval":   "50ms",
		"close.on_state_change.inactive":         "1h",
		"prospector.scanner.fingerprint.enabled": false,
		"file_identity.native":                   map[string]any{},
	}
}

// autoInputConfig is highCardinalityInputConfig with 'preset.auto' selecting
// high_cardinality from minFiles files.
func autoInputConfig(env *inputTestingEnvironment, glob string, minFiles int) (string, map[string]any) {
	id, cfg := highCardinalityInputConfig(env, glob)
	delete(cfg, "preset.high_cardinality")
	cfg["preset.auto.high_cardinality.min_files"] = minFiles
	return id, cfg
}

// fileCounts are the per-input file counters: opened and closed totals and
// the files open right now.
type fileCounts struct {
	opened, closed, active uint64
}

// readFileCounts returns the file counters of input id, and false while its
// metrics registry does not exist.
func readFileCounts(env *inputTestingEnvironment, id string) (fileCounts, bool) {
	reg, ok := env.monitoring.InputsRegistry().Get(id).(*monitoring.Registry)
	if !ok {
		return fileCounts{}, false
	}
	get := func(name string) uint64 {
		v, _ := reg.Get(name).(*monitoring.Uint)
		if v == nil {
			return 0
		}
		return v.Get()
	}
	return fileCounts{
		opened: get("files_opened_total"),
		closed: get("files_closed_total"),
		active: get("files_active"),
	}, true
}

func waitFileCounts(t *testing.T, env *inputTestingEnvironment, id string, want fileCounts, msg string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		got, ok := readFileCounts(env, id)
		assert.True(c, ok, "the metrics registry of input %q must exist", id)
		assert.Equal(c, want, got, "unexpected file counters")
	}, 10*time.Second, 10*time.Millisecond, msg)
}

// requireStableCounts asserts that the counters of input id stay at want for
// keptOpenWindow, which proves that no file is closed or opened. Call it after
// waiting for want, so the window starts with the counters at their final
// value.
func requireStableCounts(t *testing.T, env *inputTestingEnvironment, id string, want fileCounts) {
	t.Helper()
	require.Never(t, func() bool {
		got, _ := readFileCounts(env, id)
		return got != want
	}, keptOpenWindow, 10*time.Millisecond, "the file counters must not change after the files are read")
}

// TestHighCardinalityAutoSelection uses a threshold of 3 files.
func TestHighCardinalityAutoSelection(t *testing.T) {
	writeFiles := func(env *inputTestingEnvironment, names ...string) {
		for _, name := range names {
			env.mustWriteToFile(name, []byte(name+" line\n"))
		}
	}

	t.Run("below the threshold runs default and is not re-resolved", func(t *testing.T) {
		env := newInputTestingEnvironment(t)
		id, cfg := autoInputConfig(env, "*.log", 3)
		// The preset is resolved when the input is created, so the files
		// must exist by then.
		writeFiles(env, "a.log", "b.log")
		inp := env.mustCreateInput(cfg)
		env.logContains("preset resolved: default; selected by 'preset.auto';")

		ctx, cancel := context.WithCancel(t.Context())
		env.startInput(ctx, id, inp)
		env.waitUntilEventCount(2)
		want := fileCounts{opened: 2, closed: 0, active: 2}
		waitFileCounts(t, env, id, want, "files must stay open after EOF under the default preset")
		requireStableCounts(t, env, id, want)

		// Four files are above the threshold, but the preset is not
		// resolved again.
		writeFiles(env, "c.log", "d.log")
		env.waitUntilEventCount(4)
		want = fileCounts{opened: 4, closed: 0, active: 4}
		waitFileCounts(t, env, id, want, "files found after the input started must stay open after EOF")
		requireStableCounts(t, env, id, want)

		cancel()
		env.waitUntilInputStops()
	})

	t.Run("at the threshold runs high_cardinality", func(t *testing.T) {
		env := newInputTestingEnvironment(t)
		id, cfg := autoInputConfig(env, "*.log", 3)
		writeFiles(env, "a.log", "b.log", "c.log")
		inp := env.mustCreateInput(cfg)
		env.logContains("preset resolved: high_cardinality; selected by 'preset.auto';")

		ctx, cancel := context.WithCancel(t.Context())
		env.startInput(ctx, id, inp)
		env.waitUntilEventCount(3)
		waitFileCounts(t, env, id, fileCounts{opened: 3, closed: 3, active: 0},
			"files must be closed at EOF under the high_cardinality preset")

		cancel()
		env.waitUntilInputStops()
	})
}
