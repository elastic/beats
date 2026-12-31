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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/elastic/beats/v7/filebeat/input/file"
	loginp "github.com/elastic/beats/v7/filebeat/input/filestream/internal/input-logfile"
	commonfile "github.com/elastic/beats/v7/libbeat/common/file"
	"github.com/elastic/beats/v7/libbeat/common/match"
	"github.com/elastic/beats/v7/pkg/logp"
)

const (
	RecursiveGlobDepth           = 8
	DefaultFingerprintSize int64 = 1024 // 1KB
	// MinFingerprintSize is the smallest allowed fingerprint length (one SHA-256 block).
	MinFingerprintSize int64 = sha256.BlockSize
	// MaxFingerprintSize caps fingerprint length; larger values risk exhausting scanner memory.
	MaxFingerprintSize int64 = 10 * 1024 * 1024 // 10MB
)

var (
	errFileTooSmall = errors.New("file size is too small for ingestion")
	errFileEmpty    = errors.New("file is empty")
	errFileIgnored  = errors.New("ignored by scanner configuration")
)

type ignoredFileError string

func (e ignoredFileError) Error() string {
	return string(e)
}

func (e ignoredFileError) Unwrap() error {
	return errFileIgnored
}

// isMissing reports whether err means the path is no longer there.
func isMissing(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// isObservationError reports whether err means the scanner could not observe a
// path this scan (a filesystem syscall failure such as EMFILE/ENFILE, EACCES or
// EIO), as opposed to the path being genuinely gone. It is false for a missing
// path and for logical rejections that carry no *os.PathError (e.g. "file is a
// directory", "symlinks disabled").
func isObservationError(err error) bool {
	if err == nil || isMissing(err) {
		return false
	}
	var pathErr *os.PathError
	return errors.As(err, &pathErr)
}

type fingerprintConfig struct {
	// Enabled is deprecated and ignored; normalizeConfig in input.go derives it
	// from the file identity.
	Enabled bool  `config:"enabled"`
	Offset  int64 `config:"offset"`
	Length  int64 `config:"length"`
	// Growing tracks files smaller than Offset+Length using the raw bytes
	// from Offset to the file's end (hex-encoded). When a file reaches the
	// threshold, its registry key migrates to the same SHA-256 hex the static
	// fingerprint produces, so existing static-fingerprint state is preserved.
	//
	// Not user-configurable here: the YAML key under prospector.scanner.fingerprint
	// is silently ignored. The user-facing knob is file_identity.fingerprint.growing;
	// normalizeConfig in input.go propagates it here.
	Growing bool `config:"-"`
}

type fileScannerConfig struct {
	ExcludedFiles []match.Matcher   `config:"exclude_files"`
	IncludedFiles []match.Matcher   `config:"include_files"`
	Symlinks      bool              `config:"symlinks"`
	RecursiveGlob bool              `config:"recursive_glob"`
	Fingerprint   fingerprintConfig `config:"fingerprint"`
}

func defaultFileScannerConfig() fileScannerConfig {
	return fileScannerConfig{
		Symlinks:      false,
		RecursiveGlob: true,
		Fingerprint: fingerprintConfig{
			Enabled: true,
			Offset:  0,
			Length:  DefaultFingerprintSize,
			Growing: false,
		},
	}
}

// fileScanner looks for files which match the patterns in paths.
// It is able to exclude files and symlinks.
type fileScanner struct {
	smallFilesWarned atomic.Bool
	paths            []string
	cfg              fileScannerConfig
	log              *logp.Logger
	compression      string
	// completedFingerprints holds paths already complete on the previous watch scan
	// (growing mode). They need no bridging header (see needsBridgingRaw), so
	// attachBridgingRaw skips re-encoding it and toFileDescriptor may reuse an open
	// harvester's fingerprint for them.
	// Only fileWatcher.watch advances it, so prospector enumeration can't wrongly suppress it.
	completedFingerprints map[string]struct{}

	// walkGroups are glob patterns grouped by the base directory to walk;
	// literals are paths without any glob metacharacter. Set once by
	// buildWalkGroups.
	walkGroups map[string]*walkGroup
	literals   []string

	// pathIndex maps each pattern to its position in paths; pathsCanOverlap records
	// whether any two patterns can match the same file. Together they let GetFiles
	// resolve a duplicate-identity collision from the walk's scan-order index
	// instead of rescanning paths (see matchedEarlier). Set once by buildWalkGroups.
	pathIndex       map[string]int
	pathsCanOverlap bool

	// dirCache is the shared process-wide directory cache; nil means read directly.
	// dirCacheMaxAge is min(check_interval, maxDirCacheAge) and is passed per call.
	dirCache       *dirCache
	dirCacheMaxAge time.Duration

	// harvesterState holds open harvesters' descriptors for fingerprint reuse;
	// nil disables reuse.
	harvesterState *fileStateTable

	// Everything below exists only to avoid per-file allocations

	hasher       hash.Hash
	readBuffer   []byte
	sumBuffer    [sha256.Size]byte
	rawHexBuffer []byte
	// lastCount is the number of unique files the previous scan produced.
	lastCount int
}

func newFileScanner(logger *logp.Logger, paths []string, config fileScannerConfig, compression string) (*fileScanner, error) {
	return newFileScannerWithCache(logger, paths, config, compression, nil, 0, nil)
}

// newFileScannerWithCache is like newFileScanner but accepts a shared dirCache
// and the per-call maxAge (typically min(check_interval, maxDirCacheAge)).
// dc=nil means directory reads go directly to the OS without caching.
func newFileScannerWithCache(logger *logp.Logger, paths []string, config fileScannerConfig, compression string, dc *dirCache, maxAge time.Duration, harvesterState *fileStateTable) (*fileScanner, error) {
	s := fileScanner{
		paths:          paths,
		cfg:            config,
		log:            logger.Named("scanner"),
		hasher:         sha256.New(),
		compression:    compression,
		dirCache:       dc,
		dirCacheMaxAge: maxAge,
		harvesterState: harvesterState,
	}

	if s.cfg.Fingerprint.Enabled {
		if s.cfg.Fingerprint.Length < MinFingerprintSize {
			err := fmt.Errorf("fingerprint size %d bytes cannot be smaller than %d bytes", config.Fingerprint.Length, MinFingerprintSize)
			return nil, fmt.Errorf("error while reading configuration of fingerprint: %w", err)
		}
		if s.cfg.Fingerprint.Length > MaxFingerprintSize {
			s.log.Warnf("fingerprint length %d bytes exceeds the maximum of %d bytes, capping to the maximum",
				s.cfg.Fingerprint.Length, MaxFingerprintSize)
			s.cfg.Fingerprint.Length = MaxFingerprintSize
		}
		s.log.Debugf("fingerprint mode enabled: offset %d, length %d, growing %t",
			s.cfg.Fingerprint.Offset, s.cfg.Fingerprint.Length, s.cfg.Fingerprint.Growing)
		s.readBuffer = make([]byte, s.cfg.Fingerprint.Length)
		if s.cfg.Fingerprint.Growing {
			s.rawHexBuffer = make([]byte, hex.EncodedLen(int(s.cfg.Fingerprint.Length)))
		}
	}

	err := s.resolveRecursiveGlobs(config)
	if err != nil {
		return nil, err
	}
	err = s.normalizeGlobPatterns()
	if err != nil {
		return nil, err
	}

	s.buildWalkGroups()

	return &s, nil
}

// resolveRecursiveGlobs expands `**` from the globs in multiple patterns
func (s *fileScanner) resolveRecursiveGlobs(c fileScannerConfig) error {
	if !c.RecursiveGlob {
		s.log.Debug("recursive glob disabled")
		return nil
	}

	s.log.Debug("recursive glob enabled")
	var paths []string
	for _, path := range s.paths {
		patterns, err := file.GlobPatterns(path, RecursiveGlobDepth)
		if err != nil {
			return err
		}
		if len(patterns) > 1 {
			s.log.Debugf("%q expanded to %#v", path, patterns)
		}
		paths = append(paths, patterns...)
	}
	s.paths = paths
	return nil
}

// normalizeGlobPatterns calls `filepath.Abs` on all the globs from config
func (s *fileScanner) normalizeGlobPatterns() error {
	paths := make([]string, len(s.paths))
	for i, path := range s.paths {
		pathAbs, err := filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("failed to get the absolute path for %s: %w", path, err)
		}
		paths[i] = pathAbs
	}
	s.paths = paths
	return nil
}

// matchedTarget is a file already accepted for a FileID during a scan: its path
// and the scan-order index (position in s.paths) of the pattern that matched it.
// The index lets matchedEarlier resolve a later collision on the same FileID
// without rescanning s.paths (except when patterns can overlap).
type matchedTarget struct {
	name  string
	order int
}

// GetFiles walks each configured pattern's base directory a single time,
// filtering inline so files are excluded as they are discovered, and returns
// the matched descriptors, per-scan metrics, and the prefixes this scan could
// not resolve.
func (s *fileScanner) GetFiles(opts loginp.FileScanOptions) loginp.ScanResults {
	if opts.CurrentTime.IsZero() {
		opts.CurrentTime = time.Now()
	}

	st := s.newScanState(opts)

	for _, lit := range s.literals {
		if _, err := os.Lstat(lit); err != nil {
			if isObservationError(err) {
				st.recordUnobservable(lit)
			}
			continue
		}
		st.process(lit, s.pathIndex[lit])
	}

	for _, g := range s.walkGroups {
		s.walk(g, st)
	}

	return st.results()
}

// scanState is the mutable state of a single GetFiles scan. It is the walkSink
// the directory walk reports to, and the literal-path loop feeds it the same way.
type scanState struct {
	s    *fileScanner
	opts loginp.FileScanOptions

	// fdByName holds the descriptors GetFiles will return, keyed by filename.
	fdByName map[string]loginp.FileDescriptor
	// uniqueIDs maps a file identity to the path that claimed it, used to detect
	// when a symlink or a second glob resolves to an already-known target.
	uniqueIDs map[string]matchedTarget
	// uniqueFiles holds filenames already processed, used to filter duplicate
	// matches when multiple globs match the same file.
	uniqueFiles map[string]struct{}
	// unobservable collects path prefixes the scan could not read/stat/open due to
	// a resource or permission error rather than the path being gone. The watcher
	// uses them to postpone delete detection so a transient failure does not wipe
	// registry state and re-ingest files.
	unobservable map[string]struct{}
	// vanished collects paths that were listed but had disappeared by the time
	// the scan inspected them, which happens for a delete but also for a rename
	// between listing a directory and reading its contents.
	vanished map[string]struct{}

	metrics loginp.FileScanMetrics
}

// newScanState allocates the per-scan maps, pre-sized from the previous scan's
// returned count.
func (s *fileScanner) newScanState(opts loginp.FileScanOptions) *scanState {
	return &scanState{
		s:            s,
		opts:         opts,
		fdByName:     make(map[string]loginp.FileDescriptor, s.lastCount),
		uniqueIDs:    make(map[string]matchedTarget, s.lastCount),
		uniqueFiles:  make(map[string]struct{}, s.lastCount),
		unobservable: map[string]struct{}{},
		vanished:     map[string]struct{}{},
	}
}

// recordUnobservable marks path as a prefix the scan could not observe, counting
// it once.
func (st *scanState) recordUnobservable(path string) {
	if _, ok := st.unobservable[path]; ok {
		return
	}
	st.unobservable[path] = struct{}{}
	st.metrics.ScanErrors++
}

// recordVanished marks path as listed but no longer there.
func (st *scanState) recordVanished(path string) {
	st.vanished[path] = struct{}{}
}

func (st *scanState) recordPathError(path string, err error) {
	switch {
	case isObservationError(err):
		st.recordUnobservable(path)
	case isMissing(err):
		st.recordVanished(path)
	}
}

// results assembles the scan outcome and records the descriptor count as the
// size hint for the next scan's maps.
func (st *scanState) results() loginp.ScanResults {
	st.metrics.FilesUnique = int64(len(st.fdByName))
	st.s.lastCount = len(st.fdByName)

	unobservable := slices.Sorted(maps.Keys(st.unobservable))
	st.s.debugLogUnobservable(unobservable)

	return loginp.ScanResults{
		Files:        st.fdByName,
		Metrics:      st.metrics,
		Unobservable: unobservable,
		Vanished:     slices.Sorted(maps.Keys(st.vanished)),
	}
}

// process evaluates one matched filename: it filters duplicates, builds an ingest
// target and file descriptor, resolves file-identity collisions against paths
// already matched this scan, and records the descriptor (or the relevant metric)
// in the scan state. orderIndex is the position in s.paths of the pattern that
// matched filename, used to resolve identity collisions deterministically.
func (st *scanState) process(filename string, orderIndex int) {
	s, opts := st.s, st.opts
	st.metrics.FilesMatched++

	// in case multiple globs match on the same file we filter out duplicates
	if _, knownFile := st.uniqueFiles[filename]; knownFile {
		st.metrics.FilesNoIngestTarget++
		return
	}
	st.uniqueFiles[filename] = struct{}{}

	it, err := s.getIngestTarget(filename)
	if err != nil {
		if errors.Is(err, errFileEmpty) {
			st.metrics.FilesEmpty++
			return
		}

		s.log.Debugf("cannot create an ingest target for file %q: %s", filename, err)
		if errors.Is(err, errFileIgnored) {
			st.metrics.FilesIgnored++
			return
		}

		st.metrics.FilesNoIngestTarget++
		if it.symlink && isMissing(err) {
			// A dangling symlink stays listed indefinitely, so holding its state
			// would defer the delete forever.
			return
		}
		st.recordPathError(filename, err)
		return
	}

	fd, err := s.toFileDescriptor(&it)
	if errors.Is(err, errFileTooSmall) {
		st.metrics.FilesNoIngestTarget++
		if s.smallFilesWarned.CompareAndSwap(false, true) {
			s.log.Warnf("ingestion from some files will be delayed, files need to be at "+
				"least %d in size for ingestion to start. To change this "+
				"behaviour set 'prospector.scanner.fingerprint.length' and "+
				"'prospector.scanner.fingerprint.offset'. "+
				"Enable debug logging to see all file names of delayed files.",
				s.cfg.Fingerprint.Offset+s.cfg.Fingerprint.Length)
		}
		s.log.Debugf("cannot start ingesting from file %q: %s", filename, err)
		return
	}
	if err != nil {
		st.metrics.FilesNoIngestTarget++
		// The path can disappear between getIngestTarget's stat and opening it
		// for fingerprinting, even if the directory listing was fresh.
		st.recordPathError(filename, err)
		s.log.Warnf("cannot create a file descriptor for an ingest target %q: %s", filename, err)
		return
	}

	fileID := fd.FileID()
	if known, exists := st.uniqueIDs[fileID]; exists {
		st.metrics.FilesNoIngestTarget++

		// The same file is reachable via more than one path. Keep the path
		// the previous implementation would have, so the returned filename is
		// stable across scans; otherwise the "path" identity would change (file
		// re-ingested) or the fingerprint identity could open another file.
		if !s.matchedEarlier(filename, orderIndex, known.name, known.order) {
			s.log.Warnf("%q points to an already known ingest target %q. Skipping", fd.Filename, known.name)
			return
		}
		s.log.Debugf("%q supersedes already matched ingest target %q for the same file", filename, known.name)
		// the superseded descriptor was already counted as ignored if it
		// matched the ignore options; take that back so FilesIgnored counts
		// only the descriptors actually returned
		if oldFd, ok := st.fdByName[known.name]; ok && isFileIgnored(oldFd, opts) {
			st.metrics.FilesIgnored--
		}
		delete(st.fdByName, known.name)
	}
	st.uniqueIDs[fileID] = matchedTarget{name: filename, order: orderIndex}
	if !opts.SuppressBridgingRaw {
		s.attachBridgingRaw(&fd)
	}
	st.fdByName[filename] = fd
	if isFileIgnored(fd, opts) {
		st.metrics.FilesIgnored++
	}
}

// debugLogUnobservable logs a sample of the path prefixes a scan could not
// observe (permissions or file-descriptor exhaustion). prefixes must be sorted.
func (s *fileScanner) debugLogUnobservable(prefixes []string) {
	if len(prefixes) == 0 || !s.log.IsDebug() {
		return
	}
	const maxSamples = 5
	sample := prefixes[:min(len(prefixes), maxSamples)]
	s.log.Debugf("scan could not observe %d path(s) (permissions or file-descriptor exhaustion); first %d: %v",
		len(prefixes), len(sample), sample)
}

// walkGroup is a set of (absolute, ** expanded) glob patterns that share the same
// base directory, indexed by their depth below that directory so the walker only
// tests a file against the patterns that can possibly match it.
type walkGroup struct {
	root string
	// patterns is in ascending depth order, then configured order, so that
	// matchLeaf's first-match break is deterministic.
	patterns []walkPattern
}

// buildWalkGroups partitions s.paths into literal paths and walk groups keyed by
// their base directory, so patterns sharing a base read the tree only once.
// A pattern with a malformed component can match nothing; it is reported and
// dropped here.
func (s *fileScanner) buildWalkGroups() {
	// Index every pattern by its position, and record whether any two patterns can
	// match the same file. When none can, the walk's matched pattern is the file's
	// scan-order position, so matchedEarlier resolves collisions from these indices
	// instead of rescanning paths.
	s.pathIndex = make(map[string]int, len(s.paths))
	for i, p := range s.paths {
		if _, ok := s.pathIndex[p]; !ok {
			s.pathIndex[p] = i
		}
	}
	s.pathsCanOverlap = pathsCanOverlap(s.paths)

	groups := map[string]*walkGroup{}
	var literals []string
	for _, path := range s.paths {
		if !hasGlobMeta(path) {
			literals = append(literals, path)
			continue
		}

		root := globRoot(path)
		wp, err := newWalkPattern(root, path, s.pathIndex[path])
		if err != nil {
			s.log.Errorf("invalid glob pattern %q: %v", path, err)
			continue
		}
		g := groups[root]
		if g == nil {
			g = &walkGroup{root: root}
			groups[root] = g
		}
		g.patterns = append(g.patterns, wp)
	}
	for _, g := range groups {
		slices.SortStableFunc(g.patterns, func(a, b walkPattern) int {
			return len(a.comps) - len(b.comps)
		})
	}
	s.walkGroups = groups
	s.literals = literals
}

// walkPattern is a group pattern together with its path components below the
// group root, used to decide component-wise whether a directory can lead to a
// match.
type walkPattern struct {
	pattern string
	comps   []string
	// leafPrefix and leafSuffix are the literal text at either end of the last
	// component. Every file the pattern matches starts and ends with them, so a
	// name failing either is rejected without running filepath.Match.
	leafPrefix, leafSuffix string
	// orderIndex is the pattern's position in s.paths, carried through to process
	// so a matched file's scan order is known without rescanning s.paths.
	orderIndex int
}

// newWalkPattern splits pattern below root and validates every component with
// path.Match, which unlike filepath.Match parses the whole component whatever
// the name. On a separator-free component the two agree on whether a name
// matches, so a component accepted here never makes filepath.Match fail.
func newWalkPattern(root, pattern string, orderIndex int) (walkPattern, error) {
	comps := patternComponents(root, pattern)
	if len(comps) == 0 {
		return walkPattern{}, fmt.Errorf("no path component below base directory %q", root)
	}
	for _, c := range comps {
		if _, err := path.Match(c, ""); err != nil {
			return walkPattern{}, err
		}
	}
	leaf := comps[len(comps)-1]
	return walkPattern{
		pattern:    pattern,
		comps:      comps,
		leafPrefix: literalPrefix(leaf),
		leafSuffix: literalSuffix(leaf),
		orderIndex: orderIndex,
	}, nil
}

// matchName reports whether name matches comp. comp was validated by
// newWalkPattern, so filepath.Match cannot fail.
func matchName(comp, name string) bool {
	matched, _ := filepath.Match(comp, name)
	return matched
}

// leafCandidates narrows sorted names to those that can match at least one
// pattern: a match must start with its pattern's literal prefix, and names
// sharing a prefix are contiguous when sorted, so each pattern selects one
// block. The enclosing span of every block is returned; a pattern without a
// literal prefix widens it to the whole slice. matchLeaf's per-pattern check
// covers names inside the span but outside a block.
func leafCandidates(names []string, exact []walkPattern) []string {
	lo, hi := len(names), 0
	for _, p := range exact {
		if p.leafPrefix == "" {
			return names
		}
		start, _ := slices.BinarySearch(names, p.leafPrefix)
		end := start
		for end < len(names) && strings.HasPrefix(names[end], p.leafPrefix) {
			end++
		}
		lo, hi = min(lo, start), max(hi, end)
	}
	if lo >= hi {
		return nil
	}
	return names[lo:hi]
}

func (s *fileScanner) readNames(dir string, shared bool) ([]string, error) {
	if s.dirCache != nil {
		return s.dirCache.readDirNames(dir, s.dirCacheMaxAge, shared)
	}
	return osDirNames(dir)
}

func (s *fileScanner) readEntries(dir string, shared bool) ([]os.DirEntry, error) {
	if s.dirCache != nil {
		return s.dirCache.readDirEntries(dir, s.dirCacheMaxAge, shared)
	}
	return os.ReadDir(dir)
}

// walkSink receives what a walk finds: every entry matching one of the group's
// patterns, and the prefixes it could not read.
type walkSink interface {
	process(filename string, orderIndex int)
	recordUnobservable(prefix string)
	recordVanished(prefix string)
}

// walk traverses g.root once and hands sink every entry matching one of the
// group's patterns. A directory is only descended into when its name matches
// the next component of some pattern. Pattern depth bounds the recursion, which
// preserves the RecursiveGlobDepth cap and makes symlink cycles safe.
func (s *fileScanner) walk(g *walkGroup, sink walkSink) {
	// rec reads dir, whose entries are at childDepth below the root. alive holds
	// the patterns whose components matched every ancestor directory of dir.
	var rec func(dir string, depth int, alive []walkPattern)
	rec = func(dir string, depth int, alive []walkPattern) {
		childDepth := depth + 1

		// Patterns ending at this level match entries; deeper ones may match
		// below it.
		var exact, deeper []walkPattern
		for _, p := range alive {
			switch {
			case len(p.comps) == childDepth:
				exact = append(exact, p)
			case len(p.comps) > childDepth:
				deeper = append(deeper, p)
			}
		}

		// Only a path this scan already saw listed can vanish. The walk root
		// coming from config missing should not be in 'vanished'.
		listed := depth > 0
		onReadError := func(err error) {
			switch {
			case isObservationError(err):
				sink.recordUnobservable(dir)
			case listed && isMissing(err):
				sink.recordVanished(dir)
			}
			s.log.Debugf("cannot read directory %q: %s", dir, err)
		}

		// matchLeaf matches one entry name against the exact patterns. Ancestor
		// components were already matched on the way down, so only the last is
		// checked here, and the full path is built only on a match.
		matchLeaf := func(name string) {
			for _, p := range exact {
				if !strings.HasPrefix(name, p.leafPrefix) || !strings.HasSuffix(name, p.leafSuffix) {
					continue
				}
				if matchName(p.comps[childDepth-1], name) {
					sink.process(filepath.Join(dir, name), p.orderIndex)
					break
				}
			}
		}

		shared := depth == 0 // only cache the walk root

		if len(deeper) == 0 {
			// Leaf: names only; Readdirnames avoids DirEntry allocation.
			names, err := s.readNames(dir, shared)
			if err != nil {
				onReadError(err)
				return
			}
			for _, name := range leafCandidates(names, exact) {
				matchLeaf(name)
			}
			return
		}

		// Non-leaf: DirEntry values needed for IsDir / IsSymlink checks.
		entries, err := s.readEntries(dir, shared)
		if err != nil {
			onReadError(err)
			return
		}

		for _, e := range entries {
			matchLeaf(e.Name())

			isDir := e.IsDir()
			isSymlink := e.Type()&os.ModeSymlink != 0
			if !isDir && !isSymlink {
				continue
			}
			// Keep the patterns whose next component matches this directory name;
			// none matching means nothing below this directory can ever match.
			var childAlive []walkPattern
			for _, p := range deeper {
				if matchName(p.comps[childDepth-1], e.Name()) {
					childAlive = append(childAlive, p)
				}
			}
			if len(childAlive) == 0 {
				continue
			}
			full := filepath.Join(dir, e.Name())
			if !isDir {
				// Resolve the symlink to decide whether to descend.
				info, statErr := os.Stat(full)
				if statErr != nil {
					if isObservationError(statErr) {
						sink.recordUnobservable(full)
					}
					continue
				}
				isDir = info.IsDir()
			}
			if isDir {
				rec(full, childDepth, childAlive)
			}
		}
	}
	rec(g.root, 0, g.patterns)
}

// globMagic is the set of glob metacharacters filepath.Match recognises. On
// Windows the backslash is the path separator, so it does not escape there.
var globMagic = func() string {
	if filepath.Separator == '\\' {
		return `*?[`
	}
	return `*?[\`
}()

// hasGlobMeta reports whether path contains any glob metacharacter.
func hasGlobMeta(path string) bool {
	return strings.ContainsAny(path, globMagic)
}

// literalPrefix returns the leading part of a glob component that has no
// metacharacter.
func literalPrefix(comp string) string {
	if i := strings.IndexAny(comp, globMagic); i >= 0 {
		return comp[:i]
	}
	return comp
}

// literalSuffix returns the trailing part of a glob component that has no
// metacharacter. A ']' counts as one so that the body of a character class is
// never taken for literal text.
func literalSuffix(comp string) string {
	if i := strings.LastIndexAny(comp, globMagic+"]"); i >= 0 {
		return comp[i+1:]
	}
	return comp
}

// globRoot returns the longest leading directory of pattern that has no glob
// metacharacter — the directory from which the tree is walked.
func globRoot(pattern string) string {
	dir := pattern
	for hasGlobMeta(dir) {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return dir
}

// patternComponents returns pattern's path segments below root. root must be an
// ancestor of pattern.
func patternComponents(root, pattern string) []string {
	rel := strings.TrimPrefix(pattern, root)
	rel = strings.TrimPrefix(rel, string(filepath.Separator))
	if rel == "" {
		return nil
	}
	return strings.Split(rel, string(filepath.Separator))
}

// scanOrderIndex returns the index of the first pattern in s.paths that matches
// filename, reproducing the order filepath.Glob processed matches in (s.paths is
// ordered by configured path, then ascending recursive depth). Scanning all of
// s.paths keeps it correct when configured paths overlap.
func (s *fileScanner) scanOrderIndex(filename string) int {
	for i, p := range s.paths {
		if ok, _ := filepath.Match(p, filename); ok {
			return i
		}
	}

	return len(s.paths) // unreachable, rank last
}

// matchedEarlier reports whether path a would have been processed before path b
// by the previous filepath.Glob implementation. The earlier pattern wins; ties
// break on path components, mirroring Glob's per-directory sort. Used only to keep
// the same path when two resolve to the same file, preserving the old behavior.
//
// aIndex and bIndex are the walk's scan-order indices (each path's matched pattern
// position in s.paths). They are authoritative only when patterns cannot overlap;
// when they can, a file may match an earlier pattern than the walk used, so the
// indices are recomputed with scanOrderIndex.
func (s *fileScanner) matchedEarlier(a string, aIndex int, b string, bIndex int) bool {
	if s.pathsCanOverlap {
		aIndex, bIndex = s.scanOrderIndex(a), s.scanOrderIndex(b)
	}
	if aIndex != bIndex {
		return aIndex < bIndex
	}
	// filepath.Glob sorts names per directory, so its order is lexicographic on
	// path components, not full-path bytes. The two diverge when a sibling name is
	// a byte-prefix of another and the next byte sorts before '/' (e.g. Glob visits
	// "d" before "d-x", yet "d-x/a" < "d/z").
	sep := string(filepath.Separator)
	for {
		ac, aRest, aMore := strings.Cut(a, sep)
		bc, bRest, bMore := strings.Cut(b, sep)
		if ac != bc {
			return ac < bc
		}
		if !aMore || !bMore {
			return !aMore && bMore
		}
		a, b = aRest, bRest
	}
}

// pathsCanOverlap reports whether any two patterns can match the same file. It is
// conservative: it rules a pair out only when an aligned component is a differing
// literal in both (soundly proving no path matches both), so it never returns
// false when an overlap is possible. When false, matchedEarlier can trust the
// walk's index and skip scanOrderIndex.
func pathsCanOverlap(paths []string) bool {
	sep := string(filepath.Separator)
	comps := make([][]string, len(paths))
	for i, p := range paths {
		comps[i] = strings.Split(p, sep)
	}
	for i := range len(comps) {
		for j := i + 1; j < len(comps); j++ {
			// Different segment counts can never match the same path: wildcards
			// don't cross the separator and "**" is already expanded, so
			// filepath.Match requires equal segment counts.
			if len(comps[i]) != len(comps[j]) {
				continue
			}
			if patternsCanCoMatch(comps[i], comps[j]) {
				return true
			}
		}
	}
	return false
}

// patternsCanCoMatch reports whether two equal-length component lists could match
// a common path. It returns false only on a provable disjointness: an aligned
// component that is a literal (no glob metacharacter) in both and differs. Any
// other pair is treated as possibly overlapping.
func patternsCanCoMatch(a, b []string) bool {
	for k := range a {
		if !hasGlobMeta(a[k]) && !hasGlobMeta(b[k]) && a[k] != b[k] {
			return false
		}
	}
	return true
}

type ingestTarget struct {
	filename         string
	originalFilename string
	symlink          bool
	info             commonfile.ExtendedFileInfo
}

func (s *fileScanner) getIngestTarget(filename string) (it ingestTarget, err error) {
	if s.isFileExcluded(filename) {
		return it, ignoredFileError(fmt.Sprintf("file %q is excluded from ingestion", filename))
	}

	if !s.isFileIncluded(filename) {
		return it, ignoredFileError(fmt.Sprintf("file %q is not included in ingestion", filename))
	}

	it.filename = filename
	it.originalFilename = filename

	info, err := os.Lstat(it.filename) // to determine if it's a symlink
	if err != nil {
		return it, fmt.Errorf("failed to lstat %q: %w", it.filename, err)
	}
	if info.IsDir() {
		return it, fmt.Errorf("file %q is a directory", it.filename)
	}

	symlink := info.Mode()&os.ModeSymlink > 0

	// we don't need to process empty files
	if !symlink && info.Size() == 0 {
		return it, errFileEmpty
	}

	it.info = commonfile.ExtendFileInfo(info)
	it.symlink = symlink

	if it.symlink {
		if !s.cfg.Symlinks {
			return it, fmt.Errorf("file %q is a symlink and they're disabled", it.filename)
		}

		// now we know it's a symlink, we stat with link resolution
		info, err := os.Stat(it.filename)
		if err != nil {
			return it, fmt.Errorf("failed to stat the symlink %q: %w", it.filename, err)
		}
		// we don't need to process empty files
		if info.Size() == 0 {
			return it, errFileEmpty
		}

		it.info = commonfile.ExtendFileInfo(info)
		it.originalFilename, err = filepath.EvalSymlinks(it.filename)
		if err != nil {
			s.log.Debugf("finding path to original file has failed %s: %+v", it.filename, err)
			it.originalFilename = it.filename
		}

		if s.isFileExcluded(it.originalFilename) {
			return it, ignoredFileError(fmt.Sprintf("file %q->%q is excluded from ingestion", it.filename, it.originalFilename))
		}

		if !s.isFileIncluded(it.originalFilename) {
			return it, ignoredFileError(fmt.Sprintf("file %q->%q is not included in ingestion", it.filename, it.originalFilename))
		}
	}

	return it, nil
}

// cachedFingerprint returns a reusable descriptor for the open file at
// it.filename. The file at the path and the cached descriptor must both have the
// device and inode the harvester opened, the fingerprint must be complete, and
// size, modification time, and change time must match.
func (s *fileScanner) cachedFingerprint(it *ingestTarget) (loginp.FileDescriptor, bool) {
	// On most file systems a writer can restore mtime but not ctime, so reuse
	// needs a ctime. A same-size rewrite within the timestamps' precision, or on
	// a file system that derives ctime from mtime, keeps the old fingerprint
	// until the file changes again; filestream does not support editing file
	// contents in place.
	ctime := changeTime(it.info)
	if ctime == 0 {
		return loginp.FileDescriptor{}, false
	}
	// attachBridgingRaw encodes the header from readBuffer, which only a fresh
	// read of this file fills.
	if s.needsBridgingRaw(it.filename) {
		return loginp.FileDescriptor{}, false
	}

	cached, pin, ok := s.harvesterState.PinnedDescriptor(it.filename)
	// The harvester opens its file after the scan that produced the cached
	// descriptor, so the two can describe different files. The package
	// GetOSState, unlike the method, does not write the shared Info's cache.
	if !ok || cached.Info == nil || !cached.Fingerprint.Complete() ||
		!pin.IsSame(commonfile.GetOSState(it.info)) ||
		!pin.IsSame(commonfile.GetOSState(cached.Info)) ||
		cached.Info.Size() != it.info.Size() ||
		!cached.Info.ModTime().Equal(it.info.ModTime()) ||
		changeTime(cached.Info) != ctime {
		return loginp.FileDescriptor{}, false
	}
	return cached, true
}

// toFileDescriptor builds a FileDescriptor for the given ingest target.
// With fingerprinting enabled, it computes the file's identity according to
// the threshold rules:
//
//   - !Enabled: no fingerprint; FileID falls back to OS state.
//   - an open harvester holds the same unchanged file: reuse its complete
//     fingerprint without reading (see cachedFingerprint).
//   - dataSize <= offset: file is too small to read anything from offset;
//     return errFileTooSmall.
//   - dataSize >= offset+length: read bytes[offset:offset+length] and hash
//     with SHA-256 (FingerprintID.Sum, so Complete() is true). The growing-mode
//     bridging raw header is added later by attachBridgingRaw, not here.
//   - dataSize in (offset, offset+length) under growing mode: read
//     bytes[offset:dataSize] and carry its hex as FingerprintID.Raw, leaving
//     Sum empty so Complete() is false.
//   - dataSize in (offset, offset+length) under non-growing mode: return
//     errFileTooSmall (today's static-fingerprint behaviour).
//
// GZIP is honoured: all reads are on the decompressed stream.
func (s *fileScanner) toFileDescriptor(it *ingestTarget) (fd loginp.FileDescriptor, err error) {
	fd.Filename = it.filename
	fd.Info = it.info

	if !s.cfg.Fingerprint.Enabled {
		return fd, nil
	}

	if cached, ok := s.cachedFingerprint(it); ok {
		// Drop any Raw the harvester's descriptor kept: this path needs no
		// bridging header, and a fresh read would not carry one either.
		fd.Fingerprint = loginp.FingerprintID{Sum: cached.Fingerprint.Sum}
		fd.GZIP = cached.GZIP
		return fd, nil
	}

	offset := s.cfg.Fingerprint.Offset
	length := s.cfg.Fingerprint.Length
	threshold := offset + length

	var osFile *os.File
	osFile, fd.GZIP, err = s.openFingerprintSource(it)
	if osFile != nil {
		defer osFile.Close()
	}
	if err != nil {
		return fd, err
	}

	var file io.ReadSeeker = osFile
	if fd.GZIP {
		gzFile, err := newGzipSeekerReader(osFile, int(threshold))
		if err != nil {
			return fd, fmt.Errorf("failed to create gzip seeker: %w", err)
		}
		defer gzFile.Close()
		file = gzFile
	}

	// Seek to offset (for both growing and static paths).
	if offset != 0 {
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			// Seek past EOF (file smaller than offset) — untrackable.
			if errors.Is(err, io.EOF) {
				return fd, fmt.Errorf(
					"file %q is smaller than fingerprint offset %d: %w",
					fd.Filename, offset, errFileTooSmall)
			}
			return fd, fmt.Errorf("failed to seek %q to offset: %w", fd.Filename, err)
		}
	}

	// Read up to `length` bytes from offset into the read buffer.
	n, err := io.ReadFull(file, s.readBuffer[:length])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return fd, fmt.Errorf("failed to read %q for fingerprinting: %w", fd.Filename, err)
	}

	// Growing fingerprint path
	if int64(n) < length {
		// File is below threshold: bytes available from offset is n < length.
		if !s.cfg.Fingerprint.Growing {
			return fd, fmt.Errorf(
				"only %d bytes readable from offset %d in %q, expected at least %d bytes for fingerprinting: %w",
				n, offset, fd.Filename, length, errFileTooSmall)
		}

		if n == 0 {
			// nothing readable from offset — also untrackable
			return fd, fmt.Errorf(
				"file %q has no bytes available from offset %d: %w",
				fd.Filename, offset, errFileTooSmall)
		}

		// Growing mode small file: hex of bytes[offset:offset+n].
		fd.Fingerprint = loginp.FingerprintID{Raw: s.rawHex(s.readBuffer[:n])}

		return fd, nil
	}

	// File at or above threshold: compute SHA-256 of bytes[offset:offset+length].
	s.hasher.Reset()
	s.hasher.Write(s.readBuffer[:length])
	// hexBuffer is allocated on the stack. sumBuffer can't because Sum() is an
	// interface call
	var hexBuffer [2 * sha256.Size]byte
	hex.Encode(hexBuffer[:], s.hasher.Sum(s.sumBuffer[:0]))
	fd.Fingerprint = loginp.FingerprintID{Sum: string(hexBuffer[:])}

	return fd, nil
}

// rawHex returns hex(b) with the reusable buffer
func (s *fileScanner) rawHex(b []byte) string {
	n := hex.Encode(s.rawHexBuffer, b)
	return string(s.rawHexBuffer[:n])
}

// openFingerprintSource opens the file the fingerprint is read from and reports
// whether that file is GZIP. Callers must close a non-nil *os.File.
func (s *fileScanner) openFingerprintSource(it *ingestTarget) (osFile *os.File, isGZIP bool, err error) {
	switch s.compression {
	case CompressionNone:
		if err = s.checkFingerprintSize(it); err != nil {
			return nil, false, err
		}

	case CompressionGZIP:
		isGZIP = true

	case CompressionAuto:
		// Open the file to check its magic bytes
		osFile, err = openIngestTarget(it)
		if err != nil {
			return osFile, false, err
		}
		isGZIP, err = IsGZIP(osFile)
		if err != nil {
			return osFile, false, fmt.Errorf("failed to check if %q is gzip: %w",
				it.originalFilename, err)
		}
		if !isGZIP {
			err = s.checkFingerprintSize(it)
		}
		return osFile, isGZIP, err
	}

	osFile, err = openIngestTarget(it)
	return osFile, isGZIP, err
}

func openIngestTarget(it *ingestTarget) (*os.File, error) {
	osFile, err := os.Open(it.originalFilename)
	if err != nil {
		return nil, fmt.Errorf("fileScanner: failed to open %q to create FileDescriptor: %w", it.originalFilename, err)
	}
	return osFile, nil
}

// checkFingerprintSize reports errFileTooSmall when the stat size cannot yield
// a fingerprint. Not applicable to GZIP files.
func (s *fileScanner) checkFingerprintSize(it *ingestTarget) error {
	offset := s.cfg.Fingerprint.Offset
	threshold := offset + s.cfg.Fingerprint.Length

	// At or below the offset nothing is readable from it, regardless of mode.
	if it.info.Size() <= offset {
		return fmt.Errorf(
			"filesize of %q is %d bytes, less than fingerprint offset %d: %w",
			it.filename, it.info.Size(), offset, errFileTooSmall)
	}
	if !s.cfg.Fingerprint.Growing && it.info.Size() < threshold {
		return fmt.Errorf(
			"filesize of %q is %d bytes, expected at least %d bytes for fingerprinting: %w",
			it.filename, it.info.Size(), threshold, errFileTooSmall)
	}
	return nil
}

// attachBridgingRaw sets a complete descriptor's raw header. It must run right
// after toFileDescriptor read fd's file, while readBuffer still holds its header.
func (s *fileScanner) attachBridgingRaw(fd *loginp.FileDescriptor) {
	if !fd.Fingerprint.Complete() || !s.needsBridgingRaw(fd.Filename) {
		return
	}
	fd.Fingerprint.Raw = s.rawHex(s.readBuffer[:s.cfg.Fingerprint.Length])
}

// needsBridgingRaw reports whether a complete descriptor for path carries the
// raw header, so the watcher and prospector can match it to a growing entry.
func (s *fileScanner) needsBridgingRaw(path string) bool {
	if !s.cfg.Fingerprint.Growing {
		return false
	}
	_, done := s.completedFingerprints[path]
	return !done
}

func (s *fileScanner) isFileExcluded(file string) bool {
	return len(s.cfg.ExcludedFiles) > 0 && s.matchAny(s.cfg.ExcludedFiles, file)
}

func (s *fileScanner) isFileIncluded(file string) bool {
	return len(s.cfg.IncludedFiles) == 0 || s.matchAny(s.cfg.IncludedFiles, file)
}

// matchAny checks if the text matches any of the regular expressions
func (s *fileScanner) matchAny(matchers []match.Matcher, text string) bool {
	for _, m := range matchers {
		if m.MatchString(text) {
			return true
		}
	}
	return false
}
