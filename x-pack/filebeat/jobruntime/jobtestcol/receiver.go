// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package jobtestcol provides OpenTelemetry collector components that run
// Filebeat inputs as job runtime jobs the way the managed integrations worker
// (streams-managed-integrations-services) does, so that tests can run the job
// runtime inside a real collector pipeline. It is for tests only.
//
// The receiver hosts jobs as the worker's receiver hosts its executors: each
// job runs again as soon as its last run ended, with one
// jobruntime.OTelPipeline per run over the receiver's next consumer, and the
// job's destination in the client metadata of every ConsumeLogs call. The
// routing middleware sends each request to that destination, as the worker's
// managed_inputs_routing extension does.
package jobtestcol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"go.opentelemetry.io/collector/client"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/receiver"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/version"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	fbjobruntime "github.com/elastic/beats/v7/x-pack/filebeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/jobruntime"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// The metadata keys the worker routes on. They must match the worker's
// handler.MetadataKeyDestination* and its exporter's
// sending_queue.batch.partition.metadata_keys.
const (
	MetadataKeyDestinationEndpoint = "destination-endpoint"
	MetadataKeyDestinationAPIKey   = "destination-api-key"
)

// ReceiverType is the receiver's type in a collector configuration.
var ReceiverType = component.MustNewType("beats_job_test")

// Config is the receiver's configuration.
type Config struct {
	// Jobs are run concurrently, each again as soon as its last run ended.
	Jobs []JobConfig `mapstructure:"jobs"`
	// Idle is how long a job waits after a run that found nothing more to
	// do, or failed, before its next run.
	Idle time.Duration `mapstructure:"idle"`
}

// JobConfig is one job.
type JobConfig struct {
	// ID is the job's ID, the input's ID.
	ID string `mapstructure:"id"`
	// Budget and ShutdownTimeout bound every run, as in jobruntime.Job.
	Budget          time.Duration `mapstructure:"budget"`
	ShutdownTimeout time.Duration `mapstructure:"shutdown_timeout"`
	// Destination is where the job's events go: it is put in the client
	// metadata of the job's ConsumeLogs calls.
	Destination Destination `mapstructure:"destination"`
	// Input is the input's stream configuration, its type included.
	Input map[string]any `mapstructure:"input"`
}

// Destination is a job's destination, as the worker gets it from the
// coordinator.
type Destination struct {
	Endpoint string `mapstructure:"endpoint"`
	APIKey   string `mapstructure:"api_key"`
}

// Validate implements component.ConfigValidator.
func (c *Config) Validate() error {
	if len(c.Jobs) == 0 {
		return errors.New("no jobs")
	}
	for i, j := range c.Jobs {
		if j.ID == "" || j.Budget <= 0 {
			return fmt.Errorf("job %d needs an id and a budget", i)
		}
		if _, ok := j.Input["type"].(string); !ok {
			return fmt.Errorf("job %s needs an input type", j.ID)
		}
	}
	return nil
}

// Run is one run of a job, as the receiver saw it end.
type Run struct {
	Report jobruntime.Report
	// PermanentlyDropped is the run's OTelPipeline.PermanentlyDropped.
	PermanentlyDropped int64
	// DisconnectErr is what disconnecting the run's pipeline returned.
	DisconnectErr error
}

// Runs records the runs of every job, for a test to inspect.
type Runs struct {
	mu   sync.Mutex
	runs map[string][]Run
}

// Of returns the runs of job id so far, oldest first.
func (r *Runs) Of(id string) []Run {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Run(nil), r.runs[id]...)
}

func (r *Runs) add(id string, run Run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = map[string][]Run{}
	}
	r.runs[id] = append(r.runs[id], run)
}

// NewReceiverFactory returns the factory of a receiver that runs the inputs
// of plugins as jobs and records their runs in runs.
func NewReceiverFactory(plugins map[string]fbjobruntime.PluginFactory, runs *Runs) receiver.Factory {
	return receiver.NewFactory(
		ReceiverType,
		func() component.Config { return &Config{Idle: time.Second} },
		receiver.WithLogs(func(_ context.Context, set receiver.Settings, cfg component.Config, next consumer.Logs) (receiver.Logs, error) {
			c, ok := cfg.(*Config)
			if !ok {
				return nil, fmt.Errorf("unexpected config type %T", cfg)
			}
			log, err := logp.NewZapLogger(set.Logger)
			if err != nil {
				return nil, err
			}
			return &jobReceiver{cfg: c, plugins: plugins, runs: runs, next: next, log: log}, nil
		}, component.StabilityLevelDevelopment),
	)
}

type jobReceiver struct {
	cfg     *Config
	plugins map[string]fbjobruntime.PluginFactory
	runs    *Runs
	next    consumer.Logs
	log     *logp.Logger

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (r *jobReceiver) Start(_ context.Context, _ component.Host) error {
	host, _ := os.Hostname()
	info := beat.Info{
		Beat:        "filebeat",
		IndexPrefix: "filebeat",
		Version:     version.GetDefaultVersion(),
		Name:        host,
		Hostname:    host,
		Logger:      r.log,
	}
	type job struct {
		cfg   JobConfig
		input jobruntime.Input
		typ   string
	}
	jobs := make([]job, 0, len(r.cfg.Jobs))
	for _, jc := range r.cfg.Jobs {
		typ, _ := jc.Input["type"].(string)
		plugin, ok := r.plugins[typ]
		if !ok {
			return fmt.Errorf("job %s: no plugin for input type %q", jc.ID, typ)
		}
		cfg, err := conf.NewConfigFrom(jc.Input)
		if err != nil {
			return fmt.Errorf("job %s: %w", jc.ID, err)
		}
		input, err := fbjobruntime.NewInput(info, plugin, cfg)
		if err != nil {
			return fmt.Errorf("job %s: %w", jc.ID, err)
		}
		jobs = append(jobs, job{cfg: jc, input: input, typ: typ})
	}

	// Runs outlive Start's context: they end at Shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	for _, j := range jobs {
		r.wg.Go(func() {
			for ctx.Err() == nil {
				run := r.runOnce(ctx, info, j.cfg, j.typ, j.input)
				r.runs.add(j.cfg.ID, run)
				if run.Report.Err == nil && run.Report.Outcome == schedule.More {
					continue // work is left: run again at once
				}
				select {
				case <-ctx.Done():
				case <-time.After(r.cfg.Idle):
				}
			}
		})
	}
	return nil
}

// runOnce runs one job with a pipeline of its own, as the worker's executor
// does, and disconnects the pipeline after it.
func (r *jobReceiver) runOnce(ctx context.Context, info beat.Info, jc JobConfig, typ string, input jobruntime.Input) Run {
	dest := jc.Destination
	p, err := jobruntime.NewOTelPipeline(jobruntime.OTelSettings{
		Info:     info,
		Consumer: r.next,
		Decorate: func(ctx context.Context) context.Context { return withDestination(ctx, dest) },
	})
	if err != nil {
		return Run{Report: jobruntime.Report{Err: err}}
	}
	rep := jobruntime.Run(ctx, jobruntime.Job{
		ID:              jc.ID,
		InputType:       typ,
		Pipeline:        p,
		Logger:          r.log,
		Budget:          jc.Budget,
		ShutdownTimeout: jc.ShutdownTimeout,
	}, input)
	dropped := p.PermanentlyDropped()
	// The run has waited for its events within its shutdown timeout: give up
	// at once on what was not accepted.
	done, cancel := context.WithCancel(context.Background())
	cancel()
	return Run{Report: rep, PermanentlyDropped: dropped, DisconnectErr: p.Disconnect(done)}
}

// Shutdown stops the runs in progress and waits for them to end, or for ctx.
func (r *jobReceiver) Shutdown(ctx context.Context) error {
	if r.cancel == nil {
		return nil
	}
	r.cancel()
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("job runs did not stop: %w", ctx.Err())
	}
}

// withDestination puts the destination in the client metadata of ctx, as the
// worker's handler.WithDestinationMetadata does: it replaces the metadata.
func withDestination(ctx context.Context, d Destination) context.Context {
	if d.Endpoint == "" {
		return ctx
	}
	md := map[string][]string{MetadataKeyDestinationEndpoint: {d.Endpoint}}
	if d.APIKey != "" {
		md[MetadataKeyDestinationAPIKey] = []string{d.APIKey}
	}
	info := client.FromContext(ctx)
	info.Metadata = client.NewMetadata(md)
	return client.NewContext(ctx, info)
}
