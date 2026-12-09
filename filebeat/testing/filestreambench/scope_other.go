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

//go:build !linux

package filestreambench

import (
	"errors"
)

// EnterScope reports that only Linux can confine filebeat.
func EnterScope() error { return errNoCgroup }

func newLimiter() (limiter, error) { return nil, errNoCgroup }

func hostCores() ([][]int, error) { return nil, errors.New("CPU topology needs Linux") }

func pinHarness([]int) error { return errors.New("CPU affinity needs Linux") }

func processCPUList(int) string { return "" }

func openFiles(int) (int, bool) { return 0, false }

func nofileLimit() (soft, hard uint64) { return 0, 0 }

func dropCorpusCache(*Corpus) error { return errors.New("dropping the page cache needs Linux") }

func fsType(string) (string, error) { return "", nil }
