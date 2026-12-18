// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Helpers shared by the integration tests against real AWS (tag aws) and
// against the AWS Emulator (tag awsemulator).

//go:build integration && (aws || awsemulator)

package awss3

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
