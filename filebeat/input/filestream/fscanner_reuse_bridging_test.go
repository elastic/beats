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

package filestream

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

const reuseFPLength = 64

func growingScannerConfig() fileScannerConfig {
	return fileScannerConfig{
		Fingerprint: fingerprintConfig{Enabled: true, Offset: 0, Length: reuseFPLength, Growing: true},
	}
}

func headerHex(content string) string {
	return hex.EncodeToString([]byte(content[:reuseFPLength]))
}

// TestFileScannerReusedFingerprintBridgingRaw checks the bridging Raw of a
// complete file whose harvester is open.
func TestFileScannerReusedFingerprintBridgingRaw(t *testing.T) {
	otherContent := strings.Repeat("O", 2*reuseFPLength)
	cachedContent := strings.Repeat("C", 2*reuseFPLength)

	tests := []struct {
		name                string
		completedOnLastScan bool
		wantReuse           bool
		wantRaw             string
	}{
		{
			// The bridging header must be cached.log's own, so it is read.
			name:    "path missing from the previous watch scan",
			wantRaw: headerHex(cachedContent),
		},
		{
			name:                "path complete on the previous watch scan",
			completedOnLastScan: true,
			wantReuse:           true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			other := filepath.Join(dir, "other.log")
			cached := filepath.Join(dir, "cached.log")
			require.NoError(t, os.WriteFile(other, []byte(otherContent), 0o600), "write other.log")
			require.NoError(t, os.WriteFile(cached, []byte(cachedContent), 0o600), "write cached.log")

			// Literal paths are scanned in order: other.log is the last file read
			// before cached.log is looked up.
			s, err := newFileScanner(logptest.NewTestingLogger(t, ""), []string{other, cached}, growingScannerConfig(), CompressionNone)
			require.NoError(t, err, "newFileScanner")

			seed := s.GetFiles(loginp.FileScanOptions{}).Files
			cachedDesc, ok := seed[cached]
			require.True(t, ok, "seed scan must find cached.log")
			if changeTime(cachedDesc.Info) == 0 {
				t.Skip("no ctime on this platform: fingerprints are never reused")
			}

			// The harvester keeps the descriptor of the event that started it,
			// bridging header included.
			pinned := cachedDesc
			pinned.Fingerprint.Sum = cachedSentinelSum
			tbl := newFileStateTable()
			pinnedHandle(tbl, "cached-id", pinned)
			s.harvesterState = tbl

			lastScan := map[string]loginp.FileDescriptor{other: seed[other]}
			if tc.completedOnLastScan {
				lastScan[cached] = cachedDesc
			}
			advanceCompletedFingerprints(s, lastScan)

			fd, ok := s.GetFiles(loginp.FileScanOptions{}).Files[cached]
			require.True(t, ok, "scan must find cached.log")
			wantSum := cachedDesc.Fingerprint.Sum
			if tc.wantReuse {
				wantSum = cachedSentinelSum
			}
			assert.Equal(t, wantSum, fd.Fingerprint.Sum, "the cached fingerprint, or the one read from the file")
			assert.Equal(t, tc.wantRaw, fd.Fingerprint.Raw, "the bridging header")
		})
	}
}

// TestFileWatcherReusedFingerprintFalseRename renames cached.log's directory
// away and back while its harvester stays open, as with
// close.on_state_change.removed: false. growing.log, whose header is a prefix
// of other.log's, is deleted meanwhile and must not be paired with cached.log.
func TestFileWatcherReusedFingerprintFalseRename(t *testing.T) {
	otherContent := strings.Repeat("O", 2*reuseFPLength)
	cachedContent := strings.Repeat("C", 2*reuseFPLength)

	root := t.TempDir()
	dir := filepath.Join(root, "b")
	require.NoError(t, os.Mkdir(dir, 0o700), "mkdir b")
	other := filepath.Join(root, "other.log")
	growing := filepath.Join(root, "growing.log")
	cached := filepath.Join(dir, "cached.log")
	require.NoError(t, os.WriteFile(other, []byte(otherContent), 0o600), "write other.log")
	require.NoError(t, os.WriteFile(growing, []byte(otherContent[:reuseFPLength/2]), 0o600), "write growing.log")
	require.NoError(t, os.WriteFile(cached, []byte(cachedContent), 0o600), "write cached.log")

	fi, err := newFingerprintIdentifier(nil, nil)
	require.NoError(t, err, "newFingerprintIdentifier")
	cfg := defaultFileWatcherConfig()
	cfg.Scanner = growingScannerConfig()
	w, err := newTestFileWatcher(logptest.NewTestingLogger(t, ""), []string{other, cached, growing}, cfg,
		CompressionNone, false, fi, mustSourceIdentifier("test-input"))
	require.NoError(t, err, "newTestFileWatcher")
	tbl := newFileStateTable()
	w.scanner.(*fileScanner).harvesterState = tbl //nolint:errcheck // newFileWatcher always builds a *fileScanner
	scan := func() []loginp.FSEvent {
		w.watch(t.Context(), testMetrics(t), 0, time.Time{})
		return drainPendingFSEvents(w.events)
	}

	events := scan()
	requireEventSignatures(t, events, []loginp.FSEvent{
		{Op: loginp.OpCreate, NewPath: other},
		{Op: loginp.OpCreate, NewPath: growing},
		{Op: loginp.OpCreate, NewPath: cached},
	})
	created := findEvent(events, loginp.FSEvent{Op: loginp.OpCreate, NewPath: cached})
	if changeTime(created.Descriptor.Info) == 0 {
		t.Skip("no ctime on this platform: fingerprints are never reused")
	}
	pinnedHandle(tbl, created.SrcID, created.Descriptor)

	require.NoError(t, os.Rename(dir, dir+".away"), "rename b away")
	requireEventSignatures(t, scan(), []loginp.FSEvent{{Op: loginp.OpDelete, OldPath: cached}})

	require.NoError(t, os.Rename(dir+".away", dir), "rename b back")
	require.NoError(t, os.Remove(growing), "remove growing.log")
	st, err := os.Stat(cached)
	require.NoError(t, err, "stat cached.log")
	require.Equal(t, changeTime(created.Descriptor.Info), changeTime(st),
		"a parent directory rename must not change cached.log's ctime, or nothing is reused")
	events = scan()
	requireEventSignatures(t, events, []loginp.FSEvent{
		{Op: loginp.OpDelete, OldPath: growing},
		{Op: loginp.OpCreate, NewPath: cached},
	})
	assert.Equal(t, headerHex(cachedContent),
		findEvent(events, loginp.FSEvent{Op: loginp.OpCreate, NewPath: cached}).Descriptor.Fingerprint.Raw,
		"cached.log's bridging header")
}
