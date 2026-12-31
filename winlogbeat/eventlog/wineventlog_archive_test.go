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
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows/svc/eventlog"

	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/winlogbeat/checkpoint"
	"github.com/elastic/beats/v7/winlogbeat/sys/wineventlog"
)

const (
	// archiveLogSize is the smallest size that Windows accepts for a log.
	archiveLogSize = 1028 * 1024

	// archiveMessageSize makes a rollover need a few hundred events.
	archiveMessageSize = 2000

	msgArchiveOpened   = "Reading events from archived log file"
	msgArchiveFinished = "Finished reading archived log file"
	msgBookmarkGone    = "Bookmarked event not found"
	msgRecordIDGap     = "Record ID gap detected"
)

// TestReadArchives checks the read of the records that Windows moved to
// archive files. The cases use one log, because each new log is one more
// registration with the Event Log service.
func TestReadArchives(t *testing.T) {
	writer, teardown := createLog(t)
	t.Cleanup(teardown)
	archives := setArchiveMode(t, providerName)

	// The records in archive files are read in order and with no gap, and
	// then the reader continues with the channel.
	t.Run("two archive files", func(t *testing.T) {
		archives.reset(t, providerName)
		cp := readBacklog(t, writer, 5)

		// Two rollovers while the reader is stopped. The bookmark of the
		// reader is then in the first archive file.
		written := writeUntilArchived(t, writer, archives, 2)
		written += writeEvents(t, writer, 5)

		logger, logs := logptest.NewTestingLoggerWithObserver(t, "")
		log := openLogWithLogger(t, logger, &cp, map[string]any{
			"name":           providerName,
			"no_more_events": "stop",
		})
		defer log.Close()

		records := readAll(t, log)
		requireRecordIDs(t, records, cp.RecordNumber+1, written)

		assert.Len(t, logs.FilterMessageSnippet(msgArchiveOpened).All(), 2, "each archive file must be logged when it is opened")
		finished := logs.FilterMessageSnippet(msgArchiveFinished).All()
		if assert.Len(t, finished, 2, "each archive file must be logged when it is finished") {
			var fromArchives int64
			for _, entry := range finished {
				count, ok := entry.ContextMap()["records"].(int64)
				assert.True(t, ok, "the log line must have the number of records, got %T", entry.ContextMap()["records"])
				fromArchives += count
			}
			assert.Positive(t, fromArchives, "records must come from the archive files")
			assert.Less(t, fromArchives, int64(written), "the last records must come from the channel")
		}
		assert.Empty(t, logs.FilterMessageSnippet(msgBookmarkGone).All(), "no loss must be reported")
		assert.Empty(t, logs.FilterMessageSnippet(msgRecordIDGap).All(), "no gap must be found between the archive files and the channel")

		for _, r := range records {
			assert.Empty(t, r.File, "a record from an archive file is a record of the channel")
			assert.Equal(t, providerName, r.Offset.Name, "the checkpoint of a record from an archive file must be the one of the channel")
		}
	})

	// A reader that stops in the middle of an archive file continues at the
	// same place.
	t.Run("restart in an archive file", func(t *testing.T) {
		archives.reset(t, providerName)
		cp := readBacklog(t, writer, 5)
		first := cp.RecordNumber + 1
		written := writeUntilArchived(t, writer, archives, 1)
		written += writeEvents(t, writer, 5)

		const batch = 10
		config := map[string]any{
			"name":            providerName,
			"no_more_events":  "stop",
			"batch_read_size": batch,
		}
		log := openLog(t, &cp, config)
		// log is replaced below. Close the reader that is open at the end.
		defer func() { log.Close() }()

		records, err := log.Read()
		require.NoError(t, err, "the first read from the archive file must succeed")
		require.Len(t, records, batch, "the first read must return one batch")

		// Reopen without a new reader, as the runner does after a
		// recoverable error.
		require.NoError(t, log.Reset(), "reset must succeed")
		require.NoError(t, log.Open(log.Checkpoint(), nil), "reopen in the middle of the archive file must succeed")
		more, err := log.Read()
		require.NoError(t, err, "the read after the reopen must succeed")
		require.Len(t, more, batch, "the read after the reopen must return one batch")
		records = append(records, more...)

		// Restart with the saved checkpoint, as after a restart of the
		// process.
		cp = log.Checkpoint()
		require.NoError(t, log.Close(), "close must succeed")
		logger, logs := logptest.NewTestingLoggerWithObserver(t, "")
		log = openLogWithLogger(t, logger, &cp, config)
		records = append(records, readAll(t, log)...)

		requireRecordIDs(t, records, first, written)
		assert.Len(t, logs.FilterMessageSnippet(msgArchiveOpened).All(), 1, "the restart must continue in the archive file")
		assert.Empty(t, logs.FilterMessageSnippet(msgBookmarkGone).All(), "no loss must be reported")
	})

	// read_archives: false keeps the behavior from before the option: the
	// reader continues at the oldest record of the channel and logs the loss.
	t.Run("read_archives false", func(t *testing.T) {
		archives.reset(t, providerName)
		cp := readBacklog(t, writer, 5)
		written := writeUntilArchived(t, writer, archives, 1)
		written += writeEvents(t, writer, 5)

		logger, logs := logptest.NewTestingLoggerWithObserver(t, "")
		log := openLogWithLogger(t, logger, &cp, map[string]any{
			"name":           providerName,
			"no_more_events": "stop",
			"read_archives":  false,
		})
		defer log.Close()

		records := readAll(t, log)
		require.NotEmpty(t, records, "the records of the channel must be read")
		assert.Greater(t, records[0].RecordID, cp.RecordNumber+1, "the records in the archive file must not be read")
		assert.Less(t, len(records), written, "the records in the archive file must not be read")
		assert.Empty(t, logs.FilterMessageSnippet(msgArchiveOpened).All(), "no archive file must be opened")
		assert.Len(t, logs.FilterMessageSnippet(msgBookmarkGone).All(), 1, "the loss must be reported")
	})

	// The reader continues with the channel when the archive file is not
	// there.
	t.Run("archive file is gone", func(t *testing.T) {
		archives.reset(t, providerName)
		cp := readBacklog(t, writer, 5)
		writeUntilArchived(t, writer, archives, 1)
		writeEvents(t, writer, 5)
		for _, path := range archives.files(t) {
			require.NoError(t, os.Remove(path), "the test must be able to delete the archive file")
		}

		logger, logs := logptest.NewTestingLoggerWithObserver(t, "")
		log := openLogWithLogger(t, logger, &cp, map[string]any{
			"name":           providerName,
			"no_more_events": "stop",
		})
		defer log.Close()

		records := readAll(t, log)
		require.NotEmpty(t, records, "the records of the channel must be read")
		assert.Greater(t, records[0].RecordID, cp.RecordNumber+1, "the records of the deleted archive file cannot be read")
		assert.Empty(t, logs.FilterMessageSnippet(msgArchiveOpened).All(), "no archive file must be opened")
		assert.Len(t, logs.FilterMessageSnippet(msgBookmarkGone).All(), 1, "the loss must be reported")
	})

	// An archive file with repeated read errors at one position is given up,
	// and the reader continues with the channel.
	t.Run("archive file is given up", func(t *testing.T) {
		archives.reset(t, providerName)
		cp := readBacklog(t, writer, 5)
		writeUntilArchived(t, writer, archives, 1)
		writeEvents(t, writer, 5)
		paths := archives.files(t)
		require.Len(t, paths, 1, "the test needs one archive file")

		logger, logs := logptest.NewTestingLoggerWithObserver(t, "")
		cfg, err := conf.NewConfigFrom(map[string]any{"name": providerName, "no_more_events": "stop"})
		require.NoError(t, err, "the config must be valid")
		log, err := newWinEventLog(cfg, logger)
		require.NoError(t, err, "the reader must be created")
		defer log.Close()
		l, ok := log.(*winEventLog)
		require.True(t, ok, "the test needs the winEventLog implementation")

		// The state after the read of the file failed at the checkpoint as
		// many times as the limit allows.
		l.archiveRetryKey = archiveRetryKey(paths[0], cp.RecordNumber)
		l.archiveRetryCount = archiveReadRetryLimit
		require.NoError(t, log.Open(cp, monitoring.NewRegistry()), "open must succeed without the archive file")

		records := readAll(t, log)
		require.NotEmpty(t, records, "the records of the channel must be read")
		assert.Greater(t, records[0].RecordID, cp.RecordNumber+1, "the records of the archive file that was given up are not read")
		assert.Empty(t, logs.FilterMessageSnippet(msgArchiveOpened).All(), "the archive file must not be opened again")
		assert.Len(t, logs.FilterMessageSnippet("Giving up on archived log file").All(), 1, "the reader must log that it gives the file up")
		assert.Len(t, logs.FilterMessageSnippet(msgBookmarkGone).All(), 1, "the loss must be reported")
	})

	// When the reader is opened again in the middle of an archive file and
	// the file cannot be used any more, the reader must not treat the channel
	// as the archive file. The iterator opens the reader again in this way
	// when it recovers from an error of EvtNext.
	t.Run("archive file is lost during the read", func(t *testing.T) {
		archives.reset(t, providerName)
		cp := readBacklog(t, writer, 5)
		writeUntilArchived(t, writer, archives, 1)
		const afterRollover = 5
		writeEvents(t, writer, afterRollover)

		log := openLog(t, &cp, map[string]any{
			"name":            providerName,
			"no_more_events":  "stop",
			"batch_read_size": 10,
		})
		defer log.Close()
		l, ok := log.(*winEventLog)
		require.True(t, ok, "the test needs the winEventLog implementation")
		records, err := log.Read()
		require.NoError(t, err, "the first read from the archive file must succeed")
		require.NotNil(t, l.archive, "the reader must be in the archive file")

		// Stands in for a file that is gone: the next open finds no archive.
		off := false
		l.config.ReadArchives = &off
		require.NoError(t, l.iterator.Close(), "closing the iterator must succeed")
		l.iterator, err = wineventlog.NewEventIterator(
			l.log,
			wineventlog.WithSubscriptionFactory(func() (wineventlog.EvtHandle, error) {
				return l.open(l.lastRead)
			}),
			wineventlog.WithBatchSize(10))
		require.NoError(t, err, "the reader must open the channel")
		assert.Nil(t, l.archive, "the reader must know that it reads the channel")

		// The channel has the event that caused the rollover and the events
		// after it. Each one must come one time, in order.
		rest := readAll(t, log)
		require.GreaterOrEqual(t, len(rest), afterRollover, "the records of the channel must be read")
		assert.Greater(t, rest[0].RecordID, records[len(records)-1].RecordID, "the channel continues after the archive file")
		requireRecordIDs(t, rest, rest[0].RecordID, len(rest))
		last := l.lastRead.RecordNumber
		assert.Equal(t, rest[len(rest)-1].RecordID, last, "the checkpoint must be at the last record of the channel")
	})
}

func TestReadArchivesOption(t *testing.T) {
	yes, no := true, false
	tests := []struct {
		name string
		log  winEventLog
		want bool
	}{
		{name: "not set", log: winEventLog{config: config{Name: "Security"}}, want: true},
		{name: "true", log: winEventLog{config: config{Name: "Security", ReadArchives: &yes}}, want: true},
		{name: "false", log: winEventLog{config: config{Name: "Security", ReadArchives: &no}}, want: false},
		{name: "file", log: winEventLog{file: true, config: config{Name: `C:\a.evtx`}}, want: false},
		{name: "forwarded channel", log: winEventLog{config: config{Name: "ForwardedEvents"}}, want: false},
		{name: "forwarded flag", log: winEventLog{config: config{Name: "Security", Forwarded: &yes}}, want: false},
		{name: "xml_query", log: winEventLog{config: config{XMLQuery: "<QueryList></QueryList>"}}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.log.readArchives(), "readArchives for %s", tc.name)
		})
	}
}

func TestArchiveReadError(t *testing.T) {
	l := &winEventLog{}
	err := l.archiveReadError(wineventlog.ERROR_INVALID_OPERATION)
	assert.Equal(t, error(wineventlog.ERROR_INVALID_OPERATION), err, "an error of the channel must not change")
	assert.Zero(t, l.archiveRetryCount, "an error of the channel must not be counted")

	l.archive = &archiveRead{path: `C:\Archive-a.evtx`}
	l.lastRead.RecordNumber = 10
	err = l.archiveReadError(wineventlog.ERROR_INVALID_OPERATION)
	require.ErrorIs(t, err, wineventlog.ERROR_INVALID_OPERATION, "the cause must be kept")
	assert.ErrorContains(t, err, `C:\Archive-a.evtx`, "the error must name the file")
	assert.False(t, IsRecoverable(wineventlog.ERROR_INVALID_OPERATION, false), "the test needs an error that stops the read of a channel")
	assert.True(t, IsRecoverable(err, false), "an error of an archive file must not stop the input")
	_ = l.archiveReadError(wineventlog.ERROR_INVALID_OPERATION)
	assert.Equal(t, 2, l.archiveRetryCount, "errors at one position must add up")

	l.lastRead.RecordNumber = 11
	_ = l.archiveReadError(wineventlog.ERROR_INVALID_OPERATION)
	assert.Equal(t, 1, l.archiveRetryCount, "progress in the file must start the count again")

	l.archive = &archiveRead{path: `C:\Archive-b.evtx`}
	_ = l.archiveReadError(wineventlog.ERROR_INVALID_OPERATION)
	assert.Equal(t, 1, l.archiveRetryCount, "a new file must start the count again")
}

// ---- Utility Functions -----

// archiveFilesOf is the set of archive files of one log.
type archiveFilesOf struct {
	logFile string // Path of the live log file.
}

// files returns the paths of the archive files, oldest first.
func (a archiveFilesOf) files(t testing.TB) []string {
	t.Helper()
	dir := filepath.Dir(a.logFile)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err, "the test must be able to list the folder of the log file")
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	var paths []string
	for _, f := range archiveFiles(filepath.Base(a.logFile), names) {
		paths = append(paths, filepath.Join(dir, f.name))
	}
	return paths
}

// remove deletes the archive files.
func (a archiveFilesOf) remove(t testing.TB) {
	t.Helper()
	for _, path := range a.files(t) {
		if err := os.Remove(path); err != nil {
			t.Logf("failed to delete archive file %s: %v", path, err)
		}
	}
}

// reset clears the log and deletes its archive files, so that each case
// starts with an empty log and needs the same number of events for a
// rollover.
func (a archiveFilesOf) reset(t testing.TB, provider string) {
	t.Helper()
	require.NoError(t, wineventlog.EvtClearLog(wineventlog.NilHandle, provider, ""), "the test must be able to clear the log")
	a.remove(t)
	require.Empty(t, a.files(t), "an archive file from an earlier case is still there")
}

// setArchiveMode makes Windows archive the log of the provider when it is
// full, at the smallest log size. The archive files are deleted and the
// setting is removed in a clean-up of the test. The tear-down of createLog
// must be a clean-up that is registered before, so that it runs after and
// the log is still there when the setting is removed.
func setArchiveMode(t testing.TB, provider string) archiveFilesOf {
	t.Helper()

	logFile, err := wineventlog.ChannelLogFilePath(provider)
	require.NoError(t, err, "the test needs the path of the log file")
	archives := archiveFilesOf{logFile: logFile}
	// Archive files from a test run that did not clean up.
	archives.remove(t)

	wevtutil := func(args ...string) ([]byte, error) {
		// Not the context of the test: it is canceled before the clean-up.
		return exec.CommandContext(context.Background(), "wevtutil.exe", append([]string{"sl", provider}, args...)...).CombinedOutput() //nolint:gosec // No possibility of command injection.
	}
	output, err := wevtutil("/ms:"+strconv.Itoa(archiveLogSize), "/rt:true", "/ab:true")
	require.NoError(t, err, "failed to set archive mode: %s", output)
	t.Cleanup(func() {
		if output, err := wevtutil("/rt:false", "/ab:false"); err != nil {
			t.Logf("failed to remove archive mode: %v: %s", err, output)
		}
		archives.remove(t)
	})
	return archives
}

// writeEvents writes n events and returns n.
func writeEvents(t testing.TB, writer *eventlog.Log, n int) int {
	t.Helper()
	for i := range n {
		// #nosec G115 -- the event ID is in [1,1000].
		safeWriteEvent(t, writer, uint32(i%1000)+1, strconv.Itoa(i)+" "+randomSentence(archiveMessageSize))
	}
	return n
}

// writeUntilArchived writes events until the log has the wanted number of
// archive files. It returns the number of events it wrote.
func writeUntilArchived(t testing.TB, writer *eventlog.Log, archives archiveFilesOf, want int) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	var written int
	for len(archives.files(t)) < want {
		require.True(t, time.Now().Before(deadline), "Windows made %d of %d archive files after %d events", len(archives.files(t)), want, written)
		written += writeEvents(t, writer, 50)
	}
	return written
}

// readBacklog writes n events, reads all records of the channel and returns
// the checkpoint of the reader, which is then closed.
func readBacklog(t testing.TB, writer *eventlog.Log, n int) checkpoint.EventLogState {
	t.Helper()
	writeEvents(t, writer, n)
	log := openLog(t, nil, map[string]any{"name": providerName, "no_more_events": "stop"})
	records := readAll(t, log)
	require.GreaterOrEqual(t, len(records), n, "the reader must read the new events")
	cp := log.Checkpoint()
	require.NoError(t, log.Close(), "close must succeed")
	require.NotEmpty(t, cp.Bookmark, "the reader must have a bookmark")
	return cp
}

// readAll reads until the reader has no more events. The reader must have
// no_more_events: stop.
func readAll(t testing.TB, log EventLog) []Record {
	t.Helper()
	var all []Record
	for {
		records, err := log.Read()
		all = append(all, records...)
		if errors.Is(err, io.EOF) {
			return all
		}
		require.NoError(t, err, "read failed after %d records", len(all))
	}
}

// requireRecordIDs checks that the records are count records with the IDs
// first, first+1, and so on.
func requireRecordIDs(t testing.TB, records []Record, first uint64, count int) {
	t.Helper()
	require.Len(t, records, count, "all records after the checkpoint must be read")
	for i, r := range records {
		require.Equal(t, first+uint64(i), r.RecordID, "record %d of %d is out of order, or a record is missing or read two times", i, count)
	}
}
