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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LoadResults reads results.json files. A directory is searched recursively.
func LoadResults(paths ...string) ([]*Result, error) {
	var out []*Result
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("load results: %w", err)
		}
		if !info.IsDir() {
			r, err := ReadResult(p)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
			continue
		}
		if p, err = filepath.EvalSymlinks(p); err != nil { // WalkDir does not follow a symlinked root
			return nil, fmt.Errorf("load results: %w", err)
		}
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Name() != ResultFile {
				return err
			}
			r, err := ReadResult(path)
			if err == nil {
				out = append(out, r)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no results found")
	}
	return out, nil
}

// summary aggregates the repetitions of one configuration.
type summary struct {
	config        RunConfig
	runs          int
	passes        int
	failures      []Reason // distinct reasons of the runs that did not pass
	delivery      stat     // seconds, over the runs that delivered every line
	readP50       stat     // corpus read latency, seconds
	workingSetAtT stat     // over the runs that delivered every line
	workingSet    stat
	anon          stat
	anonAtStop    stat // over the runs that delivered every line
	cgroupPeak    stat
	cpuAvg        stat
	cpuAfter      stat // after T, over the runs that recorded it
	stop          stat // shutdown seconds, over the runs the harness stopped
	killed        int  // runs killed after ignoring the stop signal
	// failedAt and failedShare are when the failed runs ended and the
	// percentage of lines they delivered: progress towards a goal not met yet.
	failedAt, failedShare stat
	worst                 Outcome
	// from, to and host tell runs made together from runs made apart.
	from, to time.Time
	host     string // empty when the runs used several hosts or did not record one
}

// interleaved reports whether two sets of runs shared a host and overlapped
// in time: only then did they share a disk, which T depends on.
func interleaved(x, y *summary) bool {
	return x.host != "" && x.host == y.host && x.from.Before(y.to) && y.from.Before(x.to)
}

// stat is the median and range of one metric over repetitions.
type stat struct {
	n           int
	med, lo, hi float64
}

func newStat(v []float64) stat {
	if len(v) == 0 {
		return stat{}
	}
	v = slices.Sorted(slices.Values(v))
	s := stat{n: len(v), lo: v[0], hi: v[len(v)-1], med: v[len(v)/2]}
	if len(v)%2 == 0 {
		s.med = (v[len(v)/2-1] + v[len(v)/2]) / 2
	}
	return s
}

// format renders the median, followed by the range when there are repetitions.
func (s stat) format(f func(float64) string) string {
	if s.n == 0 {
		return "n/a"
	}
	if s.n == 1 || s.lo == s.hi {
		return f(s.med)
	}
	return fmt.Sprintf("%s [%s, %s]", f(s.med), f(s.lo), f(s.hi))
}

func formatSeconds(v float64) string {
	return time.Duration(v * float64(time.Second)).Round(100 * time.Millisecond).String()
}

// formatLatency keeps microseconds: corpus reads take tens to hundreds of them.
func formatLatency(v float64) string {
	return time.Duration(v * float64(time.Second)).Round(time.Microsecond).String()
}

func formatBytes(v float64) string { return HumanSize(int64(v)) }

func formatPercent(v float64) string { return fmt.Sprintf("%.0f%%", v) }

func summarize(results []*Result) map[string]*summary {
	groups := map[string][]*Result{}
	for _, r := range results {
		groups[r.Config.Key()] = append(groups[r.Config.Key()], r)
	}
	out := make(map[string]*summary, len(groups))
	for key, rs := range groups {
		s := &summary{config: rs[0].Config, runs: len(rs), host: rs[0].Host.Name}
		var t, read, wsAtT, ws, anon, anonAtStop, peak, cpu, cpuAfter, stop, failedAt, failedShare []float64
		add := func(dst *[]float64, v float64) { // 0 is a value the run did not record
			if v > 0 {
				*dst = append(*dst, v)
			}
		}
		for _, r := range rs {
			if s.from.IsZero() || r.StartedAt.Before(s.from) {
				s.from = r.StartedAt
			}
			if r.FinishedAt.After(s.to) {
				s.to = r.FinishedAt
			}
			if r.Host.Name != s.host {
				s.host = ""
			}
			s.worst = max(s.worst, r.Outcome())
			switch {
			case r.Pass():
				s.passes++
			case !slices.Contains(s.failures, r.Reason):
				s.failures = append(s.failures, r.Reason)
			}
			if !r.Pass() && r.Delivery.Expected > 0 {
				failedAt = append(failedAt, r.RunSeconds)
				failedShare = append(failedShare, float64(r.Delivery.Unique)/float64(r.Delivery.Expected)*100)
			}
			if r.ShutdownKilled {
				s.killed++
			}
			add(&t, r.DeliverySeconds)
			add(&read, r.Storage.CorpusReadP50Seconds)
			add(&stop, r.ShutdownSeconds)
			add(&wsAtT, float64(r.Memory.PeakWorkingSetAtTBytes))
			add(&anonAtStop, float64(r.Memory.AnonAtStopBytes))
			add(&cpuAfter, r.CPU.AfterDeliveryPercent)
			add(&ws, float64(r.Memory.PeakWorkingSetBytes))
			add(&anon, float64(r.Memory.PeakAnonBytes))
			add(&peak, float64(r.Memory.CgroupPeakBytes))
			add(&cpu, r.CPU.AvgPercent)
		}
		s.delivery, s.readP50, s.workingSet, s.anon = newStat(t), newStat(read), newStat(ws), newStat(anon)
		s.cgroupPeak, s.cpuAvg, s.stop, s.workingSetAtT = newStat(peak), newStat(cpu), newStat(stop), newStat(wsAtT)
		s.anonAtStop, s.cpuAfter = newStat(anonAtStop), newStat(cpuAfter)
		s.failedAt, s.failedShare = newStat(failedAt), newStat(failedShare)
		out[key] = s
	}
	return out
}

// filesGroups splits configurations by file count, smallest first. Within one,
// the largest cap comes first: the trend runs before the goals.
func filesGroups(groups ...map[string]*summary) [][]string {
	configs := map[string]RunConfig{}
	for _, g := range groups {
		for k, s := range g {
			configs[k] = s.config
		}
	}
	keys := slices.Collect(maps.Keys(configs))
	slices.SortFunc(keys, func(a, b string) int {
		x, y := configs[a], configs[b]
		return cmp.Or(cmp.Compare(x.Files, y.Files), cmp.Compare(y.MemoryMax, x.MemoryMax), cmp.Compare(y.CPUs, x.CPUs),
			cmp.Compare(gomemlimitRank(x.GOMEMLIMIT), gomemlimitRank(y.GOMEMLIMIT)), strings.Compare(a, b))
	})
	var out [][]string
	for i, k := range keys {
		if i == 0 || configs[k].Files != configs[keys[i-1]].Files {
			out = append(out, nil)
		}
		out[len(out)-1] = append(out[len(out)-1], k)
	}
	return out
}

// gomemlimitRank puts the default, no GOMEMLIMIT, first.
func gomemlimitRank(g string) int {
	if g == GOMEMLIMITOff {
		return 0
	}
	return 1
}

// mark is the emoji of a configuration's worst run.
func (s *summary) mark() string {
	switch s.worst {
	case OutcomePass:
		return "✅"
	case OutcomeGoalMissed:
		return "⚠️"
	default:
		return "❌"
	}
}

// verdict renders the outcome, with when the failed runs ended and the share
// of lines they delivered.
func (s *summary) verdict() string {
	switch {
	case s.worst == OutcomePass && s.config.Goal:
		return s.mark() + " goal met"
	case s.worst == OutcomePass:
		return s.mark() + " pass"
	}
	failures := make([]string, len(s.failures))
	for i, f := range s.failures {
		failures[i] = string(f)
	}
	out := strings.Join(failures, ", ")
	if s.runs > 1 {
		out = fmt.Sprintf("%d of %d runs: %s", s.runs-s.passes, s.runs, out)
	}
	if s.failedAt.n > 0 {
		out += fmt.Sprintf(" at %s, %s delivered", formatSeconds(s.failedAt.med), formatPercent(s.failedShare.med))
	}
	if s.worst == OutcomeGoalMissed {
		return s.mark() + " goal missed: " + out
	}
	return s.mark() + " " + out
}

// stopped renders the shutdown time and how many runs had to be killed.
func (s *summary) stopped() string {
	out := s.stop.format(formatSeconds)
	if s.killed > 0 {
		out += fmt.Sprintf(", killed %d/%d", s.killed, s.runs)
	}
	return out
}

// configHeader names the cells of configCells; Options only when a table
// has any.
func configHeader(withOptions bool) []string {
	h := []string{"Memory cap", "CPUs", "GOMEMLIMIT", "Hold", "Options"}
	if !withOptions {
		return h[:4]
	}
	return h
}

// configCells renders what a configuration varies, other than the file count.
func configCells(c RunConfig, withOptions bool) []string {
	mem, cpus, hold := "uncapped", "all", "none"
	if c.MemoryMax > 0 {
		mem = FormatSize(c.MemoryMax)
	}
	if c.CPUs > 0 {
		cpus = strconv.Itoa(c.CPUs)
	}
	if c.Hold > 0 {
		hold = shortDuration(time.Duration(c.Hold))
	}
	cells := []string{mem, cpus, c.GOMEMLIMIT, hold}
	if withOptions {
		cells = append(cells, cmp.Or(options(c), "none"))
	}
	return cells
}

// options lists the settings that change what a run measures, if any.
func options(c RunConfig) string {
	var opts []string
	if c.WarmCache {
		opts = append(opts, "warm cache")
	}
	if c.NoStats {
		opts = append(opts, "no /stats")
	}
	if c.ProfileEvery > 0 {
		opts = append(opts, "profiles every "+shortDuration(time.Duration(c.ProfileEvery)))
	}
	return strings.Join(opts, ", ")
}

// anyOptions reports whether a table of these configurations needs Options.
func anyOptions(configs ...RunConfig) bool {
	return slices.ContainsFunc(configs, func(c RunConfig) bool { return options(c) != "" })
}

// headerT explains T on a second line, to keep the column narrow.
const headerT = "T<br>(last line)"

// shortDuration drops trailing zero units: 6m rather than 6m0s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if t, ok := strings.CutSuffix(s, "m0s"); ok {
		s = t + "m"
	}
	if t, ok := strings.CutSuffix(s, "h0m"); ok {
		s = t + "h"
	}
	return s
}

// writeRow writes one Markdown table row.
func writeRow(b *strings.Builder, cells ...[]string) {
	b.WriteString("| " + strings.Join(slices.Concat(cells...), " | ") + " |\n")
}

// writeHeader writes a Markdown table header and its separator.
func writeHeader(b *strings.Builder, cells ...[]string) {
	all := slices.Concat(cells...)
	writeRow(b, all)
	b.WriteString(strings.Repeat("|---", len(all)) + "|\n")
}

// WriteReport writes Markdown tables with one row per configuration, one
// table per file count, and the rarely needed measurements folded away. When
// fewer than expect runs left results, it says so first.
func WriteReport(w io.Writer, results []*Result, expect int) error {
	groups := summarize(results)
	var b strings.Builder
	if len(results) < expect {
		fmt.Fprintf(&b, "❌ Only %d of %d runs left results; see the failed jobs.\n\n", len(results), expect)
	}
	for _, keys := range filesGroups(groups) {
		fmt.Fprintf(&b, "#### %s files\n\n", FormatCount(groups[keys[0]].config.Files))
		var configs []RunConfig
		for _, k := range keys {
			configs = append(configs, groups[k].config)
		}
		opts := anyOptions(configs...)
		writeHeader(&b, []string{"Verdict"}, configHeader(opts), []string{headerT, "Working set peak", "Working set peak<br>(until T)", "Anon at stop", "Runs"})
		for _, k := range keys {
			s := groups[k]
			writeRow(&b, []string{s.verdict()}, configCells(s.config, opts), []string{s.delivery.format(formatSeconds),
				s.workingSet.format(formatBytes), s.workingSetAtT.format(formatBytes), s.anonAtStop.format(formatBytes), strconv.Itoa(s.runs)})
		}
		b.WriteString("\n<details><summary>More measurements</summary>\n\n")
		writeHeader(&b, []string{""}, configHeader(opts), []string{"Read p50", "Anon peak", "memory.peak", "CPU until T", "CPU after T", "Stop"})
		for _, k := range keys {
			s := groups[k]
			writeRow(&b, []string{s.mark()}, configCells(s.config, opts), []string{s.readP50.format(formatLatency),
				s.anon.format(formatBytes), s.cgroupPeak.format(formatBytes), s.cpuAvg.format(formatPercent),
				s.cpuAfter.format(formatPercent), s.stopped()})
		}
		b.WriteString("\n</details>\n\n")
	}
	writeHosts(&b, results)
	fmt.Fprintf(&b, "\nFilebeat: %s\n", binaries(results))
	_, err := io.WriteString(w, b.String())
	return err
}

// Annotation styles of a report, as Buildkite names them.
const (
	StyleSuccess = "success" // every run passed
	StyleWarning = "warning" // only goals were missed
	StyleError   = "error"   // a run failed otherwise, or runs left no results
)

// ReportStyle grades results for a build annotation; fewer than expect
// results is an error.
func ReportStyle(results []*Result, expect int) string {
	worst := OutcomePass
	for _, r := range results {
		worst = max(worst, r.Outcome())
	}
	switch {
	case worst > OutcomeGoalMissed || len(results) < expect:
		return StyleError
	case worst == OutcomeGoalMissed:
		return StyleWarning
	default:
		return StyleSuccess
	}
}

// writeHosts lists the machines the runs used: cloud VMs of one type can
// differ in CPU model between weeks.
func writeHosts(b *strings.Builder, results []*Result) {
	runs := map[string]int{}
	for _, r := range results {
		h := fmt.Sprintf("%s, %s, %d CPUs", cmp.Or(r.Host.MachineType, "unnamed host"), cmp.Or(r.Host.CPUModel, "unknown CPU"), r.Host.CPUs)
		if r.Host.Image != "" {
			h += ", image " + r.Host.Image
		}
		runs[h]++
	}
	b.WriteString("Hosts:\n")
	for _, h := range slices.Sorted(maps.Keys(runs)) {
		fmt.Fprintf(b, "- %s: runs: %d\n", h, runs[h])
	}
}

// binaries names the filebeat builds the runs used, and the CI builds that ran them.
func binaries(results []*Result) string {
	runs := map[string]int{}
	shas := map[string]bool{}
	for _, r := range results {
		v := cmp.Or(r.Binary.Version, "unknown version")
		if r.Harness.BuildURL != "" {
			v += " (" + r.Harness.BuildURL + ")"
		}
		runs[v]++
		if r.Binary.SHA256 != "" { // a run refused before it read the binary
			shas[r.Binary.SHA256] = true
		}
	}
	var out []string
	for _, v := range slices.Sorted(maps.Keys(runs)) {
		out = append(out, fmt.Sprintf("%s: runs: %d", v, runs[v]))
	}
	s := strings.Join(out, "; ")
	if len(shas) > 1 {
		s += fmt.Sprintf("; **%d different binaries**", len(shas))
	}
	return s
}

// WriteComparison writes Markdown tables of head against base, one row per
// configuration either side ran, one table per file count.
func WriteComparison(w io.Writer, base, head []*Result) error {
	bs, hs := summarize(base), summarize(head)
	var b strings.Builder
	fmt.Fprintf(&b, "Base: %s\n\nHead: %s\n\n", binaries(base), binaries(head))
	apart := false
	var none summary // a side that did not run the configuration
	for i, keys := range filesGroups(bs, hs) {
		if i > 0 {
			b.WriteString("\n")
		}
		k0 := keys[0]
		fmt.Fprintf(&b, "#### %s files\n\n", FormatCount(cmp.Or(bs[k0], hs[k0]).config.Files))
		var configs []RunConfig
		for _, k := range keys {
			configs = append(configs, cmp.Or(bs[k], hs[k]).config)
		}
		opts := anyOptions(configs...)
		writeHeader(&b, configHeader(opts), []string{"Verdict", headerT, "CPU until T", "Read p50", "Working set peak", "Working set peak<br>(until T)", "Anon at stop"})
		for _, k := range keys {
			x, y := cmp.Or(bs[k], &none), cmp.Or(hs[k], &none)
			together := interleaved(x, y)
			apart = apart || (x.runs > 0 && y.runs > 0 && !together)
			writeRow(&b, configCells(cmp.Or(bs[k], hs[k]).config, opts), []string{
				x.verdictOrNA() + " → " + y.verdictOrNA(),
				change(x.delivery, y.delivery, formatSeconds, together),
				change(x.cpuAvg, y.cpuAvg, formatPercent, together),
				change(x.readP50, y.readP50, formatLatency, true),
				change(x.workingSet, y.workingSet, formatBytes, true),
				change(x.workingSetAtT, y.workingSetAtT, formatBytes, true),
				change(x.anonAtStop, y.anonAtStop, formatBytes, true),
			})
		}
	}
	if apart {
		b.WriteString("\nT and CPU until T are not marked unless base and head ran interleaved on one host: T follows the disk, and builds of the same code on different VMs differ by about 10%.\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// verdictOrNA is the verdict of a configuration that ran, n/a otherwise.
func (s *summary) verdictOrNA() string {
	if s.runs == 0 {
		return "n/a"
	}
	return s.verdict()
}

const (
	// minRuns is the fewest runs per side for compare to mark a change: with
	// fewer, identical builds yield ranges apart one time in three or five.
	minRuns = 3
	// minChange is the smallest relative change compare marks: runs of one
	// build can agree more closely than builds do.
	minChange = 0.05
)

// change formats "base → head (+x%)" from medians, n/a for a side without
// values. The percentage is bold when markable and the change passes the
// minRuns and minChange rules with base and head ranges that do not overlap.
func change(x, y stat, f func(float64) string, markable bool) string {
	side := func(s stat) string {
		if s.n == 0 {
			return "n/a"
		}
		return f(s.med)
	}
	out := side(x) + " → " + side(y)
	if x.n == 0 || y.n == 0 || x.med <= 0 {
		return out
	}
	rel := (y.med - x.med) / x.med
	pct := fmt.Sprintf("%+.1f%%", rel*100)
	if markable && x.n >= minRuns && y.n >= minRuns && (y.hi < x.lo || y.lo > x.hi) && math.Abs(rel) >= minChange {
		pct = "**" + pct + "**"
	}
	return out + " (" + pct + ")"
}
