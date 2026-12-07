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
	"io"
	"os"
	"path/filepath"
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
	"github.com/elastic/beats/v7/libbeat/reader/readfile/encoding"
	"github.com/elastic/beats/v7/libbeat/statestore"
	"github.com/elastic/beats/v7/libbeat/statestore/storetest"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/go-concert/unison"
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
		// This is the scenario the bounded-key optimization targets; the full
		// pipeline here (incl. the registry/WAL writes the key participates in)
		// is what scanner-only benchmarks miss. With -benchmem the B/op delta
		// against an unbounded-key build reflects the smaller per-cursor-update
		// WAL records.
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
prospector.scanner.fingerprint.enabled: false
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

		f, _, _, truncated, err := inp.openFile(
			log, tc.path, int64(len(plainData)*2), nil)
		require.NoError(t, err, "unexpected error")
		f.Close()

		assert.Equal(t, tc.want, truncated, tc.errMsg)
	}
}

func TestReadFromSourceUpdatesActiveOffset(t *testing.T) {
	inp := filestream{}
	metricsOffset := &atomic.Int64{}
	metricsOffset.Store(5)

	err := inp.readFromSource(
		v2.Context{Cancelation: context.Background(), Logger: logp.NewNopLogger()},
		logp.NewNopLogger(),
		&mockReader{
			resp: []readerResponse{
				{msg: "abc"},
				{msg: "de"},
			},
		},
		"test.log",
		state{Offset: 5},
		noopPublisher{},
		false,
		metricsOffset,
		loginp.NewMetrics(monitoring.NewRegistry(), logp.NewNopLogger()),
		nil,
	)

	require.NoError(t, err, "readFromSource should finish without error")
	assert.EqualValues(t, 10, metricsOffset.Load(), "active harvester offset")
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
func createFilestreamTestRunner(b testing.TB, logger *logp.Logger, testID string, cfg string, eventLimit int64, collectEvents bool) func(t testing.TB) []beat.Event {
	c, err := conf.NewConfigWithYAML([]byte(cfg), cfg)
	require.NoError(b, err)

	p := Plugin(logger, createTestStore(b))
	var group unison.TaskGroup
	require.NoError(b, p.Manager.Init(&group))
	b.Cleanup(func() {
		require.NoError(b, group.Stop())
		//nolint:errcheck // It's a test, let it panic if the casting fails
		p.Manager.(*loginp.InputManager).Close()
	})
	input, err := p.Manager.Create(c)
	require.NoError(b, err)

	ctx, cancel := context.WithCancel(b.Context())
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
	connector, events := newTestPipeline(eventLimit, collectEvents)
	go func() {
		defer cancel()
		for event := range events {
			out = append(out, event)
		}
	}()

	return func(t testing.TB) []beat.Event {
		err := input.Run(v2ctx, connector)
		require.NoError(b, err)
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

func newTestPipeline(eventLimit int64, collectEvents bool) (pc beat.PipelineConnector, out <-chan beat.Event) {
	var chBuf int64
	if collectEvents {
		chBuf = eventLimit
	}
	ch := make(chan beat.Event, chBuf)
	return &testPipeline{limit: eventLimit, out: ch, collect: collectEvents}, ch
}

type testPipeline struct {
	limit   int64
	out     chan beat.Event
	collect bool
}

func (p *testPipeline) ConnectWith(beat.ClientConfig) (beat.Client, error) {
	return p.Connect()
}
func (p *testPipeline) Connect() (beat.Client, error) {
	return &testClient{p}, nil
}

func (p *testPipeline) Disconnect(ctx context.Context) error {
	return nil
}

type testClient struct {
	testPipeline *testPipeline
}

type noopPublisher struct{}

func (noopPublisher) Publish(beat.Event, any) error {
	return nil
}

func (c *testClient) Publish(event beat.Event) {
	newLimit := atomic.AddInt64(&c.testPipeline.limit, -1)
	if newLimit < 0 {
		return
	}
	if c.testPipeline.collect {
		c.testPipeline.out <- event
	}
	if newLimit == 0 {
		close(c.testPipeline.out)
	}
}

func (c *testClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}
func (c *testClient) Close() error {
	return nil
}

// TestFilestream_handleReadError_ErrClosed verifies the contract
// handleReadError must uphold for ErrClosed: the readUntilEOF
// drain must happen *only* when the input is being cancelled. A plain
// ErrClosed from any other source (close.reader.after_interval,
// close.on_state_change.removed, close.on_state_change.renamed, explicit
// Close) must close the reader.
func TestFilestream_handleReadError_ErrClosed(t *testing.T) {
	newCtx := func(t *testing.T, cancelled bool) v2.Context {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		if cancelled {
			cancel()
		}
		return v2.Context{
			Cancelation: ctx,
			Logger:      logptest.NewTestingLogger(t, ""),
		}
	}

	metrics := newTestMetrics()

	t.Run("read_until_eof=false: always close", func(t *testing.T) {
		inp := &filestream{
			readUntilEOF: loginp.ReadUntilEOFConfig{Enabled: false},
		}
		for _, cancelled := range []bool{false, true} {
			ctx := newCtx(t, cancelled)
			gotErr, shouldContinue := inp.handleReadError(
				ctx, ErrClosed, ctx.Logger, "/path", metrics, false)
			assert.NoError(t, gotErr,
				"ErrClosed with read_until_eof=false must not propagate")
			assert.False(t, shouldContinue,
				"ErrClosed with read_until_eof=false must end the loop (cancelled=%v)",
				cancelled)
		}
	})

	t.Run("read_until_eof=true + input not cancelled: exit immediately", func(t *testing.T) {
		inp := &filestream{
			readUntilEOF: loginp.ReadUntilEOFConfig{Enabled: true},
		}
		ctx := newCtx(t, false)
		gotErr, shouldContinue := inp.handleReadError(
			ctx, ErrClosed, ctx.Logger, "/path", metrics, false)
		assert.NoError(t, gotErr,
			"ErrClosed must not propagate when input isn't closed")
		assert.False(t, shouldContinue,
			"ErrClosed with input not cancelled must close the reader")
	})

	t.Run("read_until_eof=true + input cancelled: triggers readUntilEOF", func(t *testing.T) {
		inp := &filestream{
			readUntilEOF: loginp.ReadUntilEOFConfig{Enabled: true},
		}
		ctx := newCtx(t, true)
		gotErr, shouldContinue := inp.handleReadError(
			ctx, ErrClosed, ctx.Logger, "/path", metrics, false)
		assert.NoError(t, gotErr,
			"handleReadError must return returning nil")
		assert.True(t, shouldContinue,
			"handleReadError must return true so readFromSource falls through to "+
				"the readUntilEOF block")
	})
}

// TestFilestream_handleReadError_OtherErrors ensures EOF / ErrInactive /
// ErrFileTruncate / unknown errors behave the same regardless of
// whether ctx is cancelled or read_until_eof is enabled.
func TestFilestream_handleReadError_OtherErrors(t *testing.T) {
	ctx := t.Context()
	logger := logptest.NewTestingLogger(t, "")
	metrics := newTestMetrics()

	for _, readUntilEOF := range []bool{false, true} {
		name := fmt.Sprintf("read_until_eof=%v", readUntilEOF)
		t.Run(name, func(t *testing.T) {
			inp := &filestream{
				readUntilEOF: loginp.ReadUntilEOFConfig{Enabled: readUntilEOF},
			}
			inpCtx := v2.Context{Cancelation: ctx, Logger: logger}

			t.Run("EOF", func(t *testing.T) {
				gotErr, shouldContinue := inp.handleReadError(
					inpCtx, io.EOF, logger, "/p", metrics, false)
				if readUntilEOF {
					assert.ErrorIs(t, gotErr, io.EOF,
						"read_until_eof=true: EOF must propagate so readFromSource "+
							"ends without entering readUntilEOF")
				} else {
					assert.NoError(t, gotErr)
				}
				assert.False(t, shouldContinue, "want shouldContinue == false")
			})

			t.Run("ErrInactive", func(t *testing.T) {
				gotErr, shouldContinue := inp.handleReadError(
					inpCtx, ErrInactive, logger, "/p", metrics, false)
				assert.ErrorIs(t, gotErr, ErrInactive)
				assert.False(t, shouldContinue, "want shouldContinue == false")
			})

			t.Run("ErrFileTruncate", func(t *testing.T) {
				gotErr, shouldContinue := inp.handleReadError(
					inpCtx, ErrFileTruncate, logger, "/p", metrics, false)
				assert.NoError(t, gotErr, "ErrFileTruncate shouldn't propagate")
				assert.False(t, shouldContinue, "want shouldContinue == false")
			})
		})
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

		f, _, _, _, err := inp.openFile(log, linkPath, 0, nil)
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

		f, _, _, _, err := inp.openFile(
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

type collectPublisher struct {
	messages []string
}

func (p *collectPublisher) Publish(event beat.Event, _ any) error {
	msg, err := event.Fields.GetValue("message")
	if err != nil {
		return err
	}
	if s, ok := msg.(string); ok {
		p.messages = append(p.messages, s)
	}
	return nil
}

func TestFilestream_Run_DeleteResolvedPath(t *testing.T) {
	logger := logp.NewNopLogger()
	data := []byte("a\nb\n")

	testCases := map[string]struct {
		deleteEnabled bool
		evalErr       error
		closer        closerConfig
		wantEval      bool
		wantRemoved   bool
	}{
		"skips path resolution when delete is disabled": {
			deleteEnabled: false,
			closer:        closerConfig{Reader: readerCloserConfig{OnEOF: true}},
			wantEval:      false,
			wantRemoved:   false,
		},
		"resolves path and deletes file when delete is enabled": {
			deleteEnabled: true,
			closer:        closerConfig{Reader: readerCloserConfig{OnEOF: true}},
			wantEval:      true,
			wantRemoved:   true,
		},
		"EOF skips deletion when resolved path is unavailable": {
			deleteEnabled: true,
			evalErr:       os.ErrNotExist,
			closer:        closerConfig{Reader: readerCloserConfig{OnEOF: true}},
			wantEval:      true,
			wantRemoved:   false,
		},
		"inactive file skips deletion when resolved path is unavailable": {
			deleteEnabled: true,
			evalErr:       os.ErrNotExist,
			closer: closerConfig{
				OnStateChange: stateChangeCloserConfig{
					Inactive:      10 * time.Millisecond,
					CheckInterval: 5 * time.Millisecond,
				},
			},
			wantEval:    true,
			wantRemoved: false,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			tempDir := t.TempDir()
			realDir := filepath.Join(tempDir, "real")
			require.NoError(t, os.MkdirAll(realDir, 0o700), "must create real dir")

			realTargetFile := filepath.Join(realDir, "target.log")
			require.NoError(
				t,
				os.WriteFile(realTargetFile, data, 0o600),
				"must write target file",
			)
			expectedResolved, err := filepath.EvalSymlinks(realTargetFile)
			require.NoError(t, err, "must resolve target file")

			linkDir := filepath.Join(tempDir, "link")
			require.NoError(
				t,
				os.Symlink(realDir, linkDir),
				"must create symlinked dir",
			)

			path := filepath.Join(linkDir, "target.log")
			fi, err := os.Stat(path)
			require.NoError(t, err, "must stat symlinked file")

			readerCfg := defaultReaderConfig()
			readerCfg.Backoff = backoffConfig{
				Init: 5 * time.Millisecond,
				Max:  10 * time.Millisecond,
			}

			var (
				evalCalled      bool
				removeCalled    bool
				gotResolvedPath string
			)
			inp := &filestream{
				symlinks:        true,
				readerConfig:    readerCfg,
				encodingFactory: encoding.Plain,
				compression:     CompressionNone,
				closerConfig:    tc.closer,
				deleterConfig: deleterConfig{
					Enabled:      tc.deleteEnabled,
					retryBackoff: 10 * time.Millisecond,
				},
				scannerCheckInterval: 10 * time.Millisecond,
				waitGracePeriodFn: func(
					ctx v2.Context,
					log *logp.Logger,
					cursor loginp.Cursor,
					p string,
					gracePeriod, checkInterval time.Duration,
					openFi os.FileInfo,
					resolvedPath string,
					statFn func(string) (os.FileInfo, error),
				) (bool, error) {
					gotResolvedPath = resolvedPath
					return waitGracePeriod(
						ctx,
						log,
						cursor,
						p,
						gracePeriod,
						checkInterval,
						openFi,
						resolvedPath,
						statFn,
					)
				},
				tickFn: time.Tick,
				removeFn: func(p string) error {
					removeCalled = true
					return os.Remove(p)
				},
				statFn: os.Stat,
				evalSymlinksFn: func(p string) (string, error) {
					evalCalled = true
					if tc.evalErr != nil {
						return "", tc.evalErr
					}
					return filepath.EvalSymlinks(p)
				},
			}

			pub := &collectPublisher{}
			v2Ctx := v2.Context{
				ID:          t.Name(),
				Cancelation: t.Context(),
				Logger:      logger,
			}
			// truncated: true starts reading at offset 0 while keeping the test
			// cursor offset at len(data) for deleteFile size verification.
			fs := fileSource{
				fileID:    "test-file",
				newPath:   path,
				truncated: true,
				desc:      loginp.FileDescriptor{Info: file.ExtendFileInfo(fi)},
			}
			cur := loginp.NewCursorForTest(path, int64(len(data)), -1)

			err = inp.Run(v2Ctx, fs, "src-1", cur, pub, newTestMetrics())
			require.NoError(t, err, "Run must succeed")
			assert.Equal(
				t,
				[]string{"a", "b"},
				pub.messages,
				"all lines must be published",
			)
			assert.Equal(
				t,
				tc.wantEval,
				evalCalled,
				"unexpected evalSymlinksFn call state",
			)
			assert.Equal(
				t,
				tc.wantRemoved,
				removeCalled,
				"unexpected removeFn call state",
			)
			if tc.wantRemoved {
				assert.Equal(
					t,
					expectedResolved,
					gotResolvedPath,
					"resolvedPath passed to waitGracePeriod must match target",
				)
			}
		})
	}
}
