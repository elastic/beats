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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"

	"github.com/elastic/beats/v7/pkg/logp"
	pkgtesting "github.com/elastic/beats/v7/pkg/testing"
)

const (
	// defaultSettle keeps filebeat running after the last line arrives for
	// two scans of the default 10s check_interval, so that a file read
	// again shows up as duplicates.
	defaultSettle       = 20 * time.Second
	defaultStopTimeout  = 30 * time.Second
	defaultPollInterval = 100 * time.Millisecond
	progressInterval    = 30 * time.Second
)

// Environment variables that name the host in results.
const (
	machineTypeEnv = "FILESTREAMBENCH_MACHINE_TYPE" // e.g. n2-standard-8
	imageEnv       = "FILESTREAMBENCH_IMAGE"        // the VM image
)

// RunOptions configures one run.
type RunOptions struct {
	Config   RunConfig
	Filebeat string // the filebeat binary under test
	WorkDir  string // each run creates a directory here for the corpus and filebeat's home
	SinkDir  string // each run creates a directory here for the sink; filebeat's home when empty
	OutDir   string // receives results.json and diagnostics
	KeepHome bool   // keep the run's directories after the run

	// Zero values mean the defaults above; tests shorten them.
	settle, stopTimeout, pollInterval time.Duration
	env                               []string // added to filebeat's environment
	memoryStorageOK                   bool     // t.TempDir may be on tmpfs
	started                           func()   // called once filebeat runs
}

// Runner runs filebeat under the configured limits.
type Runner struct {
	log *logp.Logger
	lim limiter
	// cores is the harness's CPU set before any run narrowed it.
	cores    [][]int // physical cores, each its threads
	coresErr error
}

// NewRunner prepares to confine filebeat in the cgroup EnterScope delegated.
// Without one it fails, unless allowUnconfined is set: then filebeat runs
// without limits or memory measurement and results are not enforced.
func NewRunner(log *logp.Logger, allowUnconfined bool) (*Runner, error) {
	lim, err := newLimiter()
	if err != nil {
		if !allowUnconfined || !errors.Is(err, errNoCgroup) {
			return nil, err
		}
		log.Warnw("Running filebeat without limits; results are informational", "error", err)
		lim = unconfined{}
	}
	cores, err := hostCores()
	return &Runner{log: log, lim: lim, cores: cores, coresErr: err}, nil
}

// Run generates the corpus, runs filebeat until delivery completes or the
// time limit passes, verifies the sink and writes the results to o.OutDir.
// Any failure to run or measure is a harness_error result.
func (r *Runner) Run(ctx context.Context, o RunOptions) *Result {
	res := &Result{Config: o.Config, StartedAt: time.Now().UTC(), FilebeatExitCode: -1, Host: hostInfo(), Harness: harnessInfo()}
	if err := r.run(ctx, o, res); err != nil {
		res.Reason, res.Detail = ReasonHarnessError, err.Error()
	}
	res.FinishedAt = time.Now().UTC()
	// validate refuses an empty OutDir, which would write to the current dir.
	if o.OutDir != "" {
		if err := WriteResult(o.OutDir, res); err != nil {
			r.log.Errorw("Cannot write results", "error", err)
			res.Reason, res.Detail = ReasonHarnessError, strings.TrimPrefix(res.Detail+"; "+err.Error(), "; ")
		}
	}
	r.log.Infow("Run finished", "id", o.Config.ID(), "reason", res.Reason, "detail", res.Detail,
		"delivery_seconds", res.DeliverySeconds, "delivery", res.Delivery.String(),
		"working_set_peak", HumanSize(res.Memory.PeakWorkingSetBytes), "anon_peak", HumanSize(res.Memory.PeakAnonBytes))
	return res
}

func (o *RunOptions) validate() error {
	if o.OutDir == "" {
		return errors.New("an output dir is required")
	}
	// First, so that results.json can record why the run was refused. Files
	// of an earlier run with the same ID would pass for this run's.
	if err := os.RemoveAll(o.OutDir); err != nil {
		return fmt.Errorf("clear output dir: %w", err)
	}
	if err := os.MkdirAll(o.OutDir, 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	if runtime.GOOS == "windows" {
		return errors.New("runs stop filebeat with SIGTERM, which Windows does not have")
	}
	o.settle = cmp.Or(o.settle, defaultSettle)
	o.stopTimeout = cmp.Or(o.stopTimeout, defaultStopTimeout)
	o.pollInterval = cmp.Or(o.pollInterval, defaultPollInterval)
	switch {
	case o.Config.Files < 1:
		return fmt.Errorf("files must be positive, got %d", o.Config.Files)
	case o.Config.TimeLimit <= 0:
		return fmt.Errorf("time limit must be positive, got %s", o.Config.TimeLimit)
	case o.WorkDir == "":
		return errors.New("a work dir is required")
	case o.Config.Hold < 0:
		return fmt.Errorf("hold must not be negative, got %s", o.Config.Hold)
	case o.Config.CPUs < 0:
		return fmt.Errorf("CPUs must not be negative, got %d", o.Config.CPUs)
	case o.Config.ProfileEvery != 0 && o.Config.ProfileEvery < Duration(time.Minute):
		// Periodic profiles are named by the minute.
		return fmt.Errorf("profile interval must be at least 1m, got %s", o.Config.ProfileEvery)
	}
	// filebeat runs in its home, so the paths it is given must be absolute.
	var err error
	if o.WorkDir, err = filepath.Abs(o.WorkDir); err != nil {
		return fmt.Errorf("resolve work dir: %w", err)
	}
	if o.SinkDir != "" {
		if o.SinkDir, err = filepath.Abs(o.SinkDir); err != nil {
			return fmt.Errorf("resolve sink dir: %w", err)
		}
	}
	for _, dir := range []string{o.WorkDir, o.SinkDir} {
		if s := literalPathBreaker(dir); s != "" {
			return fmt.Errorf("%s must not contain %q", dir, s)
		}
	}
	_, err = gomemlimitValue(o.Config)
	return err
}

// literalPathBreaker returns what in path filebeat would not read literally:
// it reads the corpus through a glob and expands ${...} and %{...} in its
// configuration.
func literalPathBreaker(path string) string {
	breakers := []string{"*", "?", "[", "${", "%{"}
	if runtime.GOOS != "windows" {
		breakers = append(breakers, `\`) // a glob escape, not a separator
	}
	for _, s := range breakers {
		if strings.Contains(path, s) {
			return s
		}
	}
	return ""
}

// gomemlimitValue resolves RunConfig.GOMEMLIMIT to filebeat's GOMEMLIMIT, "" for none.
func gomemlimitValue(c RunConfig) (string, error) {
	switch c.GOMEMLIMIT {
	case GOMEMLIMITOff, "":
		return "", nil
	case GOMEMLIMITCap:
		if c.MemoryMax <= 0 {
			return "", errors.New("GOMEMLIMIT=cap needs a memory cap")
		}
		return strconv.FormatInt(c.MemoryMax, 10), nil
	default:
		v, err := ParseSize(c.GOMEMLIMIT)
		if err != nil {
			return "", fmt.Errorf("invalid GOMEMLIMIT: %w", err)
		}
		return strconv.FormatInt(v, 10), nil
	}
}

func (r *Runner) run(ctx context.Context, o RunOptions, res *Result) error {
	if err := o.validate(); err != nil {
		return err
	}
	bin, err := binaryInfo(ctx, o.Filebeat, filebeatEnv(os.Environ(), "", o.env))
	if err != nil {
		return err
	}
	res.Binary = bin

	// Before writing the corpus: on tmpfs each file would take a page of RAM.
	if err := os.MkdirAll(o.WorkDir, 0o755); err != nil {
		return fmt.Errorf("create work dir: %w", err)
	}
	if _, err := storageFS(o.WorkDir, o.memoryStorageOK); err != nil {
		return err
	}
	// Every run works in directories it creates, so it never deletes a file
	// it did not write.
	work, err := os.MkdirTemp(o.WorkDir, "run-")
	if err != nil {
		return fmt.Errorf("create run dir: %w", err)
	}
	home := filepath.Join(work, "home")
	sinkParent := home
	if o.SinkDir != "" {
		if err := os.MkdirAll(o.SinkDir, 0o755); err != nil {
			return fmt.Errorf("create sink dir: %w", err)
		}
		if sinkParent, err = os.MkdirTemp(o.SinkDir, "run-"); err != nil {
			return fmt.Errorf("create run sink dir: %w", err)
		}
	}
	defer func() {
		if o.KeepHome {
			r.log.Infow("Keeping the run's files", "dir", work, "sink", sinkParent)
			return
		}
		_ = os.RemoveAll(work)
		if o.SinkDir != "" {
			_ = os.RemoveAll(sinkParent)
		}
	}()
	spec := DefaultCorpusSpec(o.Config.Files)
	began := time.Now()
	corpus, err := GenerateCorpus(ctx, filepath.Join(work, "corpus"), spec)
	if err != nil {
		return err
	}
	r.log.Infow("Corpus ready", "dir", corpus.Dir, "files", spec.Files, "lines", spec.TotalLines(), "took", time.Since(began))
	if !o.Config.WarmCache {
		if err := dropCorpusCache(corpus); err != nil {
			r.log.Warnw("Corpus may be in the page cache", "error", err)
		} else {
			res.ColdCache = true
		}
	}

	sink := filepath.Join(sinkParent, "sink")
	for _, d := range []string{filepath.Join(home, "data"), filepath.Join(home, "logs"), sink} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}
	if err := r.checkStorage(corpus, home, sink, o.memoryStorageOK, res); err != nil {
		return err
	}

	p, err := pkgtesting.AvailableTCP4Port()
	if err != nil {
		return fmt.Errorf("find a free port: %w", err)
	}
	port := int(p)
	cfg, err := renderBeatConfig(beatConfig{CorpusGlob: corpus.Glob(), SinkDir: sink, SinkBytes: spec.TotalBytes(), HTTPPort: port, ProfileRates: o.Config.ProfileEvery > 0})
	if err != nil {
		return err
	}
	cfgPath := filepath.Join(home, "filebeat.yml")
	for _, p := range []string{cfgPath, filepath.Join(o.OutDir, "filebeat.yml")} {
		if err := os.WriteFile(p, cfg, 0o600); err != nil {
			return fmt.Errorf("write filebeat.yml: %w", err)
		}
	}

	limits, err := r.limits(o.Config, res)
	if err != nil {
		return err
	}
	stderr, err := os.Create(filepath.Join(o.OutDir, "filebeat-stderr.log"))
	if err != nil {
		return fmt.Errorf("create filebeat stderr log: %w", err)
	}
	defer stderr.Close()
	// stopFilebeat, not ctx, ends filebeat, so that it is stopped gracefully.
	// The absolute path: filebeat starts in its home, where a relative one would not resolve.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), res.Binary.Path, "--strict.perms=false", "-c", cfgPath, //nolint:gosec // the binary under test is the harness's input
		"--path.home", home, "--path.data", filepath.Join(home, "data"), "--path.logs", filepath.Join(home, "logs"))
	cmd.Dir = home
	cmd.Stdout, cmd.Stderr = stderr, stderr
	cmd.Env = filebeatEnv(os.Environ(), res.Limits.GOMEMLIMIT, o.env)

	err = r.observe(ctx, o, cmd, limits, spec, sink, port, res)
	// memlog's log.json is an append log cut back at every checkpoint: up
	// to 10 MiB of noise in a number that is trended.
	res.RegistryBytes = dirSize(filepath.Join(home, "data", "registry"), "log.json")
	if cerr := os.CopyFS(filepath.Join(o.OutDir, "logs"), os.DirFS(filepath.Join(home, "logs"))); cerr != nil {
		r.log.Warnw("Cannot keep filebeat logs", "error", cerr)
	}
	return err
}

// checkStorage records the filesystems of the run and refuses memory-backed
// ones: their files are memory the cgroup counts and cannot reclaim, and
// fsync on them is free, so the numbers would not compare with a disk.
// storageFS returns the filesystem of dir and refuses one held in memory,
// unless memoryOK, since file data there is memory the cap counts.
func storageFS(dir string, memoryOK bool) (string, error) {
	fs, err := fsType(dir)
	if err == nil && (fs == "tmpfs" || fs == "ramfs") && !memoryOK {
		err = fmt.Errorf("%s is on %s; use --work-dir and --sink-dir on a disk", dir, fs)
	}
	return fs, err
}

func (r *Runner) checkStorage(corpus *Corpus, home, sink string, memoryOK bool, res *Result) error {
	var err error
	st := &res.Storage
	for _, d := range []struct {
		dir string
		fs  *string
	}{{corpus.Dir, &st.CorpusFS}, {home, &st.HomeFS}, {sink, &st.SinkFS}} {
		if *d.fs, err = storageFS(d.dir, memoryOK); err != nil {
			return err
		}
	}
	p50, worst, err := fsyncLatency(filepath.Join(home, "data"))
	if err != nil {
		return err
	}
	st.FsyncP50Seconds, st.FsyncMaxSeconds = p50.Seconds(), worst.Seconds()
	rp50, rworst, err := corpusReadLatency(corpus)
	if err != nil {
		return err
	}
	st.CorpusReadP50Seconds, st.CorpusReadMaxSeconds = rp50.Seconds(), rworst.Seconds()
	r.log.Infow("Storage", "corpus_fs", st.CorpusFS, "home_fs", st.HomeFS, "sink_fs", st.SinkFS,
		"fsync_p50", p50, "fsync_max", worst, "corpus_read_p50", rp50, "corpus_read_max", rworst)
	return nil
}

// corpusReadLatency times reading the first block of 100 files spread over
// the corpus. After eviction it is the latency of the scanner's fingerprint
// reads, which run one file at a time before any harvester starts.
func corpusReadLatency(c *Corpus) (p50, worst time.Duration, err error) {
	n := min(100, c.Spec.Files)
	buf := make([]byte, 4096)
	lat := make([]time.Duration, 0, n)
	for i := range n {
		began := time.Now()
		f, err := os.Open(c.FilePath(i * c.Spec.Files / n))
		if err != nil {
			return 0, 0, fmt.Errorf("corpus read probe: %w", err)
		}
		_, err = f.Read(buf)
		f.Close()
		if err != nil {
			return 0, 0, fmt.Errorf("corpus read probe: %w", err)
		}
		lat = append(lat, time.Since(began))
	}
	slices.Sort(lat)
	return lat[len(lat)/2], lat[len(lat)-1], nil
}

// fsyncLatency times 4 KiB synced writes in dir: 100 of them, or as many as
// fit in two seconds.
func fsyncLatency(dir string) (p50, worst time.Duration, err error) {
	f, err := os.CreateTemp(dir, "fsync-probe-")
	if err != nil {
		return 0, 0, fmt.Errorf("fsync probe: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	defer f.Close()
	buf := make([]byte, 4096)
	var lat []time.Duration
	for deadline := time.Now().Add(2 * time.Second); len(lat) < 100 && time.Now().Before(deadline); {
		began := time.Now()
		if _, err := f.WriteAt(buf, 0); err != nil {
			return 0, 0, fmt.Errorf("fsync probe: %w", err)
		}
		if err := f.Sync(); err != nil {
			return 0, 0, fmt.Errorf("fsync probe: %w", err)
		}
		lat = append(lat, time.Since(began))
	}
	slices.Sort(lat)
	return lat[len(lat)/2], lat[len(lat)-1], nil
}

// limits resolves what filebeat is confined to and records it in res.
func (r *Runner) limits(c RunConfig, res *Result) (limitSpec, error) {
	spec := limitSpec{MemoryMax: c.MemoryMax}
	res.Limits.Method = r.lim.method()
	res.Limits.MemoryMaxBytes = c.MemoryMax
	res.Limits.NoFileSoft, res.Limits.NoFileHard = nofileLimit()
	res.Limits.GOMEMLIMIT, _ = gomemlimitValue(c)
	// Filestream keeps a descriptor per file until it has been inactive for
	// 5 minutes, which is after a static backlog has been delivered.
	if hard := res.Limits.NoFileHard; hard > 0 && hard < uint64(c.Files)+1024 { //nolint:gosec // files is positive
		return spec, fmt.Errorf("the open files limit %d is below %d files plus 1024", hard, c.Files)
	}
	if c.CPUs <= 0 {
		return spec, nil
	}
	if r.coresErr != nil {
		return spec, r.coresErr
	}
	cores := r.cores
	cpus, err := chooseCPUs(cores, c.CPUs)
	if err != nil {
		return spec, err
	}
	var rest []int
	for _, t := range slices.Concat(cores...) {
		if !slices.Contains(cpus, t) {
			rest = append(rest, t)
		}
	}
	if len(rest) == 0 {
		r.log.Warnw("Filebeat gets every CPU; the harness shares them", "cpus", formatCPUList(cpus))
	} else if err := pinHarness(rest); err != nil {
		return spec, err
	}
	spec.CPUs = cpus
	res.Limits.CPUList = formatCPUList(cpus)
	return spec, nil
}

// filebeatEnv drops the Go runtime settings the harness controls, so the
// caller's environment cannot change filebeat's memory behaviour unseen.
func filebeatEnv(environ []string, gomemlimit string, extra []string) []string {
	out := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return k == "GOGC" || k == "GOMEMLIMIT" || k == "GOMAXPROCS" || k == "GODEBUG" || k == scopeEnv
	})
	if gomemlimit != "" {
		out = append(out, "GOMEMLIMIT="+gomemlimit)
	}
	return append(out, extra...)
}

// observe starts filebeat, waits for the run to end, stops filebeat and
// fills in the measurements and the verdict.
func (r *Runner) observe(ctx context.Context, o RunOptions, cmd *exec.Cmd, limits limitSpec, spec CorpusSpec, sink string, port int, res *Result) error {
	watcher := NewSinkWatcher(sink, spec.TotalLines())
	steal0 := stealSeconds(limits.CPUs)
	start := time.Now()
	proc, err := r.lim.start(cmd, limits)
	if err != nil {
		return err
	}
	res.Enforced = r.lim.method() != unconfined{}.method()
	pid := cmd.Process.Pid
	if l := processCPUList(pid); l != "" && limits.CPUs != nil {
		res.Limits.CPUList = l
	}
	r.log.Infow("Filebeat started", "pid", pid, "limits", res.Limits, "config", o.Config.ID())
	if o.started != nil {
		o.started()
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	watcher.Start(o.pollInterval)
	base := fmt.Sprintf("http://localhost:%d", port)
	diag := diagnostics{
		statsURL: base + "/stats", statsEvery: statsInterval(spec.Files), files: spec.Files,
		profiler: newProfiler(base, filepath.Join(o.OutDir, "profiles"), limits.MemoryMax), log: r.log,
		profileEvery: time.Duration(o.Config.ProfileEvery),
	}
	if o.Config.NoStats {
		diag.statsEvery = 0
	}
	mon := startMonitor(pid, proc, start, diag, func() int64 { u, _, _ := watcher.Progress(); return u })
	stopProgress := r.logProgress(watcher, proc, spec.TotalLines())

	end := r.wait(ctx, o, watcher, mon, exited, start, limits.CPUs)
	switch unique, _, _ := watcher.Progress(); {
	case end.exited || end.err != nil:
	case unique < spec.TotalLines():
		mon.snapshot(timeoutProfiles)
	default:
		mon.markStopping()
		mon.snapshot(endProfiles)
	}
	if !end.exited {
		select { // filebeat may have exited on its own while profiles were saved
		case err := <-exited:
			end.exited, end.exitedAt, end.err = true, time.Now(), errors.Join(end.err, unexpectedExit(err))
		default:
		}
	}
	if !end.exited {
		var stopErr error
		end.shutdown, end.killed, stopErr = stopFilebeat(cmd, exited, o.stopTimeout)
		end.exitedAt = time.Now()
		end.err = errors.Join(end.err, stopErr)
	}
	stealEnd := stealSeconds(limits.CPUs)
	stopProgress()
	watcher.Stop()
	m := mon.finish()

	oom, oomErr := proc.oomKilled()
	if oom == oomHost {
		oomErr = errors.Join(oomErr, errors.New("the host's OOM killer killed filebeat below its memory cap"))
	}
	cgPeak, _ := proc.peak()
	relErr := proc.release()
	report, verErr := VerifyDelivery(sink, spec)
	res.Delivery = report

	unique, first, last := watcher.Progress()
	if !first.IsZero() {
		res.FirstLineSeconds = first.Sub(start).Seconds()
	}
	if unique == spec.TotalLines() {
		// The watcher stamps a line when it reads it, which after a stop can
		// be after filebeat exited, not when it was written.
		if !end.exitedAt.IsZero() && last.After(end.exitedAt) {
			last = end.exitedAt
		}
		res.DeliverySeconds = last.Sub(start).Seconds()
	}
	res.Memory = MemoryResult{
		PeakWorkingSetBytes:    m.peak.WorkingSet,
		PeakWorkingSetAtTBytes: m.workingSetAtT,
		PeakAnonBytes:          m.peak.Anon,
		AnonAtStopBytes:        m.anonAtStop,
		PeakAnonKernelBytes:    m.peak.AnonKernel,
		CgroupPeakBytes:        cgPeak,
		RSSMaxBytes:            m.rssMax,
		PeakHeapAllocBytes:     m.heapAllocMax,
	}
	res.OpenFilesMax = m.openFilesMax
	res.HarvestersStartedSeconds = m.allStartedAt.Seconds()
	res.Profiles = m.profiles
	res.ShutdownSeconds, res.ShutdownKilled = end.shutdown.Seconds(), end.killed
	res.RunSeconds = end.exitedAt.Sub(start).Seconds()
	if ps := cmd.ProcessState; ps != nil {
		res.FilebeatExitCode = ps.ExitCode()
		res.CPU.Seconds = (ps.UserTime() + ps.SystemTime()).Seconds()
		busy, wall, steal := res.CPU.Seconds, res.RunSeconds, stealEnd
		if end.cpuAtDelivery > 0 && res.DeliverySeconds > 0 {
			busy, wall, steal = end.cpuAtDelivery, res.DeliverySeconds, end.stealAtDelivery
		}
		if wall > 0 {
			res.CPU.AvgPercent = busy / wall * 100
		}
		res.CPU.AfterDeliveryPercent = end.cpuAfterDelivery
		if steal0 >= 0 && steal >= steal0 {
			res.CPU.StealSeconds = new(steal - steal0)
		}
	}
	if err := writeSeriesCSV(filepath.Join(o.OutDir, "samples.csv"), m.series); err != nil {
		r.log.Warnw("Cannot write samples", "error", err)
	}

	if vanished := watcher.Vanished(); len(vanished) > 0 {
		return fmt.Errorf("sink files vanished during the run: %v", vanished)
	}
	if err := errors.Join(end.err, m.err, oomErr, relErr, verErr, watcher.Err()); err != nil {
		return err
	}
	res.Reason = outcome{
		timedOut:    end.timedOut,
		oomKilled:   oom == oomAtCap,
		exitedEarly: end.exited,
		delivery:    time.Duration(res.DeliverySeconds * float64(time.Second)),
		completed:   unique == spec.TotalLines(),
		limit:       time.Duration(o.Config.TimeLimit),
		report:      report,
		killed:      end.killed,
		exitCode:    res.FilebeatExitCode,
	}.reason()
	switch res.Reason {
	case ReasonPass:
	case ReasonUncleanShutdown:
		res.Detail = fmt.Sprintf("%s: exit code %d after SIGTERM, killed %t", res.Reason, res.FilebeatExitCode, res.ShutdownKilled)
	default:
		res.Detail = fmt.Sprintf("%s after %.1fs; %s", res.Reason, res.RunSeconds, report)
	}
	return nil
}

// runEnd is how the wait for delivery ended.
type runEnd struct {
	exited   bool // filebeat exited on its own
	timedOut bool // the time limit passed first
	exitedAt time.Time
	shutdown time.Duration // from the stop signal to exit
	killed   bool          // filebeat ignored the stop signal
	err      error         // the run was interrupted
	// cpuAtDelivery and stealAtDelivery are filebeat's CPU seconds and its
	// CPUs' steal seconds when the last line arrived.
	cpuAtDelivery, stealAtDelivery float64
	// cpuAfterDelivery is filebeat's CPU use from then until the stop, in percent.
	cpuAfterDelivery float64
}

// wait returns when delivery completed and settled, filebeat exited, the
// time limit passed or ctx was cancelled.
func (r *Runner) wait(ctx context.Context, o RunOptions, w *SinkWatcher, mon *monitor, exited <-chan error, start time.Time, cpus []int) runEnd {
	limit := time.NewTimer(time.Duration(o.Config.TimeLimit) - time.Since(start))
	defer limit.Stop()
	select {
	case <-w.Complete():
		cpu, steal := mon.cpuSeconds(), stealSeconds(cpus)
		mon.markDelivered()
		after := max(o.settle, time.Duration(o.Config.Hold))
		r.log.Infow("Every line delivered; watching for duplicates before stopping", "after", time.Since(start), "stop_in", after)
		select {
		case err := <-exited:
			return runEnd{exited: true, exitedAt: time.Now(), err: unexpectedExit(err), cpuAtDelivery: cpu, stealAtDelivery: steal}
		case <-time.After(after):
			end := runEnd{cpuAtDelivery: cpu, stealAtDelivery: steal}
			if cpu > 0 {
				end.cpuAfterDelivery = (mon.cpuSeconds() - cpu) / after.Seconds() * 100
			}
			return end
		case <-ctx.Done():
			return runEnd{err: ctx.Err(), cpuAtDelivery: cpu, stealAtDelivery: steal}
		}
	case err := <-exited:
		return runEnd{exited: true, exitedAt: time.Now(), err: unexpectedExit(err)}
	case <-limit.C:
		r.log.Infow("Time limit reached", "limit", o.Config.TimeLimit)
	case <-ctx.Done():
		return runEnd{err: ctx.Err()}
	}
	return runEnd{timedOut: true}
}

// unexpectedExit separates a filebeat that ran and exited, which is a
// verdict, from one the harness could not wait for.
func unexpectedExit(err error) error {
	var ee *exec.ExitError
	if err == nil || errors.As(err, &ee) {
		return nil
	}
	return fmt.Errorf("wait for filebeat: %w", err)
}

// stopFilebeat asks filebeat to stop and kills it after timeout. It returns
// how long filebeat took to exit and whether it had to be killed.
func stopFilebeat(cmd *exec.Cmd, exited <-chan error, timeout time.Duration) (took time.Duration, killed bool, err error) {
	start := time.Now()
	// ErrProcessDone: filebeat exited just as the harness stopped it.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		_ = cmd.Process.Kill()
		killed = true
	}
	select {
	case err = <-exited:
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		killed = true
		err = <-exited
	}
	return time.Since(start), killed, unexpectedExit(err)
}

func (r *Runner) logProgress(w *SinkWatcher, proc confined, total int64) (stop func()) {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(progressInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				unique, _, _ := w.Progress()
				ws := "n/a"
				if m, ok, _ := proc.memory(); ok {
					ws = HumanSize(m.WorkingSet)
				}
				r.log.Infow("Progress", "delivered", unique, "total", total,
					"percent", fmt.Sprintf("%.1f", float64(unique)*100/float64(total)), "working_set", ws)
			}
		}
	}()
	return func() { close(done) }
}

// outcome is what decides the verdict.
type outcome struct {
	// timedOut is a time limit that passed while filebeat ran; an OOM kill
	// while the harness then saves profiles or stops filebeat does not count.
	timedOut    bool
	oomKilled   bool
	exitedEarly bool // filebeat exited before the harness stopped it
	completed   bool
	delivery    time.Duration
	limit       time.Duration
	report      DeliveryReport
	killed      bool // filebeat ignored SIGTERM until the stop timeout
	exitCode    int  // -1 when a signal ended filebeat
}

func (o outcome) reason() Reason {
	switch {
	case o.timedOut && (!o.completed || o.delivery > o.limit):
		return ReasonTimeout
	case o.oomKilled:
		return ReasonOOMKilled
	case o.exitedEarly:
		return ReasonFilebeatExited
	case !o.completed || o.delivery > o.limit:
		return ReasonTimeout
	case o.report.Duplicates > 0:
		return ReasonDuplicatedLines
	case o.report.Malformed > 0:
		return ReasonMalformedLines
	case o.report.Missing > 0:
		return ReasonLostLines
	case o.killed || o.exitCode != 0:
		return ReasonUncleanShutdown
	default:
		return ReasonPass
	}
}

// binaryInfo identifies the binary; env is the environment filebeat will run with.
func binaryInfo(ctx context.Context, path string, env []string) (BinaryInfo, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return BinaryInfo{}, fmt.Errorf("resolve filebeat path: %w", err)
	}
	f, err := os.Open(abs)
	if err != nil {
		return BinaryInfo{}, fmt.Errorf("open filebeat binary: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return BinaryInfo{}, fmt.Errorf("hash filebeat binary: %w", err)
	}
	info := BinaryInfo{Path: abs, SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(vctx, abs, "version")
	cmd.Env = env
	if out, err := cmd.Output(); err == nil {
		info.Version = strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	}
	return info, nil
}

func harnessInfo() HarnessInfo {
	h := HarnessInfo{BuildURL: os.Getenv("BUILDKITE_BUILD_URL")}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				h.Revision = s.Value
			case "vcs.modified":
				h.Modified = s.Value == "true"
			}
		}
	}
	return h
}

func hostInfo() HostInfo {
	h := HostInfo{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(),
		MachineType: os.Getenv(machineTypeEnv), Image: os.Getenv(imageEnv)}
	h.Name, _ = os.Hostname()
	if lru, err := os.ReadFile("/sys/kernel/mm/lru_gen/enabled"); err == nil {
		h.LRUGen = strings.TrimSpace(string(lru))
	}
	if k, err := host.KernelVersion(); err == nil {
		h.Kernel = k
	}
	if vm, err := mem.VirtualMemory(); err == nil {
		h.MemoryBytes = int64(vm.Total) //nolint:gosec // RAM fits in int64
	}
	if ci, err := cpu.Info(); err == nil && len(ci) > 0 {
		h.CPUModel = ci[0].ModelName
	}
	return h
}

// stealSeconds sums the steal time of cpus, of every CPU when cpus is empty;
// -1 when unknown.
func stealSeconds(cpus []int) float64 {
	times, err := cpu.Times(true)
	if err != nil || len(times) == 0 {
		return -1
	}
	var sum float64
	for _, t := range times {
		n, err := strconv.Atoi(strings.TrimPrefix(t.CPU, "cpu"))
		if err == nil && (len(cpus) == 0 || slices.Contains(cpus, n)) {
			sum += t.Steal
		}
	}
	return sum
}

// dirSize sums the regular files under root except those named skip; it is a
// diagnostic, so errors count as empty.
func dirSize(root string, skip ...string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && !slices.Contains(skip, d.Name()) {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}
