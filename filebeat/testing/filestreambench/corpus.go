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

// Package filestreambench measures whether a filebeat build ingests a large
// backlog of small files exactly once within a memory cap and a time limit.
package filestreambench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/sync/errgroup"
)

// LineBytes is the length of every generated line, newline included.
const LineBytes = 80

// linePayload is sized so that every line is LineBytes long.
const linePayload = "filestream scale benchmark payload."

// fingerprintBytes is how much of a file the default filestream identity reads.
const fingerprintBytes = 1024

const (
	maxFiles        = 9_999_999 // fits the 7-digit file field
	maxLinesPerFile = 99        // fits the 2-digit line field
)

// CorpusSpec describes a generated corpus. File i holds the LIDs
// [i*LinesPerFile, (i+1)*LinesPerFile), so LIDs are contiguous over all files.
type CorpusSpec struct {
	Files        int
	LinesPerFile int
	FilesPerDir  int
}

// DefaultCorpusSpec is the gate workload: 15 lines and 1200 bytes per file.
func DefaultCorpusSpec(files int) CorpusSpec {
	return CorpusSpec{Files: files, LinesPerFile: 15, FilesPerDir: 1000}
}

// Validate rejects specs whose files the default fingerprint identity could not tell apart.
func (s CorpusSpec) Validate() error {
	switch {
	case s.Files < 1 || s.Files > maxFiles:
		return fmt.Errorf("files must be in [1, %d], got %d", maxFiles, s.Files)
	case s.LinesPerFile < 1 || s.LinesPerFile > maxLinesPerFile:
		return fmt.Errorf("lines per file must be in [1, %d], got %d", maxLinesPerFile, s.LinesPerFile)
	case s.FilesPerDir < 1:
		return fmt.Errorf("files per dir must be positive, got %d", s.FilesPerDir)
	case s.FileBytes() <= fingerprintBytes:
		return fmt.Errorf("files must be larger than the %d-byte fingerprint, got %d bytes", fingerprintBytes, s.FileBytes())
	}
	return nil
}

// FileBytes is the size of every file in the corpus.
func (s CorpusSpec) FileBytes() int { return s.LinesPerFile * LineBytes }

// TotalLines is the number of LIDs in the corpus.
func (s CorpusSpec) TotalLines() int64 { return int64(s.Files) * int64(s.LinesPerFile) }

// TotalBytes is the size of all files in the corpus.
func (s CorpusSpec) TotalBytes() int64 { return int64(s.Files) * int64(s.FileBytes()) }

// Corpus is a generated set of files on disk.
type Corpus struct {
	Dir  string
	Spec CorpusSpec
}

// Glob matches every file of the corpus and nothing else.
func (c *Corpus) Glob() string {
	return filepath.Join(c.Dir, "dir-*", "*.log")
}

// FilePath returns the path of file i.
func (c *Corpus) FilePath(i int) string {
	return filepath.Join(c.Dir, fmt.Sprintf("dir-%04d", i/c.Spec.FilesPerDir), fmt.Sprintf("file-%07d.log", i))
}

// GenerateCorpus writes a new corpus to dir, which must not exist yet, so
// that no other file is read as part of the corpus.
func GenerateCorpus(ctx context.Context, dir string, spec CorpusSpec) (*Corpus, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create corpus dir: %w", err)
	}
	c := &Corpus{Dir: dir, Spec: spec}
	if err := c.generate(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Corpus) generate(ctx context.Context) error {
	dirs := (c.Spec.Files-1)/c.Spec.FilesPerDir + 1 // cannot overflow
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for d := range dirs {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			return c.writeDir(d, make([]byte, 0, c.Spec.FileBytes()))
		})
	}
	if err := g.Wait(); err != nil {
		return fmt.Errorf("generate corpus in %s: %w", c.Dir, err)
	}
	return nil
}

func (c *Corpus) writeDir(d int, buf []byte) error {
	first := d * c.Spec.FilesPerDir
	last := min(first+c.Spec.FilesPerDir, c.Spec.Files)
	if err := os.MkdirAll(filepath.Dir(c.FilePath(first)), 0o755); err != nil {
		return fmt.Errorf("create corpus dir: %w", err)
	}
	for i := first; i < last; i++ {
		buf = c.appendFile(buf[:0], i)
		if err := os.WriteFile(c.FilePath(i), buf, 0o644); err != nil {
			return fmt.Errorf("write corpus file: %w", err)
		}
	}
	return nil
}

// appendFile appends the content of file i. Its first line holds a LID no
// other file has, so fingerprints differ within the first 1024 bytes.
func (c *Corpus) appendFile(buf []byte, i int) []byte {
	lid := int64(i) * int64(c.Spec.LinesPerFile)
	for line := range int64(c.Spec.LinesPerFile) {
		buf = c.Spec.appendLine(buf, lid+line)
	}
	return buf
}

// appendLine appends the line holding lid. A line depends only on its LID, so
// the sink can be checked byte for byte.
func (s CorpusSpec) appendLine(buf []byte, lid int64) []byte {
	file, line := lid/int64(s.LinesPerFile), lid%int64(s.LinesPerFile)
	return fmt.Appendf(buf, "lid=%012d file=%07d line=%02d msg=%q\n", lid, file, line, linePayload)
}
