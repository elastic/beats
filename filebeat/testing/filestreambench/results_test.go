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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResultOutcome(t *testing.T) {
	tests := map[Reason]int{
		ReasonPass:            0,
		ReasonOOMKilled:       1,
		ReasonFilebeatExited:  1,
		ReasonTimeout:         1,
		ReasonDuplicatedLines: 1,
		ReasonMalformedLines:  1,
		ReasonLostLines:       1,
		ReasonHarnessError:    2,
		"":                    2,
	}
	for reason, want := range tests {
		t.Run(string(reason), func(t *testing.T) {
			assert.Equal(t, want, (&Result{Reason: reason}).Outcome().ExitCode())
		})
	}
}

func TestResultOutcomeGoal(t *testing.T) {
	tests := []struct {
		goal   bool
		reason Reason
		want   Outcome
	}{
		{false, ReasonOOMKilled, OutcomeFailed},
		{true, ReasonPass, OutcomePass},
		{true, ReasonOOMKilled, OutcomeGoalMissed},
		{true, ReasonTimeout, OutcomeGoalMissed},
		{true, ReasonDuplicatedLines, OutcomeFailed},
		{true, ReasonFilebeatExited, OutcomeFailed},
		{true, ReasonHarnessError, OutcomeHarnessError},
	}
	for _, tc := range tests {
		r := &Result{Config: RunConfig{Goal: tc.goal}, Reason: tc.reason}
		assert.Equalf(t, tc.want, r.Outcome(), "goal %t, %s", tc.goal, tc.reason)
	}
	r := &Result{Config: RunConfig{Goal: true}, Reason: ReasonTimeout, Delivery: DeliveryReport{Duplicates: 1}}
	assert.Equal(t, OutcomeFailed, r.Outcome(), "duplicates fail a goal run that also timed out")
	assert.Equal(t, 3, OutcomeGoalMissed.ExitCode(), "a missed goal has its own exit code, for soft_fail")
}

func TestRunConfigKey(t *testing.T) {
	c := RunConfig{
		Files: 100_000, CPUs: 4, GOMEMLIMIT: GOMEMLIMITCap,
		MemoryMax: 1 << 30, TimeLimit: Duration(5 * time.Minute), Repetition: 2,
	}
	assert.Equal(t, "100k-files_mem-1GiB_cpus-4_gomemlimit-cap", c.Key())
	assert.Equal(t, "100k-files_mem-1GiB_cpus-4_gomemlimit-cap_rep-2", c.ID())

	uncapped := RunConfig{
		Files: 2500, GOMEMLIMIT: GOMEMLIMITOff, TimeLimit: Duration(time.Minute),
		WarmCache: true, NoStats: true, ProfileEvery: Duration(10 * time.Minute),
	}
	assert.Equal(t, "2500-files_mem-uncapped_cpus-all_gomemlimit-off_warm-cache_no-stats_profile-every-10m0s", uncapped.Key())

	relaxed := c
	relaxed.TimeLimit *= 2
	assert.Equal(t, c.Key(), relaxed.Key(), "a new time limit continues the trend")

	goal := c
	goal.Goal = true
	assert.Equal(t, c.Key(), goal.Key(), "marking a goal changes no measurement")
}

func TestWriteReadResult(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	want := &Result{
		Config: RunConfig{
			Files: 10_000, CPUs: 4, GOMEMLIMIT: GOMEMLIMITOff,
			MemoryMax: 8 << 30, TimeLimit: Duration(30 * time.Minute),
		},
		Reason:          ReasonPass,
		Enforced:        true,
		StartedAt:       start,
		FinishedAt:      start.Add(time.Minute),
		DeliverySeconds: 42.5,
		Delivery:        DeliveryReport{Expected: 150_000, Lines: 150_000, Unique: 150_000},
		Memory:          MemoryResult{PeakWorkingSetBytes: 300 << 20, PeakAnonBytes: 256 << 20},
		Limits:          Limits{Method: "systemd-run --user --scope", MemoryMaxBytes: 8 << 30, CPUList: "0-3"},
		Binary:          BinaryInfo{Path: "/x/filebeat", SHA256: "abc"},
	}
	require.NoError(t, WriteResult(dir, want), "WriteResult")

	got, err := ReadResult(filepath.Join(dir, ResultFile))
	require.NoError(t, err, "ReadResult")
	assert.Equal(t, want, got, "results.json should round-trip")

	data, err := os.ReadFile(filepath.Join(dir, ResultFile))
	require.NoError(t, err, "read results.json")
	assert.Contains(t, string(data), `"time_limit": "30m0s"`, "durations are written readably")
}

func TestReadResultRejectsOtherSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), ResultFile)
	require.NoError(t, os.WriteFile(path, []byte(`{"schema_version": 999}`), 0o600), "write result")
	_, err := ReadResult(path)
	assert.Error(t, err, "a result with another schema version must be rejected")
}
