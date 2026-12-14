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

	h, err := openPathMetadata(cleanPath)
	if err != nil {
		return "", false, ancestorErr
	}
	defer windows.CloseHandle(h)

	finalPath, err := getFinalPathByHandle(h, volumeNameDOS)
	if err != nil {
		return "", false, ancestorErr
	}

	stripped := stripExtendedPrefix(cleanPath)
	if !filepath.IsAbs(stripped) {
		absPath, err := filepath.Abs(stripped)
		if err != nil {
			return "", false, ancestorErr
		}
		stripped = absPath
	}
	lexicalPath := expandSubstDrive(stripped)
	normLexical := normalizeReadableComponents(lexicalPath)
	if strings.EqualFold(normLexical, finalPath) {
		return cleanPath, false, nil
	}

	// An 8.3 short-name component whose parent denies FILE_LIST_DIRECTORY cannot
	// be expanded by normalizeReadableComponents, while FILE_NAME_NORMALIZED
	// expands it in kernel mode. Compare against FILE_NAME_OPENED on the same
	// handle: because CreateFile resolves symlinks/junctions before creating the
	// FILE_OBJECT, FILE_NAME_OPENED still points to the target for links while
	// preserving as-opened 8.3 names for non-symlink paths.
	if openedPath, err := getFinalPathByHandle(h, volumeNameDOS|fileNameOpened); err == nil {
		if strings.EqualFold(lexicalPath, openedPath) || strings.EqualFold(normLexical, openedPath) {
			return cleanPath, false, nil
		}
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
	defer windows.CloseHandle(h)

	finalPath, err := getFinalPathByHandle(h, volumeNameDOS)
	if err != nil {
		return "", origErr
	}
	return finalPath, nil
}

const (
	volumeNameDOS  = 0x0
	fileNameOpened = 0x8
)

// openPathMetadata opens path with metadata-only access (desired access 0)
// without FILE_FLAG_OPEN_REPARSE_POINT so the Windows kernel resolves any
// intermediate symlinks or junctions without requiring FILE_READ_ATTRIBUTES on
// restricted ancestor directories.
func openPathMetadata(path string) (windows.Handle, error) {
	p, err := syscall.UTF16PtrFromString(path)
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

func getFinalPathByHandle(h windows.Handle, flags uint32) (string, error) {
	buf := make([]uint16, syscall.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), flags)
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
	devPtr, err := syscall.UTF16PtrFromString(device)
	if err != nil {
		return "", err
	}
	const maxBuf = 32768
	for size := syscall.MAX_PATH; size <= maxBuf; size *= 2 {
		buf := make([]uint16, size)
		n, err := windows.QueryDosDevice(devPtr, &buf[0], uint32(len(buf)))
		if err == nil && n > 0 {
			return syscall.UTF16ToString(buf[:n]), nil
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
			return "", err
		}
	}
	return "", windows.ERROR_INSUFFICIENT_BUFFER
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
