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

	"golang.org/x/sys/windows"
)

const (
	volumeNameDOS  = 0x0
	fileNameOpened = 0x8
)

func evalSymlinkAncestorFallback(cleanPath string, ancestorErr error) (string, bool, error) {
	if !errors.Is(ancestorErr, os.ErrPermission) {
		return "", false, ancestorErr
	}

	h, finalPath, err := resolvePathByHandle(cleanPath)
	if err != nil {
		return "", false, ancestorErr
	}
	defer windows.CloseHandle(h)

	stripped := stripExtendedPrefix(cleanPath)
	if !filepath.IsAbs(stripped) {
		absPath, err := filepath.Abs(stripped)
		if err != nil {
			return "", false, ancestorErr
		}
		stripped = absPath
	}
	lexicalPath := expandSubstDrive(stripped)
	if strings.EqualFold(lexicalPath, finalPath) {
		return cleanPath, false, nil
	}

	// 8.3 short-name components are expanded by FILE_NAME_NORMALIZED, so compare
	// against FILE_NAME_OPENED on the same handle. Because CreateFile resolves
	// symlinks/junctions before creating the FILE_OBJECT, FILE_NAME_OPENED still
	// points to the target for links while preserving as-opened 8.3 names for
	// non-symlink paths.
	if openedPath, err := getFinalPathByHandle(h, volumeNameDOS|fileNameOpened); err == nil &&
		strings.EqualFold(lexicalPath, openedPath) {
		return cleanPath, false, nil
	}

	return finalPath, true, nil
}

func evalSymlinksFallback(cleanPath string, origErr error) (string, error) {
	if !errors.Is(origErr, os.ErrPermission) {
		return "", origErr
	}

	h, finalPath, err := resolvePathByHandle(cleanPath)
	if err != nil {
		return "", origErr
	}
	_ = windows.CloseHandle(h)
	return finalPath, nil
}

// resolvePathByHandle opens path with metadata-only access (desired access 0)
// without FILE_FLAG_OPEN_REPARSE_POINT so the Windows kernel resolves any
// intermediate symlinks or junctions without requiring FILE_READ_ATTRIBUTES on
// restricted ancestor directories, then returns the open handle and its
// normalized DOS path.
func resolvePathByHandle(path string) (windows.Handle, string, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, "", err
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
		return 0, "", err
	}

	finalPath, err := getFinalPathByHandle(h, volumeNameDOS)
	if err != nil {
		_ = windows.CloseHandle(h)
		return 0, "", err
	}
	return h, finalPath, nil
}

func getFinalPathByHandle(h windows.Handle, flags uint32) (string, error) {
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), flags)
		if err != nil {
			return "", err
		}
		if n < uint32(len(buf)) {
			return stripExtendedPrefix(windows.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n)
	}
}

func stripExtendedPrefix(p string) string {
	switch {
	case len(p) >= 8 && (strings.EqualFold(p[:8], `\\?\UNC\`) || strings.EqualFold(p[:8], `\??\UNC\`)):
		return `\` + p[7:]
	case strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\??\`):
		return p[4:]
	default:
		return p
	}
}

// expandSubstDrive resolves Windows subst drive mappings (whose DOS device
// target starts with `\??\`) in p so lexical comparison against
// GetFinalPathNameByHandle does not misclassify subst drives as symlinks.
func expandSubstDrive(p string) string {
	const maxSubstDepth = 8
	for range maxSubstDepth {
		if len(p) < 2 || p[1] != ':' {
			return p
		}
		drive := p[0]
		if !((drive >= 'A' && drive <= 'Z') || (drive >= 'a' && drive <= 'z')) {
			return p
		}
		target, err := queryDosDevice(p[:2])
		if err != nil || !strings.HasPrefix(target, `\??\`) {
			return p
		}
		base := stripExtendedPrefix(target)
		rest := p[2:]
		if rest == "" {
			p = filepath.Clean(base)
		} else {
			p = filepath.Clean(strings.TrimRight(base, `\`) + `\` + strings.TrimLeft(rest, `\`))
		}
	}
	return p
}

func queryDosDevice(device string) (string, error) {
	devPtr, err := windows.UTF16PtrFromString(device)
	if err != nil {
		return "", err
	}
	const maxBuf = 32768
	for size := windows.MAX_PATH; size <= maxBuf; size *= 2 {
		buf := make([]uint16, size)
		n, err := windows.QueryDosDevice(devPtr, &buf[0], uint32(len(buf)))
		if err == nil && n > 0 {
			return windows.UTF16ToString(buf[:n]), nil
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
			return "", err
		}
	}
	return "", windows.ERROR_INSUFFICIENT_BUFFER
}
