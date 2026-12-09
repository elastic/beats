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
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseSize(t *testing.T) {
	tests := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{in: "1048576", want: 1 << 20},
		{in: "64MiB", want: 64 << 20},
		{in: "1GiB", want: 1 << 30},
		{in: "0.5GiB", want: 1 << 29},
		{in: "3.1GiB", want: 3328599654},
		{in: " 8 GiB ", want: 8 << 30},
		{in: "2KiB", want: 2048},
		{in: "1TiB", want: 1 << 40},
		{in: "1GB", wantErr: true},
		{in: "1G", wantErr: true},
		{in: "GiB", wantErr: true},
		{in: "-1MiB", wantErr: true},
		{in: "", wantErr: true},
		{in: "NaN", wantErr: true},
		{in: "nanMiB", wantErr: true},
		{in: "9223372036854775807", wantErr: true},
		{in: "8388608TiB", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseSize(tc.in)
			if tc.wantErr {
				assert.Errorf(t, err, "ParseSize(%q) = %d", tc.in, got)
				return
			}
			if assert.NoErrorf(t, err, "ParseSize(%q)", tc.in) {
				assert.Equalf(t, tc.want, got, "ParseSize(%q)", tc.in)
			}
		})
	}
}

func TestFormatSize(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{
		{0, "0B"},
		{512, "512B"},
		{64 << 20, "64MiB"},
		{1 << 30, "1GiB"},
		{3328599654, "3.1GiB"},
		{1536 << 20, "1.5GiB"},
		{1025 << 20, "1025MiB"},
		{1<<30 + 1, "1073741825B"},
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			assert.Equalf(t, tc.want, FormatSize(tc.in), "FormatSize(%d)", tc.in)
		})
	}
}

func TestParseCount(t *testing.T) {
	tests := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{in: "1000", want: 1000},
		{in: "100k", want: 100_000},
		{in: "1m", want: 1_000_000},
		{in: " 500k ", want: 500_000},
		{in: "2500", want: 2500},
		{in: "0", wantErr: true},
		{in: "-1k", wantErr: true},
		{in: "1.5k", wantErr: true},
		{in: "100K", wantErr: true},
		{in: "k", wantErr: true},
		{in: "", wantErr: true},
		{in: "3000m", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseCount(tc.in)
			if tc.wantErr {
				assert.Errorf(t, err, "ParseCount(%q) = %d", tc.in, got)
				return
			}
			if assert.NoErrorf(t, err, "ParseCount(%q)", tc.in) {
				assert.Equalf(t, tc.want, got, "ParseCount(%q)", tc.in)
			}
		})
	}
}

func TestFormatCount(t *testing.T) {
	tests := []struct {
		in   int
		want string
	}{
		{0, "0"},
		{20, "20"},
		{1000, "1k"},
		{2500, "2500"},
		{100_000, "100k"},
		{1_000_000, "1m"},
		{1_500_000, "1500k"},
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			assert.Equalf(t, tc.want, FormatCount(tc.in), "FormatCount(%d)", tc.in)
		})
	}
}

func TestHumanSize(t *testing.T) {
	assert.Equal(t, "108.3MiB", HumanSize(113553408), "below 1GiB")
	assert.Equal(t, "2.68GiB", HumanSize(2877292544), "above 1GiB")
	assert.Equal(t, "1.00GiB", HumanSize(1<<30), "exactly 1GiB")
}
