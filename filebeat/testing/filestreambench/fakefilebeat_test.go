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
	"bytes"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
)

// fakeFilebeatEnv makes the test binary act as filebeat, delivering the
// corpus as the named mode says.
const fakeFilebeatEnv = "FILESTREAMBENCH_FAKE_FILEBEAT"

// Fake filebeat modes.
const (
	fakeDeliver     = "deliver"      // every line once
	fakeLose        = "lose"         // all but one line
	fakeDuplicate   = "duplicate"    // one line twice
	fakeMalform     = "malform"      // one line split in two
	fakeHang        = "hang"         // nothing
	fakeExit        = "exit"         // half the lines, then exit 1
	fakeAllocate    = "allocate"     // nothing; allocates memory until killed
	fakeIgnoreStop  = "ignore-stop"  // every line once, and ignores SIGTERM
	fakeFailStop    = "fail-stop"    // every line once, and exits 1 on SIGTERM
	fakeDeliverSlow = "deliver-slow" // every line once, after a second
)

// fakeFilebeat reads the filebeat.yml the harness wrote and writes the
// corpus lines to the sink as mode says. It returns the exit code.
func fakeFilebeat(mode string, args []string) int {
	if slices.Contains(args, "version") {
		fmt.Fprintln(os.Stdout, "filebeat version fake")
		return 0
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
	if mode == fakeIgnoreStop {
		signal.Ignore(syscall.SIGTERM)
	}
	i := slices.Index(args, "-c")
	if i < 0 || i+1 >= len(args) {
		fmt.Fprintln(os.Stderr, "fake filebeat: no -c")
		return 3
	}
	data, err := os.ReadFile(args[i+1]) //nolint:gosec // the config the harness wrote
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake filebeat:", err)
		return 3
	}
	var cfg filebeatYML
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, "fake filebeat:", err)
		return 3
	}
	files, err := filepath.Glob(cfg.Inputs[0].Paths[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake filebeat:", err)
		return 3
	}
	var lines [][]byte
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake filebeat:", err)
			return 3
		}
		lines = append(lines, bytes.SplitAfter(data, []byte("\n"))...)
	}
	lines = slices.DeleteFunc(lines, func(l []byte) bool { return len(l) == 0 })

	switch mode {
	case fakeLose:
		lines = lines[1:]
	case fakeDuplicate:
		lines = append(lines, lines[0])
	case fakeMalform:
		first := lines[0]
		lines = append([][]byte{first[:10], []byte("\n"), first[10:]}, lines[1:]...)
	case fakeHang, fakeAllocate:
		lines = nil
	case fakeExit:
		lines = lines[:len(lines)/2]
	case fakeDeliverSlow:
		time.Sleep(time.Second)
	}
	sink := filepath.Join(cfg.Output.Path, cfg.Output.Filename+"-fake.ndjson")
	if err := os.WriteFile(sink, bytes.Join(lines, nil), 0o600); err != nil { //nolint:gosec // the sink the harness configured
		fmt.Fprintln(os.Stderr, "fake filebeat:", err)
		return 3
	}
	switch mode {
	case fakeExit:
		return 1
	case fakeAllocate:
		var hog [][]byte
		for {
			b := make([]byte, 1<<20)
			for i := range b {
				b[i] = 1
			}
			hog = append(hog, b)
			select {
			case <-stop:
				return len(hog) % 2
			default:
			}
		}
	}
	<-stop
	if mode == fakeFailStop {
		return 1
	}
	return 0
}
