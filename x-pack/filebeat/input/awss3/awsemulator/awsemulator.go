// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package awsemulator runs the AWS Emulator
// (https://docs.aws.amazon.com/emulator/latest/userguide/what-is-service.html)
// in Docker for integration tests, which then need no AWS account or
// credentials. It is for tests only.
//
// The first test to need the emulator builds its image from
// x-pack/filebeat/input/awss3/_meta/emulator/Dockerfile and starts it; the
// package's TestMain removes it with StopShared. Each test creates its own
// bucket and queue with a unique name, so tests share one emulator without
// seeing each other's data.
package awsemulator

import (
	"context"
	"crypto/fips140"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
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
)

// Region is the region the emulator serves.
const Region = "us-east-1"

// Emulator is the AWS Emulator running in Docker.
type Emulator struct {
	Endpoint string
	CAFile   string
	Key      string
	Secret   string
	// AWSConfig reaches the emulator with its credentials and CA.
	AWSConfig aws.Config
	S3        *s3.Client
	SQS       *sqs.Client
}

var (
	sharedOnce      sync.Once
	shared          *Emulator
	sharedStop      func()
	sharedErr       error
	bucketsAndQueue atomic.Int64
)

// ForTest returns the emulator shared by the tests of the process, and
// starts it on the first call. It skips the test when FIPS 140 is enforced:
// the SQS client checks the MD5 checksum of received messages, and MD5 is not
// allowed with GODEBUG=fips140=only.
func ForTest(t testing.TB) *Emulator {
	t.Helper()
	if fips140.Enforced() {
		t.Skip("the AWS Emulator tests do not run with fips140=only")
	}
	sharedOnce.Do(func() {
		shared, sharedStop, sharedErr = Start(context.Background())
	})
	require.NoError(t, sharedErr, "start the AWS Emulator")
	return shared
}

// NewForTest starts an emulator for t alone and removes it when t ends, for a
// package whose TestMain does not call StopShared. Like ForTest, it skips the
// test when FIPS 140 is enforced.
func NewForTest(t testing.TB) *Emulator {
	t.Helper()
	if fips140.Enforced() {
		t.Skip("the AWS Emulator tests do not run with fips140=only")
	}
	e, stop, err := Start(context.Background())
	require.NoError(t, err, "start the AWS Emulator")
	t.Cleanup(stop)
	return e
}

// StopShared removes the emulator ForTest started, if any. Call it from
// TestMain after the tests ran.
func StopShared() {
	if sharedStop != nil {
		sharedStop()
	}
}

// Start builds the emulator image and runs it. The emulator writes its
// credentials and CA certificate to its home folder, which is a temporary
// folder mounted at the same path, and it runs as the current user so that
// they are readable here. The returned function removes the container.
func Start(ctx context.Context) (*Emulator, func(), error) {
	dockerfileDir, err := dockerfileDir()
	if err != nil {
		return nil, nil, err
	}
	out, err := docker(ctx, "build", "-q", "-t", "beats-awss3-emulator", dockerfileDir).CombinedOutput()
	if err != nil {
		return nil, nil, fmt.Errorf("docker build %s: %w\n%s", dockerfileDir, err, out)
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
		// Ends the emulator if the test binary dies without removing it. It is
		// longer than mage's 15m test timeout, so the emulator outlives any
		// run, however long the tests between two emulator tests take.
		"--idle-timeout", "3600",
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

	e := &Emulator{Endpoint: fmt.Sprintf("https://127.0.0.1:%d", port)}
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
		awsconfig.WithRegion(Region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(e.Key, e.Secret, "")),
		awsconfig.WithBaseEndpoint(e.Endpoint),
		awsconfig.WithCustomCABundle(ca))
	if err != nil {
		stop()
		return nil, nil, err
	}
	e.AWSConfig = cfg
	e.S3 = s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	e.SQS = sqs.NewFromConfig(cfg)
	return e, stop, nil
}

// dockerfileDir is the folder of the emulator's Dockerfile, the aws-s3
// input's _meta/emulator, found from this file so that any package's tests
// can build it.
func dockerfileDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("cannot locate the emulator's Dockerfile")
	}
	return filepath.Join(filepath.Dir(file), "..", "_meta", "emulator"), nil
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

// BucketAndQueue is an S3 bucket whose object-created events go to an SQS
// queue of its own.
type BucketAndQueue struct {
	Bucket   string
	QueueURL string
}

// NewBucketAndQueue creates an S3 bucket and an SQS queue named after name,
// made unique for the run, and sends the bucket's object-created events to the
// queue.
//
// The emulator sends an s3:TestEvent message to the queue when the
// notification is set up, as S3 does. The aws-s3 input deletes it.
func (e *Emulator) NewBucketAndQueue(t testing.TB, name string) *BucketAndQueue {
	t.Helper()
	ctx := t.Context()
	name = fmt.Sprintf("%s-%d", name, bucketsAndQueue.Add(1))
	bq := &BucketAndQueue{Bucket: name + "-bucket"}
	_, err := e.S3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bq.Bucket})
	require.NoError(t, err, "create bucket %s", bq.Bucket)

	q, err := e.SQS.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String(name + "-queue")})
	require.NoError(t, err, "create queue %s-queue", name)
	bq.QueueURL = aws.ToString(q.QueueUrl)
	attrs, err := e.SQS.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl:       &bq.QueueURL,
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn},
	})
	require.NoError(t, err, "get the ARN of %s", bq.QueueURL)
	arn := attrs.Attributes[string(sqstypes.QueueAttributeNameQueueArn)]

	policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"s3.amazonaws.com"},"Action":"sqs:SendMessage","Resource":%q,"Condition":{"ArnLike":{"aws:SourceArn":"arn:aws:s3:::%s"}}}]}`, arn, bq.Bucket)
	_, err = e.SQS.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{
		QueueUrl:   &bq.QueueURL,
		Attributes: map[string]string{string(sqstypes.QueueAttributeNamePolicy): policy},
	})
	require.NoError(t, err, "set the policy of %s", bq.QueueURL)

	_, err = e.S3.PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{
		Bucket: &bq.Bucket,
		NotificationConfiguration: &s3types.NotificationConfiguration{
			QueueConfigurations: []s3types.QueueConfiguration{{
				QueueArn: aws.String(arn),
				Events:   []s3types.Event{s3types.EventS3ObjectCreated},
			}},
		},
	})
	require.NoError(t, err, "send the object-created events of %s to %s", bq.Bucket, bq.QueueURL)
	return bq
}

// QueueDepth returns the number of messages in queueURL: those a receive can
// get now, plus those in flight when inFlight is set.
func (e *Emulator) QueueDepth(t testing.TB, queueURL string, inFlight bool) int {
	t.Helper()
	attrs := []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameApproximateNumberOfMessages}
	if inFlight {
		attrs = append(attrs, sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible)
	}
	out, err := e.SQS.GetQueueAttributes(t.Context(), &sqs.GetQueueAttributesInput{
		QueueUrl:       &queueURL,
		AttributeNames: attrs,
	})
	require.NoError(t, err, "get the attributes of %s", queueURL)
	var n int
	for _, attr := range attrs {
		v, err := strconv.Atoi(out.Attributes[string(attr)])
		require.NoError(t, err, "attribute %s of %s", attr, queueURL)
		n += v
	}
	return n
}
