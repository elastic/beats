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

package filestream

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func TestFileScannerLiteralUnderRestrictedImmediateParent(t *testing.T) {
	logger := logptest.NewTestingLogger(t, "")
	base := t.TempDir()

	restrictedParent := filepath.Join(base, "restricted-parent")
	require.NoError(
		t,
		os.MkdirAll(restrictedParent, 0o700),
		"must create restricted parent directory",
	)
	regularFile := filepath.Join(restrictedParent, "app.log")
	require.NoError(
		t,
		os.WriteFile(regularFile, []byte("hello\n"), 0o600),
		"must write regular log file",
	)

	denyReadAttributesForScannerTest(t, restrictedParent)
	disableBackupPrivilegeForScannerTest(t)

	_, lstatErr := os.Lstat(restrictedParent)
	require.ErrorIs(
		t,
		lstatErr,
		os.ErrPermission,
		"os.Lstat on immediate parent must fail with ErrPermission",
	)

	cfg := fileScannerConfig{
		Symlinks:    false,
		Fingerprint: fingerprintConfig{Enabled: false},
	}
	s, err := newFileScanner(logger, []string{regularFile}, cfg, CompressionNone)
	require.NoError(t, err, "must create file scanner")

	res := s.GetFiles(loginp.FileScanOptions{})
	assert.Contains(
		t,
		res.Files,
		regularFile,
		"literal file must be discovered when immediate parent denies Lstat",
	)
	assert.Empty(
		t,
		res.Unobservable,
		"reachable literal file must not be marked unobservable",
	)
	assert.Zero(
		t,
		res.Metrics.ScanErrors,
		"reachable literal file must not increment scan errors",
	)
}

func denyReadAttributesForScannerTest(t *testing.T, path string) {
	t.Helper()

	apply := func(target, sddl string) error {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			return err
		}
		dacl, _, err := sd.DACL()
		if err != nil {
			return err
		}
		return windows.SetNamedSecurityInfo(
			target,
			windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
			nil,
			nil,
			dacl,
			nil,
		)
	}

	parent := filepath.Dir(path)
	require.NoError(
		t,
		apply(path, "D:P(D;;0x80;;;WD)(A;OICI;GA;;;WD)"),
		"must apply restrictive DACL to %s",
		path,
	)
	require.NoError(
		t,
		apply(parent, "D:P(D;;CC;;;WD)(A;OICI;GA;;;WD)"),
		"must apply restrictive DACL to parent %s",
		parent,
	)
	t.Cleanup(func() {
		_ = apply(parent, "D:P(A;OICI;GA;;;WD)")
		_ = apply(path, "D:P(A;OICI;GA;;;WD)")
	})
}

func disableBackupPrivilegeForScannerTest(t *testing.T) {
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
