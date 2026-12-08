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

package filestreambench

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testSpec is a corpus of 5 lines, small enough to spell out sinks by hand.
var testSpec = CorpusSpec{Files: 1, LinesPerFile: 5, FilesPerDir: 1}

// sinkLines returns the corpus lines of testSpec with the given LIDs.
func sinkLines(lids ...int64) string {
	var b []byte
	for _, lid := range lids {
		b = testSpec.appendLine(b, lid)
	}
	return string(b)
}

func appendSink(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err, "open sink file")
	_, err = f.WriteString(data)
	require.NoError(t, err, "write sink file")
	require.NoError(t, f.Close(), "close sink file")
}

func TestVerifyDelivery(t *testing.T) {
	line3 := sinkLines(3)
	tests := []struct {
		name      string
		files     []string
		want      DeliveryReport
		wantExact bool
	}{
		{
			name:      "exact",
			files:     []string{sinkLines(0, 1, 2, 3, 4)},
			want:      DeliveryReport{Expected: 5, Lines: 5, Unique: 5},
			wantExact: true,
		},
		{
			name:      "exact across files",
			files:     []string{sinkLines(0, 1, 2), sinkLines(3, 4)},
			want:      DeliveryReport{Expected: 5, Lines: 5, Unique: 5},
			wantExact: true,
		},
		{
			name:  "lost line",
			files: []string{sinkLines(0, 1, 3, 4)},
			want:  DeliveryReport{Expected: 5, Lines: 4, Unique: 4, Missing: 1},
		},
		{
			name:  "duplicate across files",
			files: []string{sinkLines(0, 1, 2, 3, 4), sinkLines(2)},
			want:  DeliveryReport{Expected: 5, Lines: 6, Unique: 5, Duplicates: 1},
		},
		{
			name:  "LID out of range",
			files: []string{sinkLines(0, 1, 2, 3, 4) + "lid=000000000005 file=0000001 line=00 msg=\"x\"\n"},
			want:  DeliveryReport{Expected: 5, Lines: 6, Unique: 5, Malformed: 1},
		},
		{
			name:  "split line delivers neither part",
			files: []string{sinkLines(0, 1, 2) + line3[:30] + "\n" + line3[30:] + sinkLines(4)},
			want:  DeliveryReport{Expected: 5, Lines: 6, Unique: 4, Missing: 1, Malformed: 2},
		},
		{
			name:  "merged lines deliver neither",
			files: []string{sinkLines(0, 1, 2) + strings.TrimSuffix(line3, "\n") + " " + sinkLines(4)},
			want:  DeliveryReport{Expected: 5, Lines: 4, Unique: 3, Missing: 2, Malformed: 1},
		},
		{
			name:  "altered line",
			files: []string{sinkLines(0, 1, 2) + strings.Replace(line3, "payload", "PAYLOAD", 1) + sinkLines(4)},
			want:  DeliveryReport{Expected: 5, Lines: 5, Unique: 4, Missing: 1, Malformed: 1},
		},
		{
			name:  "unterminated last line is malformed",
			files: []string{sinkLines(0, 1, 2, 3) + strings.TrimSuffix(sinkLines(4), "\n")},
			want:  DeliveryReport{Expected: 5, Lines: 5, Unique: 4, Missing: 1, Malformed: 1},
		},
		{
			name:  "truncated extra line is malformed",
			files: []string{sinkLines(0, 1, 2, 3, 4) + line3[:30]},
			want:  DeliveryReport{Expected: 5, Lines: 6, Unique: 5, Malformed: 1},
		},
		{
			name: "empty sink",
			want: DeliveryReport{Expected: 5, Missing: 5},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for i, data := range tc.files {
				appendSink(t, filepath.Join(dir, fmt.Sprintf("delivered-%d.ndjson", i)), data)
			}
			got, err := VerifyDelivery(dir, testSpec)
			require.NoError(t, err, "VerifyDelivery")
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantExact, got.Exact(), "Exact()")
		})
	}
}

func TestVerifyDeliveryMissingDir(t *testing.T) {
	_, err := VerifyDelivery(filepath.Join(t.TempDir(), "absent"), testSpec)
	assert.Error(t, err, "a missing sink dir is an error, not an empty delivery")
}

func TestForEachLID(t *testing.T) {
	tests := []struct {
		name string
		line string
		want []int64
	}{
		{"corpus line", "lid=000000000042 file=1\n", []int64{42}},
		{"no LID", "no lid here\n", nil},
		{"LID without digits", "lid= lid=x\n", nil},
		{"two LIDs", "lid=1 lid=2\n", []int64{1, 2}},
		{"LID inside a word", "xlid=7\n", []int64{7}},
		{"too many digits", "lid=1234567890123456789012\n", []int64{1<<63 - 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []int64
			forEachLID([]byte(tc.line), func(lid int64) { got = append(got, lid) })
			assert.Equalf(t, tc.want, got, "forEachLID(%q)", tc.line)
		})
	}
}

func TestSinkWatcher(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "delivered-1.ndjson")
	w := NewSinkWatcher(dir, 6)
	t.Cleanup(w.Stop)

	require.NoError(t, w.Poll(), "Poll on an empty sink")
	unique, firstAt, lastAt := w.Progress()
	assert.Zero(t, unique, "nothing delivered yet")
	assert.True(t, firstAt.IsZero(), "no first arrival yet")
	assert.True(t, lastAt.IsZero(), "no last arrival yet")

	full := sinkLines(0, 1, 2)
	appendSink(t, first, full[:len(full)-10])
	written := time.Now()
	require.NoError(t, w.Poll(), "Poll with a partial line")
	unique, firstAt, _ = w.Progress()
	assert.Equal(t, int64(2), unique, "the partial third line should not be read yet")
	assert.False(t, firstAt.Before(written), "an arrival is never stamped before it was written")

	appendSink(t, first, full[len(full)-10:]+sinkLines(1)+"lid=000000000099\n")
	require.NoError(t, w.Poll(), "Poll after the line completed")
	unique, _, _ = w.Progress()
	assert.Equal(t, int64(3), unique, "duplicates and out-of-range LIDs do not count")
	select {
	case <-w.Complete():
		t.Fatal("Complete closed before every LID arrived")
	default:
	}

	// A rotated sink continues in a new file.
	appendSink(t, filepath.Join(dir, "delivered-2.ndjson"), "lid=3 lid=4\n"+sinkLines(5))
	require.NoError(t, w.Poll(), "Poll after rotation")
	unique, firstAt, lastAt = w.Progress()
	assert.Equal(t, int64(6), unique, "every LID delivered, malformed lines included")
	assert.False(t, lastAt.Before(firstAt), "last arrival is not before the first")
	select {
	case <-w.Complete():
	default:
		t.Fatal("Complete should be closed once every LID arrived")
	}
	require.NoError(t, w.Poll(), "Poll after completion must not close Complete twice")
	assert.Empty(t, w.Vanished(), "no sink file was removed")

	w.Stop() // Windows cannot remove a file the watcher holds open
	require.NoError(t, os.Remove(first), "remove a sink file")
	assert.Equal(t, []string{first}, w.Vanished(), "a removed sink file lost its lines")
}

func TestSinkWatcherShrunkFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "delivered.ndjson")
	appendSink(t, path, sinkLines(0, 1))
	w := NewSinkWatcher(dir, 2)
	t.Cleanup(w.Stop)
	require.NoError(t, w.Poll(), "first Poll")
	require.NoError(t, os.Truncate(path, 0), "truncate sink")
	assert.Error(t, w.Poll(), "a sink file that shrank loses lines and must be reported")
	assert.Error(t, w.Err(), "Err keeps the first poll error")
}

func TestSinkWatcherNothingExpected(t *testing.T) {
	select {
	case <-NewSinkWatcher(t.TempDir(), 0).Complete():
	default:
		t.Fatal("a watcher that expects nothing is complete from the start")
	}
}

func TestSinkWatcherStartStop(t *testing.T) {
	dir := t.TempDir()
	w := NewSinkWatcher(dir, 2)
	w.Start(time.Millisecond)
	appendSink(t, filepath.Join(dir, "delivered.ndjson"), sinkLines(0, 1))
	select {
	case <-w.Complete():
	case <-time.After(10 * time.Second):
		t.Fatal("the background poll did not see the delivered lines")
	}
	w.Stop()
	w.Stop()
	assert.NoError(t, w.Err(), "no poll error expected")
}
