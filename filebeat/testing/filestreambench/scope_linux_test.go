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

//go:build linux

package filestreambench

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOOMKilled(t *testing.T) {
	tests := []struct {
		events string
		want   oomKind
	}{
		{"low 0\nhigh 0\nmax 3\noom 0\noom_kill 0\n", oomNone},
		{"low 0\nhigh 0\nmax 9\noom 1\noom_kill 1\n", oomAtCap},
		{"low 0\nhigh 0\nmax 0\noom 0\noom_kill 1\n", oomHost},
	}
	for _, tc := range tests {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.events"), []byte(tc.events), 0o600), "write memory.events")
		got, err := (&cgroupProc{dir: dir}).oomKilled()
		require.NoError(t, err, "oomKilled")
		assert.Equal(t, tc.want, got, "memory.events:\n%s", tc.events)
	}
}
