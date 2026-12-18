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

//go:build linux

package filestreambench

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const cgroupRoot = "/sys/fs/cgroup"

// EnterScope re-executes the harness in a transient systemd scope, of the
// user manager or as root the system manager, that delegates its cgroup
// subtree. It returns nil once re-executed and does not return on success.
func EnterScope() error {
	if os.Getenv(scopeEnv) != "" {
		return nil
	}
	systemdRun, err := exec.LookPath("systemd-run")
	if err != nil {
		return fmt.Errorf("%w: %w", errNoCgroup, err)
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find own executable: %w", err)
	}
	base := []string{"systemd-run"}
	if os.Geteuid() != 0 {
		base = append(base, "--user")
	}
	base = append(base, "--scope", "--quiet", "--collect", "-p", "Delegate=yes")
	// Exec cannot fail over to anything, so try the scope first.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, systemdRun, slices.Concat(base[1:], []string{"--", "true"})...).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s: %w: %s", errNoCgroup, strings.Join(base, " "), err, bytes.TrimSpace(out))
	}
	// The default unit name derives from the PID, which the exec keeps, so it
	// collides when the harness already is the main process of a scope.
	unit := fmt.Sprintf("filestream-bench-%d-%d", os.Getpid(), time.Now().UnixNano())
	args := slices.Concat(base, []string{"--unit", unit, "--", self}, os.Args[1:])
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, scopeEnv+"=") })
	return syscall.Exec(systemdRun, args, append(env, scopeEnv+"=1")) //nolint:gosec // re-executes the harness itself
}

// newLimiter takes over the cgroup subtree EnterScope delegated: the harness
// moves itself into a leaf, so that sibling leaves can hold filebeat.
func newLimiter() (limiter, error) {
	if os.Getenv(scopeEnv) == "" {
		return nil, errNoCgroup
	}
	root, err := ownCgroup()
	if err != nil {
		return nil, err
	}
	// On a hybrid hierarchy, cgroup v2 is mounted elsewhere and root is not one.
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err != nil {
		return nil, fmt.Errorf("%w: %s is not a cgroup v2 directory: %w", errNoCgroup, root, err)
	}
	harness := filepath.Join(root, "harness")
	if err := os.Mkdir(harness, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create harness cgroup: %w", err)
	}
	if err := os.WriteFile(filepath.Join(harness, "cgroup.procs"), []byte(strconv.Itoa(os.Getpid())), 0); err != nil {
		return nil, fmt.Errorf("move harness into its cgroup: %w", err)
	}
	available, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err != nil {
		return nil, fmt.Errorf("read cgroup controllers: %w", err)
	}
	var enable []string
	for c := range strings.FieldsSeq(string(available)) {
		if c == "memory" || c == "cpu" || c == "pids" {
			enable = append(enable, "+"+c)
		}
	}
	if !slices.Contains(enable, "+memory") {
		return nil, fmt.Errorf("%w: memory controller not delegated to %s", errNoCgroup, root)
	}
	if err := os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte(strings.Join(enable, " ")), 0); err != nil {
		return nil, fmt.Errorf("enable cgroup controllers in %s: %w", root, err)
	}
	m := "systemd-run --user --scope"
	if os.Geteuid() == 0 {
		m = "systemd-run --scope"
	}
	return &cgroupLimiter{root: root, how: m}, nil
}

// ownCgroup returns the cgroup v2 directory of the harness.
func ownCgroup() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("read own cgroup: %w", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok {
			return filepath.Join(cgroupRoot, p), nil
		}
	}
	return "", fmt.Errorf("%w: no cgroup v2 entry in /proc/self/cgroup", errNoCgroup)
}

type cgroupLimiter struct {
	root string
	how  string
	runs atomic.Int64
}

func (l *cgroupLimiter) method() string { return l.how }

// start starts cmd directly in a new leaf cgroup, so that filebeat is charged
// from its first allocation.
func (l *cgroupLimiter) start(cmd *exec.Cmd, spec limitSpec) (confined, error) {
	dir := filepath.Join(l.root, fmt.Sprintf("filebeat-%d", l.runs.Add(1)))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create filebeat cgroup: %w", err)
	}
	p := &cgroupProc{dir: dir}
	if err := p.apply(spec); err != nil {
		return nil, errors.Join(err, p.release())
	}
	fd, err := os.Open(dir)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open filebeat cgroup: %w", err), p.release())
	}
	defer fd.Close()
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(fd.Fd())
	// A filebeat that outlives a crashed harness would keep loading the host.
	// The signal follows the forking thread, which startWithAffinity unlocks
	// so that it stays alive.
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	if err := startWithAffinity(cmd, spec.CPUs); err != nil {
		return nil, errors.Join(err, p.release())
	}
	return p, nil
}

type cgroupProc struct {
	dir string
}

func (p *cgroupProc) apply(spec limitSpec) error {
	if spec.MemoryMax <= 0 {
		return nil
	}
	if err := os.WriteFile(filepath.Join(p.dir, "memory.max"), []byte(strconv.FormatInt(spec.MemoryMax, 10)), 0); err != nil {
		return fmt.Errorf("set memory.max: %w", err)
	}
	swap := filepath.Join(p.dir, "memory.swap.max")
	if _, err := os.Stat(swap); err != nil {
		// Without swap accounting the file is absent, and filebeat could
		// swap past its cap unless the host has no swap.
		if swaps, rerr := os.ReadFile("/proc/swaps"); rerr == nil && bytes.Count(bytes.TrimSpace(swaps), []byte("\n")) > 0 {
			return errors.New("the host has swap but no swap accounting to disable it for filebeat")
		}
		return nil
	}
	if err := os.WriteFile(swap, []byte("0"), 0); err != nil {
		return fmt.Errorf("set memory.swap.max: %w", err)
	}
	return nil
}

func (p *cgroupProc) memory() (memSample, bool, error) {
	current, err := readCgroupInt(p.dir, "memory.current")
	if err != nil {
		return memSample{}, false, err
	}
	stat, err := os.ReadFile(filepath.Join(p.dir, "memory.stat"))
	if err != nil {
		return memSample{}, false, fmt.Errorf("read memory.stat: %w", err)
	}
	s, err := parseMemoryStat(current, stat)
	return s, err == nil, err
}

// peak is absent before Linux 5.19.
func (p *cgroupProc) peak() (int64, bool) {
	v, err := readCgroupInt(p.dir, "memory.peak")
	return v, err == nil
}

// oomKilled reads memory.events: oom_kill counts kills by any OOM killer, oom
// counts the times this cgroup's own limit was hit.
func (p *cgroupProc) oomKilled() (oomKind, error) {
	data, err := os.ReadFile(filepath.Join(p.dir, "memory.events"))
	if err != nil {
		return oomNone, fmt.Errorf("read memory.events: %w", err)
	}
	events, err := parseKeyValues("memory.events", data)
	if err != nil {
		return oomNone, err
	}
	switch {
	case events["oom_kill"] == 0:
		return oomNone, nil
	case events["oom"] > 0:
		return oomAtCap, nil
	default:
		return oomHost, nil
	}
}

// release removes the cgroup, killing anything left in it first.
func (p *cgroupProc) release() error {
	_ = os.WriteFile(filepath.Join(p.dir, "cgroup.kill"), []byte("1"), 0)
	var err error
	for range 50 {
		if err = os.Remove(p.dir); err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("remove filebeat cgroup: %w", err)
}

func readCgroupInt(dir, name string) (int64, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", name, err)
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", name, err)
	}
	return v, nil
}

// startWithAffinity starts cmd restricted to cpus. The child inherits the
// affinity of the thread that forks it, so that thread is pinned for the fork.
func startWithAffinity(cmd *exec.Cmd, cpus []int) error {
	if len(cpus) == 0 {
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("start %s: %w", cmd.Path, err)
		}
		return nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var old, set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &old); err != nil {
		return fmt.Errorf("get CPU affinity: %w", err)
	}
	for _, c := range cpus {
		set.Set(c)
	}
	if err := unix.SchedSetaffinity(0, &set); err != nil {
		return fmt.Errorf("set CPU affinity to %v: %w", cpus, err)
	}
	startErr := cmd.Start()
	if err := unix.SchedSetaffinity(0, &old); err != nil {
		return errors.Join(startErr, fmt.Errorf("restore CPU affinity: %w", err))
	}
	if startErr != nil {
		return fmt.Errorf("start %s: %w", cmd.Path, startErr)
	}
	return nil
}

// hostCores lists the cores the harness may run on, grouped by physical core.
func hostCores() ([][]int, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return nil, fmt.Errorf("get CPU affinity: %w", err)
	}
	index := map[string]int{}
	var cores [][]int
	for c := range 1024 {
		if !set.IsSet(c) {
			continue
		}
		topo := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/", c)
		pkg, err1 := os.ReadFile(topo + "physical_package_id")
		core, err2 := os.ReadFile(topo + "core_id")
		id := strconv.Itoa(c) // without topology every CPU is its own core
		if err1 == nil && err2 == nil {
			id = strings.TrimSpace(string(pkg)) + ":" + strings.TrimSpace(string(core))
		}
		i, ok := index[id]
		if !ok {
			i = len(cores)
			index[id] = i
			cores = append(cores, nil)
		}
		cores[i] = append(cores[i], c)
	}
	return cores, nil
}

// pinHarness restricts every thread of the harness to cpus. Threads started
// later inherit the mask from the thread that creates them.
func pinHarness(cpus []int) error {
	var set unix.CPUSet
	for _, c := range cpus {
		set.Set(c)
	}
	// A thread that an unpinned thread starts during a pass keeps the old
	// mask, so pass again until no thread is new.
	pinned := map[int]bool{}
	for {
		tasks, err := os.ReadDir("/proc/self/task")
		if err != nil {
			return fmt.Errorf("list harness threads: %w", err)
		}
		fresh := false
		for _, t := range tasks {
			tid, err := strconv.Atoi(t.Name())
			if err != nil || pinned[tid] {
				continue
			}
			pinned[tid], fresh = true, true
			if err := unix.SchedSetaffinity(tid, &set); err != nil && !errors.Is(err, unix.ESRCH) {
				return fmt.Errorf("pin harness thread %d: %w", tid, err)
			}
		}
		if !fresh {
			return nil
		}
	}
}

// processCPUList returns the CPUs pid may run on, as the kernel reports them.
func processCPUList(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "Cpus_allowed_list:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// openFiles counts the file descriptors pid holds. Since Linux 6.2 the size
// of /proc/<pid>/fd is the count; listing a million entries takes a second.
func openFiles(pid int) (int, bool) {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	var st unix.Stat_t
	if unix.Stat(dir, &st) == nil && st.Size > 0 {
		return int(st.Size), true
	}
	f, err := os.Open(dir)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	n := 0
	for {
		names, err := f.Readdirnames(4096)
		n += len(names)
		if err != nil {
			return n, true
		}
	}
}

// nofileLimit returns the harness's open files limit. Go raised the soft
// limit to the hard limit at startup and restores the original soft limit in
// children; filebeat raises its own again, so the hard limit is what counts.
func nofileLimit() (soft, hard uint64) {
	var rl unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &rl) != nil {
		return 0, 0
	}
	return rl.Cur, rl.Max
}

// dropCorpusCache evicts the corpus's pages from the page cache so filebeat
// reads it from disk. Dentries and inodes stay cached and charged to the
// harness, also as root: drop_caches would free them too and charge them to
// filebeat, making root and non-root runs differ.
func dropCorpusCache(c *Corpus) error {
	fs, err := os.Open(c.Dir)
	if err != nil {
		return fmt.Errorf("open corpus dir: %w", err)
	}
	defer fs.Close()
	if err := unix.Syncfs(int(fs.Fd())); err != nil {
		return fmt.Errorf("sync corpus filesystem: %w", err)
	}
	for i := range c.Spec.Files {
		f, err := os.Open(c.FilePath(i))
		if err != nil {
			return fmt.Errorf("open corpus file: %w", err)
		}
		err = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
		f.Close()
		if err != nil {
			return fmt.Errorf("evict corpus file from page cache: %w", err)
		}
	}
	return nil
}

// fsType names the filesystem that holds path.
func fsType(path string) (string, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return "", fmt.Errorf("statfs %s: %w", path, err)
	}
	// Type is int32 on 32-bit platforms, too narrow for some magic numbers.
	switch uint32(st.Type) { //nolint:gosec // magic numbers fit in 32 bits
	case unix.TMPFS_MAGIC:
		return "tmpfs", nil
	case unix.RAMFS_MAGIC:
		return "ramfs", nil
	case unix.EXT4_SUPER_MAGIC:
		return "ext4", nil
	case unix.XFS_SUPER_MAGIC:
		return "xfs", nil
	case unix.BTRFS_SUPER_MAGIC:
		return "btrfs", nil
	case unix.OVERLAYFS_SUPER_MAGIC:
		return "overlayfs", nil
	case unix.NFS_SUPER_MAGIC:
		return "nfs", nil
	}
	return fmt.Sprintf("0x%x", uint32(st.Type)), nil //nolint:gosec // as above
}
