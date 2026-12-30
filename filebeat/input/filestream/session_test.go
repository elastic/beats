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
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	input "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/file"
	"github.com/elastic/beats/v7/libbeat/common/match"
	"github.com/elastic/beats/v7/libbeat/reader/readfile"
	"github.com/elastic/beats/v7/libbeat/reader/readfile/encoding"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

// --- Poll: close-on-state-change and resume/park decisions --------------

func TestHarvestSession_Poll(t *testing.T) {
	t.Run("unchanged file at EOF stays parked", func(t *testing.T) {
		s := newPollSession(t, closerConfig{}, "hello\n")
		require.Equal(t, loginp.PollPark, s.Poll())
	})

	t.Run("grown file resumes", func(t *testing.T) {
		s := newPollSession(t, closerConfig{}, "hello\n")
		s.readOffset = 0 // file has more data than we have read
		require.Equal(t, loginp.PollResume, s.Poll())
	})

	t.Run("unpublished trailing partial line still parks", func(t *testing.T) {
		s := newPollSession(t, closerConfig{}, "hello\npartial")
		s.state.Offset = int64(len("hello\n")) // only the terminated line published
		require.Equal(t, loginp.PollPark, s.Poll())
	})

	t.Run("done session closes", func(t *testing.T) {
		s := newPollSession(t, closerConfig{}, "hello\n")
		s.done = true
		require.Equal(t, loginp.PollClose, s.Poll())
	})

	t.Run("after_interval closes", func(t *testing.T) {
		closer := closerConfig{Reader: readerCloserConfig{AfterInterval: time.Nanosecond}}
		s := newPollSession(t, closer, "hello\n")
		s.openedAt = time.Now().Add(-time.Minute)
		require.Equal(t, loginp.PollClose, s.Poll())
	})

	t.Run("removed file closes", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("removing an open file is not supported on Windows; covered by the fakeFile stat subtests")
		}
		closer := closerConfig{OnStateChange: stateChangeCloserConfig{Removed: true}}
		s := newPollSession(t, closer, "hello\n")
		require.NoError(t, os.Remove(s.src.newPath))
		require.Equal(t, loginp.PollClose, s.Poll())
	})

	t.Run("renamed file closes", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("renaming an open file is not supported on Windows; covered by the fakeFile stat subtests")
		}
		closer := closerConfig{OnStateChange: stateChangeCloserConfig{Renamed: true}}
		s := newPollSession(t, closer, "hello\n")
		require.NoError(t, os.Rename(s.src.newPath, s.src.newPath+".moved"))
		require.Equal(t, loginp.PollClose, s.Poll())
	})

	t.Run("inactive file closes", func(t *testing.T) {
		closer := closerConfig{OnStateChange: stateChangeCloserConfig{Inactive: time.Minute}}
		s := newPollSession(t, closer, "hello\n")
		s.lastData = time.Now().Add(-time.Hour)
		require.Equal(t, loginp.PollClose, s.Poll())
	})

	t.Run("inactive file with delete enabled resumes for the worker to delete", func(t *testing.T) {
		closer := closerConfig{OnStateChange: stateChangeCloserConfig{Inactive: time.Minute}}
		s := newPollSession(t, closer, "hello\n")
		s.inp.deleterConfig.Enabled = true
		s.lastData = time.Now().Add(-time.Hour)
		require.Equal(t, loginp.PollResume, s.Poll())
		require.True(t, s.pendingDelete, "the session should be flagged for deletion")
	})

	t.Run("a slice cut by its budget resumes even if inactive", func(t *testing.T) {
		for name, deleteEnabled := range map[string]bool{"delete disabled": false, "delete enabled": true} {
			t.Run(name, func(t *testing.T) {
				closer := closerConfig{OnStateChange: stateChangeCloserConfig{Inactive: time.Minute}}
				s := newPollSession(t, closer, "hello\n")
				s.inp.deleterConfig.Enabled = deleteEnabled
				// The read-ahead reached EOF, but a publish blocked past both the
				// budget and the inactive timeout before the line was published.
				s.state.Offset = 0
				s.budgetCut = true
				s.lastData = time.Now().Add(-time.Hour)

				assert.Equal(t, loginp.PollResume, s.Poll(), "the lines already read must be published before the session closes")
				assert.False(t, s.pendingDelete, "the file must not be deleted before its lines are published")
			})
		}
	})

	t.Run("stat reporting not-exist closes when close.removed", func(t *testing.T) {
		s := newPollSession(t, closerConfig{OnStateChange: stateChangeCloserConfig{Removed: true}}, "x\n")
		s.file = &fakeFile{statErr: os.ErrNotExist}
		require.Equal(t, loginp.PollClose, s.Poll())
	})

	t.Run("unexpected stat error keeps the file parked", func(t *testing.T) {
		s := newPollSession(t, closerConfig{OnStateChange: stateChangeCloserConfig{Removed: true}}, "x\n")
		s.file = &fakeFile{statErr: errors.New("boom")}
		require.Equal(t, loginp.PollPark, s.Poll())
	})

	t.Run("a different file with the same identity", func(t *testing.T) {
		tests := map[string]struct {
			setup func(t *testing.T, s *harvestSession)
			want  loginp.PollResult
		}{
			"closes when the open file is removed":            {setup: removeOpenFile, want: loginp.PollClose},
			"stays parked when the open file is moved away":   {setup: moveOpenFile, want: loginp.PollPark},
			"stays parked while the open file is at its path": {want: loginp.PollPark},
			"waits for the open file's end": {setup: func(t *testing.T, s *harvestSession) {
				removeOpenFile(t, s)
				s.readOffset = 0
			}, want: loginp.PollResume},
			"waits for the lines of a slice cut by its budget": {setup: func(t *testing.T, s *harvestSession) {
				removeOpenFile(t, s)
				s.budgetCut = true
			}, want: loginp.PollResume},
			"stays parked when the scanned file was deleted": {setup: func(t *testing.T, s *harvestSession) {
				removeOpenFile(t, s)
				s.harvesterState.table.ForgetDeletedFile("id", s.harvesterState.desc.Filename)
			}, want: loginp.PollPark},
			"stays parked when following is off": {setup: func(t *testing.T, s *harvestSession) {
				removeOpenFile(t, s)
				s.inp.followReplacements = false
			}, want: loginp.PollPark},
		}
		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				s := newPollSession(t, closerConfig{}, "hello\n")
				scanIdentityIn(t, s, "hello\nworld\n")
				if tc.setup != nil {
					tc.setup(t, s)
				}

				require.Equal(t, tc.want, s.Poll())
			})
		}
	})
}

// continuationParsers joins each line that starts with whitespace to the previous line.
const continuationParsers = `
parsers:
  - multiline:
      type: pattern
      pattern: '^[[:space:]]'
      match: after`

// scanIdentityIn makes the scanner report s's identity in a different file with content.
func scanIdentityIn(t *testing.T, s *harvestSession, content string) {
	t.Helper()
	s.inp.followReplacements = true
	s.harvesterState = publishHandle(newFileStateTable(), "id", tempFileSource(t, content).desc)
	s.harvesterState.PinOSState(s.src.desc.Info.GetOSState())
}

// removeOpenFile unlinks the file s holds open, as a move or a replacement does.
func removeOpenFile(t *testing.T, s *harvestSession) {
	t.Helper()
	require.NoError(t, os.Remove(s.src.newPath), "remove the open file")
}

// moveOpenFile renames the file s holds open, as rsync --backup does.
func moveOpenFile(t *testing.T, s *harvestSession) {
	t.Helper()
	require.NoError(t, os.Rename(s.src.newPath, s.src.newPath+"~"), "move the open file")
}

// --- ReadSlice ----------------------------------------------------------

func TestHarvestSession_ReadSlice(t *testing.T) {
	t.Run("reads a file to EOF and reports done", func(t *testing.T) {
		s := newReadSession(t, closerConfig{Reader: readerCloserConfig{OnEOF: true}}, "a\nb\nc\n", 0)
		pub := &countingPublisher{}

		verdict, err := s.ReadSlice(backgroundCtx(), pub)
		require.NoError(t, err)
		require.Equal(t, loginp.SliceDone, verdict)
		require.Len(t, pub.events, 3, "all three lines should be published")
		require.Equal(t, int64(6), s.state.Offset, "offset should advance to EOF")
	})

	t.Run("a GZIP source updates the GZIP-specific metrics", func(t *testing.T) {
		s := newReadSession(t, closerConfig{Reader: readerCloserConfig{OnEOF: true}}, "a\nb\nc\n", 0)
		// Mark the source as GZIP. buildPipeline branches on the file's detected
		// compression, not on this flag, so a plain-text body still reads while
		// the GZIP metric counters are exercised.
		s.src.desc.GZIP = true
		pub := &countingPublisher{}

		verdict, err := s.ReadSlice(backgroundCtx(), pub)
		require.NoError(t, err)
		require.Equal(t, loginp.SliceDone, verdict)
		require.Len(t, pub.events, 3)

		require.Equal(t, uint64(3), s.metrics.MessagesGZIPRead.Get(), "gzip_messages_read_total")
		require.Equal(t, uint64(3), s.metrics.EventsGZIPProcessed.Get(), "gzip_events_processed_total")
		require.Positive(t, s.metrics.BytesGZIPProcessed.Get(), "gzip_bytes_processed_total")
	})

	t.Run("a trailing partial line is read but yields and then parks", func(t *testing.T) {
		content := "a\nb\npartial"
		closer := closerConfig{OnStateChange: stateChangeCloserConfig{Inactive: time.Minute}}
		s := newReadSession(t, closer, content, 0)
		pub := &countingPublisher{}

		verdict, err := s.ReadSlice(backgroundCtx(), pub)
		require.NoError(t, err)
		require.Equal(t, loginp.SliceYield, verdict)
		require.Len(t, pub.events, 2, "only the two terminated lines are published")
		require.Equal(t, int64(len("a\nb\n")), s.state.Offset, "published offset lags the partial line")
		require.Equal(t, int64(len(content)), s.readOffset, "readOffset reaches EOF including the partial line")

		require.Equal(t, loginp.PollPark, s.Poll(), "an unchanged file must park, not resume")
	})

	t.Run("a switch publishes a buffered multiline event first", func(t *testing.T) {
		content := "event1\n  cont\nevent2\n  cont\n"
		s := newReadSession(t, closerConfig{}, content, 0)
		require.NoError(t, conf.MustNewConfigFrom(continuationParsers).Unpack(&s.inp.parsers), "parsers config must unpack")
		scanIdentityIn(t, s, content+"event3\n")
		removeOpenFile(t, s)
		pub := &countingPublisher{}

		verdict, err := s.ReadSlice(backgroundCtx(), pub)
		require.NoError(t, err)
		require.Equal(t, loginp.SliceYield, verdict)
		require.Len(t, pub.events, 1, "the parser buffers event2")

		require.Equal(t, loginp.PollResume, s.Poll(), "a buffered event must be published before the switch")
		verdict, err = s.ReadSlice(backgroundCtx(), pub)
		require.NoError(t, err)
		assert.Equal(t, loginp.SliceDone, verdict, "the session ends after publishing the buffered event")
		assert.Len(t, pub.events, 2, "event2 must be published")
		assert.Equal(t, int64(len(content)), s.Offset(), "the next harvester must start after event2")
	})

	t.Run("reading filtered-out lines still counts as activity for close_inactive", func(t *testing.T) {
		s := newReadSession(t, closerConfig{Reader: readerCloserConfig{OnEOF: true}}, "drop1\ndrop2\n", 0)
		// Exclude every line, so nothing is published.
		s.inp.hasLineFilter = true
		s.inp.readerConfig.ExcludeLines = []match.Matcher{match.MustCompile("drop")}
		// Make lastData stale; reading the (dropped) lines must refresh it.
		s.lastData = time.Now().Add(-time.Hour)

		pub := &countingPublisher{}
		verdict, err := s.ReadSlice(backgroundCtx(), pub)
		require.NoError(t, err)
		require.Equal(t, loginp.SliceDone, verdict)
		require.Empty(t, pub.events, "all lines are excluded, nothing is published")
		require.WithinDuration(t, time.Now(), s.lastData, time.Minute,
			"reading filtered-out lines must refresh close_inactive activity")
	})

	t.Run("a done session reads nothing", func(t *testing.T) {
		s := newReadSession(t, closerConfig{}, "a\n", 0)
		s.done = true
		verdict, err := s.ReadSlice(backgroundCtx(), &countingPublisher{})
		require.NoError(t, err)
		require.Equal(t, loginp.SliceDone, verdict)
	})

	t.Run("a nil-file session reads nothing", func(t *testing.T) {
		s := newReadSession(t, closerConfig{}, "a\n", 0)
		s.file = nil
		verdict, err := s.ReadSlice(backgroundCtx(), &countingPublisher{})
		require.NoError(t, err)
		require.Equal(t, loginp.SliceDone, verdict)
	})

	t.Run("a cancelled context stops the read", func(t *testing.T) {
		s := newReadSession(t, closerConfig{}, "a\nb\n", 0)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		verdict, err := s.ReadSlice(input.Context{Logger: logp.NewNopLogger(), Cancelation: ctx}, &countingPublisher{})
		require.Equal(t, loginp.SliceDone, verdict)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("a publish error stops the read and is counted", func(t *testing.T) {
		s := newReadSession(t, closerConfig{Reader: readerCloserConfig{OnEOF: true}}, "a\nb\n", 0)
		pub := &countingPublisher{err: errors.New("publish failed")}
		verdict, err := s.ReadSlice(backgroundCtx(), pub)
		require.Equal(t, loginp.SliceDone, verdict)
		require.Error(t, err)
	})

	t.Run("a seek error stops the read", func(t *testing.T) {
		s := newReadSession(t, closerConfig{}, "a\n", 0)
		s.file = &fakeFile{seekErr: errors.New("seek failed")}
		verdict, err := s.ReadSlice(backgroundCtx(), &countingPublisher{})
		require.Equal(t, loginp.SliceDone, verdict)
		require.Error(t, err)
	})

	t.Run("a truncated file (offset past EOF) reports done", func(t *testing.T) {
		// Reading from an offset beyond the file size makes the reader detect
		// truncation and end the slice.
		s := newReadSession(t, closerConfig{}, "a\nb\nc\n", 100)
		verdict, err := s.ReadSlice(backgroundCtx(), &countingPublisher{})
		require.NoError(t, err)
		require.Equal(t, loginp.SliceDone, verdict)
	})

	t.Run("an unexpected read error ends the slice", func(t *testing.T) {
		s := newReadSession(t, closerConfig{}, "a\n", 0)
		s.file = &fakeFile{readFunc: func([]byte) (int, error) { return 0, errors.New("disk error") }}
		verdict, err := s.ReadSlice(backgroundCtx(), &countingPublisher{})
		require.NoError(t, err, "an unexpected read error ends the slice without surfacing the error")
		require.Equal(t, loginp.SliceDone, verdict)
	})

	t.Run("a slice budget yields before EOF even though more data remains", func(t *testing.T) {
		content := strings.Repeat("line\n", 100)
		s := newReadSession(t, closerConfig{}, content, 0)
		s.inp.sliceBudget = -time.Hour
		pub := &countingPublisher{}

		verdict, err := s.ReadSlice(backgroundCtx(), pub)
		require.NoError(t, err)
		require.Equal(t, loginp.SliceBudget, verdict,
			"a time-boxed slice with data remaining must report SliceBudget, not SliceYield or done")
		require.Empty(t, pub.events, "an already-past budget must cut the slice short before any line is read")
	})

	t.Run("a slice cut by its budget resumes on the next poll", func(t *testing.T) {
		onEOF := closerConfig{Reader: readerCloserConfig{OnEOF: true}}
		tests := []struct {
			name         string
			closer       closerConfig
			parsers      string
			content      string
			events       int
			wantRetained bool
			nextVerdict  loginp.SliceVerdict
		}{
			{
				name:        "tailing with lines left",
				content:     strings.Repeat("line\n", 100),
				events:      100,
				nextVerdict: loginp.SliceYield,
			},
			{
				name:        "close on EOF with lines left",
				closer:      onEOF,
				content:     strings.Repeat("line\n", 100),
				events:      100,
				nextVerdict: loginp.SliceDone,
			},
			{
				name:        "close on EOF after the last line",
				closer:      onEOF,
				content:     "line\n",
				events:      1,
				nextVerdict: loginp.SliceDone,
			},
			{
				name:   "close on EOF with a multiline event buffered",
				closer: onEOF,
				// Each event is complete only once the next one starts, so the parser
				// buffers an event when the budget cuts the slice.
				parsers:      continuationParsers,
				content:      strings.Repeat("event\n  continued\n", 50),
				events:       50,
				wantRetained: true,
				nextVerdict:  loginp.SliceDone,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				s := newReadSession(t, tc.closer, tc.content, 0)
				require.NoError(t, conf.MustNewConfigFrom(tc.parsers).Unpack(&s.inp.parsers), "parsers config must unpack")
				s.inp.sliceBudget = 200 * time.Millisecond
				// Each file fits in the 1 KiB read buffer, so the first read reaches
				// EOF; the first publish then outlasts the budget.
				pub := &countingPublisher{firstDelay: 300 * time.Millisecond}

				verdict, err := s.ReadSlice(backgroundCtx(), pub)
				require.NoError(t, err, "first ReadSlice")
				require.Equal(t, loginp.SliceBudget, verdict, "the budget must cut the first slice")
				assert.Len(t, pub.events, 1, "only the event published before the budget elapsed")
				assert.Equal(t, tc.wantRetained, s.pipeline != nil, "pipeline retained across the cut")
				assert.GreaterOrEqual(t, s.ReadOffset(), s.Offset(), "ReadOffset must not fall below Offset")
				assert.Equal(t, loginp.PollResume, s.Poll(), "a slice cut by its budget has not seen the end of the data")

				s.inp.sliceBudget = 0
				verdict, err = s.ReadSlice(backgroundCtx(), pub)
				require.NoError(t, err, "second ReadSlice")
				assert.Equal(t, tc.nextVerdict, verdict, "verdict of the slice after the cut")
				assert.Len(t, pub.events, tc.events, "the next slice must publish the remaining events")
			})
		}
	})

	t.Run("no slice budget reads to EOF regardless of content size", func(t *testing.T) {
		// sliceBudget's zero value (the default, when nothing needs a bounded
		// slice) must not change behaviour: the slice still runs to EOF.
		content := strings.Repeat("line\n", 100)
		s := newReadSession(t, closerConfig{Reader: readerCloserConfig{OnEOF: true}}, content, 0)
		require.Zero(t, s.inp.sliceBudget)
		pub := &countingPublisher{}

		verdict, err := s.ReadSlice(backgroundCtx(), pub)
		require.NoError(t, err)
		require.Equal(t, loginp.SliceDone, verdict)
		require.Len(t, pub.events, 100)
	})
}

// --- Close --------------------------------------------------------------

func TestHarvestSession_Close(t *testing.T) {
	t.Run("closes the file once and is idempotent", func(t *testing.T) {
		s := newPollSession(t, closerConfig{}, "hello\n")
		require.NoError(t, s.Close())
		require.Nil(t, s.file, "the file handle should be released")
		require.NoError(t, s.Close(), "Close must be idempotent")
	})

	t.Run("a session without a file closes cleanly", func(t *testing.T) {
		s := newPollSession(t, closerConfig{}, "hello\n")
		s.file.Close()
		s.file = nil
		require.NoError(t, s.Close())
	})
}

func TestHarvestSession_TrackSource(t *testing.T) {
	assert.NotPanics(t, func() {
		(&harvestSession{}).TrackSource(fileSource{})
	})

	tbl := newFileStateTable()
	h := tbl.NewHandle()
	s := &harvestSession{harvesterState: h}

	s.TrackSource(notAFileSource{})
	assert.Empty(t, tbl.entries, "a non-file source must not list the session")

	s.TrackSource(fileSource{fileID: "fingerprint::new", desc: completeDesc("sum")})
	assert.Same(t, h, tbl.entries["fingerprint::new"], "the session must be listed under the source's identity")
	assert.Equal(t, "sum", h.FingerprintSum(), "the entry must take the source's descriptor")
}

// TestHarvestSession_TrackSourceCarriesDescriptor reproduces a migration that
// lands while OpenSession is still running. The scanner's UpdateDescriptor
// under the new key finds no entry, so TrackSource must deliver the completed
// fingerprint.
func TestHarvestSession_TrackSourceCarriesDescriptor(t *testing.T) {
	inp := testFilestream(t, closerConfig{Reader: readerCloserConfig{OnEOF: true}})
	inp.includeFileFingerprint = true
	inp.harvesterState = newFileStateTable()

	oldSrc := tempFileSource(t, "first line\nsecond line\n")
	oldSrc.fileID = "fingerprint::short"
	oldSrc.desc.Fingerprint = loginp.FingerprintID{Raw: "deadbeef"}
	newSrc := oldSrc
	newSrc.fileID = "fingerprint::full"
	newSrc.desc.Fingerprint = completeFP("full-sum")

	s := mustOpenSession(t, inp, oldSrc, "id", testMetrics(t))
	assert.Empty(t, inp.harvesterState.entries, "OpenSession must not list the file under its possibly stale identity")

	inp.harvesterState.UpdateDescriptor(newSrc.Name(), newSrc.desc)
	s.TrackSource(newSrc)

	assert.Equal(t, "full-sum", s.harvesterState.FingerprintSum(),
		"TrackSource must carry the completed fingerprint")

	pub := &countingPublisher{}
	verdict, err := s.ReadSlice(backgroundCtx(), pub)
	require.NoError(t, err)
	assert.Equal(t, loginp.SliceDone, verdict, "close.on_eof must end the slice")
	assert.Len(t, pub.events, 2, "both lines must be published")
	for _, e := range pub.events {
		fp, err := e.Fields.GetValue("log.file.fingerprint")
		assert.NoError(t, err, "every event after the migration must carry log.file.fingerprint")
		assert.Equal(t, "full-sum", fp, "events must carry the completed fingerprint")
	}
}

// --- OpenSession & Test -------------------------------------------------

func TestFilestream_OpenSession_NotFileSource(t *testing.T) {
	inp := testFilestream(t, closerConfig{})
	_, err := inp.OpenSession(
		input.Context{Logger: logp.NewNopLogger(), Cancelation: context.Background()},
		notAFileSource{}, "id", loginp.NewCursorForTest("id", 0, 0), testMetrics(t))
	require.Error(t, err)
}

func TestFilestream_OpenSession_OpenError(t *testing.T) {
	inp := testFilestream(t, closerConfig{})
	src := fileSource{newPath: filepath.Join(t.TempDir(), "does-not-exist"), fileID: "id"}
	_, err := inp.OpenSession(backgroundCtx(), src, "id", loginp.NewCursorForTest("id", 0, 0), testMetrics(t))
	require.Error(t, err, "opening a missing file should fail")
}

// TestFilestream_OpenSession_HarvesterOffsetMetric asserts OpenSession
// registers a harvester ingestion progress offset (keyed by id, the source's
// registry key) for non-GZIP sources, ReadSlice keeps it in sync with the
// published offset, and Close cleans it up. GZIP sources are excluded because
// their progress can't be represented by a plain offset/size comparison.
func TestFilestream_OpenSession_HarvesterOffsetMetric(t *testing.T) {
	t.Run("registers, updates, and cleans up the offset", func(t *testing.T) {
		inp := testFilestream(t, closerConfig{Reader: readerCloserConfig{OnEOF: true}})
		metrics := testMetrics(t)
		src := tempFileSource(t, "a\nbc\n")

		s := mustOpenSession(t, inp, src, "harvester-id", metrics)
		require.NotNil(t, s.metricsOffset, "a non-GZIP source must register an offset")
		require.Zero(t, s.metricsOffset.Load())

		verdict, err := s.ReadSlice(backgroundCtx(), &countingPublisher{})
		require.NoError(t, err)
		require.Equal(t, loginp.SliceDone, verdict)
		require.EqualValues(t, len("a\nbc\n"), s.metricsOffset.Load(),
			"the registered offset must track the published offset")

		metrics.UpdateHarvesterBuckets([]loginp.HarvesterFile{{ID: "harvester-id", Size: int64(len("a\nbc\n"))}})
		require.EqualValues(t, 1, metrics.FilesIngestedPercent100.Get())

		require.NoError(t, s.Close())
		// A second Close must not double-cleanup (harvesterOffsets keys by
		// identity, not count, but this guards against a panic on re-entry).
		require.NoError(t, s.Close())
	})

	t.Run("GZIP sources are excluded", func(t *testing.T) {
		inp := testFilestream(t, closerConfig{})
		metrics := testMetrics(t)
		src := tempFileSource(t, "a\n")
		src.desc.GZIP = true

		s := mustOpenSession(t, inp, src, "gzip-id", metrics)
		assert.Nil(t, s.metricsOffset)
		assert.Nil(t, s.cleanupMetricsOffset)
	})
}

// TestLogFile_Read exercises the non-blocking reader's edge branches directly.
func TestLogFile_Read(t *testing.T) {
	t.Run("returns ErrClosed when the canceler is already cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r, err := newFileReader(logp.NewNopLogger(), ctx, &fakeFile{}, closerConfig{})
		require.NoError(t, err)
		_, err = r.Read(make([]byte, 8))
		require.ErrorIs(t, err, ErrClosed)
	})

	t.Run("delivers buffered bytes when EOF arrives with data on an active file", func(t *testing.T) {
		// An active (non close_on_eof) file whose read returns data together with
		// io.EOF must return the bytes with a nil error, not ErrWouldBlock.
		f := &fakeFile{
			readFunc: func(b []byte) (int, error) { return copy(b, "hi"), io.EOF },
			statFI:   fakeFileInfo{size: 100}, // size >= offset: not truncated
		}
		r, err := newFileReader(logp.NewNopLogger(), context.Background(), f, closerConfig{})
		require.NoError(t, err)
		n, err := r.Read(make([]byte, 8))
		require.NoError(t, err)
		require.Equal(t, 2, n)
	})
}

// TestLogFile_ReadAfterClose checks that a reader stops on Close or on its
// source's cancellation, and that Close leaves the source running.
func TestLogFile_ReadAfterClose(t *testing.T) {
	cases := []struct {
		name         string
		cancelSource bool
		closeReader  bool
		wantN        int
		wantErr      error
	}{
		{name: "open reader returns data", wantN: 2},
		{name: "closed reader returns ErrClosed", closeReader: true, wantErr: ErrClosed},
		{name: "cancelled source returns ErrClosed", cancelSource: true, wantErr: ErrClosed},
		{name: "closed reader on a cancelled source returns ErrClosed", cancelSource: true, closeReader: true, wantErr: ErrClosed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := &fakeFile{readFunc: func(b []byte) (int, error) { return copy(b, "hi"), nil }}
			r, err := newFileReader(logp.NewNopLogger(), ctx, f, closerConfig{})
			require.NoError(t, err)

			if tc.cancelSource {
				cancel()
			}
			if tc.closeReader {
				assert.NoError(t, r.Close())
			}

			n, err := r.Read(make([]byte, 8))
			assert.Equal(t, tc.wantN, n)
			assert.Equal(t, tc.wantErr, err)
			if !tc.cancelSource {
				assert.NoError(t, ctx.Err(), "closing the reader must not cancel its source")
			}
		})
	}
}

func TestFilestream_Test(t *testing.T) {
	inp := testFilestream(t, closerConfig{Reader: readerCloserConfig{OnEOF: true}})

	t.Run("not a file source errors", func(t *testing.T) {
		require.Error(t, inp.Test(notAFileSource{}, input.TestContext{Logger: logp.NewNopLogger(), Cancelation: context.Background()}))
	})

	t.Run("missing file errors", func(t *testing.T) {
		src := fileSource{newPath: filepath.Join(t.TempDir(), "does-not-exist"), fileID: "id"}
		require.Error(t, inp.Test(src, input.TestContext{Logger: logp.NewNopLogger(), Cancelation: context.Background()}))
	})

	t.Run("valid source passes", func(t *testing.T) {
		src := tempFileSource(t, "line\n")
		require.NoError(t, inp.Test(src, input.TestContext{Logger: logp.NewNopLogger(), Cancelation: context.Background()}))
	})
}

// --- scaffolding --------------------------------------------------------

func testFilestream(t *testing.T, closer closerConfig) *filestream {
	t.Helper()
	encFactory, ok := encoding.FindEncoding("")
	require.True(t, ok, "the default encoding must be available")
	return &filestream{
		compression:     CompressionNone,
		encodingFactory: encFactory,
		readerConfig:    readerConfig{BufferSize: 1024, MaxBytes: 1 << 20, LineTerminator: readfile.AutoLineTerminator},
		closerConfig:    closer,
	}
}

func testMetrics(tb testing.TB) *loginp.Metrics {
	m := loginp.NewMetrics(monitoring.NewRegistry(), logp.NewNopLogger())
	tb.Cleanup(m.Cleanup)
	return m
}

func backgroundCtx() input.Context {
	return input.Context{Logger: logp.NewNopLogger(), Cancelation: context.Background()}
}

func mustOpenSession(t *testing.T, inp *filestream, src fileSource, id string, metrics *loginp.Metrics) *harvestSession {
	t.Helper()
	sess, err := inp.OpenSession(backgroundCtx(), src, id, loginp.NewCursorForTest(id, 0, 0), metrics)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	s, ok := sess.(*harvestSession)
	require.Truef(t, ok, "Got %T instead of *harvestSession", sess)
	return s
}

func tempFileSource(t *testing.T, content string) fileSource {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.log")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	fi, err := os.Stat(path)
	require.NoError(t, err)
	return fileSource{newPath: path, fileID: "id", desc: loginp.FileDescriptor{Filename: path, Info: file.ExtendFileInfo(fi)}}
}

// newPollSession builds a harvestSession over a real file with its offset at the
// file size (caught up), enough to drive Poll/Close.
func newPollSession(t *testing.T, closer closerConfig, content string) *harvestSession {
	t.Helper()
	inp := testFilestream(t, closer)
	src := tempFileSource(t, content)
	rawFile, err := file.ReadOpen(src.newPath)
	require.NoError(t, err)
	t.Cleanup(func() { rawFile.Close() })
	f, err := inp.newFile(rawFile)
	require.NoError(t, err)
	return &harvestSession{
		inp:        inp,
		log:        logp.NewNopLogger(),
		src:        src,
		file:       f,
		metrics:    testMetrics(t),
		state:      state{Offset: int64(len(content))},
		readOffset: int64(len(content)), // caught up to EOF
		openedAt:   time.Now(),
		lastData:   time.Now(),
	}
}

// newReadSession builds a harvestSession with a detected encoding so ReadSlice
// can build its reader pipeline.
func newReadSession(t *testing.T, closer closerConfig, content string, offset int64) *harvestSession {
	t.Helper()
	s := newPollSession(t, closer, content)
	s.state.Offset = offset
	s.readOffset = offset // nothing read yet, as after OpenSession
	enc, err := s.inp.encodingFactory(s.file)
	require.NoError(t, err)
	s.enc = enc
	return s
}

// countingPublisher records published events; err, when set, fails Publish.
// firstDelay, when set, blocks the first Publish like output backpressure.
type countingPublisher struct {
	mu         sync.Mutex
	events     []beat.Event
	err        error
	firstDelay time.Duration
}

func (p *countingPublisher) Publish(e beat.Event, _ any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if len(p.events) == 0 {
		time.Sleep(p.firstDelay)
	}
	p.events = append(p.events, e)
	return nil
}

// notAFileSource is a loginp.Source that is not a fileSource.
type notAFileSource struct{}

func (notAFileSource) Name() string    { return "not-a-file" }
func (notAFileSource) LogPath() string { return "not-a-file" }

// fakeFile is a File whose Stat/Seek/Read can be programmed, to exercise error
// and edge branches that a real file does not reach.
type fakeFile struct {
	statErr  error
	statFI   fs.FileInfo
	seekErr  error
	readFunc func([]byte) (int, error)
}

func (f *fakeFile) Stat() (fs.FileInfo, error) {
	if f.statErr != nil {
		return nil, f.statErr
	}
	return f.statFI, nil
}
func (f *fakeFile) Read(b []byte) (int, error) {
	if f.readFunc != nil {
		return f.readFunc(b)
	}
	return 0, io.EOF
}
func (f *fakeFile) Seek(int64, int) (int64, error) {
	if f.seekErr != nil {
		return 0, f.seekErr
	}
	return 0, nil
}
func (f *fakeFile) Close() error     { return nil }
func (f *fakeFile) Name() string     { return "fake" }
func (f *fakeFile) OSFile() *os.File { return nil }
func (f *fakeFile) IsGZIP() bool     { return false }

// fakeFile must satisfy the File interface.
var _ File = (*fakeFile)(nil)

// fakeFileInfo is a minimal fs.FileInfo reporting a fixed size.
type fakeFileInfo struct{ size int64 }

func (fakeFileInfo) Name() string       { return "fake" }
func (f fakeFileInfo) Size() int64      { return f.size }
func (fakeFileInfo) Mode() os.FileMode  { return 0 }
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fakeFileInfo) IsDir() bool        { return false }
func (fakeFileInfo) Sys() any           { return nil }
