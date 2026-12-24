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

package prometheus

import (
	"math"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

func TestParseMetricFamiliesMalformedInput(t *testing.T) {
	logger := logp.NewLogger("test")

	malformedInputs := [][]byte{
		nil,
		{},
		[]byte("invalid"),
		[]byte("metric_name{"),
		[]byte("metric_name{label=}"),
		[]byte("{A}0"),
		[]byte("{A}00"),
		[]byte("{A}000"),
		[]byte("{A}0000"),
		[]byte("{A} 1"),
		[]byte("{A} 1\n"),
		[]byte("{A}0\n"),
		[]byte("{A}0 1"),
		[]byte("{A}0 1\n"),
		[]byte("{A}0\n000"),
		[]byte("{A}00\n"),
		[]byte("{A}00000"),
		[]byte("{A}00 1"),
		[]byte("{A}00 1\n"),
		[]byte("{A}00\n000"),
	}

	for _, input := range malformedInputs {
		assert.NotPanics(t, func() {
			_, _ = ParseMetricFamilies(input, ContentTypeTextFormat, time.Now(), logger)
		}, "ParseMetricFamilies should not panic on malformed input")
	}
}

func TestCounterOpenMetrics(t *testing.T) {
	input := `
# TYPE process_cpu_total counter
# HELP process_cpu_total Some help.
process_cpu_total 4.20072246e+06
# TYPE something counter
something_total 20
# TYPE metric_without_suffix counter
metric_without_suffix 10
# EOF
`

	expected := []*MetricFamily{
		{
			Name: new("process_cpu_total"),
			Help: new("Some help."),
			Type: "counter",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("process_cpu_total"),
					Counter: &Counter{
						Value: new(4.20072246e+06),
					},
				},
			},
		},
		{
			Name: new("something"),
			Help: nil,
			Type: "counter",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("something_total"),
					Counter: &Counter{
						Value: new(float64(20)),
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input[1:]), OpenMetricsType, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", OpenMetricsType)
	}
	require.ElementsMatch(t, expected, result)
}

func TestCounterPrometheus(t *testing.T) {
	input := `
# TYPE process_cpu_total counter
# HELP process_cpu_total Some help.
process_cpu_total 4.20072246e+06
# TYPE process_cpu counter
process_cpu 20
`

	expected := []*MetricFamily{
		{
			Name: new("process_cpu_total"),
			Help: new("Some help."),
			Type: "counter",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("process_cpu_total"),
					Counter: &Counter{
						Value: new(4.20072246e+06),
					},
				},
			},
		},
		{
			Name: new("process_cpu"),
			Help: nil,
			Type: "counter",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("process_cpu"),
					Counter: &Counter{
						Value: new(float64(20)),
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input), ContentTypeTextFormat, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", ContentTypeTextFormat)
	}
	require.ElementsMatch(t, expected, result)
}

func TestGroupWithHeaderBlockPrometheus(t *testing.T) {
	input := `
# HELP nginx_sts_server_bytes_total The request/response bytes
# TYPE nginx_sts_server_bytes_total counter
# HELP nginx_sts_server_connects_total The connects counter
# TYPE nginx_sts_server_connects_total counter
# HELP nginx_sts_server_session_seconds_total The session duration time
# TYPE nginx_sts_server_session_seconds_total counter
# HELP nginx_sts_server_session_seconds The average of session duration time in seconds
# TYPE nginx_sts_server_session_seconds gauge
# HELP nginx_sts_server_session_duration_seconds The histogram of session duration in seconds
# TYPE nginx_sts_server_session_duration_seconds histogram
nginx_sts_server_bytes_total{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP",direction="in"} 0
nginx_sts_server_bytes_total{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP",direction="out"} 0
nginx_sts_server_connects_total{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP",code="1xx"} 0
nginx_sts_server_connects_total{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP",code="2xx"} 0
nginx_sts_server_connects_total{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP",code="3xx"} 0
nginx_sts_server_connects_total{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP",code="4xx"} 0
nginx_sts_server_connects_total{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP",code="5xx"} 171
nginx_sts_server_connects_total{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP",code="total"} 171
nginx_sts_server_session_seconds_total{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP"} 0.016
nginx_sts_server_session_seconds{listen="TCP:8091:127.0.0.1",port="8091",protocol="TCP"} 0.000
`

	expected := []*MetricFamily{
		{
			Name: new("nginx_sts_server_bytes_total"),
			Help: new("The request/response bytes"),
			Type: "counter",
			Metric: []*OpenMetric{
				{
					Name: new("nginx_sts_server_bytes_total"),
					Label: []*labels.Label{
						{Name: "direction", Value: "in"},
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Counter: &Counter{Value: new(float64(0))},
				},
				{
					Name: new("nginx_sts_server_bytes_total"),
					Label: []*labels.Label{
						{Name: "direction", Value: "out"},
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Counter: &Counter{Value: new(float64(0))},
				},
			},
		},
		{
			Name: new("nginx_sts_server_connects_total"),
			Help: new("The connects counter"),
			Type: "counter",
			Metric: []*OpenMetric{
				{
					Name: new("nginx_sts_server_connects_total"),
					Label: []*labels.Label{
						{Name: "code", Value: "1xx"},
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Counter: &Counter{Value: new(float64(0))},
				},
				{
					Name: new("nginx_sts_server_connects_total"),
					Label: []*labels.Label{
						{Name: "code", Value: "2xx"},
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Counter: &Counter{Value: new(float64(0))},
				},
				{
					Name: new("nginx_sts_server_connects_total"),
					Label: []*labels.Label{
						{Name: "code", Value: "3xx"},
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Counter: &Counter{Value: new(float64(0))},
				},
				{
					Name: new("nginx_sts_server_connects_total"),
					Label: []*labels.Label{
						{Name: "code", Value: "4xx"},
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Counter: &Counter{Value: new(float64(0))},
				},
				{
					Name: new("nginx_sts_server_connects_total"),
					Label: []*labels.Label{
						{Name: "code", Value: "5xx"},
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Counter: &Counter{Value: new(float64(171))},
				},
				{
					Name: new("nginx_sts_server_connects_total"),
					Label: []*labels.Label{
						{Name: "code", Value: "total"},
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Counter: &Counter{Value: new(float64(171))},
				},
			},
		},
		{
			Name: new("nginx_sts_server_session_seconds_total"),
			Help: new("The session duration time"),
			Type: "counter",
			Metric: []*OpenMetric{
				{
					Name: new("nginx_sts_server_session_seconds_total"),
					Label: []*labels.Label{
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Counter: &Counter{Value: new(0.016)},
				},
			},
		},
		{
			Name: new("nginx_sts_server_session_seconds"),
			Help: new("The average of session duration time in seconds"),
			Type: "gauge",
			Metric: []*OpenMetric{
				{
					Name: new("nginx_sts_server_session_seconds"),
					Label: []*labels.Label{
						{Name: "listen", Value: "TCP:8091:127.0.0.1"},
						{Name: "port", Value: "8091"},
						{Name: "protocol", Value: "TCP"},
					},
					Gauge: &Gauge{Value: new(0.000)},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input), ContentTypeTextFormat, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error: %v", ContentTypeTextFormat, err)
	}
	require.ElementsMatch(t, expected, result)
}

func TestGaugeOpenMetrics(t *testing.T) {
	input := `
# TYPE first_metric gauge
first_metric{label1="value1"} 1
# TYPE second_metric gauge
# HELP second_metric Help for gauge metric.
second_metric 0
# EOF
`
	expected := []*MetricFamily{
		{
			Name: new("first_metric"),
			Help: nil,
			Type: "gauge",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{
						{
							Name:  "label1",
							Value: "value1",
						},
					},
					Name: new("first_metric"),
					Gauge: &Gauge{
						Value: new(float64(1)),
					},
				},
			},
		},
		{
			Name: new("second_metric"),
			Help: new("Help for gauge metric."),
			Type: "gauge",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("second_metric"),
					Gauge: &Gauge{
						Value: new(float64(0)),
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input[1:]), OpenMetricsType, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", OpenMetricsType)
	}
	require.ElementsMatch(t, expected, result)
}

func TestGaugePrometheus(t *testing.T) {
	input := `
# TYPE first_metric gauge
first_metric{label1="value1"} 1
# TYPE second_metric gauge
# HELP second_metric Help for gauge metric.
second_metric 0
`
	expected := []*MetricFamily{
		{
			Name: new("first_metric"),
			Help: nil,
			Type: "gauge",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{
						{
							Name:  "label1",
							Value: "value1",
						},
					},
					Name: new("first_metric"),
					Gauge: &Gauge{
						Value: new(float64(1)),
					},
				},
			},
		},
		{
			Name: new("second_metric"),
			Help: new("Help for gauge metric."),
			Type: "gauge",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("second_metric"),
					Gauge: &Gauge{
						Value: new(float64(0)),
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input[1:]), ContentTypeTextFormat, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", ContentTypeTextFormat)
	}
	require.ElementsMatch(t, expected, result)
}

func TestInfoOpenMetrics(t *testing.T) {
	input := `
# TYPE target info
target_info 1
# TYPE metric_info info
metric_info 2
# TYPE metric_without_suffix info
metric_without_suffix 3
# EOF
`
	expected := []*MetricFamily{
		{
			Name: new("target"),
			Help: nil,
			Type: "info",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("target_info"),
					Info: &Info{
						Value: new(int64(1)),
					},
				},
			},
		},
		{
			Name: new("metric_info"),
			Help: nil,
			Type: "info",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("metric_info"),
					Info: &Info{
						Value: new(int64(2)),
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input[1:]), OpenMetricsType, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", OpenMetricsType)
	}
	require.ElementsMatch(t, expected, result)
}

func TestInfoPrometheus(t *testing.T) {
	input := `
# TYPE target info
target_info 1
# TYPE first_metric gauge
first_metric{label1="value1"} 1
# EOF
`
	expected := []*MetricFamily{
		{
			Name: new("target_info"),
			Help: nil,
			Type: "unknown",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("target_info"),
					Unknown: &Unknown{
						Value: new(float64(1)),
					},
				},
			},
		},
		{
			Name: new("first_metric"),
			Help: nil,
			Type: "gauge",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{
						{
							Name:  "label1",
							Value: "value1",
						},
					},
					Name: new("first_metric"),
					Gauge: &Gauge{
						Value: new(float64(1)),
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input), ContentTypeTextFormat, time.Now(), logptest.NewTestingLogger(t, "test"))
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", OpenMetricsType)
	}
	require.ElementsMatch(t, expected, result)
}

func TestStatesetOpenMetrics(t *testing.T) {
	input := `
# TYPE a stateset
# HELP a help
a{a="bar"} 0
a{a="foo"} 1.0
# EOF
`
	expected := []*MetricFamily{
		{
			Name: new("a"),
			Help: new("help"),
			Type: "stateset",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{
						{
							Name:  "a",
							Value: "bar",
						},
					},
					Name: new("a"),
					Stateset: &Stateset{
						Value: new(int64(0)),
					},
				},
				{
					Label: []*labels.Label{
						{
							Name:  "a",
							Value: "foo",
						},
					},
					Name: new("a"),
					Stateset: &Stateset{
						Value: new(int64(1)),
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input[1:]), OpenMetricsType, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", OpenMetricsType)
	}
	require.ElementsMatch(t, expected, result)
}

func TestSummaryOpenMetrics(t *testing.T) {
	input := `
# TYPE summary_metric summary
summary_metric{quantile="0.5"} 29735
summary_metric{quantile="0.9"} 47103
summary_metric{quantile="0.99"} 50681
summary_metric{noquantile="0.2"} 50681
summary_metric_sum 234892394
summary_metric_count 44000
summary_metric_impossible 123
# EOF
`
	expected := []*MetricFamily{
		{
			Name: new("summary_metric"),
			Help: nil,
			Type: "summary",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("summary_metric"),
					Summary: &Summary{
						SampleCount: new(float64(44000)),
						SampleSum:   new(float64(234892394)),
						Quantile: []*Quantile{
							{
								Quantile: new(0.5),
								Value:    new(float64(29735)),
							},
							{
								Quantile: new(0.9),
								Value:    new(float64(47103)),
							},
							{
								Quantile: new(0.99),
								Value:    new(float64(50681)),
							},
						},
					},
					TimestampMs: nil,
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input[1:]), OpenMetricsType, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", OpenMetricsType)
	}
	require.ElementsMatch(t, expected, result)
}

func TestSummaryPrometheus(t *testing.T) {
	input := `
# TYPE summary_metric summary
summary_metric{quantile="0.5"} 29735
summary_metric{quantile="0.9"} 47103
summary_metric{quantile="0.99"} 50681
summary_metric{noquantile="0.2"} 50681
summary_metric_sum 234892394
summary_metric_count 44000
summary_metric_impossible 123
`
	expected := []*MetricFamily{
		{
			Name: new("summary_metric"),
			Help: nil,
			Type: "summary",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("summary_metric"),
					Summary: &Summary{
						SampleCount: new(float64(44000)),
						SampleSum:   new(float64(234892394)),
						Quantile: []*Quantile{
							{
								Quantile: new(0.5),
								Value:    new(float64(29735)),
							},
							{
								Quantile: new(0.9),
								Value:    new(float64(47103)),
							},
							{
								Quantile: new(0.99),
								Value:    new(float64(50681)),
							},
						},
					},
					TimestampMs: nil,
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input), ContentTypeTextFormat, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", ContentTypeTextFormat)
	}
	require.ElementsMatch(t, expected, result)
}

func TestHistogramOpenMetrics(t *testing.T) {
	input := `
# HELP http_server_requests_seconds Duration of HTTP server request handling
# TYPE http_server_requests_seconds histogram
http_server_requests_seconds{exception="None",uri="/actuator/prometheus",quantile="0.002796201"} 0.046137344
http_server_requests_seconds{exception="None",uri="/actuator/prometheus",quantile="0.003145726"} 0.046137344
http_server_requests_seconds{exception="None",uri="/actuator/prometheus",noquantile="0.005"} 1234
http_server_requests_seconds_bucket{exception="None",uri="/actuator/prometheus",le="0.001"} 0.0
http_server_requests_seconds_bucket{exception="None",uri="/actuator/prometheus",le="0.001048576"} 0.0
http_server_requests_seconds_bucket{exception="None",uri="/actuator/prometheus",nole="0.002"} 1234
http_server_requests_seconds_count{exception="None",uri="/actuator/prometheus"} 1.0
http_server_requests_seconds_sum{exception="None",uri="/actuator/prometheus"} 0.046745444
http_server_requests_seconds_created{exception="None",uri="/actuator/prometheus"} 0.046745444
# EOF`
	expected := []*MetricFamily{
		{
			Name: new("http_server_requests_seconds"),
			Help: new("Duration of HTTP server request handling"),
			Type: "histogram",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{
						{
							Name:  "exception",
							Value: "None",
						},
						{
							Name:  "uri",
							Value: "/actuator/prometheus",
						},
					},
					Name: new("http_server_requests_seconds"),
					Histogram: &Histogram{
						IsGaugeHistogram: false,
						SampleCount:      new(1.0),
						SampleSum:        new(0.046745444),
						Bucket: []*Bucket{
							{
								CumulativeCount: new(float64(0)),
								UpperBound:      new(0.001),
							},
							{
								CumulativeCount: new(float64(0)),
								UpperBound:      new(0.001048576),
							},
						},
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input[1:]), OpenMetricsType, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", OpenMetricsType)
	}
	require.ElementsMatch(t, expected, result)
}

func TestHistogramPrometheus(t *testing.T) {
	input := `
# HELP http_server_requests_seconds Duration of HTTP server request handling
# TYPE http_server_requests_seconds histogram
http_server_requests_seconds{exception="None",uri="/actuator/prometheus",quantile="0.002796201"} 0.046137344
http_server_requests_seconds{exception="None",uri="/actuator/prometheus",quantile="0.003145726"} 0.046137344
http_server_requests_seconds{exception="None",uri="/actuator/prometheus",noquantile="0.005"} 1234
http_server_requests_seconds_bucket{exception="None",uri="/actuator/prometheus",le="0.001"} 0.0
http_server_requests_seconds_bucket{exception="None",uri="/actuator/prometheus",le="0.001048576"} 0.0
http_server_requests_seconds_bucket{exception="None",uri="/actuator/prometheus",nole="0.002"} 1234
http_server_requests_seconds_count{exception="None",uri="/actuator/prometheus"} 1.0
http_server_requests_seconds_sum{exception="None",uri="/actuator/prometheus"} 0.046745444
http_server_requests_seconds_created{exception="None",uri="/actuator/prometheus"} 0.046745444`
	expected := []*MetricFamily{
		{
			Name: new("http_server_requests_seconds"),
			Help: new("Duration of HTTP server request handling"),
			Type: "histogram",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{
						{
							Name:  "exception",
							Value: "None",
						},
						{
							Name:  "uri",
							Value: "/actuator/prometheus",
						},
					},
					Name: new("http_server_requests_seconds"),
					Histogram: &Histogram{
						IsGaugeHistogram: false,
						SampleCount:      new(1.0),
						SampleSum:        new(0.046745444),
						Bucket: []*Bucket{
							{
								CumulativeCount: new(float64(0)),
								UpperBound:      new(0.001),
							},
							{
								CumulativeCount: new(float64(0)),
								UpperBound:      new(0.001048576),
							},
						},
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input), ContentTypeTextFormat, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", ContentTypeTextFormat)
	}
	require.ElementsMatch(t, expected, result)
}

var summaryAndHistogramContentTypes = []struct {
	name        string
	contentType string
	eof         string
}{
	{"prometheus", ContentTypeTextFormat, ""},
	{"openmetrics", OpenMetricsType, "# EOF\n"},
}

func TestSummaryWithoutSum(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected *Summary
	}{
		{
			name: "count and quantiles",
			input: `# TYPE rpc_duration_seconds summary
rpc_duration_seconds{quantile="0.5"} 2
rpc_duration_seconds{quantile="0.95"} 5
rpc_duration_seconds_count 100
rpc_duration_seconds_total 7
`,
			expected: &Summary{
				SampleCount: new(float64(100)),
				Quantile: []*Quantile{
					{Quantile: new(0.5), Value: new(float64(2))},
					{Quantile: new(0.95), Value: new(float64(5))},
				},
			},
		},
		{
			name: "quantiles only",
			input: `# TYPE rpc_duration_seconds summary
rpc_duration_seconds{quantile="0.5"} 2
`,
			expected: &Summary{
				Quantile: []*Quantile{
					{Quantile: new(0.5), Value: new(float64(2))},
				},
			},
		},
	}

	for _, tt := range tests {
		for _, ct := range summaryAndHistogramContentTypes {
			t.Run(tt.name+"/"+ct.name, func(t *testing.T) {
				expected := []*MetricFamily{
					{
						Name: new("rpc_duration_seconds"),
						Type: "summary",
						Metric: []*OpenMetric{
							{
								Label:   []*labels.Label{},
								Name:    new("rpc_duration_seconds"),
								Summary: tt.expected,
							},
						},
					},
				}

				result, err := ParseMetricFamilies([]byte(tt.input+ct.eof), ct.contentType, time.Now(), nil)
				require.NoError(t, err, "ParseMetricFamilies returned an error")
				assert.ElementsMatch(t, expected, result, "summary without _sum must be kept with its count and quantiles")
			})
		}
	}
}

func TestHistogramWithoutSum(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected *Histogram
	}{
		{
			name: "count and buckets",
			input: `# TYPE http_request_duration_seconds histogram
http_request_duration_seconds_bucket{le="0.1"} 1
http_request_duration_seconds_bucket{le="+Inf"} 3
http_request_duration_seconds_count 3
`,
			expected: &Histogram{
				SampleCount: new(float64(3)),
				Bucket: []*Bucket{
					{UpperBound: new(0.1), CumulativeCount: new(float64(1))},
					{UpperBound: new(math.Inf(1)), CumulativeCount: new(float64(3))},
				},
			},
		},
		{
			name: "buckets only",
			input: `# TYPE http_request_duration_seconds histogram
http_request_duration_seconds_bucket{le="+Inf"} 3
`,
			expected: &Histogram{
				Bucket: []*Bucket{
					{UpperBound: new(math.Inf(1)), CumulativeCount: new(float64(3))},
				},
			},
		},
	}

	for _, tt := range tests {
		for _, ct := range summaryAndHistogramContentTypes {
			t.Run(tt.name+"/"+ct.name, func(t *testing.T) {
				expected := []*MetricFamily{
					{
						Name: new("http_request_duration_seconds"),
						Type: "histogram",
						Metric: []*OpenMetric{
							{
								Label:     []*labels.Label{},
								Name:      new("http_request_duration_seconds"),
								Histogram: tt.expected,
							},
						},
					},
				}

				result, err := ParseMetricFamilies([]byte(tt.input+ct.eof), ct.contentType, time.Now(), nil)
				require.NoError(t, err, "ParseMetricFamilies returned an error")
				assert.ElementsMatch(t, expected, result, "histogram without _sum must be kept with its count and buckets")
			})
		}
	}
}

func TestSummaryAndHistogramLabelsExcludeQuantileAndLe(t *testing.T) {
	input := `# TYPE rpc_duration_seconds summary
rpc_duration_seconds_sum{service="a"} 3
rpc_duration_seconds_count{service="a"} 2
rpc_duration_seconds{service="a",quantile="0.5"} 1
rpc_duration_seconds_sum{service="b"} 6
rpc_duration_seconds_count{service="b"} 4
rpc_duration_seconds{service="b",quantile="0.5"} 2
# TYPE http_request_duration_seconds histogram
http_request_duration_seconds_sum{service="a"} 3
http_request_duration_seconds_count{service="a"} 2
http_request_duration_seconds_bucket{service="a",le="+Inf"} 2
`
	expected := []*MetricFamily{
		{
			Name: new("rpc_duration_seconds"),
			Type: "summary",
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{{Name: "service", Value: "a"}},
					Name:  new("rpc_duration_seconds"),
					Summary: &Summary{
						SampleCount: new(float64(2)),
						SampleSum:   new(float64(3)),
						Quantile:    []*Quantile{{Quantile: new(0.5), Value: new(float64(1))}},
					},
				},
				{
					Label: []*labels.Label{{Name: "service", Value: "b"}},
					Name:  new("rpc_duration_seconds"),
					Summary: &Summary{
						SampleCount: new(float64(4)),
						SampleSum:   new(float64(6)),
						Quantile:    []*Quantile{{Quantile: new(0.5), Value: new(float64(2))}},
					},
				},
			},
		},
		{
			Name: new("http_request_duration_seconds"),
			Type: "histogram",
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{{Name: "service", Value: "a"}},
					Name:  new("http_request_duration_seconds"),
					Histogram: &Histogram{
						SampleCount: new(float64(2)),
						SampleSum:   new(float64(3)),
						Bucket:      []*Bucket{{UpperBound: new(math.Inf(1)), CumulativeCount: new(float64(2))}},
					},
				},
			},
		},
	}

	for _, ct := range summaryAndHistogramContentTypes {
		t.Run(ct.name, func(t *testing.T) {
			result, err := ParseMetricFamilies([]byte(input+ct.eof), ct.contentType, time.Now(), nil)
			require.NoError(t, err, "ParseMetricFamilies returned an error")
			assert.ElementsMatch(t, expected, result, "series labels must not include the per-sample quantile or le label")
		})
	}
}

func TestGaugeHistogramOpenMetrics(t *testing.T) {
	input := `
# TYPE ggh gaugehistogram
ggh_bucket{le=".9"} 2
ggh_bucket{nole=".99"} 10
ggh_gcount 2
ggh_gsum 1
ggh_impossible 321
ggh 99
# EOF`
	expected := []*MetricFamily{
		{
			Name: new("ggh"),
			Help: nil,
			Type: "gaugehistogram",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("ggh"),
					Histogram: &Histogram{
						IsGaugeHistogram: true,
						SampleCount:      new(2.0),
						SampleSum:        new(float64(1)),
						Bucket: []*Bucket{
							{
								CumulativeCount: new(float64(2)),
								UpperBound:      new(0.9),
							},
						},
					},
				},
			},
		},
	}

	result, err := ParseMetricFamilies([]byte(input[1:]), OpenMetricsType, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", OpenMetricsType)
	}
	require.ElementsMatch(t, expected, result)
}

func TestUnknownOpenMetrics(t *testing.T) {
	input := `
# HELP redis_connected_clients Redis connected clients
# TYPE redis_connected_clients unknown
redis_connected_clients{instance="rough-snowflake-web"} 10.0
# EOF`
	expected := []*MetricFamily{
		{
			Name: new("redis_connected_clients"),
			Help: new("Redis connected clients"),
			Type: "unknown",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{
						{
							Name:  "instance",
							Value: "rough-snowflake-web",
						},
					},
					Name: new("redis_connected_clients"),
					Unknown: &Unknown{
						Value: new(float64(10)),
					},
				},
			},
		},
	}
	result, err := ParseMetricFamilies([]byte(input[1:]), OpenMetricsType, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", OpenMetricsType)
	}
	require.ElementsMatch(t, expected, result)
}

func TestUntypedPrometheus(t *testing.T) {
	input := `
# HELP redis_connected_clients Redis connected clients
# TYPE redis_connected_clients untyped
redis_connected_clients{instance="rough-snowflake-web"} 10.0`
	expected := []*MetricFamily{
		{
			Name: new("redis_connected_clients"),
			Help: new("Redis connected clients"),
			Type: "unknown",
			Unit: nil,
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{
						{
							Name:  "instance",
							Value: "rough-snowflake-web",
						},
					},
					Name: new("redis_connected_clients"),
					Unknown: &Unknown{
						Value: new(float64(10)),
					},
				},
			},
		},
	}
	result, err := ParseMetricFamilies([]byte(input), ContentTypeTextFormat, time.Now(), nil)
	if err != nil {
		t.Fatalf("ParseMetricFamilies for content type %s returned an error.", ContentTypeTextFormat)
	}
	require.ElementsMatch(t, expected, result)
}

func TestParseMetricFamiliesContentTypes(t *testing.T) {
	inputPrometheus := `
# TYPE process_cpu_total counter
# HELP process_cpu_total Some help.
process_cpu_total 4.20072246e+06
`

	inputOpenMetricsType := `# TYPE process_cpu_total counter
# HELP process_cpu_total Some help.
process_cpu_total 4200722.46
# EOF
`

	expected := []*MetricFamily{
		{
			Name: new("process_cpu_total"),
			Help: new("Some help."),
			Type: "counter",
			Metric: []*OpenMetric{
				{
					Label: []*labels.Label{},
					Name:  new("process_cpu_total"),
					Counter: &Counter{
						Value: new(4.20072246e+06),
					},
				},
			},
		},
	}

	tests := []struct {
		name        string
		contentType string
		wantErr     bool
	}{
		{"plain", "text/plain", false},
		{"plain_charset", "text/plain; charset=utf-8", false},
		{"plain_version_0_0_4", "text/plain; version=0.0.4; charset=utf-8", false},
		{"plain_version_1.0.0", "text/plain; version=1.0.0; charset=utf-8", false},
		{"json", "application/json", false},
		{"html", "text/html; charset=utf-8", false},
		{"empty_content_type", "", false},
		{"openmetrics", "application/openmetrics-text", false},
		{"octet_stream", "application/octet-stream", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := inputPrometheus

			if tt.contentType == OpenMetricsType {
				input = inputOpenMetricsType
			}

			result, err := ParseMetricFamilies([]byte(input), tt.contentType, time.Now(), logptest.NewTestingLogger(t, "test"))
			if tt.wantErr {
				require.Error(t, err, "expected error for %s", tt.contentType)
				return
			}

			require.NoError(t, err, "unexpected error for %s", tt.contentType)
			require.ElementsMatch(t, expected, result)
		})
	}
}

func TestInfoGetters(t *testing.T) {
	// nil receiver
	var nilInfo *Info
	assert.Equal(t, int64(0), nilInfo.GetValue())
	assert.False(t, nilInfo.HasValidValue())

	// valid Info with value 1
	val := int64(1)
	info := &Info{Value: &val}
	assert.Equal(t, int64(1), info.GetValue())
	assert.True(t, info.HasValidValue())

	// Info with value 0
	val0 := int64(0)
	info0 := &Info{Value: &val0}
	assert.Equal(t, int64(0), info0.GetValue())
	assert.False(t, info0.HasValidValue())
}

func TestStatesetGetters(t *testing.T) {
	// nil receiver
	var nilStateset *Stateset
	assert.Equal(t, int64(0), nilStateset.GetValue())
	assert.False(t, nilStateset.HasValidValue())

	// Stateset with value 1
	val1 := int64(1)
	ss1 := &Stateset{Value: &val1}
	assert.Equal(t, int64(1), ss1.GetValue())
	assert.True(t, ss1.HasValidValue())

	// Stateset with value 0
	val0 := int64(0)
	ss0 := &Stateset{Value: &val0}
	assert.Equal(t, int64(0), ss0.GetValue())
	assert.True(t, ss0.HasValidValue())

	// Stateset with invalid value
	val2 := int64(2)
	ss2 := &Stateset{Value: &val2}
	assert.False(t, ss2.HasValidValue())
}

func TestUnknownGetters(t *testing.T) {
	// nil receiver
	var nilUnknown *Unknown
	assert.Equal(t, float64(0), nilUnknown.GetValue())

	// valid Unknown
	val := 42.5
	u := &Unknown{Value: &val}
	assert.Equal(t, 42.5, u.GetValue())
}

func TestOpenMetricGetters(t *testing.T) {
	// nil receiver
	var nilMetric *OpenMetric
	assert.Nil(t, nilMetric.GetName())
	assert.Nil(t, nilMetric.GetInfo())
	assert.Nil(t, nilMetric.GetStateset())
	assert.Nil(t, nilMetric.GetUnknown())
	assert.Nil(t, nilMetric.GetGaugeHistogram())
	assert.Equal(t, int64(0), nilMetric.GetTimestampMs())

	// OpenMetric with Info
	name := "test_info"
	val := int64(1)
	metric := &OpenMetric{
		Name: &name,
		Info: &Info{Value: &val},
	}
	assert.Equal(t, &name, metric.GetName())
	assert.NotNil(t, metric.GetInfo())

	// OpenMetric with Stateset
	ssVal := int64(1)
	ssMetric := &OpenMetric{
		Stateset: &Stateset{Value: &ssVal},
	}
	assert.NotNil(t, ssMetric.GetStateset())

	// OpenMetric with Unknown
	uVal := 42.0
	uMetric := &OpenMetric{
		Unknown: &Unknown{Value: &uVal},
	}
	assert.NotNil(t, uMetric.GetUnknown())

	// OpenMetric with GaugeHistogram
	ghMetric := &OpenMetric{
		Histogram: &Histogram{IsGaugeHistogram: true},
	}
	assert.NotNil(t, ghMetric.GetGaugeHistogram())
	assert.Nil(t, ghMetric.GetHistogram()) // regular GetHistogram should return nil for gauge histogram

	// OpenMetric with timestamp
	ts := int64(1234567890)
	tsMetric := &OpenMetric{
		TimestampMs: &ts,
	}
	assert.Equal(t, int64(1234567890), tsMetric.GetTimestampMs())
}

func TestMetricFamilyGetUnit(t *testing.T) {
	// nil unit
	mf := &MetricFamily{}
	assert.Empty(t, mf.GetUnit())

	// empty unit
	empty := ""
	mf2 := &MetricFamily{Unit: &empty}
	assert.Empty(t, mf2.GetUnit())

	// valid unit
	unit := "bytes"
	mf3 := &MetricFamily{Unit: &unit}
	assert.Equal(t, "bytes", mf3.GetUnit())
}

func TestGetContentType(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		expected    string
	}{
		{"empty", "", ""},
		{"text_plain", "text/plain", ContentTypeTextFormat},
		{"text_plain_version", "text/plain; version=0.0.4", ContentTypeTextFormat},
		{"text_plain_wrong_version", "text/plain; version=1.0.0", ""},
		{"openmetrics", "application/openmetrics-text", OpenMetricsType},
		{"openmetrics_delimited", "application/openmetrics-text; encoding=delimited", OpenMetricsType},
		{"openmetrics_wrong_encoding", "application/openmetrics-text; encoding=protobuf", ""},
		{"json", "application/json", ""},
		{"invalid", "not a valid; content type", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := make(map[string][]string)
			if tt.contentType != "" {
				header["Content-Type"] = []string{tt.contentType}
			}
			result := GetContentType(header)
			assert.Equal(t, tt.expected, result)
		})
	}
}
