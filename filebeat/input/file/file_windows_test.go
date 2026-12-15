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
	// Layout under base:
	//   target-dir/restricted-ancestor/child/app.log  (restricted-ancestor denies Lstat)
	//   target-dir/restricted-ancestor/<long...>/app.log  (> MAX_PATH)
	//   link-dir -> target-dir
	base := t.TempDir()
	targetDir := filepath.Join(base, "target-dir")
	restrictedAncestor := filepath.Join(targetDir, "restricted-ancestor")
	childDir := filepath.Join(restrictedAncestor, "child")
	regularFile := filepath.Join(childDir, "app.log")
	require.NoError(t, os.MkdirAll(childDir, 0o700), "must create nested dir")
	require.NoError(t, os.WriteFile(regularFile, []byte("log"), 0o600), "must write log")

	expectedResolved, err := filepath.EvalSymlinks(regularFile)
	require.NoError(t, err, "EvalSymlinks must succeed before restricting DACL")

	longSeg := strings.Repeat("a", 60)
	longRel := filepath.Join(longSeg, longSeg, longSeg, longSeg, "app.log")
	longRegularFile := filepath.Join(restrictedAncestor, longRel)
	require.Greater(
		t,
		len(longRegularFile),
		windows.MAX_PATH,
		"long path must exceed MAX_PATH",
	)
	require.NoError(
		t,
		os.MkdirAll(filepath.Dir(longRegularFile), 0o700),
		"must create long dir",
	)
	require.NoError(
		t,
		os.WriteFile(longRegularFile, []byte("log"), 0o600),
		"must write long log",
	)

	expectedLongResolved, err := filepath.EvalSymlinks(longRegularFile)
	require.NoError(
		t,
		err,
		"EvalSymlinks must succeed on long path before restricting DACL",
	)

	linkDir := filepath.Join(base, "link-dir")
	createDirectoryLink(t, targetDir, linkDir)
	fileViaLink := filepath.Join(linkDir, "restricted-ancestor", "child", "app.log")
	longViaLink := filepath.Join(linkDir, "restricted-ancestor", longRel)

	// Capture 8.3 short name before restricting DACLs (requires parent listing).
	shortComp := filepath.Base(shortPathName(t, restrictedAncestor))
	shortSkip := ""
	if strings.EqualFold(shortComp, filepath.Base(restrictedAncestor)) {
		shortSkip = "8.3 short names are disabled on this volume"
	}
	shortRegular := filepath.Join(targetDir, shortComp, "child", "app.log")
	shortViaLink := filepath.Join(linkDir, shortComp, "child", "app.log")

	substDrive := mapSubstDrive(t, base)
	substSkip := ""
	if substDrive == "" {
		substSkip = "no free drive letter available for subst test"
	}
	substRegular := filepath.Join(substDrive+`\`, "target-dir", "restricted-ancestor", "child", "app.log")
	substViaLink := filepath.Join(substDrive+`\`, "link-dir", "restricted-ancestor", "child", "app.log")

	winacltest.DenyReadAttributes(t, restrictedAncestor)

	cases := []struct {
		name          string
		input         string
		chdir         string
		wantSymlink   bool
		wantCanonical string
		skip          string
	}{
		{name: "regular file", input: regularFile},
		{name: "lowercase regular", input: strings.ToLower(regularFile)},
		{
			name:  "relative regular",
			input: filepath.Join("target-dir", "restricted-ancestor", "child", "app.log"),
			chdir: base,
		},
		{name: "symlink above restricted dir", input: fileViaLink, wantSymlink: true},
		{
			name:        "relative symlink",
			input:       filepath.Join("link-dir", "restricted-ancestor", "child", "app.log"),
			chdir:       base,
			wantSymlink: true,
		},
		{name: "8.3 short-name regular", input: shortRegular, skip: shortSkip},
		{name: "8.3 short-name symlink", input: shortViaLink, wantSymlink: true, skip: shortSkip},
		{name: "extended-length regular", input: `\\?\` + regularFile},
		{name: "extended-length symlink", input: `\\?\` + fileViaLink, wantSymlink: true},
		{name: "long path (>MAX_PATH) regular", input: longRegularFile, wantCanonical: expectedLongResolved},
		{
			name:          "long path (>MAX_PATH) symlink",
			input:         longViaLink,
			wantSymlink:   true,
			wantCanonical: expectedLongResolved,
		},
		{name: "subst drive regular", input: substRegular, skip: substSkip},
		{name: "subst drive symlink", input: substViaLink, wantSymlink: true, skip: substSkip},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != "" {
				t.Skip(tc.skip)
			}
			if tc.chdir != "" {
				t.Chdir(tc.chdir)
			}

			wantCanonical := tc.wantCanonical
			if wantCanonical == "" {
				wantCanonical = expectedResolved
			}

			resolved, isSymlink, err := EvalSymlinkPath(tc.input)
			require.NoError(t, err, "EvalSymlinkPath(%q) must succeed", tc.input)
			assert.Equal(t, tc.wantSymlink, isSymlink, "isSymlink mismatch for %q", tc.input)

			wantPath := tc.input
			if tc.wantSymlink {
				wantPath = wantCanonical
			}
			assert.Equal(t, wantPath, resolved, "EvalSymlinkPath(%q) path mismatch", tc.input)

			canonical, err := EvalSymlinks(tc.input)
			require.NoError(t, err, "EvalSymlinks(%q) must succeed", tc.input)
			assert.Equal(
				t,
				wantCanonical,
				canonical,
				"EvalSymlinks(%q) must return canonical path",
				tc.input,
			)
		})
	}

	t.Run("normalized lookup denied falls back to FILE_NAME_OPENED", func(t *testing.T) {
		denyNormalized := func(h windows.Handle, flags uint32) (string, error) {
			if flags&fileNameOpened == 0 {
				return "", windows.ERROR_ACCESS_DENIED
			}
			return getFinalPathByHandle(h, flags)
		}

		resolved, isSymlink, err := evalSymlinkAncestorFallbackWith(
			regularFile,
			os.ErrPermission,
			denyNormalized,
		)
		require.NoError(
			t,
			err,
			"regular file must succeed via FILE_NAME_OPENED when normalized lookup is denied",
		)
		assert.False(t, isSymlink, "regular file must not be flagged as symlink")
		assert.Equal(t, regularFile, resolved, "regular file path must be returned unchanged")

		_, isSymlink, err = evalSymlinkAncestorFallbackWith(
			fileViaLink,
			os.ErrPermission,
			denyNormalized,
		)
		require.ErrorIs(
			t,
			err,
			os.ErrPermission,
			"symlink must fail closed when normalized lookup is denied",
		)
		assert.False(t, isSymlink, "failed lookup must not flag path as symlink")
	})

	t.Run("non-permission error is returned as-is", func(t *testing.T) {
		_, isSymlink, err := evalSymlinkAncestorFallback(regularFile, os.ErrNotExist)
		require.ErrorIs(t, err, os.ErrNotExist, "non-permission error must propagate")
		assert.False(t, isSymlink, "non-permission error must not flag as symlink")

		_, err = evalSymlinksFallback(regularFile, os.ErrNotExist)
		require.ErrorIs(
			t,
			err,
			os.ErrNotExist,
			"evalSymlinksFallback must propagate non-permission error",
		)
	})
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

func TestExtendedPrefixHelpers(t *testing.T) {
	stripCases := []struct {
		in   string
		want string
	}{
		{`\\?\C:\Users\vagrant\log.log`, `C:\Users\vagrant\log.log`},
		{`\??\C:\Users\vagrant\log.log`, `C:\Users\vagrant\log.log`},
		{`\\?\UNC\server\share\dir\log.log`, `\\server\share\dir\log.log`},
		{`\??\UNC\server\share\dir\log.log`, `\\server\share\dir\log.log`},
		{`C:\Users\vagrant\log.log`, `C:\Users\vagrant\log.log`},
	}
	for _, tc := range stripCases {
		assert.Equal(
			t,
			tc.want,
			stripExtendedPrefix(tc.in),
			"stripExtendedPrefix(%q) must return %q",
			tc.in,
			tc.want,
		)
	}

	longTail := strings.Repeat(`a\`, 130) + "app.log"
	addCases := []struct {
		in   string
		want string
	}{
		{`C:\short\app.log`, `C:\short\app.log`},
		{`C:\` + longTail, `\\?\C:\` + longTail},
		{`\\server\share\` + longTail, `\\?\UNC\server\share\` + longTail},
		{`\\?\C:\` + longTail, `\\?\C:\` + longTail},
		{`\??\C:\` + longTail, `\??\C:\` + longTail},
		{`\\.\pipe\` + longTail, `\\.\pipe\` + longTail},
	}
	for _, tc := range addCases {
		assert.Equal(
			t,
			tc.want,
			addExtendedPrefix(tc.in),
			"addExtendedPrefix(%q) must return %q",
			tc.in,
			tc.want,
		)
	}
}
