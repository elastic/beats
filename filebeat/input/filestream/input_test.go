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

// This file was contributed to by generative AI

package filestream

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/filebeat/testing/gziptest"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/file"
	"github.com/elastic/beats/v7/libbeat/processors"
	"github.com/elastic/beats/v7/libbeat/publisher/processing"
	publishertest "github.com/elastic/beats/v7/libbeat/publisher/testing"
	"github.com/elastic/beats/v7/libbeat/reader/readfile/encoding"
	"github.com/elastic/beats/v7/libbeat/statestore"
	"github.com/elastic/beats/v7/libbeat/statestore/storetest"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

func BenchmarkFilestream(b *testing.B) {
	// Info level keeps per-line Debugf calls out of the hot path.
	logger := logptest.NewTestingLogger(b, "", zap.IncreaseLevel(zap.InfoLevel))

	cases := []struct {
		name        string
		lineCount   int
		fileCount   int
		fingerprint bool
		growing     bool
	}{
		{"1_file/inode", 10_000, 1, false, false},
		{"1_file/fingerprint", 10_000, 1, true, false},
		{"100_files/inode", 1000, 100, false, false},
		{"100_files/fingerprint", 1000, 100, true, false},
		{"1000_files/fingerprint", 20, 1000, true, false},
		{"10000_files/fingerprint", 20, 10_000, true, false},
		// Growing fingerprint: many small files that stay below the 1024-byte
		// threshold, so each is tracked by a bounded growing-fingerprint key.
		{"1000_files/growing", 5, 1000, true, true},
		{"10000_files/growing", 5, 10_000, true, true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			dir := b.TempDir()
			var ingestPath string
			for i := 0; i < tc.fileCount; i++ {
				ingestPath = generateFile(b, dir, tc.lineCount)
			}

			if tc.fileCount > 1 {
				ingestPath = filepath.Join(dir, "*")
			}

			expEvents := tc.lineCount * tc.fileCount
			cfg := filestreamBenchCfg(ingestPath, tc.fingerprint, tc.growing)
			b.ResetTimer()

			for i := 0; i < b.N; i++ {
				runFilestreamBenchmark(b, logger, fmt.Sprintf("%s-%d", tc.name, i), cfg, expEvents)
			}
		})
	}

	b.Run("line_filter", func(b *testing.B) {
		lineCount := 10_000
		filename := generateFile(b, b.TempDir(), lineCount)
		b.ResetTimer()

		filterCases := []struct {
			name         string
			includeLines string
			excludeLines string
			expEvents    int
		}{
			{"none", "", "", lineCount},
			{"include", "include_lines: ['^rather']", "", lineCount},
			{"exclude", "", "exclude_lines: ['^NOMATCH']", lineCount},
			{"include_and_exclude", "include_lines: ['^rather']", "exclude_lines: ['^NOMATCH']", lineCount},
			{"drop_all", "include_lines: [' - 9999$']", "", 1},
		}
		for _, fc := range filterCases {
			b.Run(fc.name, func(b *testing.B) {
				cfg := fmt.Sprintf(`
type: filestream
prospector.scanner.check_interval: 100ms
prospector.scanner.fingerprint.enabled: false
close.reader.on_eof: true
file_identity.native: ~
%s
%s
paths:
    - %s
`, fc.includeLines, fc.excludeLines, filename)
				for i := 0; i < b.N; i++ {
					runFilestreamBenchmark(b, logger, fmt.Sprintf("filter-%s-%d", fc.name, i), cfg, fc.expEvents)
				}
			})
		}
	})

	b.Run("multiline", func(b *testing.B) {
		const eventCount = 2000
		const linesPerEvent = 5 // 1 header + 4 continuation lines = 10k lines total
		filename := generateMultilineFile(b, b.TempDir(), eventCount, linesPerEvent)
		cfg := fmt.Sprintf(`
type: filestream
prospector.scanner.check_interval: 100ms
prospector.scanner.fingerprint.enabled: false
file_identity.native: ~
close.reader.on_eof: true
parsers:
  - multiline:
      type: pattern
      pattern: '^[[:space:]]'
      negate: false
      match: after
paths:
    - %s
`, filename)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			runFilestreamBenchmark(b, logger, fmt.Sprintf("multiline-%d", i), cfg, eventCount)
		}
	})

	b.Run("container", func(b *testing.B) {
		const lineCount = 10_000
		filename := generateContainerFile(b, b.TempDir(), lineCount)
		cfg := fmt.Sprintf(`
type: filestream
prospector.scanner.check_interval: 100ms
prospector.scanner.fingerprint.enabled: false
file_identity.native: ~
close.reader.on_eof: true
parsers:
  - container:
      stream: all
      format: docker
paths:
    - %s
`, filename)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			runFilestreamBenchmark(b, logger, fmt.Sprintf("container-%d", i), cfg, lineCount)
		}
	})
}

// generateContainerFile writes lineCount complete (non-partial) Docker-JSON log
// lines, the common container-logging case.
func generateContainerFile(t testing.TB, dir string, lineCount int) string {
	t.Helper()
	file, err := os.CreateTemp(dir, "*")
	require.NoError(t, err)
	filename := file.Name()
	for i := range lineCount {
		fmt.Fprintf(file,
			`{"log":"rather mediocre container log line %d\n","stream":"stdout","time":"2024-01-01T00:00:00.000000000Z"}`+"\n",
			i)
	}
	require.NoError(t, file.Close())
	return filename
}

// generateMultilineFile writes eventCount stack-trace-like events, each a header
// line followed by linesPerEvent-1 whitespace-indented continuation lines, so a
// `^[[:space:]]` multiline pattern groups each event into one message.
func generateMultilineFile(t testing.TB, dir string, eventCount, linesPerEvent int) string {
	t.Helper()
	file, err := os.CreateTemp(dir, "*")
	require.NoError(t, err)
	filename := file.Name()
	for i := range eventCount {
		fmt.Fprintf(file, "ERROR event %d failed in %s\n", i, filename)
		for j := 1; j < linesPerEvent; j++ {
			fmt.Fprintf(file, "\tat com.example.Service.call(Service.java:%d) line %d\n", j, i)
		}
	}
	require.NoError(t, file.Close())
	return filename
}

func filestreamBenchCfg(path string, fingerprint, growing bool) string {
	identity := `
prospector.scanner.fingerprint.enabled: false
file_identity.native: ~`
	if fingerprint {
		identity = `
prospector.scanner.fingerprint.enabled: true
file_identity.fingerprint: ~`
	}
	if growing {
		identity = `
prospector.scanner.fingerprint.enabled: true
file_identity.fingerprint:
  growing: true`
	}
	return fmt.Sprintf(`
id: benchmark
type: filestream
prospector.scanner.check_interval: 100ms
close.reader.on_eof: true%s
paths:
  - %s
`, identity, path)
}

// BenchmarkFilestreamSliceBudget measures how the slice time budget affects
// ingestion throughput (events/s) for a single busy file. The budget is active
// only when one of harvester_limit / close.on_state_change.renamed /
// close.reader.after_interval is set; here harvester_limit:1 activates it and
// close.on_state_change.check_interval is the budget. Smaller budgets yield the
// slice more often, so the reader parks/rebuilds its pipeline and re-seeks more
// frequently — the "disabled" case (sliceBudget == 0, one uninterrupted read to
// EOF) is the baseline to compare against.
func BenchmarkFilestreamSliceBudget(b *testing.B) {
	// Info level keeps per-line Debugf calls out of the hot path.
	logger := logptest.NewTestingLogger(b, "", zap.IncreaseLevel(zap.InfoLevel))
	const lineCount = 100_000

	cases := []struct {
		name          string
		harvesterLim  int    // 0 => sliceBudget disabled
		checkInterval string // slice budget when harvesterLim > 0
	}{
		{"disabled", 0, ""},
		{"budget_1s", 1, "1s"},
		{"budget_100ms", 1, "100ms"},
		{"budget_10ms", 1, "10ms"},
		{"budget_1ms", 1, "1ms"},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			filename := generateFile(b, b.TempDir(), lineCount)
			cfg := sliceBudgetBenchCfg(filename, tc.harvesterLim, tc.checkInterval)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				runFilestreamBenchmark(b, logger, fmt.Sprintf("slicebudget-%s-%d", tc.name, i), cfg, lineCount)
			}
			b.StopTimer()
			b.ReportMetric(float64(lineCount)*float64(b.N)/b.Elapsed().Seconds(), "events/s")
		})
	}
}

func sliceBudgetBenchCfg(path string, harvesterLimit int, checkInterval string) string {
	budget := ""
	if harvesterLimit > 0 {
		budget = fmt.Sprintf(`
harvester_limit: %d
close.on_state_change.check_interval: %s`, harvesterLimit, checkInterval)
	}
	return fmt.Sprintf(`
id: benchmark-slicebudget
type: filestream
prospector.scanner.check_interval: 100ms
prospector.scanner.fingerprint.enabled: false
file_identity.native: ~
close.reader.on_eof: true%s
paths:
  - %s
`, budget, path)
}

func TestTakeOverTags(t *testing.T) {
	testCases := []struct {
		name     string
		takeOver bool
		testFunc func(t *testing.T, event beat.Event)
	}{
		{
			name:     "test-take_over-true",
			takeOver: true,
			testFunc: func(t *testing.T, event beat.Event) {
				tags, err := event.GetValue("tags")
				require.NoError(t, err)
				require.Contains(t, tags, "take_over")
			},
		},
		{
			name:     "test-take_over-false",
			takeOver: false,
			testFunc: func(t *testing.T, event beat.Event) {
				_, err := event.GetValue("tags")
				require.ErrorIs(t, err, mapstr.ErrKeyNotFound)
			},
		},
	}
	logger := logptest.NewTestingLogger(t, "")
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			filename := generateFile(t, t.TempDir(), 5)
			cfg := fmt.Sprintf(`
type: filestream
id: foo
prospector.scanner.check_interval: 1s
file_identity.native: ~
take_over.enabled: %t
paths:
    - %s`, testCase.takeOver, filename)
			runner := createFilestreamTestRunner(t, logger, testCase.name, cfg, 5, true)
			events := runner(t)
			for _, event := range events {
				testCase.testFunc(t, event)
			}
		})
	}
}

// TestParsersNormalizedInPlace checks that parsers do not share maps between
// events when the processing chain normalizes them in place.
func TestParsersNormalizedInPlace(t *testing.T) {
	testCases := []struct {
		name    string
		parsers string
		content string
		want    []mapstr.M
	}{
		{
			name: "ndjson",
			parsers: `
parsers:
  - ndjson:
      target: ""`,
			content: `{"msg":"one","nested":{"k":"v1"},"n":1}
{"msg":"two","nested":{"k":"v2"},"n":2}
`,
			want: []mapstr.M{
				{"msg": "one", "nested": mapstr.M{"k": "v1"}, "n": int64(1)},
				{"msg": "two", "nested": mapstr.M{"k": "v2"}, "n": int64(2)},
			},
		},
		{
			name: "multiline",
			parsers: `
parsers:
  - multiline:
      type: pattern
      pattern: '^[[:space:]]'
      negate: false
      match: after`,
			content: "one\n  continued\ntwo\n  continued\n",
			want: []mapstr.M{
				{"message": "one\n  continued"},
				{"message": "two\n  continued"},
			},
		},
		{
			name: "container",
			parsers: `
parsers:
  - container:
      stream: all
      format: docker`,
			content: `{"log":"one\n","stream":"stdout","time":"2026-01-01T00:00:00.000000000Z"}
{"log":"two\n","stream":"stderr","time":"2026-01-01T00:00:01.000000000Z"}
`,
			want: []mapstr.M{
				{"message": "one\n", "stream": "stdout"},
				{"message": "two\n", "stream": "stderr"},
			},
		},
	}

	logger := logptest.NewTestingLogger(t, "")
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "log")
			require.NoError(t, os.WriteFile(filename, []byte(testCase.content), 0o600))

			cfg := fmt.Sprintf(`
type: filestream
id: %s
prospector.scanner.check_interval: 1s
file_identity.native: ~
paths:
    - %s%s`, testCase.name, filename, testCase.parsers)

			runner := createFilestreamTestRunner(t, logger, testCase.name, cfg, int64(len(testCase.want)), true)
			events := runner(t)

			got := make([]mapstr.M, 0, len(events))
			for _, event := range events {
				// Offsets and paths differ per run.
				delete(event.Fields, "log")
				got = append(got, event.Fields)
			}
			assert.Equal(t, testCase.want, got)
		})
	}
}

// TestConfigure_SliceBudget asserts configure only bounds ReadSlice's duration
// (filestream.sliceBudget, at close.on_state_change.check_interval) when
// something depends on Poll running while a file stays continuously busy:
// harvester_limit needs a close condition to free its slot, and
// close.on_state_change.renamed only matters for a file still being written to
// under its old name. Otherwise it's left unbounded to avoid the extra
// pipeline-rebuild/stat overhead where nothing needs it.
func TestConfigure_SliceBudget(t *testing.T) {
	logger := logptest.NewTestingLogger(t, "")
	srcIdentifier, err := loginp.NewSourceIdentifier(pluginName, "test")
	require.NoError(t, err)

	build := func(t *testing.T, extra string) *filestream {
		t.Helper()
		cfg := conf.MustNewConfigFrom(fmt.Sprintf(`
type: filestream
id: test
paths:
  - /var/log/foo
%s
`, extra))
		_, harvester, err := configure(cfg, logger, srcIdentifier, nil)
		require.NoError(t, err)
		fs, ok := harvester.(*filestream)
		require.True(t, ok)
		return fs
	}

	t.Run("unset by default", func(t *testing.T) {
		fs := build(t, "")
		assert.Zero(t, fs.sliceBudget, "no setting needs a bounded slice")
	})

	t.Run("set when harvester_limit is enabled", func(t *testing.T) {
		fs := build(t, "harvester_limit: 5")
		assert.Equal(t, fs.closerConfig.OnStateChange.CheckInterval, fs.sliceBudget)
	})

	t.Run("set when close.on_state_change.renamed is enabled", func(t *testing.T) {
		fs := build(t, "close.on_state_change.renamed: true")
		assert.Equal(t, fs.closerConfig.OnStateChange.CheckInterval, fs.sliceBudget)
	})

	t.Run("set when close.reader.after_interval is enabled", func(t *testing.T) {
		fs := build(t, "close.reader.after_interval: 30s")
		assert.Equal(t, fs.closerConfig.OnStateChange.CheckInterval, fs.sliceBudget)
	})

	t.Run("unaffected by settings that don't need it", func(t *testing.T) {
		fs := build(t, "close.on_state_change.inactive: 1m\nclose.on_state_change.removed: true")
		assert.Zero(t, fs.sliceBudget)
	})
}

func TestNewFile(t *testing.T) {
	tempDir := t.TempDir()

	plainFileContent := "this is a plain file"
	plainFilePath := filepath.Join(tempDir, "plain.txt")
	err := os.WriteFile(plainFilePath, []byte(plainFileContent), 0644)
	require.NoError(t, err, "could not write plain file")

	gzipFileContent := "this is a gzipped file"
	var gzipBuf bytes.Buffer
	gzipWriter := gzip.NewWriter(&gzipBuf)
	_, err = gzipWriter.Write([]byte(gzipFileContent))
	require.NoError(t, err)
	err = gzipWriter.Close()
	require.NoError(t, err)
	gzippedFilePath := filepath.Join(tempDir, "test.gz")
	err = os.WriteFile(gzippedFilePath, gzipBuf.Bytes(), 0644)
	require.NoError(t, err)

	testCases := map[string]struct {
		compression   string
		filePath      string
		expectedType  any
		expectError   bool
		errorContains string
		setup         func(t *testing.T, filePath string) *os.File
	}{
		"compression_none_returns_plain_file": {
			compression:  CompressionNone,
			filePath:     plainFilePath,
			expectedType: &plainFile{},
		},
		"compression_gzip_with_gzip_file_returns_gzip_reader": {
			compression:  CompressionGZIP,
			filePath:     gzippedFilePath,
			expectedType: &gzipSeekerReader{},
		},
		"compression_gzip_with_plain_file_returns_error": {
			compression:   CompressionGZIP,
			filePath:      plainFilePath,
			expectError:   true,
			errorContains: "failed to create gzip reader",
		},
		"compression_auto_with_plain_file_returns_plain_file": {
			compression:  CompressionAuto,
			filePath:     plainFilePath,
			expectedType: &plainFile{},
		},
		"compression_auto_with_gzip_file_returns_gzip_reader": {
			compression:  CompressionAuto,
			filePath:     gzippedFilePath,
			expectedType: &gzipSeekerReader{},
		},
		"compression_auto_with_unreadable_file_returns_error": {
			compression: CompressionAuto,
			filePath:    plainFilePath, // content doesn't matter
			setup: func(t *testing.T, filePath string) *os.File {
				// Return a file that is already closed to trigger a read error
				// in IsGZIP
				f, err := os.Open(filePath)
				require.NoError(t, err)
				f.Close()
				return f
			},
			expectError:   true,
			errorContains: "gzip detection error",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			inp := &filestream{
				compression:  tc.compression,
				readerConfig: defaultReaderConfig(),
			}

			var rawFile *os.File
			if tc.setup != nil {
				rawFile = tc.setup(t, tc.filePath)
			} else {
				var err error
				rawFile, err = os.Open(tc.filePath)
				require.NoError(t, err)
			}
			defer rawFile.Close()

			file, err := inp.newFile(rawFile)

			if tc.expectError {
				require.Error(t, err)
				if tc.errorContains != "" {
					assert.Contains(t, err.Error(), tc.errorContains)
				}
				assert.Nil(t, file)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, file)
				assert.IsType(t, tc.expectedType, file)
			}
		})
	}
}

func TestOpenFile_GZIPNeverTruncated(t *testing.T) {
	log := logptest.NewTestingLogger(t, "", zap.AddStacktrace(zapcore.ErrorLevel+1))

	tempDir := t.TempDir()
	plainData := []byte("some plain data\n")

	plainPath := filepath.Join(tempDir, "plain.txt")
	err := os.WriteFile(plainPath, plainData, 0644)
	require.NoError(t, err, "could not save plain file")

	data := gziptest.Compress(t, plainData, gziptest.CorruptNone)
	gzPath := filepath.Join(tempDir, "test.gz")
	err = os.WriteFile(gzPath, data, 0644)
	require.NoError(t, err, "could not save gzip file")

	tcs := []struct {
		name        string
		compression string
		path        string
		want        bool
		errMsg      string
	}{
		{
			name:        "plain file is truncated",
			compression: CompressionNone,
			path:        plainPath,
			want:        true,
			errMsg:      "plain file should be considered truncated",
		},
		{
			name:        "GZIP file is never truncated",
			compression: CompressionAuto,
			path:        gzPath,
			want:        false,
			errMsg:      "GZIP file skips truncated validation",
		},
	}

	for _, tc := range tcs {
		inp := filestream{
			compression:     tc.compression,
			encodingFactory: encoding.Plain,
			readerConfig:    readerConfig{BufferSize: 32},
		}

		f, _, truncated, err := inp.openFile(
			log, tc.path, int64(len(plainData)*2), nil)
		require.NoError(t, err, "unexpected error")
		f.Close()

		assert.Equal(t, tc.want, truncated, tc.errMsg)
	}
}

func TestOpenFile_SymlinkAndIdentityChecks(t *testing.T) {
	log := logp.NewNopLogger()

	plainData := []byte("some plain data\n")
	plainPath := filepath.Join(t.TempDir(), "plain.txt")
	require.NoError(t, os.WriteFile(plainPath, plainData, 0o644), "could not save plain file")

	t.Run("rejects symlink when symlinks are disabled", func(t *testing.T) {
		linkPath := filepath.Join(t.TempDir(), "link.log")
		require.NoError(t, os.Symlink(plainPath, linkPath))

		inp := filestream{
			compression:     CompressionNone,
			encodingFactory: encoding.Plain,
			readerConfig:    readerConfig{BufferSize: 32},
			symlinks:        false,
		}

		f, _, _, err := inp.openFile(log, linkPath, 0, nil)
		assert.Nil(t, f, "file handle must be nil when symlink is rejected")
		assert.ErrorContains(
			t,
			err,
			"symlinks are disabled",
			"openFile must reject symlinks when disabled",
		)
	})

	t.Run("rejects file when target changed after scan", func(t *testing.T) {
		otherPath := filepath.Join(t.TempDir(), "other.log")
		require.NoError(t, os.WriteFile(otherPath, plainData, 0o644))
		otherFi, err := os.Stat(otherPath)
		require.NoError(t, err)

		inp := filestream{
			compression:     CompressionNone,
			encodingFactory: encoding.Plain,
			readerConfig:    readerConfig{BufferSize: 32},
		}

		f, _, _, err := inp.openFile(
			log,
			plainPath,
			0,
			file.ExtendFileInfo(otherFi),
		)
		assert.Nil(t, f, "file handle must be nil when identity does not match")
		assert.ErrorContains(
			t,
			err,
			"changed since it was scanned",
			"openFile must reject a file whose identity differs from scan time",
		)
	})
}

func TestCanDeleteFile_SymlinkAndIdentityChecks(t *testing.T) {
	log := logp.NewNopLogger()
	content := []byte("some log data\n")

	t.Run("allows deletion when file identity and resolved path match", func(t *testing.T) {
		filePath := filepath.Join(t.TempDir(), "app.log")
		require.NoError(t, os.WriteFile(filePath, content, 0o644))

		openFi, err := os.Stat(filePath)
		require.NoError(t, err)
		resolvedPath, err := filepath.EvalSymlinks(filePath)
		require.NoError(t, err)

		canDelete, err := canDeleteFile(
			log,
			filePath,
			int64(len(content)),
			openFi,
			resolvedPath,
			os.Stat,
		)
		require.NoError(t, err)
		assert.True(t, canDelete, "canDeleteFile must return true when identity and path match")
	})

	t.Run("refuses deletion when file was replaced with another file of same size", func(t *testing.T) {
		dir := t.TempDir()
		filePath := filepath.Join(dir, "app.log")
		otherPath := filepath.Join(dir, "other.log")
		require.NoError(t, os.WriteFile(filePath, content, 0o644))
		require.NoError(t, os.WriteFile(otherPath, content, 0o644))

		otherFi, err := os.Stat(otherPath)
		require.NoError(t, err)
		resolvedPath, err := filepath.EvalSymlinks(filePath)
		require.NoError(t, err)

		canDelete, err := canDeleteFile(
			log,
			filePath,
			int64(len(content)),
			otherFi,
			resolvedPath,
			os.Stat,
		)
		require.NoError(t, err)
		assert.False(
			t,
			canDelete,
			"canDeleteFile must return false when file identity differs from open file",
		)
	})

	t.Run("refuses deletion when parent directory is replaced with symlink", func(t *testing.T) {
		baseDir := t.TempDir()
		subDir := filepath.Join(baseDir, "sub")
		require.NoError(t, os.MkdirAll(subDir, 0o700))

		filePath := filepath.Join(subDir, "app.log")
		require.NoError(t, os.WriteFile(filePath, content, 0o644))

		openFi, err := os.Stat(filePath)
		require.NoError(t, err)
		resolvedPath, err := filepath.EvalSymlinks(filePath)
		require.NoError(t, err)

		// Rename subDir to targetDir and replace subDir with a symlink to
		// targetDir so the file keeps the same inode (passing os.SameFile)
		// while its resolved path changes.
		targetDir := filepath.Join(baseDir, "target")
		require.NoError(t, os.Rename(subDir, targetDir))
		require.NoError(t, os.Symlink(targetDir, subDir))

		canDelete, err := canDeleteFile(
			log,
			filePath,
			int64(len(content)),
			openFi,
			resolvedPath,
			os.Stat,
		)
		require.NoError(t, err)
		assert.False(
			t,
			canDelete,
			"canDeleteFile must return false when resolved path changed via directory symlink",
		)
	})
}

// runFilestreamBenchmark runs the entire filestream input with the in-memory registry and the test pipeline.
// `testID` must be unique for each test run
// `cfg` must be a valid YAML string containing valid filestream configuration
// `expEventCount` is an expected amount of produced events
func runFilestreamBenchmark(b *testing.B, logger *logp.Logger, testID string, cfg string, expEventCount int) {
	b.Helper()
	// we don't include initialization in the benchmark time
	b.StopTimer()
	runner := createFilestreamTestRunner(b, logger, testID, cfg, int64(expEventCount), false)
	// this is where the benchmark actually starts
	b.StartTimer()
	_ = runner(b)
}

// createFilestreamTestRunner can be used for both benchmarks and regular tests to run a filestream input
// with the given configuration and event limit.
// `testID` must be unique for each test run
// `cfg` must be a valid YAML string containing valid filestream configuration
// `eventLimit` is an amount of produced events after which the filestream will shut down
// `collectEvents` if `true` the runner will return a list of all events produced by the filestream input.
// Events should not be collected in benchmarks due to high extra costs of using the channel.
//
// returns a runner function that returns produced events.
func createFilestreamTestRunner(tb testing.TB, logger *logp.Logger, testID string, cfg string, eventLimit int64, collectEvents bool) func(t testing.TB) []beat.Event {
	c, err := conf.NewConfigWithYAML([]byte(cfg), cfg)
	require.NoError(tb, err)

	p := Plugin(logger, createTestStore(tb))
	//nolint:errcheck // It's a test, let it panic if the casting fails
	tb.Cleanup(p.Manager.(*filestreamInputManager).Close)
	input, err := p.Manager.Create(c)
	require.NoError(tb, err)

	ctx, cancel := context.WithCancel(tb.Context())
	v2ctx := v2.Context{
		ID:              testID,
		IDWithoutName:   testID,
		Name:            "filestream-test",
		Agent:           beat.Info{},
		Cancelation:     ctx,
		MetricsRegistry: monitoring.NewRegistry(),
		Logger:          logger,
	}

	var out []beat.Event
	if collectEvents {
		out = make([]beat.Event, 0, eventLimit)
	}
	connector, events := newTestPipeline(tb, logger, eventLimit, collectEvents)
	go func() {
		defer cancel()
		for event := range events {
			out = append(out, event)
		}
	}()

	return func(t testing.TB) []beat.Event {
		defer func() { require.NoError(t, connector.Close(), "failed closing the test pipeline") }()
		err := input.Run(v2ctx, connector)
		require.NoError(t, err, "filestream input failed")
		return out
	}
}

func generateFile(t testing.TB, dir string, lineCount int) string {
	t.Helper()
	file, err := os.CreateTemp(dir, "*")
	require.NoError(t, err)
	filename := file.Name()
	for i := range lineCount {
		fmt.Fprintf(file, "rather mediocre log line message in %s - %d\n", filename, i)
	}
	err = file.Close()
	require.NoError(t, err)
	return filename
}

func createTestStore(t testing.TB) statestore.States {
	return &testStore{registry: statestore.NewRegistry(storetest.NewMemoryStoreBackend())}
}

var _ statestore.States = (*testStore)(nil)

type testStore struct {
	registry *statestore.Registry
}

func (s *testStore) Close() {
	s.registry.Close()
}

func (s *testStore) StoreFor(_, _ string) (*statestore.Store, error) {
	return s.registry.Get("filestream-benchmark")
}

func (s *testStore) StoreKey(_, _ string) string {
	return fmt.Sprintf("test:%p", s.registry)
}

func (s *testStore) CleanupInterval() time.Duration {
	return time.Second
}

func newTestPipeline(t testing.TB, logger *logp.Logger, eventLimit int64, collectEvents bool) (p *testPipeline, out <-chan beat.Event) {
	support, err := processing.MakeDefaultSupport(true, nil)(beat.Info{Logger: logger}, logger, conf.NewConfig())
	require.NoError(t, err, "failed building the event processing support")

	var chBuf int64
	if collectEvents {
		chBuf = eventLimit
	}
	ch := make(chan beat.Event, chBuf)
	p = &testPipeline{out: ch, collect: collectEvents, support: support}
	p.limit.Store(eventLimit)
	p.ConnectFunc = func(cfg beat.ClientConfig) (beat.Client, error) {
		procs, err := support.Create(cfg.Processing, false)
		if err != nil {
			return nil, err
		}
		return &publishertest.FakeClient{
			PublishFunc: func(event beat.Event) {
				processed, err := procs.Run(&event)
				if !assert.NoError(t, err, "event processing failed") {
					return
				}
				if processed != nil {
					p.publish(*processed)
				}
			},
			CloseFunc: func() error {
				return processors.Close(procs)
			},
		}, nil
	}
	return p, ch
}

type testPipeline struct {
	publishertest.FakeConnector
	limit   atomic.Int64
	mu      sync.Mutex
	out     chan beat.Event
	collect bool
	support processing.Supporter
}

func (p *testPipeline) Close() error {
	return p.support.Close()
}

func (p *testPipeline) publish(event beat.Event) {
	// Serialize collectors so the last sender cannot close out ahead of another.
	if p.collect {
		p.mu.Lock()
		defer p.mu.Unlock()
	}
	remaining := p.limit.Add(-1)
	if remaining < 0 {
		return
	}
	if p.collect {
		p.out <- event
	}
	if remaining == 0 {
		close(p.out)
	}
}
