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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"golang.org/x/text/transform"

	inputfile "github.com/elastic/beats/v7/filebeat/input/file"
	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	input "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/common/cleanup"
	"github.com/elastic/beats/v7/libbeat/common/file"
	"github.com/elastic/beats/v7/libbeat/common/match"
	"github.com/elastic/beats/v7/libbeat/feature"
	"github.com/elastic/beats/v7/libbeat/reader"
	"github.com/elastic/beats/v7/libbeat/reader/debug"
	"github.com/elastic/beats/v7/libbeat/reader/parser"
	"github.com/elastic/beats/v7/libbeat/reader/readfile"
	"github.com/elastic/beats/v7/libbeat/reader/readfile/encoding"
	"github.com/elastic/beats/v7/libbeat/statestore"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/go-concert/ctxtool"
)

const pluginName = "filestream"

type state struct {
	Offset int64 `json:"offset" struct:"offset"`
	EOF    bool  `json:"eof" struct:"eof"`
}

type fileMeta struct {
	Source         string `json:"source" struct:"source"`
	IdentifierName string `json:"identifier_name" struct:"identifier_name"`
	FingerprintLen int64  `json:"fingerprint_len,omitempty" struct:"fingerprint_len,omitempty"`
}

// filestream is the input for reading from files which
// are actively written by other applications.
type filestream struct {
	readerConfig              readerConfig
	encodingFactory           encoding.EncodingFactory
	closerConfig              closerConfig
	deleterConfig             deleterConfig
	parsers                   parser.Config
	takeOver                  loginp.TakeOverConfig
	scannerCheckInterval      time.Duration
	readUntilEOF              loginp.ReadUntilEOFConfig
	compression               string
	includeFileOwnerName      bool
	includeFileOwnerGroupName bool
	includeFileFingerprint    bool
	hasLineFilter             bool
	symlinks                  bool

	// Function references for testing
	waitGracePeriodFn func(
		ctx input.Context,
		logger *logp.Logger,
		cursor loginp.Cursor,
		path string,
		gracePeriod, checkInterval time.Duration,
		openFi os.FileInfo,
		resolvedPath string,
		statFn func(string) (os.FileInfo, error),
	) (bool, error)
	tickFn         func(time.Duration) <-chan time.Time
	removeFn       func(string) error
	statFn         func(string) (os.FileInfo, error)
	evalSymlinksFn func(string) (string, error)
}

// Plugin creates a new filestream input plugin for creating a stateful input.
func Plugin(log *logp.Logger, store statestore.States) input.Plugin {
	return input.Plugin{
		Name:       pluginName,
		Stability:  feature.Stable,
		Deprecated: false,
		Info:       "filestream input",
		Doc:        "The filestream input collects logs from the local filestream service",
		Manager: &loginp.InputManager{
			Logger:              log,
			StateStore:          store,
			Type:                pluginName,
			Configure:           configure,
			DefaultCleanTimeout: -1,
		},
	}
}

func configure(
	cfg *conf.C,
	log *logp.Logger,
	src *loginp.SourceIdentifier) (loginp.Prospector, loginp.Harvester, error) {

	c := defaultConfig()
	if err := cfg.Unpack(&c); err != nil {
		return nil, nil, err
	}

	if err := normalizeConfig(cfg, &c); err != nil {
		return nil, nil, err
	}

	// zero must also disable clean_inactive, see:
	// https://github.com/elastic/beats/issues/45601
	// for more details. At the same time we need to allow
	// users to keep the old behaviour.
	if !c.LegacyCleanInactive && c.CleanInactive == 0 {
		c.CleanInactive = -1
	}

	// log warning if deprecated params are set
	c.checkUnsupportedParams(log)

	c.TakeOver.LogWarnings(log)

	prospector, err := newProspector(c, log, src)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot create prospector: %w", err)
	}

	encodingFactory, ok := encoding.FindEncoding(c.Reader.Encoding)
	if !ok || encodingFactory == nil {
		return nil, nil, fmt.Errorf("unknown encoding('%v')", c.Reader.Encoding)
	}

	filestream := &filestream{
		readerConfig:              c.Reader,
		encodingFactory:           encodingFactory,
		closerConfig:              c.Close,
		readUntilEOF:              c.ReadUntilEOF,
		parsers:                   c.Reader.Parsers,
		takeOver:                  c.TakeOver,
		compression:               c.Compression,
		includeFileOwnerName:      c.IncludeFileOwnerName,
		includeFileOwnerGroupName: c.IncludeFileOwnerGroupName,
		includeFileFingerprint:    c.IncludeFileFingerprint,
		hasLineFilter:             len(c.Reader.IncludeLines) > 0 || len(c.Reader.ExcludeLines) > 0,
		symlinks:                  c.FileWatcher.Scanner.Symlinks,
		deleterConfig:             c.Delete,
		waitGracePeriodFn:         waitGracePeriod,
		tickFn:                    time.Tick,
		removeFn:                  os.Remove,
		statFn:                    os.Stat,
		evalSymlinksFn:            filepath.EvalSymlinks,
	}

	// Read the scan interval from the prospector so we can use during the
	// grace period of the delete
	filestream.scannerCheckInterval = c.FileWatcher.Interval

	return prospector, filestream, nil
}

// normalizeConfig reconciles filestream defaults with file_identity semantics.
// In 9.x, scanner fingerprinting defaults to enabled, but non-fingerprint
// identities should turn it off unless the user explicitly sets it.
//
// For the fingerprint identity it reads the user-facing
// `file_identity.fingerprint.growing` flag — the only public knob for growing
// mode — and propagates it to the scanner's fingerprint config so the
// scanner-side computation honours growing mode. Any value set under
// `prospector.scanner.fingerprint.growing` in YAML is silently ignored.
//
// When file_identity is omitted, the default identity is the fingerprint
// identity (see newFileIdentifier), so the same growing default is applied.
func normalizeConfig(cfg *conf.C, c *config) error {
	if c.FileIdentity == nil {
		// Default (no file_identity): the fingerprint identity is used, so
		// apply its growing default just like the explicit branch below.
		c.FileWatcher.Scanner.Fingerprint.Growing = defaultFingerprintIdentityConfig().Growing
		return nil
	}

	name := c.FileIdentity.Name()
	if name == fingerprintName {
		fingerprintCfg := defaultFingerprintIdentityConfig()
		if sub := c.FileIdentity.Config(); sub != nil {
			if err := sub.Unpack(&fingerprintCfg); err != nil {
				return fmt.Errorf("cannot read 'file_identity.fingerprint' config: %w", err)
			}
		}
		// file_identity.fingerprint is the ONLY user-facing config for
		// growing mode. Propagate to the scanner config.
		c.FileWatcher.Scanner.Fingerprint.Growing = fingerprintCfg.Growing
		return nil
	}

	hasScannerFingerprint, err := cfg.Has("prospector.scanner.fingerprint.enabled", -1)
	if err != nil {
		return fmt.Errorf("cannot read 'prospector.scanner.fingerprint.enabled': %w", err)
	}
	if !hasScannerFingerprint {
		c.FileWatcher.Scanner.Fingerprint.Enabled = false
	}

	return nil
}

func (inp *filestream) Name() string { return pluginName }

func (inp *filestream) Test(src loginp.Source, ctx input.TestContext) error {
	fs, ok := src.(fileSource)
	if !ok {
		return fmt.Errorf("not file source")
	}

	reader, _, _, _, err := inp.open(ctx.Logger, ctx.Cancelation, fs, 0)
	if err != nil {
		return err
	}
	return reader.Close()
}

func (inp *filestream) Run(
	ctx input.Context,
	src loginp.Source,
	sourceID string,
	cursor loginp.Cursor,
	publisher loginp.Publisher,
	metrics *loginp.Metrics) error {
	fs, ok := src.(fileSource)
	if !ok {
		return fmt.Errorf("not file source")
	}

	state := initState(ctx.Logger, cursor, fs)
	if state.EOF {
		// TODO: change it to debug once GZIP isn't experimental anymore.
		ctx.Logger.Infof("GZIP file already read to EOF, not reading it again, file name '%s'",
			fs.newPath)
		return nil
	}

	// The reader is tied to ctx.Cancelation so it exits promptly on shutdown
	// (upstream behavior). When read_until_eof is enabled, it "resets" the
	// reader via startReadUntilEOF by swapping in a fresh, read_until_eof-scoped
	// context so the drain read can proceed past ctx.Cancelation.
	r, openFi, startReadUntilEOF, truncated, err := inp.open(ctx.Logger, ctx.Cancelation, fs, state.Offset)
	if err != nil {
		ctx.Logger.Errorf("File could not be opened for reading: %v", err)
		return err
	}

	// Only resolve the path when deletion is enabled, since resolvedPath is used
	// solely by canDeleteFile to verify the target has not changed before
	// removal. If resolution fails (for example, the file was rotated or unlinked
	// right after open), keep harvesting the open handle and disable deletion for
	// this harvester run.
	var resolvedPath string
	if inp.deleterConfig.Enabled {
		resolved, err := inp.evalSymlinksFn(fs.newPath)
		if err != nil {
			ctx.Logger.Warnf("cannot resolve path %q for deletion; disabling delete for this harvester: %v", fs.newPath, err)
		} else {
			resolvedPath = resolved
		}
	}

	if truncated {
		state.Offset = 0
	}

	var metricsOffset *atomic.Int64
	if !fs.desc.GZIP {
		var cleanupActiveOffset func()
		metricsOffset, cleanupActiveOffset = metrics.RegisterHarvesterOffset(sourceID, state.Offset)
		defer cleanupActiveOffset()
	}

	metrics.FilesActive.Inc()
	metrics.HarvesterRunning.Inc()
	defer metrics.FilesActive.Dec()
	defer metrics.HarvesterRunning.Dec()
	if fs.desc.GZIP {
		metrics.FilesGZIPActive.Inc()
		metrics.HarvesterGZIPRunning.Inc()
		defer metrics.FilesGZIPActive.Dec()
		defer metrics.HarvesterGZIPRunning.Dec()
	}

	defer func() {
		ctx.Logger.Debug("Closing reader of filestream")
		if err := r.Close(); err != nil {
			ctx.Logger.Errorf("Error stopping filestream reader: %v", err)
		}
	}()

	// The caller of Run already reports the error and filters out errors that
	// must not be reported, like 'context cancelled'.
	err = inp.readFromSource(
		ctx, ctx.Logger, r, fs.newPath, state, publisher, fs.desc.GZIP, metricsOffset, metrics,
		startReadUntilEOF)
	if err != nil {
		// First handle actual errors
		if !errors.Is(err, io.EOF) && !errors.Is(err, ErrInactive) {
			return fmt.Errorf("error reading from source: %w", err)
		}

		if inp.deleterConfig.Enabled && resolvedPath != "" {
			if err := inp.deleteFile(ctx, ctx.Logger, cursor, fs.newPath, openFi, resolvedPath); err != nil {
				return fmt.Errorf("cannot remove file '%s': %w", fs.newPath, err)
			}
		}
	}

	return nil
}

func (inp *filestream) deleteFile(
	ctx input.Context,
	logger *logp.Logger,
	cursor loginp.Cursor,
	path string,
	openFi os.FileInfo,
	resolvedPath string,
) error {
	// We can only try deleting the file if all events have been published.
	// There are some cases when not all events have been published:
	//   - The output is a little behind the input
	//   - Filebeat is experiencing back pressure
	//   - The output is down
	// If not all events have been published, return so the harvester
	// can close. It will be recreated in the next scan.
	if !cursor.AllEventsPublished() {
		logger.Debugf(
			"not all events from '%s' have been published, "+
				"closing harvester",
			path)
		return nil
	}
	logger.Infof(
		"all events from '%s' have been published, waiting for %s grace period",
		path, inp.deleterConfig.GracePeriod.String())

	st := state{}
	if err := cursor.Unpack(&st); err != nil {
		return fmt.Errorf("cannot unpack cursor from '%s' to read offset: %w", path, err)
	}

	canRemove, err := inp.waitGracePeriodFn(
		ctx,
		logger,
		cursor,
		path,
		inp.deleterConfig.GracePeriod,
		inp.scannerCheckInterval,
		openFi,
		resolvedPath,
		inp.statFn,
	)
	if err != nil {
		return err
	}

	if !canRemove {
		return nil
	}

	if err := inp.removeFn(path); err != nil {
		// The first try at removing the file failed,
		// retry with a constant backoff
		lastErr := err

		tickerChan := inp.tickFn(inp.deleterConfig.retryBackoff)

		retries := 0
		for retries < inp.deleterConfig.retries {
			logger.Errorf(
				"could not remove '%s', retrying in 2s. Error: %s",
				path,
				lastErr,
			)

			select {
			case <-ctx.Cancelation.Done():
				return ctx.Cancelation.Err()

			case <-tickerChan:
				retries++
				ok, err := canDeleteFile(logger, path, st.Offset, openFi, resolvedPath, inp.statFn)
				if err != nil {
					lastErr = err
					break
				}
				if !ok {
					return nil
				}
				err = inp.removeFn(path)
				if err == nil {
					logger.Infof("'%s' removed", path)
					return nil
				}
				if errors.Is(err, os.ErrNotExist) {
					logger.Infof("'%s' was removed by an external process", path)
					return nil
				}

				lastErr = err
			}
		}

		return fmt.Errorf(
			"cannot remove '%s' after %d retries. Last error: %w",
			path,
			retries,
			lastErr)
	}

	logger.Infof("'%s' removed", path)
	return nil
}

// waitGracePeriod waits for the delete grace period while monitoring the file
// for any changes, if the file changes or any error is encountered, false
// is returned. True is only returned if the grace period expires with
// no error and no context cancellation.
func waitGracePeriod(
	ctx input.Context,
	logger *logp.Logger,
	cursor loginp.Cursor,
	path string,
	gracePeriod, checkInterval time.Duration,
	openFi os.FileInfo,
	resolvedPath string,
	statFn func(string) (os.FileInfo, error),
) (bool, error) {
	// Check if file grows during the grace period
	// We know all events have been published because cursor.AllEventsPublished
	// returns is true (it is called by deleteFile), so we can get the offset
	// from the cursor and compare it with the file size.
	st := state{}
	if err := cursor.Unpack(&st); err != nil {
		return false, fmt.Errorf("cannot unpack cursor from '%s' to read offset: %w",
			path,
			err)
	}

	if gracePeriod > 0 {
		graceTimerChan := time.After(gracePeriod)
		checkIntervalTickerChan := time.Tick(checkInterval)
		// Wait for the grace period or for the context to be cancelled
	LOOP:
		for {
			select {
			case <-ctx.Cancelation.Done():
				return false, ctx.Cancelation.Err()
			case <-checkIntervalTickerChan:
				canDelete, err := canDeleteFile(logger, path, st.Offset, openFi, resolvedPath, statFn)
				if !canDelete || err != nil {
					return false, err
				}
			case <-graceTimerChan:
				break LOOP
			}
		}
	}

	return canDeleteFile(logger, path, st.Offset, openFi, resolvedPath, statFn)
}

// canDeleteFile returns true if the file size and identity have not changed and
// the file can be removed. If the file does not exist, false is returned.
// If there is an error reading the file size, false and an error are returned.
func canDeleteFile(
	logger *logp.Logger,
	path string,
	expectedSize int64,
	openFi os.FileInfo,
	resolvedPath string,
	statFn func(string) (os.FileInfo, error),
) (bool, error) {

	stat, err := statFn(path)
	if err != nil {
		// If the file does not exist any more, return false
		// (do not delete) and no error.
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		// Return the error and cause the harvester to close
		return false, fmt.Errorf("cannot stat '%s': %w", path, err)
	}

	if !os.SameFile(openFi, stat) {
		logger.Warnf("'%s' was replaced, won't remove. Closing harvester", path)
		return false, nil
	}

	currentResolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("cannot resolve '%s': %w", path, err)
	}
	if currentResolved != resolvedPath {
		logger.Warnf(
			"'%s' resolved path changed from '%s' to '%s', won't remove. Closing harvester",
			path,
			resolvedPath,
			currentResolved,
		)
		return false, nil
	}

	// If the file has been written to, close the harvester so the filewatcher
	// can start a new one
	if stat.Size() != expectedSize {
		logger.Debugf("'%s' was updated, won't remove. Closing harvester", path)
		return false, nil
	}

	return true, nil
}

func initState(log *logp.Logger, c loginp.Cursor, s fileSource) state {
	var state state
	if c.IsNew() || s.truncated {
		return state
	}

	err := c.Unpack(&state)
	if err != nil {
		log.Error("Cannot serialize cursor data into file state: %+v", err)
	}

	return state
}

func (inp *filestream) open(
	log *logp.Logger,
	canceler input.Canceler,
	fs fileSource,
	offset int64,
) (reader.Reader, os.FileInfo, func(ctxtool.CancelContext), bool, error) {

	f, openFi, encoding, truncated, err := inp.openFile(log, fs.newPath, offset, fs.desc.Info)
	if err != nil {
		return nil, nil, nil, truncated, err
	}

	if truncated {
		offset = 0
	}

	ok := false // used for cleanup
	defer cleanup.IfNot(&ok, cleanup.IgnoreError(f.Close))

	log.Debug("newLogFileReader with config.MaxBytes:", inp.readerConfig.MaxBytes)

	// if the file is archived, it means that it is not going to be updated in the future
	// thus, when EOF is reached, it can be closed
	closerCfg := inp.closerConfig
	if fs.archived && !inp.closerConfig.Reader.OnEOF {
		closerCfg = closerConfig{
			Reader: readerCloserConfig{
				OnEOF:         true,
				AfterInterval: inp.closerConfig.Reader.AfterInterval,
			},
			OnStateChange: inp.closerConfig.OnStateChange,
		}
	}
	// NewLineReader uses additional buffering to deal with encoding and testing
	// for new lines in input stream. Simple 8-bit based encodings, or plain
	// don't require 'complicated' logic.
	logReader, startReadUntilEOF, err := newFileReader(
		log, canceler, f, inp.readerConfig, closerCfg, inp.readUntilEOF.Enabled)
	if err != nil {
		return nil, nil, nil, truncated, err
	}

	dbgReader, err := debug.AppendReaders(logReader, log)
	if err != nil {
		return nil, nil, nil, truncated, err
	}

	// Configure MaxBytes limit for EncodeReader as multiplied by 4
	// for the worst case scenario where incoming UTF32 charchers are decoded to the single byte UTF-8 characters.
	// This limit serves primarily to avoid memory bload or potential OOM with expectedly long lines in the file.
	// The further size limiting is performed by LimitReader at the end of the readers pipeline as needed.
	encReaderMaxBytes := inp.readerConfig.MaxBytes * 4

	var r reader.Reader
	r, err = readfile.NewEncodeReader(dbgReader, readfile.Config{
		Codec:      encoding,
		BufferSize: inp.readerConfig.BufferSize,
		Terminator: inp.readerConfig.LineTerminator,
		MaxBytes:   encReaderMaxBytes,
	}, log)
	if err != nil {
		return nil, nil, nil, truncated, err
	}

	r = readfile.NewStripNewline(r, inp.readerConfig.LineTerminator)

	// Only publish the completed SHA-256. A still-growing fingerprint's material
	// is the raw hex of the file header, not a hash, so publishing it would
	// expose file content.
	var fingerprint string
	if inp.includeFileFingerprint && fs.desc.Fingerprint.Complete() {
		fingerprint = fs.desc.Fingerprint.Sum
	}
	r = readfile.NewFilemeta(r, fs.newPath, fs.desc.Info, inp.includeFileOwnerName, inp.includeFileOwnerGroupName, fingerprint, offset)

	r = inp.parsers.Create(r, log)

	r = readfile.NewLimitReader(r, inp.readerConfig.MaxBytes)

	if f.IsGZIP() {
		r = NewEOFLookaheadReader(r, io.EOF)
	}

	ok = true // used for cleanup: no need to close the file
	return r, openFi, startReadUntilEOF, truncated, nil
}

// openFile opens a file and checks for the encoding. In case the encoding cannot be detected
// or the file cannot be opened because for example of failing read permissions, an error
// is returned and the harvester is closed. The file will be picked up again the next time
// the file system is scanned.
//
// openFile will also detect and handle file truncation. If a file is truncated
// then the 4th return value is true.
func (inp *filestream) openFile(
	log *logp.Logger,
	path string,
	offset int64,
	expectedInfo file.ExtendedFileInfo,
) (File, os.FileInfo, encoding.Encoding, bool, error) {
	_, isSymlink, err := inputfile.EvalSymlinkPath(path)
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("failed to evaluate symlinks for %s: %w", path, err)
	}

	if isSymlink && !inp.symlinks {
		return nil, nil, nil, false, fmt.Errorf("failed to open file %s: file is a symlink and symlinks are disabled", path)
	}

	statFi, err := os.Stat(path)
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("failed to stat file %s: %w", path, err)
	}

	// it must be checked if the file is not a named pipe before we try to open it
	// if it is a named pipe os.OpenFile fails, so there is no need to try opening it.
	if statFi.Mode()&os.ModeNamedPipe != 0 {
		return nil, nil, nil, false, fmt.Errorf("failed to open file %s, named pipes are not supported", statFi.Name())
	}

	rawFile, err := file.ReadOpen(path)
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("failed opening %s: %w", path, err)
	}

	ok := false
	defer cleanup.IfNot(&ok, cleanup.IgnoreError(rawFile.Close))

	fi, err := rawFile.Stat()
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("failed to stat source file %s: %w", path, err)
	}

	if !os.SameFile(statFi, fi) {
		return nil, nil, nil, false, fmt.Errorf("file %s changed while opening", path)
	}

	if expectedInfo != nil {
		if expectedOS := expectedInfo.GetOSState(); expectedOS != (file.StateOS{}) && !expectedOS.IsSame(file.GetOSState(fi)) {
			return nil, nil, nil, false, fmt.Errorf("file %s changed since it was scanned", path)
		}
	}

	err = checkFileBeforeOpening(fi)
	if err != nil {
		return nil, nil, nil, false, err
	}

	f, err := inp.newFile(rawFile)
	if err != nil {
		return nil, nil, nil, false,
			fmt.Errorf("failed to create a File from an os.File: %w", err)
	}

	truncated := false
	// GZIP files are considered static, they're not supposed to change or be
	// truncated. Also:
	//  - as the offset is tracked on the decompressed data, it's
	// expected to see offset > fi.Size()
	//  - it should not start reading GZIP files from the beginning if it
	//  already started ingesting the file.
	// The only situation a GZIP file should change is if it's still been
	// written to disk when filebeat picks it up. It should only grow, not
	// shrink.
	// Therefore, only check truncation for plain files.
	if !f.IsGZIP() && fi.Size() < offset {
		// if the file was truncated we need to reset the offset and notify
		// all callers so they can also reset their offsets
		truncated = true
		log.Infof("File was truncated. Reading file from offset 0. Path=%s", path)
		offset = 0
	}

	err = inp.initFileOffset(f, offset)
	if err != nil {
		return nil, nil, nil, truncated, err
	}

	enc, err := inp.encodingFactory(f)
	if err != nil {
		if errors.Is(err, transform.ErrShortSrc) {
			return nil, nil, nil, truncated, fmt.Errorf("initialising encoding for '%v' failed due to file being too short", f)
		}
		return nil, nil, nil, truncated, fmt.Errorf("initialising encoding for '%v' failed: %w", f, err)
	}

	ok = true // no need to close the file
	return f, fi, enc, truncated, nil
}

// newFile wraps the given os.File into an appropriate File interface implementation.
//
// The behavior depends on the compression setting:
//   - "" (none): returns a plain file reader (plainFile)
//   - "gzip": always creates a gzipSeekerReader (errors if file is not gzip)
//   - "auto": auto-detects gzip files; returns gzipSeekerReader for gzip files,
//     plainFile otherwise
//
// It returns an error if any happens.
func (inp *filestream) newFile(rawFile *os.File) (File, error) {
	switch inp.compression {
	case CompressionNone:
		return newPlainFile(rawFile), nil

	case CompressionGZIP:
		f, err := newGzipSeekerReader(rawFile, inp.readerConfig.BufferSize)
		if err != nil {
			return nil, fmt.Errorf(
				"failed to create gzip reader for %s: %w", rawFile.Name(), err)
		}
		return f, nil

	case CompressionAuto:
		isGZIP, err := IsGZIP(rawFile)
		if err != nil {
			return nil, fmt.Errorf(
				"gzip detection error on %s: %w", rawFile.Name(), err)
		}

		if !isGZIP {
			return newPlainFile(rawFile), nil
		}

		f, err := newGzipSeekerReader(rawFile, inp.readerConfig.BufferSize)
		if err != nil {
			return nil, fmt.Errorf(
				"failed to create gzip reader for %s: %w", rawFile.Name(), err)
		}
		return f, nil

	default:
		// This should not happen as validation catches invalid values
		return nil, fmt.Errorf("invalid compression mode: %q", inp.compression)
	}
}

func checkFileBeforeOpening(fi os.FileInfo) error {
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("tried to open non regular file: %q %s", fi.Mode(), fi.Name())
	}

	return nil
}

func (inp *filestream) initFileOffset(file File, offset int64) error {
	if offset > 0 {
		_, err := file.Seek(offset, io.SeekCurrent)
		return err
	}

	// get offset from file in case of encoding factory was required to read some data.
	_, err := file.Seek(0, io.SeekCurrent)
	return err
}

func (inp *filestream) readFromSource(
	ctx input.Context,
	log *logp.Logger,
	r reader.Reader,
	path string,
	s state,
	p loginp.Publisher,
	isGZIP bool,
	metricsOffset *atomic.Int64,
	metrics *loginp.Metrics,
	startReadUntilEOF func(ctxtool.CancelContext)) error {

	metrics.FilesOpened.Inc()
	metrics.HarvesterOpenFiles.Inc()
	metrics.HarvesterStarted.Inc()
	defer metrics.FilesClosed.Inc()
	defer metrics.HarvesterOpenFiles.Dec()
	defer metrics.HarvesterClosed.Inc()

	if isGZIP {
		metrics.FilesGZIPOpened.Inc()
		metrics.HarvesterOpenGZIPFiles.Inc()
		metrics.HarvesterGZIPStarted.Inc()
		defer metrics.FilesGZIPClosed.Inc()
		defer metrics.HarvesterOpenGZIPFiles.Dec()
		defer metrics.HarvesterGZIPClosed.Inc()
	}

	var err error
	for ctx.Cancelation.Err() == nil {
		err = inp.readLineFromSource(r, log, metrics, isGZIP, &s, metricsOffset, p)
		err, shouldContinue := inp.handleReadError(ctx, err, log, path, metrics, isGZIP)
		if !shouldContinue {
			return err
		}
	}

	if inp.readUntilEOF.Enabled {
		eofCtx, cancel := context.WithTimeout(
			context.Background(), inp.readUntilEOF.Timeout)
		defer cancel()
		eofCancelCtx := ctxtool.WithCancelContext(eofCtx)
		// Set the underlying logFile into close-on-EOF mode and wake any
		// in-flight backoff so the next EOF terminates this loop.
		startReadUntilEOF(eofCancelCtx)

		log.Debugf("input closing, read_until_eof enabled, waiting EOF or %s timeout, whichever happens first",
			inp.readUntilEOF.Timeout)
	LOOP:
		for eofCancelCtx.Err() == nil {
			err = inp.readLineFromSource(r, log, metrics, isGZIP, &s, metricsOffset, p)
			err, shouldContinue := inp.handleReadError(ctx, err, log, path, metrics, isGZIP)
			if errors.Is(err, io.EOF) {
				log.Debug("read_until_eof enabled, EOF reached. closing input")
				break LOOP
			}

			if !shouldContinue {
				return err
			}
		}
		if eofCancelCtx.Err() != nil {
			log.Infof("read_until_eof enabled, %s timeout reached. closing input", inp.readUntilEOF.Timeout)
		}
	}
	return nil
}

func (inp *filestream) readLineFromSource(r reader.Reader, log *logp.Logger, metrics *loginp.Metrics, isGZIP bool, s *state, metricsOffset *atomic.Int64, p loginp.Publisher) error {
	message, err := r.Next()
	if err != nil {
		return err
	}

	// state offset increase. Mutated through *s so subsequent reads in
	// readFromSource see the accumulated offset
	s.Offset += int64(message.Bytes) + int64(message.Offset)
	if metricsOffset != nil {
		metricsOffset.Store(s.Offset)
	}

	flags, err := message.Fields.GetValue("log.flags")
	if err == nil {
		if flags, ok := flags.([]string); ok {
			if slices.Contains(flags, "truncated") { //nolint:typecheck,nolintlint // linter fails to infer generics
				metrics.MessagesTruncated.Add(1)
				if isGZIP {
					// Truncation shouldn't happen for GZIP files, but as
					// there it the overall metric for filestream, this case
					// is handled for completeness.
					metrics.MessagesGZIPTruncated.Add(1)
				}
			}
		}
	}

	metrics.MessagesRead.Inc()
	if isGZIP {
		metrics.MessagesGZIPRead.Inc()
	}
	if message.IsEmpty() || (inp.hasLineFilter && inp.isDroppedLine(log, message.Content)) {
		return nil
	}

	//nolint:gosec // message.Bytes is always positive
	metrics.BytesProcessed.Add(uint64(message.Bytes))
	if isGZIP {
		//nolint:gosec // message.Bytes is always positive, no risk of overflow here
		metrics.BytesGZIPProcessed.Add(uint64(message.Bytes))
	}

	// add "take_over" tag if `take_over` is set to true
	if inp.takeOver.Enabled {
		_ = mapstr.AddTags(message.Fields, []string{"take_over"})
	}

	if isGZIP {
		if err, ok := (message.Private).(error); ok && errors.Is(err, io.EOF) {
			s.EOF = true
		}
	}
	if err := p.Publish(message.ToEvent(), *s); err != nil {
		metrics.ProcessingErrors.Inc()
		if isGZIP {
			metrics.ProcessingGZIPErrors.Inc()
		}
		return err
	}

	metrics.EventsProcessed.Inc()
	metrics.ProcessingTime.Update(time.Since(message.Ts).Nanoseconds())
	if isGZIP {
		metrics.EventsGZIPProcessed.Inc()
		metrics.ProcessingGZIPTime.Update(time.Since(message.Ts).Nanoseconds())
	}

	return nil
}

func (inp *filestream) handleReadError(
	ctx input.Context,
	err error,
	log *logp.Logger,
	path string,
	metrics *loginp.Metrics,
	isGZIP bool) (error, bool) {
	if err == nil {
		return nil, true
	}

	if errors.Is(err, ErrFileTruncate) {
		log.Infof("File was truncated, nothing to read. Path='%s'", path)
	} else if errors.Is(err, ErrClosed) {
		// Enter the readUntilEOF drain only when the input itself is being
		// cancelled: returning (nil, true) here makes readFromSource's
		// outer loop re-check ctx.Cancelation and fall through to the
		// readUntilEOF block.
		//
		// For any other source of ErrClosed — close.reader.after_interval,
		// close.on_state_change.removed, close.on_state_change.renamed, or
		// an explicit Close — the input is not shutting down and we must
		// close normally.
		if inp.readUntilEOF.Enabled && ctx.Cancelation.Err() != nil {
			return nil, true //nolint:nilerr // intentional
		}

		log.Debugf("Reader was closed. Closing. Path='%s'", path)
	} else if errors.Is(err, io.EOF) {
		log.Debugf("EOF has been reached. Closing. Path='%s'", path)
		if inp.deleterConfig.Enabled || inp.readUntilEOF.Enabled {
			return err, false
		}
	} else if errors.Is(err, ErrInactive) {
		log.Debugf("File is inactive. Closing. Path='%s'", path)
		return err, false
	} else {
		log.Errorf("Read line error: %v", err)
		metrics.ProcessingErrors.Inc()
		if isGZIP {
			metrics.ProcessingGZIPErrors.Inc()
		}
	}

	return nil, false
}

// isDroppedLine decides if the line is exported or not based on
// the include_lines and exclude_lines options.
func (inp *filestream) isDroppedLine(log *logp.Logger, line []byte) bool {
	if len(inp.readerConfig.IncludeLines) > 0 {
		if !matchAny(inp.readerConfig.IncludeLines, line) {
			if log.IsDebug() {
				log.Debugf("Drop line as it does not match any of the include patterns %s", line)
			}
			return true
		}
	}
	if len(inp.readerConfig.ExcludeLines) > 0 {
		if matchAny(inp.readerConfig.ExcludeLines, line) {
			if log.IsDebug() {
				log.Debugf("Drop line as it does match one of the exclude patterns %s", line)
			}
			return true
		}
	}

	return false
}

func matchAny(matchers []match.Matcher, text []byte) bool {
	for _, m := range matchers {
		if m.Match(text) {
			return true
		}
	}
	return false
}
