// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/features"
	"github.com/elastic/beats/v7/libbeat/statestore"
	"github.com/elastic/beats/v7/libbeat/statestore/storetest"
	"github.com/elastic/beats/v7/libbeat/tests/integration"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/awss3"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/awss3/awsemulator"
	fbjobruntime "github.com/elastic/beats/v7/x-pack/filebeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/filebeat/jobruntime/jobtestcol"
	"github.com/elastic/beats/v7/x-pack/libbeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
	"github.com/elastic/beats/v7/x-pack/otel/oteltestcol"
	"github.com/elastic/go-elasticsearch/v8"
)

// TestFilebeatJobsInOTelCollector runs the aws-s3 input as job runtime jobs
// inside an OpenTelemetry collector, as the managed integrations worker
// (streams-managed-integrations-services) runs them: a receiver hosts the jobs
// over its next consumer, and the collector's Elasticsearch exporter, set up
// as the worker sets it up, sends each job's events to the destination in its
// client metadata through a routing middleware. The sources are SQS queues of
// the AWS Emulator; the destination is the test's Elasticsearch.
//
// It checks the contract the worker relies on: the events reach the
// destination exactly once with Filebeat's processing, each job's requests
// carry its own destination through the exporter's batching, and stopping the
// collector during a job loses nothing.
func TestFilebeatJobsInOTelCollector(t *testing.T) {
	emulator := awsemulator.NewForTest(t)
	enableAWSS3V2(t)
	esURL := integration.GetESURL(t, "http")
	destination := fmt.Sprintf("%s://%s", esURL.Scheme, esURL.Host)
	admin := integration.GetESAdminClient(t, "http")
	suffix := strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))[:20] + fmt.Sprint(time.Now().UnixNano())

	t.Run("jobs run at once deliver every line once to their own destination", func(t *testing.T) {
		jobs := []*collectorJob{
			newCollectorJob(t, emulator, admin, destination, "a"+suffix, 6),
			newCollectorJob(t, emulator, admin, destination, "b"+suffix, 6),
		}
		routes, runs := &jobtestcol.Routes{}, &jobtestcol.Runs{}
		col := startJobCollector(t, jobs, routes, runs, 2*time.Second, "5m")

		for _, j := range jobs {
			require.Eventually(t, func() bool {
				return countDocs(t, admin, j.index) >= len(j.want) && emulator.QueueDepth(t, j.bq.QueueURL, true) == 0
			}, 2*time.Minute, 500*time.Millisecond, "job %s did not deliver its %d lines and empty its queue", j.id, len(j.want))
		}
		stopped := time.Now()
		col.Shutdown()
		assert.Less(t, time.Since(stopped), 30*time.Second, "the collector stops promptly")

		for _, j := range jobs {
			docs := searchDocs(t, admin, j.index)
			assert.Equal(t, j.want, messagesOf(docs), "job %s: every line once, in its own data stream", j.id)
			for _, d := range docs {
				assert.Equal(t, "aws-s3", dig(d, "input", "type"), "input.type is set")
				assert.Equal(t, "agentless-"+j.id, dig(d, "agent", "name"), "the stream's agent.name is kept")
				assert.Equal(t, "filebeat", dig(d, "agent", "type"), "the Beat's agent fields are added")
				assert.Contains(t, d["tags"], "forwarded", "the stream's tags are added")
				assert.Equal(t, j.bq.Bucket, dig(d, "aws", "s3", "bucket", "name"), "the input's fields are kept")
			}

			jobRuns := runs.Of(j.id)
			require.NotEmpty(t, jobRuns, "job %s ran", j.id)
			exhausted := false
			for i, r := range jobRuns {
				assert.NoError(t, r.Report.Err, "job %s run %d succeeds", j.id, i)
				assert.Equal(t, r.Report.Published, r.Report.Acked, "job %s run %d: every event is acknowledged", j.id, i)
				assert.NoError(t, r.DisconnectErr, "job %s run %d: nothing is abandoned", j.id, i)
				assert.Zero(t, r.PermanentlyDropped, "job %s run %d: nothing is refused", j.id, i)
				exhausted = exhausted || r.Report.Outcome == schedule.Exhausted
			}
			assert.True(t, exhausted, "job %s drained its queue", j.id)
		}

		routed := routes.All()
		require.NotEmpty(t, routed, "requests went through the routing middleware")
		keys := map[string]bool{}
		for _, r := range routed {
			assert.Equal(t, destination, r.Endpoint, "every request goes to its job's destination")
			assert.True(t, strings.HasSuffix(r.Path, "/_bulk"), "the exporter's bulk path is kept: %s", r.Path)
			keys[r.APIKey] = true
		}
		assert.Equal(t, map[string]bool{jobs[0].apiKey: true, jobs[1].apiKey: true}, keys, "each job's requests carry its own API key")
	})

	t.Run("a collector stopped during a job drains it", func(t *testing.T) {
		j := newCollectorJob(t, emulator, admin, destination, "c"+suffix, 30)
		// A slow destination, so that the collector stops while the job
		// waits for a bulk request.
		const delay = 3 * time.Second
		routes, runs := &jobtestcol.Routes{}, &jobtestcol.Runs{}
		routes.Delay(delay)
		col := startJobCollector(t, []*collectorJob{j}, routes, runs, time.Minute, "5s")
		require.Eventually(t, func() bool { return routes.Delayed() > 0 }, time.Minute, 10*time.Millisecond, "the job did not send anything")

		indexed := countDocs(t, admin, j.index)
		stopped := time.Now()
		col.Shutdown()
		took := time.Since(stopped)
		t.Logf("the collector stopped in %v; %d of %d lines were indexed when it was told to", took, indexed, len(j.want))
		assert.Less(t, indexed, len(j.want), "the collector stopped during the job")
		assert.Less(t, took, delay+jobShutdownTimeout, "the collector stops once the request in flight is answered")

		// The stop reaches the run during its cycle or while it waits for its
		// events to be accepted, depending on timing; either way the run
		// drains within its shutdown timeout.
		rep := onlyRun(t, runs, j.id)
		assert.Positive(t, rep.Published, "the run had published events")
		assert.Equal(t, rep.Published, rep.Acked, "the run's events were accepted within its shutdown timeout")
		assert.True(t, rep.Drained, "the run drained")

		deliverRest(t, emulator, admin, j)
	})

	t.Run("a collector stopped while the destination hangs loses nothing", func(t *testing.T) {
		j := newCollectorJob(t, emulator, admin, destination, "d"+suffix, 30)
		// The destination never answers: the run cannot drain within its
		// shutdown timeout, and the exporter's request ends at its timeout.
		routes, runs := &jobtestcol.Routes{}, &jobtestcol.Runs{}
		routes.Delay(time.Hour)
		col := startJobCollector(t, []*collectorJob{j}, routes, runs, time.Minute, "5s")
		require.Eventually(t, func() bool { return routes.Delayed() > 0 }, time.Minute, 10*time.Millisecond, "the job did not send anything")

		stopped := time.Now()
		col.Shutdown()
		took := time.Since(stopped)
		t.Logf("the collector stopped in %v", took)
		assert.Less(t, took, jobShutdownTimeout+exporterTimeout+10*time.Second, "the collector stops within the job's shutdown timeout and the exporter's request timeout")

		rep := onlyRun(t, runs, j.id)
		require.Error(t, rep.Err, "the run fails")
		assert.Positive(t, rep.Published, "the run had published events")
		assert.Zero(t, rep.Acked, "nothing was accepted")
		assert.False(t, rep.Drained, "the run could not drain")
		assert.Zero(t, countDocs(t, admin, j.index), "nothing reached the destination")

		// The messages were not deleted: they come back after their
		// visibility timeout, and the next collector delivers them.
		deliverRest(t, emulator, admin, j)
	})
}

const (
	// jobShutdownTimeout is every job's shutdown timeout.
	jobShutdownTimeout = 10 * time.Second
	// exporterTimeout is the worker exporter's request timeout.
	exporterTimeout = 20 * time.Second
)

// onlyRun returns the report of the one run job id had.
func onlyRun(t *testing.T, runs *jobtestcol.Runs, id string) jobruntime.Report {
	t.Helper()
	got := runs.Of(id)
	require.Len(t, got, 1, "one run was in progress")
	rep := got[0].Report
	t.Logf("the run: cancelled %v, published %d, acked %d, drained %v, err %v", rep.Cancelled, rep.Published, rep.Acked, rep.Drained, rep.Err)
	return rep
}

// deliverRest starts a collector for job j with a destination that answers,
// and checks that it delivers every line of j's objects that is missing. A
// line in flight when an earlier collector stopped may arrive twice.
func deliverRest(t *testing.T, emulator *awsemulator.Emulator, admin *elasticsearch.Client, j *collectorJob) {
	t.Helper()
	startJobCollector(t, []*collectorJob{j}, &jobtestcol.Routes{}, &jobtestcol.Runs{}, 2*time.Second, "5s")
	require.Eventually(t, func() bool {
		return emulator.QueueDepth(t, j.bq.QueueURL, true) == 0 && countDocs(t, admin, j.index) >= len(j.want)
	}, 2*time.Minute, 500*time.Millisecond, "the next collector did not deliver every line")
	got := messagesOf(searchDocs(t, admin, j.index))
	t.Logf("%d documents for %d lines", len(got), len(j.want))
	assert.Equal(t, j.want, slices.Compact(slices.Clone(got)), "every line arrives")
}

// collectorJob is one aws-s3 SQS job, its queue of objects and its
// destination.
type collectorJob struct {
	emulator *awsemulator.Emulator
	id       string
	bq       *awsemulator.BucketAndQueue
	want     []string // the lines of the objects, sorted
	apiKey   string
	index    string
	dest     string
}

// newCollectorJob creates a bucket and queue holding objects objects of 5
// lines, and an API key that may write to the job's data stream.
func newCollectorJob(t *testing.T, emulator *awsemulator.Emulator, admin *elasticsearch.Client, destination, id string, objects int) *collectorJob {
	t.Helper()
	j := &collectorJob{
		emulator: emulator,
		id:       id,
		bq:       emulator.NewBucketAndQueue(t, "job-"+id[:1]),
		index:    "logs-jobtest." + id + "-default",
		dest:     destination,
	}
	for i := range objects {
		var body strings.Builder
		for k := range 5 {
			line := fmt.Sprintf("%s object %d line %d", id, i, k)
			j.want = append(j.want, line)
			fmt.Fprintln(&body, line)
		}
		_, err := emulator.S3.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket:      awssdk.String(j.bq.Bucket),
			Key:         awssdk.String(fmt.Sprintf("object-%d.log", i)),
			Body:        strings.NewReader(body.String()),
			ContentType: awssdk.String("text/plain"),
		})
		require.NoError(t, err, "put object %d", i)
	}
	slices.Sort(j.want)
	require.Eventually(t, func() bool {
		return emulator.QueueDepth(t, j.bq.QueueURL, false) >= objects+1 // and the s3:TestEvent
	}, 30*time.Second, 100*time.Millisecond, "the object-created notifications did not reach the queue")

	resp, err := admin.Security.CreateAPIKey(strings.NewReader(fmt.Sprintf(`{
		"name": "jobtest-%s",
		"role_descriptors": {"job": {"index": [{"names": [%q], "privileges": ["auto_configure", "create_doc"]}]}}
	}`, id, j.index)))
	require.NoError(t, err, "create the API key of job %s", id)
	defer resp.Body.Close()
	require.False(t, resp.IsError(), "create the API key of job %s: %s", id, resp.String())
	var key struct {
		Encoded string `json:"encoded"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&key), "decode the API key")
	j.apiKey = key.Encoded
	return j
}

// startJobCollector starts a collector whose receiver runs jobs, and whose
// exporter is the worker's: its config.yaml, with its defaults.
func startJobCollector(t *testing.T, jobs []*collectorJob, routes *jobtestcol.Routes, runs *jobtestcol.Runs, budget time.Duration, visibilityTimeout string) *oteltestcol.Collector {
	t.Helper()
	var jobConfigs []map[string]any
	for _, j := range jobs {
		jobConfigs = append(jobConfigs, map[string]any{
			"id":               j.id,
			"budget":           budget.String(),
			"shutdown_timeout": jobShutdownTimeout.String(),
			"destination":      map[string]any{"endpoint": j.dest, "api_key": j.apiKey},
			"input":            j.input(visibilityTimeout),
		})
	}
	cfg := map[string]any{
		"extensions": map[string]any{jobtestcol.RoutingType.String(): map[string]any{}},
		"receivers": map[string]any{
			jobtestcol.ReceiverType.String(): map[string]any{"jobs": jobConfigs, "idle": "500ms"},
		},
		"exporters": map[string]any{"elasticsearch": workerExporterConfig()},
		"service": map[string]any{
			"extensions": []string{jobtestcol.RoutingType.String()},
			"pipelines": map[string]any{
				"logs": map[string]any{
					"receivers": []string{jobtestcol.ReceiverType.String()},
					"exporters": []string{"elasticsearch"},
				},
			},
			"telemetry": map[string]any{"logs": map[string]any{"level": "info"}},
		},
	}
	out, err := yaml.Marshal(cfg)
	require.NoError(t, err, "render the collector config")
	return oteltestcol.New(t, string(out),
		oteltestcol.WithReceivers(jobtestcol.NewReceiverFactory(map[string]fbjobruntime.PluginFactory{
			"aws-s3": func(log *logp.Logger, scheduler schedule.Scheduler) v2.Plugin {
				return awss3.Plugin(log, newMemoryStates(), nil, scheduler)
			},
		}, runs)),
		oteltestcol.WithExtensions(jobtestcol.NewRoutingFactory(routes)),
	)
}

// input is the job's aws-s3 stream as Fleet compiles it: the input's
// settings, plus processors and tags.
func (j *collectorJob) input(visibilityTimeout string) map[string]any {
	e := j.emulator
	return map[string]any{
		"type":               "aws-s3",
		"queue_url":          j.bq.QueueURL,
		"region":             awsemulator.Region,
		"endpoint":           e.Endpoint,
		"access_key_id":      e.Key,
		"secret_access_key":  e.Secret,
		"ssl":                map[string]any{"certificate_authorities": []string{e.CAFile}},
		"number_of_workers":  2,
		"visibility_timeout": visibilityTimeout,
		"path_style":         true,
		"sqs.wait_time":      "1s",
		"tags":               []string{"forwarded"},
		"processors": []any{
			map[string]any{"add_fields": map[string]any{
				"target": "data_stream",
				"fields": map[string]any{"type": "logs", "dataset": "jobtest." + j.id, "namespace": "default"},
			}},
			map[string]any{"add_fields": map[string]any{
				"target": "agent",
				"fields": map[string]any{"name": "agentless-" + j.id},
			}},
		},
	}
}

// workerExporterConfig is the Elasticsearch exporter of the worker's
// cmd/worker/config/config.yaml, with its defaults: a placeholder endpoint,
// replaced per request by the routing middleware from the client metadata
// the exporter's batches are partitioned on, and a sending queue that
// returns only once the destination answered.
func workerExporterConfig() map[string]any {
	return map[string]any{
		"endpoint":          "https://endpoint.invalid",
		"version_detection": map[string]any{"enabled": false},
		"timeout":           exporterTimeout.String(),
		"sending_queue": map[string]any{
			"enabled":         true,
			"wait_for_result": true,
			"sizer":           "bytes",
			"queue_size":      40000000,
			"batch": map[string]any{
				"min_size":      1000000,
				"max_size":      4000000,
				"flush_timeout": "1s",
				"partition": map[string]any{
					"metadata_keys": []string{jobtestcol.MetadataKeyDestinationEndpoint, jobtestcol.MetadataKeyDestinationAPIKey},
				},
			},
		},
		"retry": map[string]any{
			"enabled":          true,
			"initial_interval": "5s",
			"max_interval":     "40s",
			"max_retries":      3,
			"retry_on_status":  []int{429, 502, 503, 504},
		},
		"middlewares": []map[string]any{{"id": jobtestcol.RoutingType.String()}},
	}
}

func enableAWSS3V2(t *testing.T) {
	t.Helper()
	set := func(enabled bool) error {
		return features.UpdateFromConfig(config.MustNewConfigFrom(map[string]any{
			"features": map[string]any{"aws_s3_v2": map[string]any{"enabled": enabled}},
		}))
	}
	require.NoError(t, set(true), "enable aws-s3 V2")
	t.Cleanup(func() { _ = set(false) })
}

// memoryStates is an in-memory cursor store; aws-s3 in SQS mode keeps no
// cursor.
type memoryStates struct {
	registry *statestore.Registry
}

func newMemoryStates() *memoryStates {
	return &memoryStates{registry: statestore.NewRegistry(storetest.NewMemoryStoreBackend())}
}

func (s *memoryStates) StoreFor(string, string) (*statestore.Store, error) {
	return s.registry.Get("filebeat")
}
func (s *memoryStates) StoreKey(string, string) string { return fmt.Sprintf("memory:%p", s.registry) }
func (s *memoryStates) CleanupInterval() time.Duration { return 24 * time.Hour }

// countDocs is the number of documents in index, 0 if it does not exist yet.
func countDocs(t *testing.T, es *elasticsearch.Client, index string) int {
	t.Helper()
	_, _ = es.Indices.Refresh(es.Indices.Refresh.WithIndex(index))
	resp, err := es.Count(es.Count.WithIndex(index))
	require.NoError(t, err, "count the documents of %s", index)
	defer resp.Body.Close()
	if resp.IsError() {
		return 0
	}
	var out struct {
		Count int `json:"count"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out), "decode the count of %s", index)
	return out.Count
}

// searchDocs returns the sources of the documents in index.
func searchDocs(t *testing.T, es *elasticsearch.Client, index string) []map[string]any {
	t.Helper()
	_, _ = es.Indices.Refresh(es.Indices.Refresh.WithIndex(index))
	resp, err := es.Search(es.Search.WithIndex(index), es.Search.WithSize(10000))
	require.NoError(t, err, "search %s", index)
	defer resp.Body.Close()
	require.False(t, resp.IsError(), "search %s: %s", index, resp.String())
	var out struct {
		Hits struct {
			Hits []struct {
				Source map[string]any `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out), "decode the search of %s", index)
	docs := make([]map[string]any, 0, len(out.Hits.Hits))
	for _, h := range out.Hits.Hits {
		docs = append(docs, h.Source)
	}
	return docs
}

// messagesOf returns the message of every document, sorted.
func messagesOf(docs []map[string]any) []string {
	out := make([]string, 0, len(docs))
	for _, d := range docs {
		msg, _ := d["message"].(string)
		out = append(out, msg)
	}
	slices.Sort(out)
	return out
}

// dig returns the value at path in a document, or nil.
func dig(m map[string]any, path ...string) any {
	var v any = m
	for _, k := range path {
		mm, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = mm[k]
	}
	return v
}
