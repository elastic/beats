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

package file

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createDirectoryLink creates a directory symlink or falls back on Windows to
// an NTFS directory junction ("mklink /J") when the test runs under a
// non-elevated account that lacks SeCreateSymbolicLinkPrivilege.
func createDirectoryLink(t *testing.T, targetDir, linkDir string) {
	t.Helper()

	err := os.Symlink(targetDir, linkDir)
	if err == nil {
		return
	}
	if runtime.GOOS == "windows" {
		t.Log("Fallback to mklink")
		out, juncErr := exec.CommandContext(
			t.Context(),
			"cmd",
			"/c",
			"mklink",
			"/J",
			linkDir,
			targetDir,
		).CombinedOutput()
		require.NoError(
			t,
			juncErr,
			"must create directory junction %s -> %s: %s",
			linkDir,
			targetDir,
			string(out),
		)
		return
	}
	require.NoError(t, err, "must create directory symlink %s -> %s", linkDir, targetDir)
}

func TestEvalSymlinkPath(t *testing.T) {
	base := t.TempDir()
	regularFile := filepath.Join(base, "sub", "app.log")
	require.NoError(
		t,
		os.MkdirAll(filepath.Dir(regularFile), 0o700),
		"must create parent directory",
	)
	require.NoError(
		t,
		os.WriteFile(regularFile, []byte("log"), 0o600),
		"must write regular file",
	)

	resolved, isSymlink, err := EvalSymlinkPath(regularFile)
	require.NoError(t, err, "EvalSymlinkPath must succeed on regular file")
	assert.False(
		t,
		isSymlink,
		"regular file under t.TempDir must not be flagged as symlink",
	)
	assert.Equal(
		t,
		regularFile,
		resolved,
		"non-symlink path must be returned unchanged",
	)

	symlinkDir := filepath.Join(base, "link")
	createDirectoryLink(t, filepath.Dir(regularFile), symlinkDir)
	viaSymlinkDir := filepath.Join(symlinkDir, "app.log")
	resolved, isSymlink, err = EvalSymlinkPath(viaSymlinkDir)
	require.NoError(
		t,
		err,
		"EvalSymlinkPath must succeed on file inside symlinked directory",
	)
	assert.True(
		t,
		isSymlink,
		"file under symlinked directory must be flagged as symlink",
	)
	expectedResolved, err := filepath.EvalSymlinks(regularFile)
	require.NoError(t, err, "EvalSymlinks must succeed on regular file")
	assert.Equal(
		t,
		expectedResolved,
		resolved,
		"resolved path must match symlink target",
	)

	root := filepath.VolumeName(base) + string(filepath.Separator)
	resolved, isSymlink, err = EvalSymlinkPath(root)
	require.NoError(t, err, "EvalSymlinkPath must succeed on filesystem root")
	assert.False(t, isSymlink, "filesystem root must not be flagged as symlink")
	assert.Equal(t, root, resolved, "filesystem root must be returned unchanged")

	missing := filepath.Join(base, "does-not-exist.log")
	_, isSymlink, err = EvalSymlinkPath(missing)
	require.ErrorIs(t, err, os.ErrNotExist, "missing path must return ErrNotExist")
	assert.False(t, isSymlink, "missing path must not be flagged as symlink")
}

func TestIsExemptSystemSymlink(t *testing.T) {
	isDarwin := runtime.GOOS == "darwin"

	testCases := []struct {
		name string
		path string
		want bool
	}{
		{name: "/var", path: "/var", want: isDarwin},
		{name: "/tmp", path: "/tmp", want: isDarwin},
		{name: "/etc", path: "/etc", want: isDarwin},
		{name: "/var with trailing slash", path: "/var/", want: isDarwin},
		{name: "child under /var", path: "/var/log", want: false},
		{name: "/private/var", path: "/private/var", want: false},
		{name: "/usr", path: "/usr", want: false},
		{name: "root", path: "/", want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(
				t,
				tc.want,
				IsExemptSystemSymlink(tc.path),
				"IsExemptSystemSymlink(%q) must return %t on %s",
				tc.path,
				tc.want,
				runtime.GOOS,
			)
		})
	}
}
