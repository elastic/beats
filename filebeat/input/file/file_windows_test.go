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
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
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

	denyReadAttributesOnObject(t, restrictedAncestor)
	denyReadAttributesOnObject(t, restrictedSubdir)
	disableBackupPrivilegeForTest(t)

	_, lstatErr := os.Lstat(restrictedAncestor)
	require.ErrorIs(
		t,
		lstatErr,
		os.ErrPermission,
		"os.Lstat on restricted ancestor must fail with ErrPermission",
	)

	t.Run("regular file under unreadable ancestor is not flagged as symlink", func(t *testing.T) {
		resolved, isSymlink, err := EvalSymlinkPath(regularFile)
		require.NoError(
			t,
			err,
			"EvalSymlinkPath must succeed on regular file under unreadable ancestor",
		)
		assert.False(
			t,
			isSymlink,
			"regular file under unreadable ancestor must not be flagged as symlink",
		)
		assert.Equal(
			t,
			regularFile,
			resolved,
			"resolved path must match input path for non-symlink",
		)
	})

	t.Run("symlink above restricted subdirectory is still detected", func(t *testing.T) {
		_, subLstatErr := os.Lstat(filepath.Dir(filepath.Dir(fileViaLink)))
		require.ErrorIs(
			t,
			subLstatErr,
			os.ErrPermission,
			"os.Lstat on restricted subdirectory must fail with ErrPermission",
		)

		resolved, isSymlink, err := EvalSymlinkPath(fileViaLink)
		require.NoError(
			t,
			err,
			"EvalSymlinkPath must resolve target when subdirectory below symlink denies Lstat",
		)
		assert.True(
			t,
			isSymlink,
			"file reached via symlink above restricted subdirectory must be flagged as symlink",
		)
		assert.True(
			t,
			strings.EqualFold(expectedTargetResolved, resolved),
			"resolved path %q must match target %q",
			resolved,
			expectedTargetResolved,
		)
	})
}

// denyReadAttributesOnObject applies a protected DACL to path that denies
// FILE_READ_ATTRIBUTES (0x80) on path itself without inheritance, and denies
// FILE_LIST_DIRECTORY (0x1, SDDL "CC") on the parent directory of path so
// GetFileAttributesExW cannot read path's attributes via the parent directory
// entry while child paths under path remain reachable via Windows bypass
// traverse checking (SeChangeNotifyPrivilege).
func denyReadAttributesOnObject(t *testing.T, path string) {
	t.Helper()

	sd, err := windows.SecurityDescriptorFromString("D:P(D;;0x80;;;WD)(A;OICI;GA;;;WD)")
	require.NoError(t, err, "must parse restrictive SDDL")
	dacl, _, err := sd.DACL()
	require.NoError(t, err, "must extract DACL from security descriptor")

	err = windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	)
	require.NoError(t, err, "must apply restrictive DACL to %s", path)

	parent := filepath.Dir(path)
	parentSD, err := windows.SecurityDescriptorFromString("D:P(D;;CC;;;WD)(A;OICI;GA;;;WD)")
	require.NoError(t, err, "must parse parent restrictive SDDL")
	parentDACL, _, err := parentSD.DACL()
	require.NoError(t, err, "must extract parent DACL from security descriptor")

	err = windows.SetNamedSecurityInfo(
		parent,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		parentDACL,
		nil,
	)
	require.NoError(t, err, "must apply restrictive DACL to parent %s", parent)

	t.Cleanup(func() {
		restoreSD, err := windows.SecurityDescriptorFromString("D:P(A;OICI;GA;;;WD)")
		if err != nil {
			return
		}
		restoreDACL, _, err := restoreSD.DACL()
		if err != nil {
			return
		}
		_ = windows.SetNamedSecurityInfo(
			parent,
			windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
			nil,
			nil,
			restoreDACL,
			nil,
		)
		_ = windows.SetNamedSecurityInfo(
			path,
			windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
			nil,
			nil,
			restoreDACL,
			nil,
		)
	})
}

// createDirectoryLink creates a directory symlink or falls back to an NTFS
// directory junction ("mklink /J") when the test runs under a non-elevated
// Windows account that lacks SeCreateSymbolicLinkPrivilege.
func createDirectoryLink(t *testing.T, targetDir, linkDir string) {
	t.Helper()

	if err := os.Symlink(targetDir, linkDir); err == nil {
		return
	}
	t.Log("Fallback to mklink")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", linkDir, targetDir).CombinedOutput()
	require.NoError(
		t,
		err,
		"must create directory junction %s -> %s: %s",
		linkDir,
		targetDir,
		string(out),
	)
}

// disableBackupPrivilegeForTest disables SeBackupPrivilege on the current
// process token for the duration of the test so DACLs are enforced even when
// tests run inside an elevated WinRM/CI shell that enables SeBackupPrivilege.
func disableBackupPrivilegeForTest(t *testing.T) {
	t.Helper()

	var token windows.Token
	err := windows.OpenProcessToken(
		windows.CurrentProcess(),
		windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY,
		&token,
	)
	require.NoError(t, err, "must open current process token")
	t.Cleanup(func() {
		_ = token.Close()
	})

	var luid windows.LUID
	privName, err := windows.UTF16PtrFromString("SeBackupPrivilege")
	require.NoError(t, err, "must convert SeBackupPrivilege to UTF16")
	err = windows.LookupPrivilegeValue(nil, privName, &luid)
	require.NoError(t, err, "must look up SeBackupPrivilege LUID")

	var prev windows.Tokenprivileges
	var returnLen uint32
	disable := windows.Tokenprivileges{
		PrivilegeCount: 1,
		Privileges: [1]windows.LUIDAndAttributes{
			{Luid: luid, Attributes: 0},
		},
	}
	err = windows.AdjustTokenPrivileges(
		token,
		false,
		&disable,
		uint32(unsafe.Sizeof(prev)),
		&prev,
		&returnLen,
	)
	require.NoError(t, err, "must disable SeBackupPrivilege on process token")

	t.Cleanup(func() {
		if prev.PrivilegeCount > 0 {
			_ = windows.AdjustTokenPrivileges(token, false, &prev, 0, nil, nil)
		}
	})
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
