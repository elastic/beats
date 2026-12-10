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
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeFilebeatEnv); mode != "" {
		os.Exit(fakeFilebeat(mode, os.Args[1:]))
	}
	// Run as filebeat without a mode, the test binary would run every test
	// again, and each would start it again: refuse instead.
	for _, a := range os.Args[1:] {
		if a == "version" || a == "-c" || strings.HasPrefix(a, "--strict.perms") {
			fmt.Fprintf(os.Stderr, "test binary started as filebeat without %s\n", fakeFilebeatEnv)
			os.Exit(3)
		}
	}
	os.Exit(m.Run())
}

// fakeRunOptions runs the test binary as a fake filebeat in mode over a small corpus.
func fakeRunOptions(t *testing.T, mode string, timeLimit time.Duration) RunOptions {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("runs stop filebeat with SIGTERM, which Windows does not have")
	}
	self, err := os.Executable()
	require.NoError(t, err, "find the test binary")
	dir := t.TempDir()
	return RunOptions{
		Config: RunConfig{
			Files: 20, GOMEMLIMIT: GOMEMLIMITOff, TimeLimit: Duration(timeLimit), WarmCache: true,
		},
		Filebeat:     self,
		WorkDir:      filepath.Join(dir, "work"),
		OutDir:       filepath.Join(dir, "out"),
		settle:       200 * time.Millisecond,
		stopTimeout:  2 * time.Second,
		pollInterval: 10 * time.Millisecond,
		// The race detector pauses 1 s at exit, half of stopTimeout.
		env:             []string{fakeFilebeatEnv + "=" + mode, "GORACE=atexit_sleep_ms=0"},
		memoryStorageOK: true,
	}
}

func TestRunVerdicts(t *testing.T) {
	tests := []struct {
		mode      string
		timeLimit time.Duration
		want      Reason
	}{
		{fakeDeliver, time.Minute, ReasonPass},
		{fakeLose, 2 * time.Second, ReasonTimeout},
		{fakeDuplicate, time.Minute, ReasonDuplicatedLines},
		{fakeMalform, time.Minute, ReasonMalformedLines},
		{fakeHang, 2 * time.Second, ReasonTimeout},
		{fakeExit, time.Minute, ReasonFilebeatExited},
		{fakeIgnoreStop, time.Minute, ReasonUncleanShutdown},
		{fakeFailStop, time.Minute, ReasonUncleanShutdown},
		{fakeDeliverSlow, 500 * time.Millisecond, ReasonTimeout},
	}
	for _, tc := range tests {
		t.Run(tc.mode, func(t *testing.T) {
			runner, err := NewRunner(logptest.NewTestingLogger(t, ""), true)
			require.NoError(t, err, "NewRunner")
			o := fakeRunOptions(t, tc.mode, tc.timeLimit)
			stale := filepath.Join(o.OutDir, "profiles", "heap-timeout.pb.gz")
			require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o755), "create an earlier run's profiles")
			require.NoError(t, os.WriteFile(stale, nil, 0o644), "write an earlier run's profile")
			res := runner.Run(t.Context(), o)
			assert.Equalf(t, tc.want, res.Reason, "reason; detail: %s", res.Detail)
			assert.NoFileExists(t, stale, "an earlier run's files are removed")

			written, err := ReadResult(filepath.Join(o.OutDir, ResultFile))
			require.NoError(t, err, "results.json should be written")
			assert.Equal(t, res.Reason, written.Reason, "results.json reason")
			assert.Equal(t, int64(300), res.Delivery.Expected, "20 files of 15 lines")
			left, err := os.ReadDir(o.WorkDir)
			require.NoError(t, err, "read work dir")
			assert.Empty(t, left, "the run's files are removed unless kept")
			assert.Equal(t, tc.mode == fakeIgnoreStop, res.ShutdownKilled, "only a filebeat that ignores SIGTERM is killed")
			assert.GreaterOrEqual(t, res.RunSeconds, res.DeliverySeconds, "filebeat exits after the last line")
			if runtime.GOOS == "linux" {
				assert.NotNil(t, res.CPU.StealSeconds, "steal is read from /proc/stat")
			}
			if tc.want == ReasonPass {
				assert.Positive(t, res.DeliverySeconds, "T of a complete delivery")
				assert.True(t, res.Delivery.Exact(), "a pass has exact delivery")
			}
		})
	}
}

func runFake(t *testing.T, o RunOptions) *Result {
	t.Helper()
	runner, err := NewRunner(logptest.NewTestingLogger(t, ""), true)
	require.NoError(t, err, "NewRunner")
	return runner.Run(t.Context(), o)
}

func TestRunHarnessErrors(t *testing.T) {
	runner, err := NewRunner(logptest.NewTestingLogger(t, ""), true)
	require.NoError(t, err, "NewRunner")

	o := fakeRunOptions(t, fakeDeliver, time.Minute)
	o.Filebeat = filepath.Join(t.TempDir(), "absent")
	res := runner.Run(t.Context(), o)
	assert.Equal(t, ReasonHarnessError, res.Reason, "a missing binary is a harness error")
	assert.Equal(t, 2, res.Outcome().ExitCode(), "harness errors exit 2")

	o = fakeRunOptions(t, fakeDeliver, time.Minute)
	o.Config.GOMEMLIMIT = GOMEMLIMITCap
	res = runner.Run(t.Context(), o)
	assert.Equal(t, ReasonHarnessError, res.Reason, "GOMEMLIMIT=cap without a cap is a harness error")
	assert.Contains(t, res.Detail, "GOMEMLIMIT=cap needs a memory cap", "the refusal keeps its cause")
	assert.FileExists(t, filepath.Join(o.OutDir, ResultFile), "a refused run still writes results.json")

	if runtime.GOOS == "linux" && os.Getenv(scopeEnv) == "" {
		o = fakeRunOptions(t, fakeDeliver, time.Minute)
		o.Config.MemoryMax = 1 << 30
		res = runner.Run(t.Context(), o)
		assert.Equal(t, ReasonHarnessError, res.Reason, "a memory cap without a cgroup is a harness error")
	}
}

func TestRunInterrupted(t *testing.T) {
	runner, err := NewRunner(logptest.NewTestingLogger(t, ""), true)
	require.NoError(t, err, "NewRunner")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	o := fakeRunOptions(t, fakeHang, time.Minute)
	o.started = cancel
	res := runner.Run(ctx, o)
	assert.Equal(t, ReasonHarnessError, res.Reason, "an interrupted run has no verdict")
	assert.Contains(t, res.Detail, context.Canceled.Error(), "the run was interrupted while filebeat ran")
	assert.False(t, res.ShutdownKilled, "filebeat is stopped gracefully")
	assert.Positive(t, res.ShutdownSeconds, "the harness stops filebeat")
}

// TestRunConfined runs the harness's own limits: a memory cap, the OOM
// killer and CPU affinity. It needs a cgroup the user manager delegates.
func TestRunConfined(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cgroup limits need Linux")
	}
	if os.Getenv(scopeEnv) == "" {
		reexecInScope(t, "^TestRunConfined$")
		return
	}
	runner, err := NewRunner(logptest.NewTestingLogger(t, ""), false)
	require.NoError(t, err, "NewRunner in a delegated cgroup")
	hasPeak := hasMemoryPeak()

	t.Run("oom", func(t *testing.T) {
		o := fakeRunOptions(t, fakeAllocate, time.Minute)
		o.Config.MemoryMax = 64 << 20
		res := runner.Run(t.Context(), o)
		assert.Equalf(t, ReasonOOMKilled, res.Reason, "detail: %s", res.Detail)
		assert.True(t, res.Enforced, "limits were applied")
		assert.Equal(t, int64(64<<20), res.Limits.MemoryMaxBytes, "applied cap")
		if hasPeak {
			// The kernel charges a dying OOM victim past memory.max, so the peak may overshoot by pages.
			assert.InDelta(t, int64(64<<20), res.Memory.CgroupPeakBytes, 1<<20, "memory.peak is at the cap")
		}
	})
	t.Run("capped pass", func(t *testing.T) {
		o := fakeRunOptions(t, fakeDeliver, time.Minute)
		o.Config.MemoryMax = 256 << 20
		o.Config.CPUs = 1
		res := runner.Run(t.Context(), o)
		assert.Equalf(t, ReasonPass, res.Reason, "detail: %s", res.Detail)
		assert.Positive(t, res.Memory.PeakWorkingSetBytes, "memory is measured in the cgroup")
		assert.Positive(t, res.Memory.PeakWorkingSetAtTBytes, "the first sample precedes delivery")
		assert.LessOrEqual(t, res.Memory.PeakWorkingSetAtTBytes, res.Memory.PeakWorkingSetBytes, "the peak at T is part of the run's peak")
		assert.Positive(t, res.Memory.AnonAtStopBytes, "memory before the stop is kept")
		if hasPeak {
			assert.Positive(t, res.Memory.CgroupPeakBytes, "memory.peak is read")
		}
		assert.Regexp(t, `^[0-9]+$`, res.Limits.CPUList, "filebeat runs on one CPU")
	})
}

// hasMemoryPeak reports whether this process's cgroup has memory.peak, which
// Linux has had since 5.19.
func hasMemoryPeak() bool {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return false
	}
	p, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "0::")
	if !ok {
		return false
	}
	_, err = os.Stat(filepath.Join("/sys/fs/cgroup", p, "memory.peak")) //nolint:gosec // the kernel names the path
	return err == nil
}

// reexecInScope runs the named test of this binary in a systemd scope that
// delegates its cgroup, and skips when the user manager cannot provide one.
func reexecInScope(t *testing.T, test string) {
	t.Helper()
	probe, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// The scope must delegate a cgroup v2 subtree with the memory controller.
	check := `grep -qw memory "/sys/fs/cgroup$(sed -n 's/^0:://p' /proc/self/cgroup)/cgroup.controllers"`
	if out, err := exec.CommandContext(probe, "systemd-run", "--user", "--scope", "--quiet", "-p", "Delegate=yes", "--", "sh", "-c", check).CombinedOutput(); err != nil {
		t.Skipf("no systemd user scope: %v: %s", err, out)
	}
	cmd := exec.CommandContext(t.Context(), "systemd-run", "--user", "--scope", "--quiet", "--collect", "-p", "Delegate=yes", "--", //nolint:gosec // runs this test binary
		os.Args[0], "-test.run="+test, "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), scopeEnv+"=1")
	out, err := cmd.CombinedOutput()
	assert.NoErrorf(t, err, "%s in a delegated scope:\n%s", test, out)
	assert.Contains(t, string(out), "--- PASS: "+strings.Trim(test, "^$"), "the test should run and pass in the scope")
}

func TestOutcomeReason(t *testing.T) {
	exact := DeliveryReport{Expected: 10, Lines: 10, Unique: 10}
	done := outcome{completed: true, delivery: time.Second, limit: time.Minute, report: exact}
	with := func(f func(*outcome)) outcome { o := done; f(&o); return o }
	tests := []struct {
		name string
		in   outcome
		want Reason
	}{
		{"pass", done, ReasonPass},
		{"oom wins over everything", with(func(o *outcome) { o.oomKilled, o.exitedEarly, o.completed = true, true, false }), ReasonOOMKilled},
		{"exit wins over timeout", with(func(o *outcome) { o.exitedEarly, o.completed = true, false }), ReasonFilebeatExited},
		{"incomplete", with(func(o *outcome) { o.completed = false; o.report.Missing = 3 }), ReasonTimeout},
		{"oom after the limit passed", with(func(o *outcome) { o.timedOut, o.oomKilled, o.completed = true, true, false }), ReasonTimeout},
		{"complete after the limit", with(func(o *outcome) { o.delivery = 2 * time.Minute }), ReasonTimeout},
		{"oom after a late delivery", with(func(o *outcome) { o.timedOut, o.oomKilled, o.delivery = true, true, 2*time.Minute }), ReasonTimeout},
		{"duplicates", with(func(o *outcome) { o.report.Duplicates = 1; o.report.Malformed = 1 }), ReasonDuplicatedLines},
		{"malformed", with(func(o *outcome) { o.report.Malformed = 1; o.report.Missing = 1 }), ReasonMalformedLines},
		{"lost", with(func(o *outcome) { o.report.Missing = 1 }), ReasonLostLines},
		{"killed at stop", with(func(o *outcome) { o.killed, o.exitCode = true, -1 }), ReasonUncleanShutdown},
		{"killed as it exited", with(func(o *outcome) { o.killed = true }), ReasonUncleanShutdown},
		{"failed at stop", with(func(o *outcome) { o.exitCode = 2 }), ReasonUncleanShutdown},
		{"delivery wins over a killed stop", with(func(o *outcome) { o.exitCode = -1; o.report.Duplicates = 1 }), ReasonDuplicatedLines},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.in.reason(), "verdict for %+v", tc.in)
		})
	}
}

func TestFilebeatEnv(t *testing.T) {
	got := filebeatEnv([]string{"PATH=/bin", "GOGC=50", "GOMEMLIMIT=1", "GOMAXPROCS=2", "GODEBUG=x=1", "GOPATH=/go"}, "1024", []string{"X=1"})
	assert.Equal(t, []string{"PATH=/bin", "GOPATH=/go", "GOMEMLIMIT=1024", "X=1"}, got, "Go runtime variables are replaced by the harness's")
}

func TestGOMEMLIMITValue(t *testing.T) {
	tests := []struct {
		name    string
		in      RunConfig
		want    string
		wantErr bool
	}{
		{name: "off", in: RunConfig{GOMEMLIMIT: GOMEMLIMITOff, MemoryMax: 1 << 30}},
		{name: "cap", in: RunConfig{GOMEMLIMIT: GOMEMLIMITCap, MemoryMax: 1 << 30}, want: "1073741824"},
		{name: "cap without a cap", in: RunConfig{GOMEMLIMIT: GOMEMLIMITCap}, wantErr: true},
		{name: "size", in: RunConfig{GOMEMLIMIT: "512MiB"}, want: "536870912"},
		{name: "invalid", in: RunConfig{GOMEMLIMIT: "lots"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := gomemlimitValue(tc.in)
			if tc.wantErr {
				assert.Error(t, err, "invalid GOMEMLIMIT")
				return
			}
			require.NoError(t, err, "valid GOMEMLIMIT")
			assert.Equal(t, tc.want, got, "filebeat's GOMEMLIMIT")
		})
	}
}

func TestRunRefusesMemoryStorage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("filesystem types are checked on Linux")
	}
	shm, err := os.MkdirTemp("/dev/shm", "filestreambench-")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shm) })
	o := fakeRunOptions(t, fakeDeliver, time.Minute)
	o.WorkDir, o.memoryStorageOK = shm, false
	res := runFake(t, o)
	assert.Equal(t, ReasonHarnessError, res.Reason, "a work dir on tmpfs must be refused")
	assert.Contains(t, res.Detail, "tmpfs", "the error names the filesystem")
	assert.NoDirExists(t, filepath.Join(shm, "corpus"), "the corpus is not written to memory")
}

func TestRunHold(t *testing.T) {
	o := fakeRunOptions(t, fakeDeliver, time.Minute)
	o.Config.Hold = Duration(time.Second)
	res := runFake(t, o)
	assert.Equal(t, ReasonPass, res.Reason, "detail: %s", res.Detail)
	held := res.RunSeconds - res.DeliverySeconds
	assert.GreaterOrEqual(t, held, 1.0, "filebeat must keep running for the hold after delivery")
	assert.Contains(t, res.Config.Key(), "_hold-1s", "the hold is part of the configuration")
}

func TestFsyncLatency(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows clock ticks too coarsely to time a fast fsync")
	}
	p50, worst, err := fsyncLatency(t.TempDir())
	require.NoError(t, err, "fsyncLatency")
	assert.Positive(t, p50, "median latency")
	assert.GreaterOrEqual(t, worst, p50, "the worst is at least the median")
}

func TestDirSizeSkips(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "active.dat"), make([]byte, 10), 0o600), "write file")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "log.json"), make([]byte, 100), 0o600), "write file")
	assert.Equal(t, int64(110), dirSize(dir), "every file")
	assert.Equal(t, int64(10), dirSize(dir, "log.json"), "log.json skipped")
}

func TestRunRelativePaths(t *testing.T) {
	o := fakeRunOptions(t, fakeDeliver, time.Minute)
	t.Chdir(filepath.Dir(o.WorkDir))
	var err error
	o.Filebeat, err = filepath.Rel(filepath.Dir(o.WorkDir), o.Filebeat)
	require.NoError(t, err, "relative path to the test binary")
	o.WorkDir, o.SinkDir = "work", "sinks"
	res := runFake(t, o)
	assert.Equal(t, ReasonPass, res.Reason, "relative paths must resolve from the caller's directory; detail: %s", res.Detail)
}

func TestRunKeepsFilesItDidNotWrite(t *testing.T) {
	o := fakeRunOptions(t, fakeDeliver, time.Minute)
	precious := filepath.Join(o.WorkDir, "home", "precious.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(precious), 0o755), "create a home of the user's")
	require.NoError(t, os.WriteFile(precious, []byte("keep"), 0o600), "write the user's file")
	res := runFake(t, o)
	assert.Equal(t, ReasonPass, res.Reason, "detail: %s", res.Detail)
	assert.FileExists(t, precious, "a file the run did not write is kept")
}

func TestValidateRejectsUnliteralPaths(t *testing.T) {
	cfg := RunConfig{Files: 1, TimeLimit: Duration(time.Minute)}
	for name, o := range map[string]RunOptions{
		"glob work dir":     {WorkDir: filepath.Join(t.TempDir(), "bench[1]")},
		"variable sink dir": {WorkDir: t.TempDir(), SinkDir: filepath.Join(t.TempDir(), "${HOME}")},
		"format sink dir":   {WorkDir: t.TempDir(), SinkDir: filepath.Join(t.TempDir(), "%{+yyyy}")},
	} {
		o.Config, o.OutDir = cfg, t.TempDir()
		assert.Errorf(t, o.validate(), "%s is rejected", name)
	}
	t.Run("relative work dir under a glob", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "bench[1]")
		require.NoError(t, os.Mkdir(parent, 0o755), "create parent")
		t.Chdir(parent)
		o := RunOptions{Config: cfg, WorkDir: "work", OutDir: t.TempDir()}
		assert.Error(t, o.validate(), "the resolved path is checked")
	})
}

func TestValidateRejectsShortProfileInterval(t *testing.T) {
	o := RunOptions{Config: RunConfig{Files: 1, TimeLimit: Duration(time.Minute), ProfileEvery: Duration(30 * time.Second)},
		WorkDir: t.TempDir(), OutDir: t.TempDir()}
	assert.Error(t, o.validate(), "profiles are named by the minute")
}

func TestValidateRejectsNegativeLimits(t *testing.T) {
	for name, cfg := range map[string]RunConfig{
		"hold": {Files: 1, TimeLimit: Duration(time.Minute), Hold: -1},
		"CPUs": {Files: 1, TimeLimit: Duration(time.Minute), CPUs: -1},
	} {
		o := RunOptions{Config: cfg, WorkDir: t.TempDir(), OutDir: t.TempDir()}
		assert.Errorf(t, o.validate(), "a negative %s is rejected", name)
	}
}
