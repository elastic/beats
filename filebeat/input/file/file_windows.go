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
	return evalSymlinkAncestorFallbackWith(cleanPath, ancestorErr, getFinalPathByHandle)
}

func evalSymlinkAncestorFallbackWith(
	cleanPath string,
	ancestorErr error,
	queryFinalPath func(windows.Handle, uint32) (string, error),
) (string, bool, error) {
	if !errors.Is(ancestorErr, os.ErrPermission) {
		return "", false, ancestorErr
	}

	h, err := openPathMetadata(cleanPath)
	if err != nil {
		return "", false, ancestorErr
	}
	defer windows.CloseHandle(h) //nolint:errcheck // best-effort cleanup of metadata handle

	stripped := stripExtendedPrefix(cleanPath)
	if !filepath.IsAbs(stripped) {
		absPath, err := filepath.Abs(stripped)
		if err != nil {
			return "", false, ancestorErr
		}
		stripped = absPath
	}
	lexicalPath := expandSubstDrive(stripped)

	finalPath, normErr := queryFinalPath(h, volumeNameDOS)
	if normErr == nil && strings.EqualFold(lexicalPath, finalPath) {
		return cleanPath, false, nil
	}

	// Try FILE_NAME_OPENED when FILE_NAME_NORMALIZED either differed (e.g.,
	// 8.3 short names) or was denied (e.g., SMB shares whose ancestor denies
	// normalized lookup). Because CreateFile resolves symlinks/junctions before
	// creating the FILE_OBJECT, FILE_NAME_OPENED still points to the target for
	// links while preserving as-opened names for non-symlink paths.
	if normErr == nil || errors.Is(normErr, os.ErrPermission) {
		if openedPath, err := queryFinalPath(h, volumeNameDOS|fileNameOpened); err == nil &&
			strings.EqualFold(lexicalPath, openedPath) {
			return cleanPath, false, nil
		}
	}

	if normErr != nil {
		return "", false, ancestorErr
	}
	return finalPath, true, nil
}

func evalSymlinksFallback(cleanPath string, origErr error) (string, error) {
	if !errors.Is(origErr, os.ErrPermission) {
		return "", origErr
	}

	h, err := openPathMetadata(cleanPath)
	if err != nil {
		return "", origErr
	}
	defer windows.CloseHandle(h) //nolint:errcheck // best-effort cleanup of metadata handle

	finalPath, err := getFinalPathByHandle(h, volumeNameDOS)
	if err != nil {
		return "", origErr
	}
	return finalPath, nil
}

// openPathMetadata opens path with metadata-only access (desired access 0)
// without FILE_FLAG_OPEN_REPARSE_POINT so the Windows kernel resolves any
// intermediate symlinks or junctions without requiring FILE_READ_ATTRIBUTES on
// restricted ancestor directories.
func openPathMetadata(cleanPath string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(addExtendedPrefix(cleanPath))
	if err != nil {
		return 0, err
	}

	return windows.CreateFile(
		p,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
}

// addExtendedPrefix prepends \\?\ (or \\?\UNC\ for UNC paths) when cleanPath
// resolves to >= 248 bytes (MAX_PATH - 12), matching Go's os.fixLongPath so
// raw CreateFile calls succeed on Windows hosts without LongPathsEnabled.
func addExtendedPrefix(cleanPath string) string {
	if strings.HasPrefix(cleanPath, `\\?\`) ||
		strings.HasPrefix(cleanPath, `\??\`) ||
		strings.HasPrefix(cleanPath, `\\.\`) {
		return cleanPath
	}

	abs := cleanPath
	if !filepath.IsAbs(abs) {
		var err error
		abs, err = filepath.Abs(abs)
		if err != nil {
			return cleanPath
		}
	}
	if len(abs) < 248 {
		return cleanPath
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}

func getFinalPathByHandle(h windows.Handle, flags uint32) (string, error) {
	// Keep the common < MAX_PATH case on the stack (520 bytes). When the buffer
	// is too small (e.g., extended-length paths > MAX_PATH), GetFinalPathNameByHandle
	// returns n >= size with the exact required length including the NUL
	// terminator, so we allocate n on the heap and retry.
	var stackBuf [windows.MAX_PATH]uint16
	buf := stackBuf[:]
	size := uint32(windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], size, flags)
		if err != nil {
			return "", err
		}
		if n < size {
			return stripExtendedPrefix(windows.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n)
		size = n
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
		if (drive < 'A' || drive > 'Z') && (drive < 'a' || drive > 'z') {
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
	// QueryDosDevice does not report the required buffer size on
	// ERROR_INSUFFICIENT_BUFFER, so double up to windows.MAX_LONG_PATH (32768
	// UTF-16 code units, the maximum extended-length path size on Windows) to
	// cover long subst targets while bounding allocations.
	for size := uint32(windows.MAX_PATH); ; {
		buf := make([]uint16, size)
		n, err := windows.QueryDosDevice(devPtr, &buf[0], size)
		if err == nil && n > 0 {
			return windows.UTF16ToString(buf[:n]), nil
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
			return "", err
		}
		if size >= windows.MAX_LONG_PATH {
			return "", windows.ERROR_INSUFFICIENT_BUFFER
		}
		size = min(size*2, windows.MAX_LONG_PATH)
	}
}
