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

package eventlog

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultLogFileName(t *testing.T) {
	assert.Equal(t, "Application.evtx", defaultLogFileName("Application"),
		"a channel without a slash keeps its name")
	assert.Equal(t, "Microsoft-Windows-PowerShell%4Operational.evtx",
		defaultLogFileName("Microsoft-Windows-PowerShell/Operational"),
		"Windows writes the slash of a channel name as %%4")
}

func TestParseArchiveTime(t *testing.T) {
	tests := []struct {
		in   string
		want time.Time
		ok   bool
	}{
		{in: "2026-12-08-16-09-36-060", want: time.Date(2026, 12, 8, 16, 9, 36, 60*int(time.Millisecond), time.UTC), ok: true},
		{in: "2026-01-01-00-00-00-000", want: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ok: true},
		{in: "2026-12-08-16-09-36-999", want: time.Date(2026, 12, 8, 16, 9, 36, 999*int(time.Millisecond), time.UTC), ok: true},
		{in: ""},
		{in: "2026-12-08-16-09-36"},
		{in: "2026-12-08-16-09-36-06"},
		{in: "2026-12-08-16-09-36-0600"},
		{in: "2026-12-08-16-09-36.060"},
		{in: "2026-12-08-16-09-36-+60"},
		{in: "2026-13-08-16-09-36-060"},
		{in: "Bar-2026-12-08-16-09-36"},
	}
	for _, tc := range tests {
		got, ok := parseArchiveTime(tc.in)
		assert.Equal(t, tc.ok, ok, "parse result for %q", tc.in)
		assert.True(t, tc.want.Equal(got), "time for %q: want %v, got %v", tc.in, tc.want, got)
	}
}

func TestArchiveFiles(t *testing.T) {
	names := func(files []archiveFile) []string {
		out := make([]string, 0, len(files))
		for _, f := range files {
			out = append(out, f.name)
		}
		return out
	}

	t.Run("only the archives of the log, oldest first", func(t *testing.T) {
		got := archiveFiles("Application.evtx", []string{
			"Application.evtx",
			"Archive-Application-2026-12-08-16-11-49-262.evtx",
			"Archive-Application-2026-12-08-16-09-36-060.evtx",
			"Archive-Application-2026-12-07-23-59-59-999.evtx",
			"Archive-Security-2026-12-08-16-10-23-958.evtx",
			"Security.evtx",
		})
		assert.Equal(t, []string{
			"Archive-Application-2026-12-07-23-59-59-999.evtx",
			"Archive-Application-2026-12-08-16-09-36-060.evtx",
			"Archive-Application-2026-12-08-16-11-49-262.evtx",
		}, names(got), "the result must have the archives of Application only, in time order")
		assert.True(t, got[0].time.Equal(time.Date(2026, 12, 7, 23, 59, 59, 999*int(time.Millisecond), time.UTC)),
			"the time of an archive must come from its name, got %v", got[0].time)
	})

	t.Run("a log name that starts another log name", func(t *testing.T) {
		got := archiveFiles("App.evtx", []string{
			"Archive-App-2026-12-08-16-09-36-060.evtx",
			"Archive-App-Extra-2026-12-08-16-09-36-060.evtx",
			"Archive-App-2026-2026-12-08-16-09-36-060.evtx",
			"Archive-Application-2026-12-08-16-09-36-060.evtx",
		})
		assert.Equal(t, []string{"Archive-App-2026-12-08-16-09-36-060.evtx"}, names(got),
			"archives of logs with a longer name must not pass")
	})

	t.Run("a channel name with a slash", func(t *testing.T) {
		got := archiveFiles(defaultLogFileName("Microsoft-Windows-PowerShell/Operational"), []string{
			"Archive-Microsoft-Windows-PowerShell%4Operational-2026-12-08-16-09-52-023.evtx",
			"Archive-Microsoft-Windows-PowerShell%4Admin-2026-12-08-16-09-52-023.evtx",
		})
		assert.Equal(t, []string{"Archive-Microsoft-Windows-PowerShell%4Operational-2026-12-08-16-09-52-023.evtx"},
			names(got), "the %%4 form of the channel name must match")
	})

	t.Run("file names are not case sensitive", func(t *testing.T) {
		got := archiveFiles("application.EVTX", []string{
			"archive-Application-2026-12-08-16-09-36-060.evtx",
		})
		assert.Len(t, got, 1, "a name that differs only in case must match")
	})

	t.Run("names that are not archives", func(t *testing.T) {
		got := archiveFiles("Application.evtx", []string{
			"Archive-Application-2026-12-08-16-09-36-060.evtx.bak",
			"Archive-Application-2026-12-08-16-09-36-060.txt",
			"Archive-Application-2026-12-08-16-09-36.evtx",
			"Archive-Application-not-a-time-at-all-00.evtx",
			"Copy of Archive-Application-2026-12-08-16-09-36-060.evtx",
			"Archive-Application-.evtx",
			"",
		})
		assert.Empty(t, got, "no name in the list is an archive of the log")
	})

	// These names have the length of an archive name of the log, so only the
	// check of the part that is wrong can reject them.
	t.Run("names of the right length that are not archives of the log", func(t *testing.T) {
		const valid = "Archive-Application-2026-12-08-16-09-36-060.evtx"
		for _, name := range []string{
			"Archive-OtherLog123-2026-12-08-16-09-36-060.evtx",
			"Backup1-Application-2026-12-08-16-09-36-060.evtx",
			"Archive-Application-2026-12-08-16-09-36-060.json",
			"Archive-Application-not-a-valid-timestamp00.evtx",
			"Archive-Application-2026-12-08-16-09-36-0x0.evtx",
			"Archive-Application-2026-13-08-16-09-36-060.evtx",
			"Archive-Application-2026-12-08-16-09-36.0600evtx",
		} {
			require.Len(t, name, len(valid), "the test needs a name with the length of an archive name: %q", name)
			assert.Empty(t, archiveFiles("Application.evtx", []string{name}), "%q is not an archive of the log", name)
		}
		assert.Len(t, archiveFiles("Application.evtx", []string{valid}), 1, "the valid name must match")
	})

	t.Run("a log file name with dots", func(t *testing.T) {
		got := archiveFiles("My.App.evtx", []string{
			"Archive-My.App-2026-12-08-16-09-36-060.evtx",
			"Archive-My-2026-12-08-16-09-36-060.App.evtx",
		})
		assert.Equal(t, []string{"Archive-My.App-2026-12-08-16-09-36-060.evtx"}, names(got),
			"only the last dot starts the extension")
	})

	t.Run("two archives with the same time", func(t *testing.T) {
		got := archiveFiles("Application.evtx", []string{
			"archive-Application-2026-12-08-16-09-36-060.evtx",
			"Archive-Application-2026-12-08-16-09-36-060.evtx",
		})
		assert.Equal(t, []string{
			"Archive-Application-2026-12-08-16-09-36-060.evtx",
			"archive-Application-2026-12-08-16-09-36-060.evtx",
		}, names(got), "the order of archives with the same time must be stable")
	})

	t.Run("a log file name with no extension", func(t *testing.T) {
		got := archiveFiles("Application", []string{
			"Archive-Application-2026-12-08-16-09-36-060",
			"Archive-Application-2026-12-08-16-09-36-060.evtx",
		})
		assert.Equal(t, []string{"Archive-Application-2026-12-08-16-09-36-060"}, names(got),
			"the archive must have the extension of the log file")
	})
}

func TestFindArchive(t *testing.T) {
	at := func(minute int) time.Time {
		return time.Date(2026, 12, 8, 16, minute, 0, 0, time.UTC)
	}
	files := []archiveFile{
		{name: "a10", time: at(10)},
		{name: "a20", time: at(20)},
		{name: "a30", time: at(30)},
	}

	t.Run("the oldest archive that has the record", func(t *testing.T) {
		var asked []string
		got, err := findArchive(files, time.Time{}, "", func(name string) (bool, error) {
			asked = append(asked, name)
			return name != "a10", nil
		})
		require.NoError(t, err, "no check failed")
		assert.Equal(t, "a20", got, "a20 is the oldest archive that has the record")
		assert.Equal(t, []string{"a10", "a20"}, asked, "newer archives must not be opened after a match")
	})

	t.Run("archives from before the last read record are skipped", func(t *testing.T) {
		var asked []string
		got, err := findArchive(files, at(25), "", func(name string) (bool, error) {
			asked = append(asked, name)
			return true, nil
		})
		require.NoError(t, err, "no check failed")
		assert.Equal(t, "a30", got, "only a30 was made after the last read record")
		assert.Equal(t, []string{"a30"}, asked, "an archive from before the last read record must not be opened")
	})

	t.Run("the time in the name can be a little before the last read record", func(t *testing.T) {
		got, err := findArchive(files, at(20).Add(archiveTimeSlack), "", func(name string) (bool, error) {
			return name == "a20", nil
		})
		require.NoError(t, err, "no check failed")
		assert.Equal(t, "a20", got, "an archive inside the slack must be checked")

		got, err = findArchive(files, at(20).Add(archiveTimeSlack+time.Millisecond), "", func(name string) (bool, error) {
			return name == "a20", nil
		})
		require.NoError(t, err, "no check failed")
		assert.Empty(t, got, "an archive outside the slack must be skipped")
	})

	t.Run("no archive has the record", func(t *testing.T) {
		got, err := findArchive(files, time.Time{}, "", func(string) (bool, error) { return false, nil })
		require.NoError(t, err, "a missing record is not an error")
		assert.Empty(t, got, "no archive has the record")

		got, err = findArchive(nil, time.Time{}, "", func(string) (bool, error) { return true, nil })
		require.NoError(t, err, "no files is not an error")
		assert.Empty(t, got, "there is no archive to return")
	})

	t.Run("the skipped archive is not opened and not returned", func(t *testing.T) {
		var asked []string
		got, err := findArchive(files, time.Time{}, "A10", func(name string) (bool, error) {
			asked = append(asked, name)
			return true, nil
		})
		require.NoError(t, err, "no check failed")
		assert.Equal(t, "a20", got, "a10 is skipped, so a20 is the oldest archive that has the record")
		assert.Equal(t, []string{"a20"}, asked, "the skipped archive must not be opened")

		got, err = findArchive(files[:1], time.Time{}, "a10", func(string) (bool, error) { return true, nil })
		require.NoError(t, err, "no check failed")
		assert.Empty(t, got, "the only archive is skipped")
	})

	t.Run("a file that cannot be read does not hide a later match", func(t *testing.T) {
		errDenied := errors.New("access is denied")
		got, err := findArchive(files, time.Time{}, "", func(name string) (bool, error) {
			if name == "a10" {
				return false, errDenied
			}
			return name == "a20", nil
		})
		require.NoError(t, err, "a match must not come with an error")
		assert.Equal(t, "a20", got, "the search must go on after a file that cannot be read")
	})

	t.Run("the errors are returned when nothing matches", func(t *testing.T) {
		errDenied := errors.New("access is denied")
		got, err := findArchive(files, time.Time{}, "", func(name string) (bool, error) {
			return false, errDenied
		})
		assert.Empty(t, got, "no archive could be read")
		require.ErrorIs(t, err, errDenied, "the cause must be in the error")
		assert.ErrorContains(t, err, "a10", "the error must name the file")
		assert.ErrorContains(t, err, "a30", "the error must name each file that failed")
	})
}

func TestArchiveQueries(t *testing.T) {
	assert.Equal(t, "*[System[EventRecordID=1501]]", archiveRecordQuery(1501),
		"the query for one record")
	assert.Equal(t, "*[System[EventRecordID>1500]]", archiveQueryAfter(1500),
		"the query for the records after the last read one")
	assert.NotEqual(t, archiveRetryKey(`C:\a.evtx`, 1), archiveRetryKey(`C:\a.evtx`, 2),
		"the key must change with the record")
	assert.NotEqual(t, archiveRetryKey(`C:\a.evtx`, 1), archiveRetryKey(`C:\b.evtx`, 1),
		"the key must change with the file")
}
