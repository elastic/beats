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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func evalSymlinkAncestorFallback(cleanPath string, ancestorErr error) (string, bool, error) {
	if !errors.Is(ancestorErr, os.ErrPermission) {
		return "", false, ancestorErr
	}

	finalPath, err := getFinalPath(cleanPath)
	if err != nil {
		return "", false, ancestorErr
	}

	normLexical := normalizeReadableComponents(cleanPath)
	if strings.EqualFold(normLexical, finalPath) {
		return cleanPath, false, nil
	}
	return finalPath, true, nil
}

const volumeNameDOS = 0x0

// getFinalPath opens path with metadata-only access (desired access 0) and
// queries the Windows kernel for its canonical resolved DOS path via
// GetFinalPathNameByHandle. Because the leaf was already verified by os.Lstat
// before any ancestor check, opening it without FILE_FLAG_OPEN_REPARSE_POINT
// resolves any intermediate symlinks or junctions in kernel mode without
// requiring FILE_READ_ATTRIBUTES on restricted ancestor directories.
func getFinalPath(path string) (string, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}

	h, err := windows.CreateFile(
		p,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)

	buf := make([]uint16, syscall.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), volumeNameDOS)
		if err != nil {
			return "", err
		}
		if n < uint32(len(buf)) {
			resolved := syscall.UTF16ToString(buf[:n])
			return stripExtendedPrefix(resolved), nil
		}
		buf = make([]uint16, n)
	}
}

func stripExtendedPrefix(p string) string {
	switch {
	case strings.HasPrefix(p, `\\?\UNC\`) || strings.HasPrefix(p, `\\?\unc\`):
		return `\` + p[7:]
	case strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\??\`):
		return p[4:]
	default:
		return p
	}
}

// normalizeReadableComponents expands 8.3 short names (such as BUILDK~1) on
// components whose parent directory allows FindFirstFileW, while preserving
// components whose parent directory denies listing.
func normalizeReadableComponents(cleanPath string) string {
	vol := filepath.VolumeName(cleanPath)
	rest := cleanPath[len(vol):]
	if len(vol) == 2 && vol[1] == ':' {
		vol = strings.ToUpper(vol)
	}
	if rest == "" || rest == `\` || rest == "." {
		return vol + rest
	}

	trimmed := strings.TrimPrefix(rest, `\`)
	parts := strings.Split(trimmed, `\`)
	cur := vol + `\`
	for i, part := range parts {
		candidate := filepath.Join(cur, part)
		if longName, err := findLongComponentName(candidate); err == nil && longName != "" {
			parts[i] = longName
		}
		cur = filepath.Join(cur, parts[i])
	}
	return vol + `\` + strings.Join(parts, `\`)
}

func findLongComponentName(path string) (string, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	var data syscall.Win32finddata
	h, err := syscall.FindFirstFile(p, &data)
	if err != nil {
		return "", err
	}
	_ = syscall.FindClose(h)
	return syscall.UTF16ToString(data.FileName[:]), nil
}
