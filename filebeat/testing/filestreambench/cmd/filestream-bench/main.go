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
	"syscall"
	"time"

	bench "github.com/elastic/beats/v7/filebeat/testing/filestreambench"
	"github.com/elastic/beats/v7/pkg/logp"
)

// Exit codes: 0 pass, 1 benchmark failed, 2 harness or usage error.
const exitHarness = 2

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "run":
		os.Exit(runCmd(os.Args[2:]))
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: filestream-bench run [flags]   (run -h for flags)")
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
	allowUnconfined := fs.Bool("allow-unconfined", false, "run without limits when no cgroup can be delegated; results are informational")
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
	if err := bench.EnterScope(); err != nil {
		if !*allowUnconfined {
			log.Errorw("Cannot confine filebeat; pass --allow-unconfined to run without limits", "error", err)
			return exitHarness
		}
		log.Warnw("Cannot confine filebeat", "error", err)
	}
	cfg := bench.RunConfig{CPUs: *cpus, GOMEMLIMIT: *gomemlimit, TimeLimit: bench.Duration(*timeLimit), Hold: bench.Duration(*hold)}
	cfg.Files, err = bench.ParseCount(*files)
	if err == nil && *memoryMax != "" {
		cfg.MemoryMax, err = bench.ParseSize(*memoryMax)
	}
	if err == nil && *filebeat == "" {
		err = errors.New("--filebeat is required")
	}
	if err == nil && *reps < 1 {
		err = fmt.Errorf("--reps must be at least 1, got %d", *reps)
	}
	if err != nil {
		log.Errorw("Invalid flags", "error", err)
		return exitHarness
	}
	runner, err := bench.NewRunner(log, *allowUnconfined)
	if err != nil {
		log.Errorw("Cannot confine filebeat", "error", err)
		return exitHarness
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	worst := bench.OutcomePass
	for rep := 1; rep <= *reps; rep++ {
		cfg.Repetition = rep
		res := runner.Run(ctx, bench.RunOptions{
			Config:    cfg,
			Filebeat:  *filebeat,
			WorkDir:   *workDir,
			SinkDir:   *sinkDir,
			OutDir:    filepath.Join(*out, cfg.ID()),
			KeepHome:  *keepHome,
			ColdCache: *coldCache,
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
