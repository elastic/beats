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
	"testing"

	"github.com/stretchr/testify/assert"

	mbtest "github.com/elastic/beats/v7/metricbeat/mb/testing"
	_ "github.com/elastic/beats/v7/metricbeat/module/linux"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

func TestData(t *testing.T) {
	f := mbtest.NewReportingMetricSetV2Error(t, getConfig())
	err := mbtest.WriteEventsReporterV2Error(f, t, ".")
	if err != nil {
		t.Fatal("write", err)
	}
}

func TestFetch(t *testing.T) {
	f := mbtest.NewReportingMetricSetV2Error(t, getConfig())
	events, errs := mbtest.ReportingFetchV2Error(f)

	assert.Empty(t, errs, "fetch returned errors")
	if !assert.NotEmpty(t, events, "no events") {
		t.FailNow()
	}

	sem := events[0].BeatEvent("linux", "ipc").Fields["linux"].(mapstr.M)["ipc"].(mapstr.M)["sem"].(mapstr.M)
	assert.Equal(t, int64(3), sem["arrays"], "arrays")
	assert.Equal(t, int64(29), sem["semaphores"], "semaphores")
	assert.Equal(t, mapstr.M{
		"max_per_array":    int64(32000),
		"max_system":       int64(1024000000),
		"max_ops_per_call": int64(500),
		"max_arrays":       int64(32000),
	}, sem["limits"], "limits")
}

func getConfig() map[string]any {
	return map[string]any{
		"module":     "linux",
		"metricsets": []string{"ipc"},
		"hostfs":     "./_meta/testdata",
	}
}
