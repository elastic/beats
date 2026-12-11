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
	"fmt"
	"math"
	"strconv"
	"strings"
)

var sizeUnits = []struct {
	name  string
	bytes int64
}{
	{"TiB", 1 << 40},
	{"GiB", 1 << 30},
	{"MiB", 1 << 20},
	{"KiB", 1 << 10},
	{"B", 1},
}

// ParseSize parses a byte count such as "512MiB", "3.1GiB" or "1048576".
// Only binary units are accepted, so "GB" cannot be misread.
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	num, mult := s, int64(1)
	for _, u := range sizeUnits {
		if rest, ok := strings.CutSuffix(s, u.name); ok {
			num, mult = strings.TrimSpace(rest), u.bytes
			break
		}
	}
	v, err := strconv.ParseFloat(num, 64)
	if err != nil || !(v >= 0) { // also rejects NaN
		return 0, fmt.Errorf("invalid size %q: want a number with an optional KiB, MiB, GiB or TiB suffix", s)
	}
	b := math.Round(v * float64(mult))
	if !(b < 1<<63) {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return int64(b), nil
}

// FormatSize formats a byte count in the largest binary unit that ParseSize
// reads back exactly with at most two decimals: 3328599654 is "3.1GiB" and
// 1025MiB stays "1025MiB".
func FormatSize(b int64) string {
	for _, u := range sizeUnits {
		if b < u.bytes {
			continue
		}
		s := strconv.FormatFloat(math.Round(float64(b)/float64(u.bytes)*100)/100, 'f', -1, 64) + u.name
		if v, err := ParseSize(s); err == nil && v == b {
			return s
		}
	}
	return strconv.FormatInt(b, 10) + "B"
}

var countUnits = []struct {
	name string
	n    int
}{
	{"m", 1_000_000},
	{"k", 1_000},
}

// ParseCount parses a positive count such as "100k", "1m" or "2500".
func ParseCount(s string) (int, error) {
	num, mult := strings.TrimSpace(s), 1
	for _, u := range countUnits {
		if rest, ok := strings.CutSuffix(num, u.name); ok {
			num, mult = rest, u.n
			break
		}
	}
	v, err := strconv.Atoi(num)
	if err != nil || v < 1 || v > math.MaxInt32/mult {
		return 0, fmt.Errorf("invalid count %q: want a positive number with an optional k or m suffix", s)
	}
	return v * mult, nil
}

// FormatCount formats a count with the largest suffix that divides it exactly.
func FormatCount(n int) string {
	for _, u := range countUnits {
		if n > 0 && n%u.n == 0 {
			return strconv.Itoa(n/u.n) + u.name
		}
	}
	return strconv.Itoa(n)
}

// HumanSize formats a byte count for people: MiB with one decimal below 1GiB,
// GiB with two above.
func HumanSize(b int64) string {
	if b >= 1<<30 {
		return strconv.FormatFloat(float64(b)/(1<<30), 'f', 2, 64) + "GiB"
	}
	return strconv.FormatFloat(float64(b)/(1<<20), 'f', 1, 64) + "MiB"
}
