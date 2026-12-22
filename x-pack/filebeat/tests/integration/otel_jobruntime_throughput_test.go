// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-telemetry/opentelemetry-collector-contrib/exporter/elasticsearchexporter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/exporter"
	"go.opentelemetry.io/collector/exporter/exportertest"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/acker"
	"github.com/elastic/beats/v7/libbeat/tests/integration"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/libbeat/jobruntime"
)

// minEventsPerSecond is the throughput every case must beat. It is far below
// what the job runtime reaches, and far above what a pipeline that waits for
// one partial batch per flush_timeout reaches (about 1,600 events/s), so it
// fails only when a job's events stop being batched together.
const minEventsPerSecond = 5000

// TestOTelJobThroughput publishes events one at a time, as aws-s3, CEL and
// httpjson do, through a job's OTelPipeline to an Elasticsearch exporter that
// batches by bytes and waits for each request's result.
//
// It guards against a throughput cliff: when a job's pipeline sends one batch
// at a time and waits for its result, a batch that falls outside the
// exporter's batch size window waits for flush_timeout, which caps a single
// client at about one batch per second whatever the message size.
func TestOTelJobThroughput(t *testing.T) {
	esURL := integration.GetESURL(t, "http")
	const events = 32000

	for _, message := range []int{10, 100, 500, 2000} {
		for _, clients := range []int{1, 8} {
			t.Run(fmt.Sprintf("message_%dB/%d_clients", message, clients), func(t *testing.T) {
				exp := newThroughputExporter(t, esURL)
				p, err := jobruntime.NewOTelPipeline(jobruntime.OTelSettings{
					Info:     beat.Info{Beat: "filebeat", IndexPrefix: "filebeat", Version: "9.7.0", Logger: logp.NewNopLogger()},
					Consumer: exp,
				})
				require.NoError(t, err, "create the job's pipeline")

				var acked atomic.Int64
				per := events / clients
				total := int64(per * clients)
				body := strings.Repeat("x", message)
				start := time.Now()
				var wg sync.WaitGroup
				for c := range clients {
					client, err := p.ConnectWith(beat.ClientConfig{
						EventListener: acker.Counting(func(n int) { acked.Add(int64(n)) }),
					})
					require.NoError(t, err, "connect client %d", c)
					wg.Go(func() {
						defer client.Close()
						for i := range per {
							client.Publish(beat.Event{
								Timestamp: time.Now(),
								Fields: mapstr.M{
									"message":     body,
									"seq":         i,
									"client":      c,
									"data_stream": mapstr.M{"type": "logs", "dataset": "jobruntime.throughput", "namespace": "default"},
								},
							})
						}
					})
				}
				wg.Wait()
				require.Eventually(t, func() bool { return acked.Load() == total }, 2*time.Minute, 10*time.Millisecond,
					"only %d of %d events were acknowledged", acked.Load(), total)
				elapsed := time.Since(start)

				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				assert.NoError(t, p.Disconnect(ctx), "every event was acknowledged, so none can be abandoned")
				assert.Zero(t, p.PermanentlyDropped(), "Elasticsearch must accept every event")

				rate := float64(total) / elapsed.Seconds()
				t.Logf("%d events of %dB from %d clients acknowledged in %s: %.0f events/s",
					total, message, clients, elapsed.Round(time.Millisecond), rate)
				assert.Greater(t, rate, float64(minEventsPerSecond),
					"a job's events must be batched together; a rate near one batch per flush_timeout means they are not")
			})
		}
	}
}

// newThroughputExporter starts an Elasticsearch exporter that batches 1MB to
// 4MB of events, flushes a partial batch after 1s, and waits for each
// request's result, as a collector running jobs is expected to.
func newThroughputExporter(t *testing.T, esURL url.URL) exporter.Logs {
	t.Helper()
	pass, _ := esURL.User.Password()
	f := elasticsearchexporter.NewFactory()
	cfg := f.CreateDefaultConfig()
	require.NoError(t, confmap.NewFromStringMap(map[string]any{
		"endpoint":          (&url.URL{Scheme: esURL.Scheme, Host: esURL.Host}).String(),
		"user":              esURL.User.Username(),
		"password":          pass,
		"version_detection": map[string]any{"enabled": false},
		"timeout":           "20s",
		"sending_queue": map[string]any{
			"enabled":           true,
			"wait_for_result":   true,
			"block_on_overflow": true,
			"sizer":             "bytes",
			"queue_size":        40000000,
			"batch": map[string]any{
				"min_size":      1000000,
				"max_size":      4000000,
				"flush_timeout": "1s",
			},
		},
	}).Unmarshal(cfg), "configure the Elasticsearch exporter")
	exp, err := f.CreateLogs(t.Context(), exportertest.NewNopSettings(f.Type()), cfg)
	require.NoError(t, err, "create the Elasticsearch exporter")
	require.NoError(t, exp.Start(t.Context(), componenttest.NewNopHost()), "start the Elasticsearch exporter")
	t.Cleanup(func() { _ = exp.Shutdown(context.Background()) })
	return exp
}
