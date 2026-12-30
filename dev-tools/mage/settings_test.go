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

package mage

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestFuncMapTitleConcurrent checks that the "title" template function is safe
// to call from several goroutines. Package builds expand templates in parallel
// (see Parallel in Package), and a shared cases.Caser is not goroutine-safe.
// Run with -race.
func TestFuncMapTitleConcurrent(t *testing.T) {
	title, ok := FuncMap["title"].(func(string) string)
	if !ok {
		t.Fatalf("FuncMap[\"title\"] has type %T, want func(string) string", FuncMap["title"])
	}

	inputs := map[string]string{
		"cloudbeat":      "Cloudbeat",
		"filebeat":       "Filebeat",
		"elastic-agent":  "Elastic-Agent",
		"x":              "X",
		"":               "",
		"already Titled": "Already Titled",
	}

	var wg sync.WaitGroup
	for range 32 {
		for in, want := range inputs {
			wg.Go(func() {
				for range 200 {
					if !assert.Equalf(t, want, title(in), "title(%q)", in) {
						return
					}
				}
			})
		}
	}
	wg.Wait()
}
