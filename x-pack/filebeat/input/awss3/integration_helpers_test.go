// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// The aws-s3 input's integration tests run against the AWS Emulator
// (https://docs.aws.amazon.com/emulator/latest/userguide/what-is-service.html)
// in Docker, and need no AWS account or credentials. They run with the other
// integration tests (mage goIntegTest); to run only the aws-s3 input's:
//
//	cd x-pack/filebeat
//	mage goAWSS3IntegTest
//
// The first test to need the emulator builds its image from
// _meta/emulator/Dockerfile and starts it; TestMain removes it at the end.
// Each test creates its own bucket and queue with a unique name, so the tests
// share one emulator without seeing each other's data.
//
// The tests against real AWS resources skip unless the Terraform module in
// _meta/terraform has been applied; see _meta/terraform/README.md.

//go:build integration

package awss3

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/stretchr/testify/require"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/features"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

const inputID = "test_id"

func createSQSInput(t *testing.T, cfg *conf.C) *sqsReaderInput {
	t.Helper()
	in, err := Plugin(logptest.NewTestingLogger(t, inputName), openTestStatestore(), nil).Manager.Create(cfg)
	require.NoError(t, err, "failed to create V1 input")
	sqsIn, ok := in.(*sqsReaderInput)
	require.True(t, ok, "expected *sqsReaderInput, got %T", in)
	return sqsIn
}

func uploadS3TestFiles(t *testing.T, region, bucket string, s3Client *s3.Client, filenames ...string) {
	t.Helper()

	_, basefile, _, _ := runtime.Caller(0)
	basedir := path.Dir(basefile)
	for _, filename := range filenames {
		data, err := os.ReadFile(path.Join(basedir, filename))
		if err != nil {
			t.Fatalf("Failed to open file %q, %v", filename, err)
		}

		contentType := ""
		if strings.HasSuffix(filename, "ndjson") || strings.HasSuffix(filename, "ndjson.gz") {
			contentType = contentTypeNDJSON + "; charset=UTF-8"
		} else if strings.HasSuffix(filename, "json") || strings.HasSuffix(filename, "json.gz") {
			contentType = contentTypeJSON + "; charset=UTF-8"
		}

		// Upload the file to S3.
		_, err = s3Client.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket:      aws.String(bucket),
			Key:         aws.String(filepath.Base(filename)),
			Body:        bytes.NewReader(data),
			ContentType: aws.String(contentType),
		})
		if err != nil {
			t.Fatalf("Failed to upload file %q: %v", filename, err)
		}
		t.Logf("File %s uploaded to bucket %s", filepath.Base(filename), bucket)
	}
}

type countingPipeline struct {
	events atomic.Int64
	// onFirstPublish, if set, runs once, when the first event is published.
	onFirstPublish func()
	once           sync.Once

	mu       sync.Mutex
	byObject map[string]int // events per aws.s3.object.key
}

// eventsByObject returns the number of events published for each S3 object
// key.
func (p *countingPipeline) eventsByObject() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.byObject)
}

func (p *countingPipeline) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	return &countingClient{pipeline: p, listener: cfg.EventListener}, nil
}

func (p *countingPipeline) Connect() (beat.Client, error) {
	return p.ConnectWith(beat.ClientConfig{})
}

func (p *countingPipeline) Disconnect(context.Context) error { return nil }

type countingClient struct {
	pipeline *countingPipeline
	listener beat.EventListener
}

func (c *countingClient) Close() error { return nil }

func (c *countingClient) Publish(event beat.Event) {
	if key, err := event.GetValue("aws.s3.object.key"); err == nil {
		c.pipeline.mu.Lock()
		if c.pipeline.byObject == nil {
			c.pipeline.byObject = map[string]int{}
		}
		c.pipeline.byObject[fmt.Sprint(key)]++
		c.pipeline.mu.Unlock()
	}
	c.pipeline.events.Add(1)
	if c.pipeline.onFirstPublish != nil {
		c.pipeline.once.Do(c.pipeline.onFirstPublish)
	}
	if c.listener != nil {
		c.listener.AddEvent(event, true)
		c.listener.ACKEvents(1)
	}
}

func (c *countingClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}

func newV2ContextWithRegistry(t *testing.T) (v2.Context, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	return v2.Context{
		Logger:          logptest.NewTestingLogger(t, inputName).With("id", inputID),
		ID:              inputID,
		Cancelation:     ctx,
		MetricsRegistry: monitoring.NewRegistry(),
	}, cancel
}

func enableV2(t *testing.T) {
	t.Helper()
	cfg := conf.MustNewConfigFrom(map[string]any{
		"features": map[string]any{
			"aws_s3_v2": map[string]any{
				"enabled": true,
			},
		},
	})
	require.NoError(t, features.UpdateFromConfig(cfg), "failed to enable V2 flag")
	t.Cleanup(func() {
		cfg := conf.MustNewConfigFrom(map[string]any{
			"features": map[string]any{
				"aws_s3_v2": map[string]any{
					"enabled": false,
				},
			},
		})
		_ = features.UpdateFromConfig(cfg)
	})
}

func createV2Input(t *testing.T, cfg *conf.C) *inputV2 {
	t.Helper()
	enableV2(t)
	in, err := Plugin(logptest.NewTestingLogger(t, inputName), openTestStatestore(), nil).Manager.Create(cfg)
	require.NoError(t, err, "failed to create V2 input")
	v2in, ok := in.(*inputV2)
	require.True(t, ok, "expected *inputV2, got %T", in)
	return v2in
}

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
	if fips140.Enforced() {
		// The SQS client checks the MD5 checksum of received messages, and
		// MD5 is not allowed with GODEBUG=fips140=only.
		t.Skip("the AWS Emulator tests do not run with fips140=only")
	}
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
	out, err := docker(ctx, "build", "-q", "-t", "beats-awss3-emulator", filepath.Join("_meta", "emulator")).CombinedOutput()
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
	out, err = docker(ctx, "run", "-d", "--rm",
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
		_ = docker(context.Background(), "rm", "-f", id).Run()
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
		logs, _ := docker(ctx, "logs", id).CombinedOutput()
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

// docker returns the docker command with args.
func docker(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	// The Dockerfile needs BuildKit: it uses RUN --mount and TARGETARCH.
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	return cmd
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

	q, err := e.SQS.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String(name + "-queue")})
	require.NoError(t, err, "create queue %s-queue", name)
	src.QueueURL = aws.ToString(q.QueueUrl)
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
				QueueArn: aws.String(arn),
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
