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

// Command filestream-bench checks whether a filebeat build ingests N small
// files exactly once within a memory cap and a time limit.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	bench "github.com/elastic/beats/v7/filebeat/testing/filestreambench"
	"github.com/elastic/beats/v7/pkg/logp"
)

// exitHarness is the exit code of a usage or setup error, as for
// bench.OutcomeHarnessError.
const exitHarness = 2

const usageText = `usage:
  filestream-bench run --filebeat PATH [--files N] [--memory-max M] [flags]   run filebeat and write results
  filestream-bench report [--expect N] DIR|FILE...                            Markdown tables of results
  filestream-bench compare BASE HEAD                                          Markdown table of HEAD against BASE

Each takes -h for its flags.`

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "run":
		os.Exit(runCmd(os.Args[2:]))
	case "report":
		os.Exit(reportCmd(os.Args[2:]))
	case "compare":
		os.Exit(compareCmd(os.Args[2:]))
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, usageText)
	os.Exit(exitHarness)
}

func runCmd(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	files := fs.String("files", "1k", "number of files, e.g. 100k or 1m")
	filebeat := fs.String("filebeat", "", "filebeat binary under test (required)")
	memoryMax := fs.String("memory-max", "", "memory cap for filebeat, e.g. 1GiB; empty for none")
	timeLimit := fs.Duration("time-limit", time.Hour, "time from filebeat's start to the last delivered line")
	cpus := fs.Int("cpus", 0, "CPUs filebeat may use, whole cores first; 0 for all")
	gomemlimit := fs.String("gomemlimit", bench.GOMEMLIMITOff, "filebeat's GOMEMLIMIT: off, cap (the memory cap) or a size")
	reps := fs.Int("reps", 1, "repetitions")
	hold := fs.Duration("hold", 0, "keep filebeat running this long after delivery, measuring memory while idle files close")
	workDir := fs.String("work-dir", defaultWorkDir(), "on a disk; each run creates its corpus and filebeat home in a new directory here and removes it")
	sinkDir := fs.String("sink-dir", "", "where each run creates a directory for delivered lines; filebeat's home when empty")
	out := fs.String("out", filepath.Join("build", "filestreambench"), "results directory; each run writes a subdirectory")
	keepHome := fs.Bool("keep-home", false, "keep the run's corpus, registry, logs and sink; their directories are logged")
	coldCache := fs.Bool("cold-cache", true, "evict the corpus from the page cache before each run")
	noStats := fs.Bool("no-stats", false, "do not read filebeat's /stats, to measure what reading it costs")
	profileEvery := fs.Duration("profile-every", 0, "take CPU, mutex and block profiles and a goroutine dump at this interval; slows filebeat")
	allowUnconfined := fs.Bool("allow-unconfined", false, "run without limits when no cgroup can be delegated; results are informational")
	goal := fs.Bool("goal", false, "the limits are a goal not met yet: report a failure as a warning")
	_ = fs.Parse(args)
	if fs.NArg() > 0 { // flag parsing stops at the first one, ignoring later flags
		fmt.Fprintf(os.Stderr, "unexpected arguments: %q\n", fs.Args())
		return exitHarness
	}

	log, err := logp.NewDevelopmentLogger("filestreambench")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create logger:", err)
		return exitHarness
	}
	cfg := bench.RunConfig{
		CPUs: *cpus, GOMEMLIMIT: *gomemlimit, TimeLimit: bench.Duration(*timeLimit), Hold: bench.Duration(*hold),
		WarmCache: !*coldCache, NoStats: *noStats, Goal: *goal, ProfileEvery: bench.Duration(*profileEvery),
	}
	cfg.Files, err = bench.ParseCount(*files)
	if err == nil && *memoryMax != "" {
		cfg.MemoryMax, err = bench.ParseSize(*memoryMax)
	}
	if err == nil && *filebeat == "" {
		err = errors.New("--filebeat is required")
	}
	if err == nil && *gomemlimit != bench.GOMEMLIMITOff && *gomemlimit != bench.GOMEMLIMITCap {
		// Checked before the run, whose output dir is named after it.
		_, err = bench.ParseSize(*gomemlimit)
	}
	if err == nil && *reps < 1 {
		err = fmt.Errorf("--reps must be at least 1, got %d", *reps)
	}
	if err != nil {
		log.Errorw("Invalid flags", "error", err)
		return exitHarness
	}
	if err := bench.EnterScope(); err != nil {
		if !*allowUnconfined {
			log.Errorw("Cannot confine filebeat; pass --allow-unconfined to run without limits", "error", err)
			return exitHarness
		}
		log.Warnw("Cannot confine filebeat", "error", err)
	}
	runner, err := bench.NewRunner(log, *allowUnconfined)
	if err != nil {
		log.Errorw("Cannot confine filebeat", "error", err)
		return exitHarness
	}

	// Repetitions left by an earlier, longer or interrupted run would be
	// reported with these.
	entries, err := os.ReadDir(*out)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), cfg.Key()+"_rep-") {
			err = errors.Join(err, os.RemoveAll(filepath.Join(*out, e.Name())))
		}
	}
	if err != nil {
		log.Errorw("Cannot clear earlier repetitions", "error", err)
		return exitHarness
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	worst := bench.OutcomePass
	for rep := 1; rep <= *reps; rep++ {
		cfg.Repetition = rep
		res := runner.Run(ctx, bench.RunOptions{
			Config:   cfg,
			Filebeat: *filebeat,
			WorkDir:  *workDir,
			SinkDir:  *sinkDir,
			OutDir:   filepath.Join(*out, cfg.ID()),
			KeepHome: *keepHome,
		})
		fmt.Fprintf(os.Stdout, "%s\t%s\tT=%.1fs\tworking_set_peak=%s\tanon_peak=%s\t%s\n", cfg.ID(), res.Reason, res.DeliverySeconds,
			bench.HumanSize(res.Memory.PeakWorkingSetBytes), bench.HumanSize(res.Memory.PeakAnonBytes), res.Delivery)
		worst = max(worst, res.Outcome())
		if ctx.Err() != nil {
			break
		}
	}
	return worst.ExitCode()
}

// defaultWorkDir is on a disk: /tmp is often tmpfs, which the harness refuses.
func defaultWorkDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.TempDir(), "filestreambench")
	}
	return "/var/tmp/filestreambench"
}

func reportCmd(args []string) int {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	expect := fs.Int("expect", 0, "runs expected; fewer results are reported as an error")
	styleFile := fs.String("style-file", "", "also write the Buildkite annotation style here: success, warning (only goals missed) or error")
	_ = fs.Parse(args)
	if fs.NArg() == 0 {
		usage()
	}
	results, err := bench.LoadResults(fs.Args()...)
	if err == nil {
		err = bench.WriteReport(os.Stdout, results, *expect)
	}
	if err == nil && *styleFile != "" {
		err = os.WriteFile(*styleFile, []byte(bench.ReportStyle(results, *expect)), 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "report:", err)
		return exitHarness
	}
	return 0
}

func compareCmd(args []string) int {
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() != 2 {
		usage()
	}
	base, err := bench.LoadResults(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "compare: base:", err)
		return exitHarness
	}
	head, err := bench.LoadResults(fs.Arg(1))
	if err != nil {
		fmt.Fprintln(os.Stderr, "compare: head:", err)
		return exitHarness
	}
	if err := bench.WriteComparison(os.Stdout, base, head); err != nil {
		fmt.Fprintln(os.Stderr, "compare:", err)
		return exitHarness
	}
	return 0
}
