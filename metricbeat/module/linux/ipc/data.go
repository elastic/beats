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

package ipc

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// semLimits holds the values of /proc/sys/kernel/sem.
type semLimits struct {
	MaxPerArray   int64
	MaxSystem     int64
	MaxOpsPerCall int64
	MaxArrays     int64
}

// semStats summarises /proc/sysvipc/sem.
type semStats struct {
	Arrays     int64
	Semaphores int64
}

// readSemLimits parses /proc/sys/kernel/sem: "SEMMSL SEMMNS SEMOPM SEMMNI".
func readSemLimits(path string) (semLimits, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return semLimits{}, fmt.Errorf("error reading file %s: %w", path, err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 4 {
		return semLimits{}, fmt.Errorf("expected 4 fields in %s, got %d", path, len(fields))
	}
	var v [4]int64
	for i, f := range fields {
		v[i], err = strconv.ParseInt(f, 10, 64)
		if err != nil {
			return semLimits{}, fmt.Errorf("error converting %q in %s: %w", f, path, err)
		}
	}
	return semLimits{MaxPerArray: v[0], MaxSystem: v[1], MaxOpsPerCall: v[2], MaxArrays: v[3]}, nil
}

// readSemStats parses /proc/sysvipc/sem, counting sets and their semaphores.
// The "nsems" value is the fourth column.
func readSemStats(path string) (semStats, error) {
	f, err := os.Open(path)
	if err != nil {
		return semStats{}, fmt.Errorf("error opening file %s: %w", path, err)
	}
	defer f.Close()

	var stats semStats
	sc := bufio.NewScanner(f)
	header := true
	for sc.Scan() {
		if header { // first line is the column header
			header = false
			continue
		}
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 4 {
			return semStats{}, fmt.Errorf("malformed line in %s: %q", path, sc.Text())
		}
		n, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return semStats{}, fmt.Errorf("error converting nsems %q in %s: %w", fields[3], path, err)
		}
		stats.Arrays++
		stats.Semaphores += n
	}
	if err := sc.Err(); err != nil {
		return semStats{}, fmt.Errorf("error reading %s: %w", path, err)
	}
	return stats, nil
}
