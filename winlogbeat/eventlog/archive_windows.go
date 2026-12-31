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

package eventlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	win "github.com/elastic/beats/v7/winlogbeat/sys/wineventlog"
)

// archiveReadRetryLimit is the number of read errors at one position of an
// archive file after which the reader gives the file up.
const archiveReadRetryLimit = 3

// errArchiveRead marks an error from the read of an archive file. The runner
// opens the reader again after it, as after other recoverable errors, and
// openArchive gives the file up at archiveReadRetryLimit. Without the mark,
// an error that is not recoverable for a channel stops the input, for a file
// that the reader did not open at all before it read archive files.
var errArchiveRead = errors.New("error reading archived log file")

// archiveRead is the state of the read of one archive file.
type archiveRead struct {
	path  string // Path of the archive file.
	count int    // Number of records read from the file.
}

// readArchives returns true if the reader looks for archive files when the
// bookmark is gone from the channel.
func (l *winEventLog) readArchives() bool {
	return !l.file && !l.isForwarded() && l.config.XMLQuery == "" &&
		(l.config.ReadArchives == nil || *l.config.ReadArchives)
}

// openArchive opens the archive file that has the record after the last read
// one, at that record. It returns false when there is no such file or when
// the file cannot be read. The caller then continues without the archive.
// skip is the path of an archive file that must not be opened, or empty.
func (l *winEventLog) openArchive(skip string) (win.EvtHandle, bool) {
	last := l.lastRead.RecordNumber
	if !l.readArchives() || last == 0 {
		return win.NilHandle, false
	}

	logFile := l.logFilePath()
	dir := filepath.Dir(logFile)
	entries, err := os.ReadDir(dir)
	if err != nil {
		l.log.Warnw("Cannot look for archived log files.",
			"path", dir,
			"error", err)
		return win.NilHandle, false
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	skipName := ""
	if skip != "" {
		skipName = filepath.Base(skip)
	}

	name, err := findArchive(
		archiveFiles(filepath.Base(logFile), names),
		l.lastRead.Timestamp,
		skipName,
		func(name string) (bool, error) {
			return archiveHasRecord(filepath.Join(dir, name), last+1)
		})
	if name == "" {
		if err != nil {
			l.log.Warnw("Cannot read archived log files.",
				"path", dir,
				"error", err)
		}
		return win.NilHandle, false
	}
	path := filepath.Join(dir, name)

	if l.archiveRetryCount >= archiveReadRetryLimit && l.archiveRetryKey == archiveRetryKey(path, last) {
		l.log.Warnw("Giving up on archived log file after repeated read errors.",
			"path", path,
			"last_record_id", last,
			"retry_count", l.archiveRetryCount,
			"retry_limit", archiveReadRetryLimit)
		return win.NilHandle, false
	}

	h, err := win.EvtQuery(0, path, archiveQueryAfter(last), win.EvtQueryFilePath|win.EvtQueryForwardDirection)
	if err != nil {
		l.log.Warnw("Cannot open archived log file.",
			"path", path,
			"error", err)
		return win.NilHandle, false
	}

	// The iterator opens the file again when it recovers from an error of
	// EvtNext. That is the same read.
	if l.archive == nil || l.archive.path != path {
		l.archive = &archiveRead{path: path}
		l.log.Infow("Reading events from archived log file.",
			"path", path,
			"first_record_id", last+1)
	}
	return h, true
}

// logFilePath returns the path of the file that backs the channel. Windows
// puts the archives of the channel in the folder of that file.
func (l *winEventLog) logFilePath() string {
	path, err := win.ChannelLogFilePath(l.channelName)
	if err == nil {
		return path
	}
	l.log.Debugw("Cannot get the log file path of the channel, using the default folder.",
		"error", err)
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		dir = filepath.Join(os.Getenv("SystemRoot"), "System32")
	}
	return filepath.Join(dir, "winevt", "Logs", defaultLogFileName(l.channelName))
}

// archiveHasRecord returns true if the archive file has the record.
func archiveHasRecord(path string, recordID uint64) (bool, error) {
	h, err := win.EvtQuery(0, path, archiveRecordQuery(recordID), win.EvtQueryFilePath|win.EvtQueryForwardDirection)
	if err != nil {
		return false, err
	}
	defer h.Close()

	handles, err := win.EventHandles(h, 1)
	if err != nil {
		if errors.Is(err, win.ERROR_NO_MORE_ITEMS) {
			return false, nil
		}
		return false, err
	}
	for _, eh := range handles {
		eh.Close()
	}
	return len(handles) > 0, nil
}

// finishArchive is called at the end of an archive file. It continues with
// the next archive file, or with the channel when no archive file has the
// next record.
func (l *winEventLog) finishArchive() error {
	finished := l.archive.path
	l.log.Infow("Finished reading archived log file.",
		"path", finished,
		"records", l.archive.count,
		"last_record_id", l.lastRead.RecordNumber)
	l.archive = nil
	if l.lastRead.RecordNumber == 0 {
		// The last event of the file was dropped after render errors and its
		// record number is not known.
		l.log.Warn("Cannot look for the next archived log file because the last record number is not known. " +
			"Continuing with the channel. Later archived log files, if there are any, are not read.")
	}

	// As in Reset: keep the batch size that the iterator reduced. It is
	// stored now, because Reset cannot read it when the code below fails
	// and leaves no iterator.
	l.batchSize = l.iterator.BatchSize()
	if err := l.iterator.Close(); err != nil {
		l.log.Debugw("Failed closing archived log file.", "error", err)
	}
	l.iterator = nil

	// The next source is opened here and not through an error and Open in
	// the runner, because the runner waits after each error. With a wait at
	// the end of each archive file, a log that Windows archives often could
	// stay ahead of the reader.
	//
	// The finished file is not a candidate. When its last event was dropped
	// with no bookmark, the position did not move and the file still has the
	// next record.
	h, ok := l.openArchive(finished)
	if !ok {
		// The record number of the last read record is kept. If the oldest
		// record of the channel is not the next one, gap detection reports
		// it, and the next Open looks for an archive file again.
		var err error
		if h, err = l.subscribeAtOldest(); err != nil {
			return err
		}
	}

	var err error
	l.iterator, err = win.NewEventIterator(
		l.log,
		win.WithSubscription(h),
		win.WithSubscriptionFactory(func() (win.EvtHandle, error) {
			return l.open(l.lastRead)
		}),
		win.WithBatchSize(l.batchSize))
	if err != nil {
		h.Close()
	}
	return err
}

// subscribeAtOldest subscribes to the channel at its oldest record.
func (l *winEventLog) subscribeAtOldest() (win.EvtHandle, error) {
	signalEvent, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		return win.NilHandle, err
	}
	defer windows.CloseHandle(signalEvent) //nolint:errcheck // This is just a resource release.

	return win.Subscribe(0, signalEvent, l.channelName, l.query, 0, win.EvtSubscribeStartAtOldestRecord)
}

// archiveReadError marks a read error as an error of the archive file and
// counts it for the current position in the file, when an archive file is
// being read. openArchive gives the file up at the limit, so that a file that
// cannot be read does not stop the read of the channel.
func (l *winEventLog) archiveReadError(err error) error {
	if l.archive == nil {
		return err
	}
	key := archiveRetryKey(l.archive.path, l.lastRead.RecordNumber)
	if key != l.archiveRetryKey {
		l.archiveRetryKey = key
		l.archiveRetryCount = 0
	}
	l.archiveRetryCount++
	return fmt.Errorf("%w %s: %w", errArchiveRead, l.archive.path, err)
}
