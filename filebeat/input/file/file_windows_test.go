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
	"golang.org/x/sys/windows"

	"github.com/elastic/beats/v7/filebeat/input/internal/winacltest"
)

func TestEvalSymlinkPathWithRestrictedAncestorDACL(t *testing.T) {
	// Directory structure created under base:
	//   <base>/
	//   ├── restricted-ancestor/             (DACL denies FILE_READ_ATTRIBUTES)
	//   │   └── child/
	//   │       └── app.log                  (regularFile)
	//   ├── parent-dir/
	//   │   └── link-dir -> <base>/target-dir
	//   │       └── restricted-subdir/       (DACL denies FILE_READ_ATTRIBUTES)
	//   │           └── nested-dir/
	//   │               └── other.log        (fileViaLink)
	//   └── target-dir/
	//       └── restricted-subdir/           (DACL denies FILE_READ_ATTRIBUTES)
	//           └── nested-dir/
	//               └── other.log            (targetFile)
	base := t.TempDir()
	restrictedAncestor := filepath.Join(base, "restricted-ancestor")
	childDir := filepath.Join(restrictedAncestor, "child")
	require.NoError(
		t,
		os.MkdirAll(childDir, 0o700),
		"must create nested directory",
	)
	regularFile := filepath.Join(childDir, "app.log")
	require.NoError(
		t,
		os.WriteFile(regularFile, []byte("log"), 0o600),
		"must write regular file",
	)
	expectedRegularResolved, err := filepath.EvalSymlinks(regularFile)
	require.NoError(
		t,
		err,
		"EvalSymlinks must succeed on regular file before restricting DACL",
	)

	targetDir := filepath.Join(base, "target-dir")
	restrictedSubdir := filepath.Join(targetDir, "restricted-subdir")
	nestedDir := filepath.Join(restrictedSubdir, "nested-dir")
	require.NoError(
		t,
		os.MkdirAll(nestedDir, 0o700),
		"must create symlink target nested directory",
	)
	targetFile := filepath.Join(nestedDir, "other.log")
	require.NoError(
		t,
		os.WriteFile(targetFile, []byte("other"), 0o600),
		"must write target file",
	)
	expectedTargetResolved, err := filepath.EvalSymlinks(targetFile)
	require.NoError(
		t,
		err,
		"EvalSymlinks must succeed on target file before restricting DACL",
	)

	parentDir := filepath.Join(base, "parent-dir")
	require.NoError(
		t,
		os.MkdirAll(parentDir, 0o700),
		"must create parent directory for symlink",
	)
	linkDir := filepath.Join(parentDir, "link-dir")
	createDirectoryLink(t, targetDir, linkDir)
	fileViaLink := filepath.Join(
		linkDir,
		"restricted-subdir",
		"nested-dir",
		"other.log",
	)

	// Capture 8.3 short paths before restricting DACLs, since GetShortPathNameW
	// requires listing parent directories.
	shortComp := filepath.Base(shortPathName(t, restrictedAncestor))
	shortSubComp := filepath.Base(shortPathName(t, restrictedSubdir))
	shortNamesDisabled := strings.EqualFold(shortComp, filepath.Base(restrictedAncestor)) ||
		strings.EqualFold(shortSubComp, filepath.Base(restrictedSubdir))
	shortRegularFile := filepath.Join(
		filepath.Dir(restrictedAncestor),
		shortComp,
		"child",
		"app.log",
	)
	fileViaLinkShort := filepath.Join(
		linkDir,
		shortSubComp,
		"nested-dir",
		"other.log",
	)

	substDrive := mapSubstDrive(t, base)
	substRegular := filepath.Join(substDrive+`\`, "restricted-ancestor", "child", "app.log")
	substViaLink := filepath.Join(
		substDrive+`\`,
		"parent-dir",
		"link-dir",
		"restricted-subdir",
		"nested-dir",
		"other.log",
	)

	winacltest.DenyReadAttributes(t, restrictedAncestor)
	winacltest.DenyReadAttributes(t, restrictedSubdir)
	winacltest.DisableBackupPrivilege(t)

	_, lstatErr := os.Lstat(restrictedAncestor)
	require.ErrorIs(
		t,
		lstatErr,
		os.ErrPermission,
		"os.Lstat on restricted ancestor must fail with ErrPermission",
	)
	_, subLstatErr := os.Lstat(filepath.Dir(filepath.Dir(fileViaLink)))
	require.ErrorIs(
		t,
		subLstatErr,
		os.ErrPermission,
		"os.Lstat on restricted subdirectory must fail with ErrPermission",
	)

	shortSkip := ""
	if shortNamesDisabled {
		shortSkip = "8.3 short names are disabled on this volume"
	}
	substSkip := ""
	if substDrive == "" {
		substSkip = "no free drive letter available for subst test"
	}

	evalPathCases := []struct {
		name         string
		input        string
		wantSymlink  bool
		wantResolved string
		skipReason   string
	}{
		{
			name:         "regular file under unreadable ancestor",
			input:        regularFile,
			wantSymlink:  false,
			wantResolved: regularFile,
		},
		{
			name:         "symlink above restricted subdirectory",
			input:        fileViaLink,
			wantSymlink:  true,
			wantResolved: expectedTargetResolved,
		},
		{
			name:         "8.3 short-name regular path",
			input:        shortRegularFile,
			wantSymlink:  false,
			wantResolved: shortRegularFile,
			skipReason:   shortSkip,
		},
		{
			name:         "8.3 short-name symlink path",
			input:        fileViaLinkShort,
			wantSymlink:  true,
			wantResolved: expectedTargetResolved,
			skipReason:   shortSkip,
		},
		{
			name:         "extended-length regular path",
			input:        `\\?\` + regularFile,
			wantSymlink:  false,
			wantResolved: `\\?\` + regularFile,
		},
		{
			name:         "extended-length symlink path",
			input:        `\\?\` + fileViaLink,
			wantSymlink:  true,
			wantResolved: expectedTargetResolved,
		},
		{
			name:         "subst drive regular path",
			input:        substRegular,
			wantSymlink:  false,
			wantResolved: substRegular,
			skipReason:   substSkip,
		},
		{
			name:         "subst drive symlink path",
			input:        substViaLink,
			wantSymlink:  true,
			wantResolved: expectedTargetResolved,
			skipReason:   substSkip,
		},
	}

	for _, tc := range evalPathCases {
		t.Run("EvalSymlinkPath/"+tc.name, func(t *testing.T) {
			if tc.skipReason != "" {
				t.Skip(tc.skipReason)
			}
			resolved, isSymlink, err := EvalSymlinkPath(tc.input)
			require.NoError(
				t,
				err,
				"EvalSymlinkPath(%q) must succeed",
				tc.input,
			)
			assert.Equal(
				t,
				tc.wantSymlink,
				isSymlink,
				"isSymlink mismatch for %q",
				tc.input,
			)
			if tc.wantSymlink {
				assert.True(
					t,
					strings.EqualFold(tc.wantResolved, resolved),
					"resolved path %q must match target %q",
					resolved,
					tc.wantResolved,
				)
			} else {
				assert.Equal(
					t,
					tc.wantResolved,
					resolved,
					"non-symlink path must be returned unchanged",
				)
			}
		})
	}

	evalSymlinksCases := []struct {
		name       string
		input      string
		want       string
		skipReason string
	}{
		{
			name:  "lowercase regular path",
			input: strings.ToLower(regularFile),
			want:  expectedRegularResolved,
		},
		{
			name:  "symlink above restricted subdir",
			input: fileViaLink,
			want:  expectedTargetResolved,
		},
		{
			name:       "8.3 short-name regular path",
			input:      shortRegularFile,
			want:       expectedRegularResolved,
			skipReason: shortSkip,
		},
	}

	for _, tc := range evalSymlinksCases {
		t.Run("EvalSymlinks/"+tc.name, func(t *testing.T) {
			if tc.skipReason != "" {
				t.Skip(tc.skipReason)
			}
			resolved, err := EvalSymlinks(tc.input)
			require.NoError(
				t,
				err,
				"EvalSymlinks(%q) must succeed under restricted ancestor",
				tc.input,
			)
			assert.Equal(
				t,
				tc.want,
				resolved,
				"EvalSymlinks(%q) must return canonical path",
				tc.input,
			)
		})
	}
}

func mapSubstDrive(t *testing.T, target string) string {
	t.Helper()

	var drive string
	for c := byte('Z'); c >= 'D'; c-- {
		candidate := string([]byte{c, ':'})
		if _, err := queryDosDevice(candidate); err != nil {
			drive = candidate
			break
		}
	}
	if drive == "" {
		return ""
	}

	devPtr, err := windows.UTF16PtrFromString(drive)
	require.NoError(t, err, "must convert drive %q to UTF16", drive)
	targetPtr, err := windows.UTF16PtrFromString(target)
	require.NoError(t, err, "must convert target %q to UTF16", target)

	err = windows.DefineDosDevice(windows.DDD_NO_BROADCAST_SYSTEM, devPtr, targetPtr)
	require.NoError(t, err, "DefineDosDevice(%s -> %s) must succeed", drive, target)
	t.Cleanup(func() {
		_ = windows.DefineDosDevice(
			windows.DDD_REMOVE_DEFINITION|windows.DDD_EXACT_MATCH_ON_REMOVE|windows.DDD_NO_BROADCAST_SYSTEM,
			devPtr,
			targetPtr,
		)
	})
	return drive
}

func shortPathName(t *testing.T, path string) string {
	t.Helper()

	p, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err, "must convert %q to UTF16", path)

	buf := make([]uint16, len(path)+1)
	for {
		n, err := windows.GetShortPathName(p, &buf[0], uint32(len(buf)))
		require.NoError(t, err, "GetShortPathName(%q) must succeed", path)
		if n < uint32(len(buf)) {
			return windows.UTF16ToString(buf[:n])
		}
		buf = make([]uint16, n)
	}
}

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

		_, err = evalSymlinksFallback(regularFile, os.ErrNotExist)
		require.ErrorIs(
			t,
			err,
			os.ErrNotExist,
			"evalSymlinksFallback must propagate non-permission error",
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
		createDirectoryLink(t, subDir, linkDir)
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
			name: "NT UNC prefix",
			in:   `\??\UNC\server\share\dir\log.log`,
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
