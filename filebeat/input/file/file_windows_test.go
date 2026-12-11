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

//go:build windows

package file

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvalSymlinkAncestorFallback(t *testing.T) {
	base := t.TempDir()
	subDir := filepath.Join(base, "restricted-parent-dir", "child")
	require.NoError(
		t,
		os.MkdirAll(subDir, 0o700),
		"must create nested directory",
	)
	regularFile := filepath.Join(subDir, "app.log")
	require.NoError(
		t,
		os.WriteFile(regularFile, []byte("log"), 0o600),
		"must write regular file",
	)

	t.Run("non-permission error is returned as-is", func(t *testing.T) {
		_, isSymlink, err := evalSymlinkAncestorFallback(regularFile, os.ErrNotExist)
		require.ErrorIs(
			t,
			err,
			os.ErrNotExist,
			"non-permission error must be propagated",
		)
		assert.False(
			t,
			isSymlink,
			"non-permission error must not flag path as symlink",
		)
	})

	t.Run("regular file with simulated ancestor permission error", func(t *testing.T) {
		resolved, isSymlink, err := evalSymlinkAncestorFallback(regularFile, os.ErrPermission)
		require.NoError(
			t,
			err,
			"fallback must succeed when leaf handle can be opened",
		)
		assert.False(
			t,
			isSymlink,
			"regular file must not be flagged as symlink when kernel path matches",
		)
		assert.Equal(
			t,
			regularFile,
			resolved,
			"resolved path must match input path for non-symlink",
		)
	})

	t.Run("case-insensitive drive and component comparison", func(t *testing.T) {
		lowerPath := strings.ToLower(regularFile)
		resolved, isSymlink, err := evalSymlinkAncestorFallback(lowerPath, os.ErrPermission)
		require.NoError(
			t,
			err,
			"fallback must succeed on lowercase path",
		)
		assert.False(
			t,
			isSymlink,
			"case differences must not flag regular file as symlink",
		)
		assert.Equal(
			t,
			lowerPath,
			resolved,
			"resolved path must preserve input path when not a symlink",
		)
	})

	t.Run("file under symlinked ancestor with simulated permission error", func(t *testing.T) {
		linkDir := filepath.Join(base, "link-dir")
		require.NoError(
			t,
			os.Symlink(subDir, linkDir),
			"must create directory symlink",
		)
		viaLink := filepath.Join(linkDir, "app.log")

		resolved, isSymlink, err := evalSymlinkAncestorFallback(viaLink, os.ErrPermission)
		require.NoError(
			t,
			err,
			"fallback must resolve target path via kernel handle",
		)
		assert.True(
			t,
			isSymlink,
			"file under symlinked ancestor must be flagged as symlink",
		)
		expectedResolved, err := filepath.EvalSymlinks(regularFile)
		require.NoError(
			t,
			err,
			"EvalSymlinks must succeed on target file",
		)
		assert.True(
			t,
			strings.EqualFold(expectedResolved, resolved),
			"kernel-resolved path %q must match target %q",
			resolved,
			expectedResolved,
		)
	})
}

func TestStripExtendedPrefix(t *testing.T) {
	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "DOS extended prefix",
			in:   `\\?\C:\Users\vagrant\AppData\Local\Temp\log.log`,
			want: `C:\Users\vagrant\AppData\Local\Temp\log.log`,
		},
		{
			name: "NT global prefix",
			in:   `\??\C:\Users\vagrant\log.log`,
			want: `C:\Users\vagrant\log.log`,
		},
		{
			name: "UNC extended prefix",
			in:   `\\?\UNC\server\share\dir\log.log`,
			want: `\\server\share\dir\log.log`,
		},
		{
			name: "already plain path",
			in:   `C:\Users\vagrant\log.log`,
			want: `C:\Users\vagrant\log.log`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(
				t,
				tc.want,
				stripExtendedPrefix(tc.in),
				"stripExtendedPrefix(%q) must return %q",
				tc.in,
				tc.want,
			)
		})
	}
}
