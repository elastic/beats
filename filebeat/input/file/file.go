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
	"path/filepath"

	"github.com/elastic/beats/v7/pkg/logp"
)

// IsSameFile checks if the given File path corresponds with the FileInfo given
// It is used to check if the file has been renamed.
func IsSameFile(path string, info os.FileInfo, logger *logp.Logger) bool {
	fileInfo, err := os.Stat(path)
	if err != nil {
		logger.Errorf("Error during file comparison: %s with %s - Error: %s", path, info.Name(), err)
		return false
	}

	return os.SameFile(fileInfo, info)
}

// EvalSymlinkPath checks whether path or any of its ancestor components
// is a symlink (excluding macOS top-level /var, /tmp, /etc symlinks) and,
// if so, resolves the target path via filepath.EvalSymlinks.
func EvalSymlinkPath(path string) (string, bool, error) {
	cleanPath := filepath.Clean(path)
	volLen := len(filepath.VolumeName(cleanPath))
	cur := cleanPath
	parent := filepath.Dir(cur)
	isSymlink := false

	for len(cur) > volLen {
		if IsExemptSystemSymlink(cur) {
			break
		}
		fi, err := os.Lstat(cur)
		if err != nil {
			if cur != cleanPath {
				return evalSymlinkAncestorFallback(cleanPath, err)
			}
			return "", false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			isSymlink = true
			break
		}
		if parent == cur {
			break
		}
		nextParent := filepath.Dir(parent)
		// A filesystem root ("/", "C:\", "\\server\share\", ".") cannot be a
		// symlink, and the child Lstat above already verified it exists.
		if nextParent == parent {
			break
		}
		cur, parent = parent, nextParent
	}

	if !isSymlink {
		return path, false, nil
	}
	resolved, err := EvalSymlinks(path)
	if err != nil {
		return "", true, err
	}
	return resolved, true, nil
}

// EvalSymlinks resolves symbolic links in path via filepath.EvalSymlinks,
// falling back on Windows to handle-based kernel resolution when an ancestor
// directory denies FILE_READ_ATTRIBUTES.
func EvalSymlinks(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		cleanPath := filepath.Clean(path)
		if resolvedFallback, _, fallbackErr := evalSymlinkAncestorFallback(cleanPath, err); fallbackErr == nil {
			return resolvedFallback, nil
		}
		return "", err
	}
	return resolved, nil
}
