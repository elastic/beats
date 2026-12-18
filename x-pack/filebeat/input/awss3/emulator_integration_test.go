// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// The tests in this file run the aws-s3 input against the AWS Emulator
// (https://docs.aws.amazon.com/emulator/latest/userguide/what-is-service.html)
// in Docker. They need Docker, but no AWS account or credentials, and CI runs
// them on every x-pack/filebeat build:
//
//	cd x-pack/filebeat
//	mage goAWSEmulatorTest
//
// or directly:
//
//	cd x-pack/filebeat/input/awss3
//	go test -tags integration,awsemulator -run OnEmulator -v .
//
// The first test to need the emulator builds its image from
// _meta/emulator/Dockerfile and starts it; TestMain removes it at the end.
// Each test creates its own bucket and queue with a unique name, so the tests
// share one emulator without seeing each other's data.
//
// The tests that create real AWS resources with Terraform are tagged aws
// instead; see _meta/terraform/README.md.

//go:build integration && awsemulator

package awss3

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

const emulatorRegion = "us-east-1"

// The test objects that the SQS and polling tests upload.
var emulatorTestObjects = []string{
	"testdata/events-array.json",
	"testdata/invalid.json",
	"testdata/log.json",
	"testdata/log.ndjson",
	"testdata/multiline.json",
	"testdata/multiline.json.gz",
	"testdata/multiline.txt",
	"testdata/log.txt",
}

// emulatorTestEvents is the number of events that the input makes of each of
// emulatorTestObjects with emulatorTestFileSelectors. log.txt matches no
// file selector, and invalid.json cannot be parsed.
var emulatorTestEvents = map[string]int{
	"events-array.json": 2,
	"log.json":          2,
	"log.ndjson":        2,
	"multiline.json":    2,
	"multiline.json.gz": 2,
	"multiline.txt":     2,
}

// emulatorTestFileSelectors is the file_selectors setting that reads
// emulatorTestObjects.
var emulatorTestFileSelectors = []map[string]any{
	{
		"regex":                        `events-array\.json$`,
		"expand_event_list_from_field": "Events",
		"include_s3_metadata":          []string{"last-modified", "x-amz-version-id", "x-amz-storage-class", "Content-Length", "Content-Type"},
	},
	{"regex": `\.(?:nd)?json(\.gz)?$`},
	{
		"regex": `multiline\.txt$`,
		"parsers": []map[string]any{
			{"multiline": map[string]any{
				"pattern": "^<Event",
				"negate":  true,
				"match":   "after",
			}},
		},
	},
}

func TestMain(m *testing.M) {
	code := m.Run()
	if emulatorStop != nil {
		emulatorStop()
	}
	os.Exit(code)
}

// awsEmulator is the AWS Emulator running in Docker.
type awsEmulator struct {
	Endpoint string
	CAFile   string
	Key      string
	Secret   string
	S3       *s3.Client
	SQS      *sqs.Client
}

var (
	emulatorOnce    sync.Once
	emulatorShared  *awsEmulator
	emulatorStop    func()
	emulatorErr     error
	emulatorSources atomic.Int64
)

// emulatorForTest returns the emulator of the run, and starts it on the
// first call.
func emulatorForTest(t *testing.T) *awsEmulator {
	t.Helper()
	emulatorOnce.Do(func() {
		emulatorShared, emulatorStop, emulatorErr = startAWSEmulator(t.Context())
	})
	require.NoError(t, emulatorErr, "start the AWS Emulator")
	return emulatorShared
}

// startAWSEmulator builds the emulator image and runs it. The emulator writes
// its credentials and CA certificate to its home folder, which is a temporary
// folder mounted at the same path, and it runs as the current user so that
// they are readable here. The returned function removes the container.
func startAWSEmulator(ctx context.Context) (*awsEmulator, func(), error) {
	//nolint:gosec // G204: a test running docker with arguments it builds itself
	build := exec.CommandContext(ctx, "docker", "build", "-q", "-t", "beats-awss3-emulator", filepath.Join("_meta", "emulator"))
	// The Dockerfile needs BuildKit: it uses RUN --mount and TARGETARCH.
	build.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	out, err := build.CombinedOutput()
	if err != nil {
		return nil, nil, fmt.Errorf("docker build _meta/emulator: %w\n%s", err, out)
	}
	image := strings.TrimSpace(string(out))

	home, err := os.MkdirTemp("", "awss3-emulator")
	if err != nil {
		return nil, nil, err
	}
	// Docker Desktop on macOS mounts /private/var/..., not its /var/... link.
	if home, err = filepath.EvalSymlinks(home); err != nil {
		return nil, nil, err
	}
	port, err := freeTCPPort(ctx)
	if err != nil {
		return nil, nil, err
	}
	//nolint:gosec // G204: a test running docker with arguments it builds itself
	out, err = exec.CommandContext(ctx, "docker", "run", "-d", "--rm",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-p", fmt.Sprintf("127.0.0.1:%d:%d", port, port),
		"-e", "HOME="+home, "-v", home+":"+home,
		image, "-p", strconv.Itoa(port), "--telemetry", "off",
		// Ends the emulator if the test binary dies without removing it.
		"--idle-timeout", "600",
	).CombinedOutput()
	if err != nil {
		_ = os.RemoveAll(home)
		return nil, nil, fmt.Errorf("docker run %s: %w\n%s", image, err, out)
	}
	id := strings.TrimSpace(string(out))
	stop := func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "-f", id).Run()
		_ = os.RemoveAll(home)
	}

	e := &awsEmulator{Endpoint: fmt.Sprintf("https://127.0.0.1:%d", port)}
	dir := filepath.Join(home, ".aws", "emulator", strconv.Itoa(port))
	e.CAFile = filepath.Join(dir, "ca.pem")
	healthy := false
	for deadline := time.Now().Add(time.Minute); !healthy && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		healthy = emulatorHealthy(ctx, e.Endpoint, e.CAFile)
	}
	if !healthy {
		logs, _ := exec.CommandContext(ctx, "docker", "logs", id).CombinedOutput()
		stop()
		return nil, nil, fmt.Errorf("the AWS Emulator was not healthy after a minute. Its logs:\n%s", logs)
	}

	creds, err := os.ReadFile(filepath.Join(dir, "emulator_credentials"))
	if err != nil {
		stop()
		return nil, nil, err
	}
	for line := range strings.SplitSeq(string(creds), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch strings.TrimSpace(k) {
		case "aws_access_key_id":
			e.Key = strings.TrimSpace(v)
		case "aws_secret_access_key":
			e.Secret = strings.TrimSpace(v)
		}
	}
	if e.Key == "" || e.Secret == "" {
		stop()
		return nil, nil, errors.New("no credentials in the emulator's emulator_credentials file")
	}

	ca, err := os.Open(e.CAFile)
	if err != nil {
		stop()
		return nil, nil, err
	}
	defer func() { _ = ca.Close() }()
	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(emulatorRegion),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(e.Key, e.Secret, "")),
		awsconfig.WithBaseEndpoint(e.Endpoint),
		awsconfig.WithCustomCABundle(ca))
	if err != nil {
		stop()
		return nil, nil, err
	}
	e.S3 = s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	e.SQS = sqs.NewFromConfig(cfg)
	return e, stop, nil
}

func emulatorHealthy(ctx context.Context, endpoint, caFile string) bool {
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return false
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	client := &http.Client{
		Timeout:   time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/__admin/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func freeTCPPort(ctx context.Context) (int, error) {
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("listener address %v is not TCP", l.Addr())
	}
	return addr.Port, nil
}

// inputConfig is the aws-s3 input configuration that reaches the emulator,
// with settings added.
func (e *awsEmulator) inputConfig(settings map[string]any) *conf.C {
	cfg := map[string]any{
		"endpoint":          e.Endpoint,
		"region":            emulatorRegion,
		"path_style":        true,
		"access_key_id":     e.Key,
		"secret_access_key": e.Secret,
		"ssl": map[string]any{
			"certificate_authorities": []string{e.CAFile},
		},
	}
	maps.Copy(cfg, settings)
	return conf.MustNewConfigFrom(cfg)
}

// emulatorSource is a bucket whose object-created events go to a queue of
// its own.
type emulatorSource struct {
	e        *awsEmulator
	Bucket   string
	QueueURL string
}

// newSource creates a bucket and a queue named after name, made unique for
// the run, and sends the bucket's object-created events to the queue.
//
// The emulator sends an s3:TestEvent message to the queue when the
// notification is set up, as S3 does. The input deletes it.
func (e *awsEmulator) newSource(t *testing.T, name string) *emulatorSource {
	t.Helper()
	ctx := t.Context()
	name = fmt.Sprintf("%s-%d", name, emulatorSources.Add(1))
	src := &emulatorSource{e: e, Bucket: name + "-bucket"}
	_, err := e.S3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &src.Bucket})
	require.NoError(t, err, "create bucket %s", src.Bucket)

	q, err := e.SQS.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: awssdk.String(name + "-queue")})
	require.NoError(t, err, "create queue %s-queue", name)
	src.QueueURL = awssdk.ToString(q.QueueUrl)
	attrs, err := e.SQS.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl:       &src.QueueURL,
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn},
	})
	require.NoError(t, err, "get the ARN of %s", src.QueueURL)
	arn := attrs.Attributes[string(sqstypes.QueueAttributeNameQueueArn)]

	policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"s3.amazonaws.com"},"Action":"sqs:SendMessage","Resource":%q,"Condition":{"ArnLike":{"aws:SourceArn":"arn:aws:s3:::%s"}}}]}`, arn, src.Bucket)
	_, err = e.SQS.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{
		QueueUrl:   &src.QueueURL,
		Attributes: map[string]string{string(sqstypes.QueueAttributeNamePolicy): policy},
	})
	require.NoError(t, err, "set the policy of %s", src.QueueURL)

	_, err = e.S3.PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{
		Bucket: &src.Bucket,
		NotificationConfiguration: &s3types.NotificationConfiguration{
			QueueConfigurations: []s3types.QueueConfiguration{{
				QueueArn: awssdk.String(arn),
				Events:   []s3types.Event{s3types.EventS3ObjectCreated},
			}},
		},
	})
	require.NoError(t, err, "send the object-created events of %s to %s", src.Bucket, src.QueueURL)
	return src
}

// queueDepth is the number of messages on the queue, visible or in flight.
func (s *emulatorSource) queueDepth(t *testing.T) int {
	t.Helper()
	out, err := s.e.SQS.GetQueueAttributes(t.Context(), &sqs.GetQueueAttributesInput{
		QueueUrl: &s.QueueURL,
		AttributeNames: []sqstypes.QueueAttributeName{
			sqstypes.QueueAttributeNameApproximateNumberOfMessages,
			sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible,
		},
	})
	require.NoError(t, err, "get the depth of %s", s.QueueURL)
	var n int
	for _, name := range []sqstypes.QueueAttributeName{
		sqstypes.QueueAttributeNameApproximateNumberOfMessages,
		sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible,
	} {
		v, err := strconv.Atoi(out.Attributes[string(name)])
		require.NoError(t, err, "%s of %s", name, s.QueueURL)
		n += v
	}
	return n
}

// runUntil runs the input until done is true, then stops it and returns the
// error of its Run. The test fails if done is not true within a minute, and
// reports what status returns then.
func runUntil(t *testing.T, run func(ctx context.Context) error, done func() bool, status func() string) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- run(ctx) }()

	timeout := time.After(time.Minute)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for !done() {
		select {
		case err := <-result:
			require.FailNow(t, "the input returned before it was done", "Run returned %v", err)
		case <-timeout:
			cancel()
			err := <-result
			require.FailNow(t, "the input was not done within a minute", "%s; Run returned %v", status(), err)
		case <-tick.C:
		}
	}
	cancel()
	return <-result
}

// inputContext is the input context of a run that ends with ctx and keeps
// its metrics in reg.
func inputContext(t *testing.T, ctx context.Context, reg *monitoring.Registry) v2.Context {
	return v2.Context{
		Logger:          logptest.NewTestingLogger(t, inputName).With("id", inputID),
		ID:              inputID,
		Cancelation:     ctx,
		MetricsRegistry: reg,
	}
}

// uintMetric returns the value of the input metric name in reg. It can be
// called while the input runs.
func uintMetric(t *testing.T, reg *monitoring.Registry, name string) uint64 {
	t.Helper()
	m, ok := reg.Get(name).(*monitoring.Uint)
	if !ok {
		return 0 // not registered yet
	}
	return m.Get()
}

// TestInputRunSQSOnEmulator reads S3 objects through their SQS
// notifications with the V1 input.
func TestInputRunSQSOnEmulator(t *testing.T) {
	e := emulatorForTest(t)
	src := e.newSource(t, "v1-sqs")
	uploadS3TestFiles(t, emulatorRegion, src.Bucket, e.S3, emulatorTestObjects...)

	in := createSQSInput(t, e.inputConfig(map[string]any{
		"queue_url":          src.QueueURL,
		"number_of_workers":  1,
		"visibility_timeout": "30s",
		"file_selectors":     emulatorTestFileSelectors,
	}))
	pipeline := &countingPipeline{}
	reg := monitoring.NewRegistry()
	err := runUntil(t,
		func(ctx context.Context) error { return in.Run(inputContext(t, ctx, reg), pipeline) },
		// The 7 object notifications that can be read and the s3:TestEvent
		// message are deleted. The message for invalid.json waits for its
		// visibility timeout.
		func() bool { return uintMetric(t, reg, "sqs_messages_deleted_total") == 8 },
		func() string {
			return fmt.Sprintf("published %v, deleted %d messages", pipeline.eventsByObject(), uintMetric(t, reg, "sqs_messages_deleted_total"))
		},
	)
	require.NoError(t, err, "V1 SQS input run")
	assert.Equal(t, emulatorTestEvents, pipeline.eventsByObject(), "events published for each object")

	assert.EqualValues(t, 9, in.metrics.sqsMessagesReceivedTotal.Get()) // 8 object notifications and the s3:TestEvent message.
	assert.EqualValues(t, 0, in.metrics.sqsMessagesInflight.Get())
	assert.EqualValues(t, 1, in.metrics.sqsMessagesReturnedTotal.Get()) // invalid.json, so that it can eventually be DLQed.
	assert.EqualValues(t, 0, in.metrics.sqsVisibilityTimeoutExtensionsTotal.Get())
	assert.EqualValues(t, 0, in.metrics.s3ObjectsInflight.Get())
	assert.EqualValues(t, 7, in.metrics.s3ObjectsRequestedTotal.Get()) // All but log.txt, which matches no file selector.
	assert.Zero(t, in.metrics.sqsWorkerUtilization.Get())              // Workers are reset after processing and hence utilization should be 0 at the end
	assert.Equal(t, 1, src.queueDepth(t), "messages left on the queue")
}

// TestV2InputRunSQSOnEmulator reads S3 objects through their SQS
// notifications with the V2 input.
func TestV2InputRunSQSOnEmulator(t *testing.T) {
	e := emulatorForTest(t)
	src := e.newSource(t, "v2-sqs")
	uploadS3TestFiles(t, emulatorRegion, src.Bucket, e.S3, emulatorTestObjects...)

	in := createV2Input(t, e.inputConfig(map[string]any{
		"queue_url":          src.QueueURL,
		"number_of_workers":  1,
		"visibility_timeout": "30s",
		"file_selectors":     emulatorTestFileSelectors,
	}))
	pipeline := &countingPipeline{}
	reg := monitoring.NewRegistry()
	err := runUntil(t,
		func(ctx context.Context) error { return in.Run(inputContext(t, ctx, reg), pipeline) },
		// The 7 object notifications that can be read and the s3:TestEvent
		// message are deleted. The message for invalid.json waits for its
		// visibility timeout.
		func() bool { return uintMetric(t, reg, "sqs_messages_deleted_total") == 8 },
		func() string {
			return fmt.Sprintf("published %v, deleted %d messages", pipeline.eventsByObject(), uintMetric(t, reg, "sqs_messages_deleted_total"))
		},
	)
	require.NoError(t, err, "V2 SQS input run")
	assert.Equal(t, emulatorTestEvents, pipeline.eventsByObject(), "events published for each object")
	assert.EqualValues(t, 9, uintMetric(t, reg, "sqs_messages_received_total"), "8 object notifications and the s3:TestEvent message")
	assert.Equal(t, 1, src.queueDepth(t), "messages left on the queue")
}

// TestV2InputStopSQSOnEmulator stops the V2 SQS input while it is reading
// an object and checks what SQS sees: the message is not deleted, and it is
// visible again at once rather than after its visibility timeout.
func TestV2InputStopSQSOnEmulator(t *testing.T) {
	e := emulatorForTest(t)
	src := e.newSource(t, "v2-stop")

	// An NDJSON object of many lines: the reader checks for a stop before
	// each one, so the stop lands mid-object.
	const lines = 1000
	key := "stop.ndjson"
	_, err := e.S3.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket:      awssdk.String(src.Bucket),
		Key:         awssdk.String(key),
		Body:        strings.NewReader(strings.Repeat(`{"message":"line"}`+"\n", lines)),
		ContentType: awssdk.String(contentTypeNDJSON),
	})
	require.NoError(t, err, "upload %s", key)

	// A visibility timeout far longer than the test waits below: a message
	// that comes back in time was returned by the input.
	const visibilityTimeout = 5 * time.Minute
	in := createV2Input(t, e.inputConfig(map[string]any{
		"queue_url":          src.QueueURL,
		"number_of_workers":  1,
		"visibility_timeout": visibilityTimeout.String(),
	}))

	inputCtx, cancel := newV2ContextWithRegistry(t)
	t.Cleanup(cancel)
	// The input stops as soon as the object's first event is published.
	pipeline := &countingPipeline{onFirstPublish: cancel}
	noEvents := time.AfterFunc(time.Minute, cancel)
	defer noEvents.Stop()
	require.NoError(t, in.Run(inputCtx, pipeline), "V2 SQS input run")

	published := pipeline.events.Load()
	t.Logf("V2 SQS input published %d of %d events before it stopped", published, lines)
	require.Positive(t, published, "the input never read the object")
	require.Less(t, published, int64(lines), "the input read the whole object; the stop did not land mid-object")

	var found bool
	for deadline := time.Now().Add(15 * time.Second); !found && time.Now().Before(deadline); {
		out, err := e.SQS.ReceiveMessage(t.Context(), &sqs.ReceiveMessageInput{
			QueueUrl:                    &src.QueueURL,
			MaxNumberOfMessages:         10,
			WaitTimeSeconds:             1,
			MessageSystemAttributeNames: []sqstypes.MessageSystemAttributeName{sqstypes.MessageSystemAttributeNameApproximateReceiveCount},
		})
		require.NoError(t, err)
		for _, msg := range out.Messages {
			if !strings.Contains(awssdk.ToString(msg.Body), key) {
				continue
			}
			found = true
			// The input received it before, so this is the same message
			// again, not a new one.
			n, err := strconv.Atoi(msg.Attributes[sqsApproximateReceiveCountAttribute])
			require.NoError(t, err)
			assert.GreaterOrEqual(t, n, 2, "receive count of the stopped message")
		}
	}
	require.True(t, found, "the message for %s was not visible again after the stop: the input deleted it, or left it hidden for its %v visibility timeout", key, visibilityTimeout)
}

// TestV2InputRunS3PollingOnEmulator reads S3 objects by listing their bucket
// with the V2 input.
func TestV2InputRunS3PollingOnEmulator(t *testing.T) {
	e := emulatorForTest(t)
	src := e.newSource(t, "v2-poll")
	uploadS3TestFiles(t, emulatorRegion, src.Bucket, e.S3, emulatorTestObjects...)

	in := createV2Input(t, e.inputConfig(map[string]any{
		"non_aws_bucket_name":  src.Bucket,
		"number_of_workers":    1,
		"bucket_list_interval": "2s",
		"file_selectors":       emulatorTestFileSelectors,
	}))
	pipeline := &countingPipeline{}
	// Once every event is published, run two more listings, so that an
	// object read twice shows in the count.
	var want int64
	for _, n := range emulatorTestEvents {
		want += int64(n)
	}
	var allPublished time.Time
	err := runUntil(t,
		func(ctx context.Context) error {
			return in.Run(inputContext(t, ctx, monitoring.NewRegistry()), pipeline)
		},
		func() bool {
			if allPublished.IsZero() && pipeline.events.Load() >= want {
				allPublished = time.Now()
			}
			return !allPublished.IsZero() && time.Since(allPublished) > 5*time.Second
		},
		func() string {
			return fmt.Sprintf("published %d of %d events (%v)", pipeline.events.Load(), want, pipeline.eventsByObject())
		},
	)
	require.NoError(t, err, "V2 polling input run")
	assert.Equal(t, emulatorTestEvents, pipeline.eventsByObject(), "events published for each object")
}
