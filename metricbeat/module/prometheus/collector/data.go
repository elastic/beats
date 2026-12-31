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

package collector

import (
	"math"
	"strconv"

	"github.com/elastic/beats/v7/metricbeat/helper/labelhash"
	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/pkg/mapstr"

	p "github.com/elastic/beats/v7/metricbeat/helper/prometheus"
)

// PromEvent stores a set of one or more metrics with the same labels
type PromEvent struct {
	Data   mapstr.M
	Labels mapstr.M
}

// LabelsHash returns a repeatable string that is unique for the set of labels in this event
func (p *PromEvent) LabelsHash() string {
	return labelhash.LabelHash(p.Labels)
}

// DefaultPromEventsGeneratorFactory returns the default prometheus events generator
func DefaultPromEventsGeneratorFactory(ms mb.BaseMetricSet) (PromEventsGenerator, error) {
	return &promEventGenerator{}, nil
}

type promEventGenerator struct{}

func (p *promEventGenerator) Start() {}
func (p *promEventGenerator) Stop()  {}

// GeneratePromEvents DefaultPromEventsGenerator stores all Prometheus metrics using
// only double field type in Elasticsearch.
func (p *promEventGenerator) GeneratePromEvents(mf *p.MetricFamily) []PromEvent {
	var events []PromEvent

	name := *mf.Name
	_ = name // skip noisy linter
	metrics := mf.Metric
	for _, metric := range metrics {
		labels := mapstr.M{}

		if len(metric.Label) != 0 {
			for _, label := range metric.Label {
				if label.Name != "" && label.Value != "" {
					labels[label.Name] = label.Value
				}
			}
		}

		counter := metric.GetCounter()
		if counter != nil {
			if !math.IsNaN(counter.GetValue()) && !math.IsInf(counter.GetValue(), 0) {
				events = append(events, PromEvent{
					Data: mapstr.M{
						"metrics": mapstr.M{
							name: counter.GetValue(),
						},
					},
					Labels: labels,
				})
			}
		}

		gauge := metric.GetGauge()
		if gauge != nil {
			if !math.IsNaN(gauge.GetValue()) && !math.IsInf(gauge.GetValue(), 0) {
				events = append(events, PromEvent{
					Data: mapstr.M{
						"metrics": mapstr.M{
							name: gauge.GetValue(),
						},
					},
					Labels: labels,
				})
			}
		}

		summary := metric.GetSummary()
		if summary != nil {
			if fields := sumAndCount(name, summary.SampleSum, summary.SampleCount); len(fields) > 0 {
				events = append(events, PromEvent{
					Data: mapstr.M{
						"metrics": fields,
					},
					Labels: labels,
				})
			}

			for _, quantile := range summary.GetQuantile() {
				if math.IsNaN(quantile.GetValue()) || math.IsInf(quantile.GetValue(), 0) {
					continue
				}

				quantileLabels := labels.Clone()
				quantileLabels["quantile"] = strconv.FormatFloat(quantile.GetQuantile(), 'f', -1, 64)
				events = append(events, PromEvent{
					Data: mapstr.M{
						"metrics": mapstr.M{
							name: quantile.GetValue(),
						},
					},
					Labels: quantileLabels,
				})
			}
		}

		histogram := metric.GetHistogram()
		if histogram != nil {
			if fields := sumAndCount(name, histogram.SampleSum, histogram.SampleCount); len(fields) > 0 {
				events = append(events, PromEvent{
					Data: mapstr.M{
						"metrics": fields,
					},
					Labels: labels,
				})
			}

			for _, bucket := range histogram.GetBucket() {
				if math.IsNaN(bucket.GetCumulativeCount()) || math.IsInf(bucket.GetCumulativeCount(), 0) {
					continue
				}

				bucketLabels := labels.Clone()
				bucketLabels["le"] = strconv.FormatFloat(bucket.GetUpperBound(), 'f', -1, 64)

				events = append(events, PromEvent{
					Data: mapstr.M{
						"metrics": mapstr.M{
							name + "_bucket": uint64(bucket.GetCumulativeCount()),
						},
					},
					Labels: bucketLabels,
				})
			}
		}

		untyped := metric.GetUnknown()
		if untyped != nil {
			if !math.IsNaN(untyped.GetValue()) && !math.IsInf(untyped.GetValue(), 0) {
				events = append(events, PromEvent{
					Data: mapstr.M{
						"metrics": mapstr.M{
							name: untyped.GetValue(),
						},
					},
					Labels: labels,
				})
			}
		}
	}
	return events
}

// sumAndCount returns the _sum and _count fields of a summary or histogram.
// Both are optional in the exposition formats, so a missing one is not
// reported as 0. A NaN or Inf sum drops both fields.
func sumAndCount(name string, sum, count *float64) mapstr.M {
	if sum != nil && (math.IsNaN(*sum) || math.IsInf(*sum, 0)) {
		return nil
	}
	fields := mapstr.M{}
	if sum != nil {
		fields[name+"_sum"] = *sum
	}
	if count != nil {
		fields[name+"_count"] = uint64(*count)
	}
	return fields
}
