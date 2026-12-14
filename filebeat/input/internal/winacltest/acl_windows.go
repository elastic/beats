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

package winacltest

import (
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// DenyReadAttributes applies a protected DACL to path that denies
// FILE_READ_ATTRIBUTES (0x80) on path itself without inheritance, and denies
// FILE_LIST_DIRECTORY (0x1, SDDL "CC") on the parent directory of path so
// GetFileAttributesExW cannot read path's attributes via the parent directory
// entry while child paths remain reachable via bypass traverse checking
// (SeChangeNotifyPrivilege). Both DACLs are restored on test cleanup.
func DenyReadAttributes(t *testing.T, path string) {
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

// DisableBackupPrivilege disables SeBackupPrivilege on the current process
// token for the duration of the test so DACLs are enforced even inside an
// elevated WinRM/CI shell that enables SeBackupPrivilege.
func DisableBackupPrivilege(t *testing.T) {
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
