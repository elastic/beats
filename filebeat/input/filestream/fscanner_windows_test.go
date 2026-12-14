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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	"github.com/elastic/beats/v7/filebeat/input/internal/winacltest"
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

	winacltest.DenyReadAttributes(t, restrictedParent)
	winacltest.DisableBackupPrivilege(t)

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
