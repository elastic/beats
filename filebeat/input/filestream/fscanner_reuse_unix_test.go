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

//go:build unix

package filestream

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	"github.com/elastic/beats/v7/libbeat/common/file"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

// otherInodeInfo reports fi's stat with another inode number: a different file
// whose size and timestamps equal fi's.
type otherInodeInfo struct{ os.FileInfo }

func (o otherInodeInfo) Sys() any {
	st := *o.FileInfo.Sys().(*syscall.Stat_t) //nolint:errcheck // a unix stat always returns *syscall.Stat_t
	st.Ino++
	return &st
}

// TestFileScannerReuseChecksDescriptorInode covers a harvester that opened the
// file now at the path, while its descriptor may come from the earlier scan of
// another file.
func TestFileScannerReuseChecksDescriptorInode(t *testing.T) {
	tests := []struct {
		name      string
		info      func(os.FileInfo) os.FileInfo
		wantReuse bool
	}{
		{
			name:      "descriptor of the pinned file",
			info:      func(fi os.FileInfo) os.FileInfo { return fi },
			wantReuse: true,
		},
		{
			name: "descriptor of another file with the same size and timestamps",
			info: func(fi os.FileInfo) os.FileInfo { return otherInodeInfo{fi} },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.log")
			require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("Y", 128)), 0o600), "write app.log")
			fi, err := os.Stat(path)
			require.NoError(t, err, "stat app.log")

			cfg := fileScannerConfig{Fingerprint: fingerprintConfig{Enabled: true, Offset: 0, Length: 64}}
			s, err := newFileScanner(logptest.NewTestingLogger(t, ""), []string{path}, cfg, CompressionNone)
			require.NoError(t, err, "newFileScanner")
			scanSum := func() string {
				fd, ok := s.GetFiles(loginp.FileScanOptions{}).Files[path]
				require.True(t, ok, "scan must find app.log")
				return fd.Fingerprint.Sum
			}
			want := scanSum()

			tbl := newFileStateTable()
			h := publishHandle(tbl, "id", loginp.FileDescriptor{
				Filename:    path,
				Info:        file.ExtendFileInfo(tc.info(fi)),
				Fingerprint: completeFP(cachedSentinelSum),
			})
			h.PinOSState(file.GetOSState(fi))
			s.harvesterState = tbl
			if tc.wantReuse {
				want = cachedSentinelSum
			}
			assert.Equal(t, want, scanSum(), "the cached fingerprint, or the one read from the file")
		})
	}
}
