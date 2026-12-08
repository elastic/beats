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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/bits"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// maxLIDDigits keeps parsed LIDs far from int64 overflow.
const maxLIDDigits = 18

// maxSinkLine bounds one sink line; generated lines are LineBytes long.
const maxSinkLine = 1 << 20

var lidNeedle = []byte("lid=")

// DeliveryReport compares the sink with the corpus, line by line.
type DeliveryReport struct {
	Expected   int64 `json:"expected"`   // lines in the corpus
	Lines      int64 `json:"lines"`      // complete lines in the sink
	Unique     int64 `json:"unique"`     // corpus lines delivered at least once
	Duplicates int64 `json:"duplicates"` // repeats of a delivered line
	Missing    int64 `json:"missing"`    // corpus lines never delivered intact
	Malformed  int64 `json:"malformed"`  // sink lines that are not exactly one corpus line
}

// Exact reports whether the sink holds every corpus line once and nothing else.
func (r DeliveryReport) Exact() bool {
	return r.Missing == 0 && r.Duplicates == 0 && r.Malformed == 0
}

func (r DeliveryReport) String() string {
	return fmt.Sprintf("expected=%d lines=%d unique=%d duplicates=%d missing=%d malformed=%d",
		r.Expected, r.Lines, r.Unique, r.Duplicates, r.Missing, r.Malformed)
}

// VerifyDelivery reads every file in dir from the start and compares each
// line with the corpus line its LID names. A split, merged or truncated line
// is malformed and does not deliver its LID.
func VerifyDelivery(dir string, spec CorpusSpec) (DeliveryReport, error) {
	expected := spec.TotalLines()
	r := DeliveryReport{Expected: expected}
	seen := newBitset(expected)
	want := make([]byte, 0, LineBytes)
	buf := make([]byte, 64<<10)
	err := forEachSinkFile(dir, func(path string) error {
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open sink file: %w", err)
		}
		defer f.Close()
		n, err := scanLines(f, buf, func(line []byte) {
			r.Lines++
			lid, ok := leadingLID(line)
			if !ok || lid >= expected {
				r.Malformed++
				return
			}
			want = spec.appendLine(want[:0], lid)
			switch {
			case !bytes.Equal(line, want):
				r.Malformed++
			case seen.set(lid):
				r.Duplicates++
			}
		})
		if err != nil {
			return err
		}
		st, err := f.Stat()
		if err != nil {
			return fmt.Errorf("stat sink file: %w", err)
		}
		if n < st.Size() { // a line cut off before its newline
			r.Lines++
			r.Malformed++
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	r.Unique = seen.count()
	r.Missing = expected - r.Unique
	return r, nil
}

// leadingLID parses the LID a corpus line starts with.
func leadingLID(line []byte) (int64, bool) {
	rest, ok := bytes.CutPrefix(line, lidNeedle)
	if !ok {
		return 0, false
	}
	n := countDigits(rest)
	if n == 0 || n > maxLIDDigits {
		return 0, false
	}
	return parseDigits(rest[:n]), true
}

// SinkWatcher follows the sink while filebeat runs and records when corpus
// LIDs first arrive. It decides completion only: it counts a LID wherever it
// appears, so that a malformed delivery ends the run early and
// VerifyDelivery reports it.
//
// Sink files stay open between polls: reopening one and reading its last
// page again would count as a second access, which can move the page into
// the active page cache that filebeat's working set includes.
type SinkWatcher struct {
	dir      string
	expected int64

	pollMu sync.Mutex // serialises polls; guards files, seen and buf
	files  map[string]*sinkFile
	seen   *bitset
	buf    []byte

	mu     sync.Mutex // guards the progress below
	unique int64
	first  time.Time
	last   time.Time
	err    error

	complete chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewSinkWatcher creates a watcher of the files in dir for the LIDs [0, expected).
// It reads only when Poll is called, until Start.
func NewSinkWatcher(dir string, expected int64) *SinkWatcher {
	w := &SinkWatcher{
		dir:      dir,
		expected: expected,
		files:    map[string]*sinkFile{},
		seen:     newBitset(expected),
		buf:      make([]byte, 64<<10),
		complete: make(chan struct{}),
		stop:     make(chan struct{}),
	}
	if expected <= 0 {
		close(w.complete)
	}
	return w
}

// Start polls every interval until Stop.
func (w *SinkWatcher) Start(interval time.Duration) {
	w.wg.Go(func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-t.C:
				_ = w.Poll() // kept in w.err
			}
		}
	})
}

// Stop ends polling, reads what arrived since the last poll and closes the
// files. Later calls do nothing.
func (w *SinkWatcher) Stop() {
	w.stopOnce.Do(func() {
		close(w.stop)
		w.wg.Wait()
		_ = w.Poll() // kept in w.err
		w.pollMu.Lock()
		defer w.pollMu.Unlock()
		for _, f := range w.files {
			_ = f.Close()
		}
	})
}

// Complete is closed once every expected LID has arrived.
func (w *SinkWatcher) Complete() <-chan struct{} { return w.complete }

// Progress returns the number of distinct expected LIDs seen, and when the
// first and the most recent of them arrived.
func (w *SinkWatcher) Progress() (unique int64, first, last time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.unique, w.first, w.last
}

// Err returns the first error a poll hit.
func (w *SinkWatcher) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Vanished returns the sink files the watcher read that no longer exist:
// their lines are lost to VerifyDelivery.
func (w *SinkWatcher) Vanished() []string {
	w.pollMu.Lock()
	defer w.pollMu.Unlock()
	var out []string
	for path := range w.files {
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			out = append(out, path)
		}
	}
	return out
}

// Poll reads every complete line appended to the sink since the last poll.
// An arrival is stamped once its file has been read, so it is never early
// and at most one interval plus one poll late.
func (w *SinkWatcher) Poll() error {
	w.pollMu.Lock()
	defer w.pollMu.Unlock()
	err := forEachSinkFile(w.dir, w.pollFile)
	if err != nil {
		w.mu.Lock()
		if w.err == nil {
			w.err = err
		}
		w.mu.Unlock()
	}
	return err
}

// sinkFile is an open sink file and how far the watcher has read it.
type sinkFile struct {
	*os.File
	off int64
}

func (w *SinkWatcher) pollFile(path string) error {
	f, ok := w.files[path]
	if !ok {
		fd, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open sink file: %w", err)
		}
		f = &sinkFile{File: fd}
		w.files[path] = f
	}
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat sink file: %w", err)
	}
	switch {
	case st.Size() == f.off:
		return nil
	case st.Size() < f.off:
		return fmt.Errorf("sink file %s shrank from %d to %d bytes", path, f.off, st.Size())
	}
	var added int64
	n, err := scanLines(io.NewSectionReader(f, f.off, st.Size()-f.off), w.buf, func(line []byte) {
		forEachLID(line, func(lid int64) {
			if lid < w.expected && !w.seen.set(lid) {
				added++
			}
		})
	})
	f.off += n
	if added > 0 {
		now := time.Now()
		w.mu.Lock()
		w.unique += added
		if w.first.IsZero() {
			w.first = now
		}
		w.last = now
		if w.unique == w.expected {
			close(w.complete)
		}
		w.mu.Unlock()
	}
	return err
}

// forEachSinkFile calls fn for each regular file in dir, in name order.
func forEachSinkFile(dir string, fn func(path string) error) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read sink dir: %w", err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		if err := fn(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// scanLines calls fn for every newline-terminated line in r and returns the
// bytes consumed. A trailing partial line is left for the next read.
func scanLines(r io.Reader, buf []byte, fn func(line []byte)) (int64, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(buf, maxSinkLine)
	sc.Split(scanCompleteLines)
	var n int64
	for sc.Scan() {
		line := sc.Bytes()
		n += int64(len(line))
		fn(line)
	}
	if err := sc.Err(); err != nil {
		return n, fmt.Errorf("scan sink: %w", err)
	}
	return n, nil
}

// scanCompleteLines is bufio.ScanLines without the final unterminated line.
// It keeps the newline so callers can count consumed bytes.
func scanCompleteLines(data []byte, _ bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i+1], nil
	}
	return 0, nil, nil
}

// forEachLID calls fn for every "lid=<decimal>" in line. A number too long to
// be a LID is passed as the largest int64, which no corpus reaches.
func forEachLID(line []byte, fn func(lid int64)) {
	for {
		i := bytes.Index(line, lidNeedle)
		if i < 0 {
			return
		}
		line = line[i+len(lidNeedle):]
		n := countDigits(line)
		if n == 0 {
			continue
		}
		lid := int64(1<<63 - 1)
		if n <= maxLIDDigits {
			lid = parseDigits(line[:n])
		}
		line = line[n:]
		fn(lid)
	}
}

func countDigits(b []byte) int {
	n := 0
	for n < len(b) && b[n] >= '0' && b[n] <= '9' {
		n++
	}
	return n
}

func parseDigits(b []byte) int64 {
	var v int64
	for _, c := range b {
		v = v*10 + int64(c-'0')
	}
	return v
}

// bitset is a fixed-size bit array; a million files of 15 lines take 1.9 MB.
type bitset struct {
	words []uint64
}

func newBitset(n int64) *bitset {
	return &bitset{words: make([]uint64, (max(n, 0)+63)/64)}
}

// set marks bit i and reports whether it was already set.
func (b *bitset) set(i int64) bool {
	w, mask := i/64, uint64(1)<<(i%64)
	was := b.words[w]&mask != 0
	b.words[w] |= mask
	return was
}

func (b *bitset) count() int64 {
	var n int
	for _, w := range b.words {
		n += bits.OnesCount64(w)
	}
	return int64(n)
}
