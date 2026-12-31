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

package parser

import (
	"testing"

	"github.com/elastic/beats/v7/libbeat/reader"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
)

type nopReader struct{}

func (nopReader) Next() (reader.Message, error) { return reader.Message{}, nil }
func (nopReader) Close() error                  { return nil }

// BenchmarkCreate measures building a parser chain, which inputs do every time
// they open a reader pipeline (filestream slice, S3 object, Kafka claim).
func BenchmarkCreate(b *testing.B) {
	benchmarks := map[string][]any{
		"container+multiline": {
			map[string]any{"container": map[string]any{"stream": "all", "format": "auto"}},
			map[string]any{"multiline": map[string]any{
				"type":    "pattern",
				"pattern": `^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}`,
				"negate":  true,
				"match":   "after",
			}},
		},
		"ndjson+include_message": {
			map[string]any{"ndjson": map[string]any{"target": "", "message_key": "msg"}},
			map[string]any{"include_message": map[string]any{"patterns": []string{"^ERR", "^WARN"}}},
		},
		"syslog": {
			map[string]any{"syslog": map[string]any{"format": "auto", "timezone": "America/New_York"}},
		},
	}

	for name, parsers := range benchmarks {
		b.Run(name, func(b *testing.B) {
			var c Config
			cfg := config.MustNewConfigFrom(map[string]any{"parsers": parsers})
			if err := cfg.Unpack(&c); err != nil {
				b.Fatalf("unpacking parsers config: %v", err)
			}
			log := logp.NewNopLogger()

			b.ReportAllocs()
			for b.Loop() {
				if _, err := c.Create(nopReader{}, log); err != nil {
					b.Fatalf("creating parsers: %v", err)
				}
			}
		})
	}
}
