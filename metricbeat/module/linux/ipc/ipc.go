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
	"fmt"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/systemmetrics/metric/system/resolve"
)

func init() {
	mb.Registry.MustAddMetricSet("linux", "ipc", New)
}

// MetricSet reports System V IPC semaphore metrics.
type MetricSet struct {
	mb.BaseMetricSet
	mod resolve.Resolver
}

// New creates a new instance of the MetricSet.
func New(base mb.BaseMetricSet) (mb.MetricSet, error) {
	sys, ok := base.Module().(resolve.Resolver)
	if !ok {
		return nil, fmt.Errorf("module %T does not implement resolve.Resolver", base.Module())
	}

	return &MetricSet{
		BaseMetricSet: base,
		mod:           sys,
	}, nil
}

// Fetch gathers semaphore usage and kernel limits and publishes one event.
func (m *MetricSet) Fetch(report mb.ReporterV2) error {
	stats, err := readSemStats(m.mod.ResolveHostFS("/proc/sysvipc/sem"))
	if err != nil {
		return fmt.Errorf("error fetching semaphore stats: %w", err)
	}

	limits, err := readSemLimits(m.mod.ResolveHostFS("/proc/sys/kernel/sem"))
	if err != nil {
		return fmt.Errorf("error fetching semaphore limits: %w", err)
	}

	report.Event(mb.Event{
		MetricSetFields: mapstr.M{
			"sem": mapstr.M{
				"arrays":     stats.Arrays,
				"semaphores": stats.Semaphores,
				"limits": mapstr.M{
					"max_per_array":    limits.MaxPerArray,
					"max_system":       limits.MaxSystem,
					"max_ops_per_call": limits.MaxOpsPerCall,
					"max_arrays":       limits.MaxArrays,
				},
			},
		},
	})

	return nil
}
