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
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// When a log has the retention setting "Archive the log when full", Windows
// renames the full log file to
//
//	Archive-<log file name without extension>-<UTC time>.evtx
//
// in the same folder and starts an empty log. The record IDs continue in the
// new log. This file has the choice of the archive file to read. It has no
// Windows calls, so its tests run on every platform.

const (
	archivePrefix = "Archive-"

	// archiveTimeLayout is the time in an archive file name without the
	// milliseconds, which follow after one more "-".
	archiveTimeLayout = "2006-01-02-15-04-05"

	// archiveTimeLen is the length of the time in an archive file name, for
	// example "2026-12-08-16-09-36-060".
	archiveTimeLen = len(archiveTimeLayout) + len("-000")

	// archiveTimeSlack is how much older than the last read record the time
	// in an archive file name can be. The name has millisecond precision,
	// and the two times are not taken at the same instant, so the time in
	// the name can be a little before the time of a record in the file. The
	// slack also covers a small step back of the clock. After a larger step
	// the archive is not found, and the reader does what it did before it
	// read archive files.
	archiveTimeSlack = time.Minute
)

// archiveFile is an archive of a log, as its file name describes it.
type archiveFile struct {
	name string    // File name without the folder.
	time time.Time // Time when Windows made the archive.
}

// defaultLogFileName returns the file name that Windows gives to the log of
// a channel when the channel has no custom path.
func defaultLogFileName(channel string) string {
	return strings.ReplaceAll(channel, "/", "%4") + ".evtx"
}

// archiveFiles returns the archives of the log among names, oldest first.
// logFile is the file name of the live log, for example "Application.evtx".
// names are the file names in the folder of the live log.
func archiveFiles(logFile string, names []string) []archiveFile {
	ext := ""
	if i := strings.LastIndexByte(logFile, '.'); i > 0 {
		logFile, ext = logFile[:i], logFile[i:]
	}
	prefix := archivePrefix + logFile + "-"

	var files []archiveFile
	for _, name := range names {
		// File names are not case sensitive on Windows.
		if len(name) != len(prefix)+archiveTimeLen+len(ext) ||
			!strings.EqualFold(name[:len(prefix)], prefix) ||
			!strings.EqualFold(name[len(name)-len(ext):], ext) {
			continue
		}
		// The time must be the complete rest of the name, so that an archive
		// of the log "App-Extra" does not pass as an archive of the log "App".
		t, ok := parseArchiveTime(name[len(prefix) : len(prefix)+archiveTimeLen])
		if !ok {
			continue
		}
		files = append(files, archiveFile{name: name, time: t})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].time.Equal(files[j].time) {
			return files[i].name < files[j].name
		}
		return files[i].time.Before(files[j].time)
	})
	return files
}

// parseArchiveTime parses the time in an archive file name, for example
// "2026-12-08-16-09-36-060". The time is in UTC.
func parseArchiveTime(s string) (time.Time, bool) {
	if len(s) != archiveTimeLen || s[len(archiveTimeLayout)] != '-' {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation(archiveTimeLayout, s[:len(archiveTimeLayout)], time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	millis := s[len(archiveTimeLayout)+1:]
	for _, c := range millis {
		if c < '0' || c > '9' {
			return time.Time{}, false
		}
	}
	ms, err := strconv.Atoi(millis)
	if err != nil {
		return time.Time{}, false
	}
	return t.Add(time.Duration(ms) * time.Millisecond), true
}

// findArchive returns the name of the oldest archive for which hasRecord is
// true. hasRecord reports if the file has the record that follows the last
// read record, so a file that passes continues the log with no gap.
//
// lastRead is the time of the last read record. Archives that Windows made
// before that time are skipped, so that the old archives of a log are not
// opened. They cannot have the next record. They can only have a record with
// the same ID, when the record IDs of the log started again after the
// archives were made, for example because the log file was deleted. A zero
// lastRead skips no file.
//
// skip is the name of an archive that must not be returned, or empty. The
// reader gives the archive that it has just read to the end, so that it
// cannot open that file again and again when its position did not move.
//
// The name is empty when no archive has the record. The error then has the
// failures of hasRecord, if there were any.
func findArchive(files []archiveFile, lastRead time.Time, skip string, hasRecord func(name string) (bool, error)) (string, error) {
	var errs []error
	for _, f := range files {
		if !lastRead.IsZero() && f.time.Before(lastRead.Add(-archiveTimeSlack)) {
			continue
		}
		if skip != "" && strings.EqualFold(f.name, skip) {
			continue
		}
		ok, err := hasRecord(f.name)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.name, err))
			continue
		}
		if ok {
			return f.name, nil
		}
	}
	return "", errors.Join(errs...)
}

// archiveRecordQuery returns the query for the record with the given ID.
func archiveRecordQuery(recordID uint64) string {
	return fmt.Sprintf("*[System[EventRecordID=%d]]", recordID)
}

// archiveQueryAfter returns the query for all records after the given ID.
func archiveQueryAfter(recordID uint64) string {
	return fmt.Sprintf("*[System[EventRecordID>%d]]", recordID)
}

// archiveRetryKey identifies a position in an archive file, to count the read
// errors at that position.
func archiveRetryKey(path string, recordID uint64) string {
	return fmt.Sprintf("%s:%d", path, recordID)
}
