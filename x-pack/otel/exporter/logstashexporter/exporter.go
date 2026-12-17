// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package logstashexporter

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/exporter"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/elastic/beats/v7/libbeat/outputs"

	"github.com/elastic/beats/v7/libbeat/otel/otelctx"
	"github.com/elastic/beats/v7/libbeat/outputs/logstash"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/transport"
	"github.com/elastic/beats/v7/x-pack/otel/exporter/logstashexporter/internal"
)

const (
	defaultDeadlockTimeout = 5 * time.Minute
)

type logstashExporter struct {
	config        *logstashOutputConfig
	rawConfig     *config.C
	logger        *logp.Logger
	workers       []internal.Worker
	workQueue     chan *internal.Work
	settings      exporter.Settings
	observer      outputs.Observer
	mu            sync.RWMutex
	componentHost component.Host

	// shutdown is closed by Shutdown so that ConsumeLogs calls blocked in
	// enqueueWork return instead of waiting for workers that no longer exist.
	shutdown     chan struct{}
	shutdownOnce sync.Once
}

// errExporterShutdown is returned by enqueueWork when the exporter is shut
// down while a batch is waiting for a free worker.
var errExporterShutdown = errors.New("logstash exporter is shut down")

func newLogstashExporter(settings exporter.Settings, cfg component.Config) (*logstashExporter, error) {
	rawConfig, logstashConfig, err := parseLogstashConfig(&cfg)
	if err != nil {
		return nil, err
	}

	logger, err := logp.ConfigureWithCoreLocal(logp.Config{}, settings.Logger.Core())
	if err != nil {
		return nil, err
	}

	// The work queue size should be the same as the number of outputs.Client created by the
	// otelconsumer.makeOtelConsumer. A lower size will cause backpressure on the callers of
	// ConsumeLogs, which wait in enqueueWork in arrival order.
	workQueueSize := runtime.NumCPU()

	meterProvider := settings.MeterProvider
	if meterProvider == nil {
		meterProvider = noop.NewMeterProvider()
	}
	observer, err := newOTelObserver(meterProvider.Meter(scopeName))
	if err != nil {
		return nil, fmt.Errorf("failed to create Logstash exporter metrics: %w", err)
	}

	return &logstashExporter{
		config:    logstashConfig,
		rawConfig: rawConfig,
		logger:    logger,
		workQueue: make(chan *internal.Work, workQueueSize),
		settings:  settings,
		observer:  observer,
		shutdown:  make(chan struct{}),
	}, nil
}

func (l *logstashExporter) Start(_ context.Context, host component.Host) error {
	// Clients are initialized on the first ConsumeLogs call and not here on purpose.
	// The context passed to Start doesn't have the necessary values to create
	// the Logstash clients.
	l.componentHost = host
	return nil
}

func (l *logstashExporter) Shutdown(context.Context) error {
	l.shutdownOnce.Do(func() { close(l.shutdown) })
	return l.shutdownLogstashWorkers()
}

func (l *logstashExporter) Capabilities() consumer.Capabilities {
	return consumer.Capabilities{MutatesData: false}
}

func (l *logstashExporter) ConsumeLogs(ctx context.Context, ld plog.Logs) error {
	_, err := l.makeLogstashWorkers(ctx)
	if err != nil {
		return err
	}

	batch, err := internal.NewLogBatch(ld, l.config.Index)
	if err != nil {
		return err
	}

	work := internal.NewWork(batch)
	if err := l.enqueueWork(ctx, work); err != nil {
		return consumererror.NewLogs(err, ld)
	}

	return l.processWorkResult(ctx, ld, work, batch)
}

// enqueueWork hands w to the worker queue, blocking until there is room.
//
// Blocked senders on a Go channel are woken in arrival order, so batches are
// admitted to the workers first-in-first-out. This matters because the
// pipeline releases a batch's events only in order: if a batch waiting here is
// repeatedly overtaken by newer ones, every batch behind it is already done
// but its events stay in memory until this one completes.
func (l *logstashExporter) enqueueWork(ctx context.Context, w *internal.Work) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-l.shutdown:
		return errExporterShutdown
	case l.workQueue <- w:
		return nil
	}
}

func (l *logstashExporter) processWorkResult(
	ctx context.Context,
	ld plog.Logs,
	work *internal.Work,
	batch *internal.LogBatch,
) error {
	for {
		select {
		case <-ctx.Done():
			return consumererror.NewLogs(ctx.Err(), ld)

		case workRes := <-work.Result():
			complete, res := l.processBatchResult(ctx, workRes, ld, batch, work)
			if complete {
				return res
			}

		case <-time.After(defaultDeadlockTimeout):
			// See logstash.deadlockListener for reasoning behind this log.
			l.logger.Warnf("Logstash worker hasn't completed processing in the last %v", defaultDeadlockTimeout)
		}
	}
}

func (l *logstashExporter) processBatchResult(
	ctx context.Context,
	workRes error,
	ld plog.Logs,
	batch *internal.LogBatch,
	work *internal.Work,
) (bool, error) {
	for {
		select {
		case <-ctx.Done():
			return true, consumererror.NewLogs(ctx.Err(), ld)

		case batchRes := <-batch.Result():
			return l.handleBatchResult(ctx, batchRes, workRes, ld, batch, work)

		case <-time.After(defaultDeadlockTimeout):
			// See logstash.deadlockListener for reasoning behind this log.
			l.logger.Warnf("Logstash batch hasn't completed processing in the last %v.", defaultDeadlockTimeout)
		}
	}
}

func (l *logstashExporter) handleBatchResult(
	ctx context.Context,
	batchRes internal.LogBatchResult,
	workRes error,
	ld plog.Logs,
	batch *internal.LogBatch,
	work *internal.Work,
) (bool, error) {
	switch batchRes {
	case internal.LogBatchResultACK:
		// Report status OK
		componentstatus.ReportStatus(l.componentHost, componentstatus.NewEvent(componentstatus.StatusOK))
		// Batch was acknowledged, processing complete
		return true, nil

	case internal.LogBatchResultDrop:
		// Batch was explicitly dropped, report permanent error
		return true, consumererror.NewPermanent(fmt.Errorf("batch was dropped: %w", workRes))

	case internal.LogBatchResultCancelled:
		// Check for any connectivity errors that may have caused batch cancellation
		l.reportConnectivityStatus()
		if err := l.enqueueWork(ctx, work); err != nil {
			return true, consumererror.NewLogs(fmt.Errorf("failed to requeue cancelled batch: %w", err), ld)
		}
		return false, nil

	case internal.LogBatchResultRetry:
		return l.handleRetry(ctx, workRes, ld, batch, work)

	default:
		return true, consumererror.NewPermanent(fmt.Errorf("unexpected batch result: %v", batchRes))
	}
}

func (l *logstashExporter) reportConnectivityStatus() {
	// Report degraded satus if we are not able to connect to all of the configured hosts.
	connected := false
	workers := l.getWorkers()
	if len(workers) == 0 {
		return
	}

	for _, worker := range workers {
		if err := worker.Connected(); err == nil {
			connected = true
			break
		}
	}

	if !connected {
		componentstatus.ReportStatus(l.componentHost, componentstatus.NewRecoverableErrorEvent(fmt.Errorf("logstash request failed: %w", workers[0].Connected())))
	}
}

func (l *logstashExporter) handleRetry(
	ctx context.Context,
	workRes error,
	ld plog.Logs,
	batch *internal.LogBatch,
	work *internal.Work,
) (bool, error) {
	// Connection errors don't count against retry limit. The Logstash clients might close
	// the connection for different reasons, and workers don't have access to the internal
	// client's state to properly determine when the connection was closed.
	if workRes != nil && errors.Is(workRes, transport.ErrNotConnected) {
		// Decrement the number of retries to not count this against the max retries.
		batch.AddRetry(-1)
		if err := l.enqueueWork(ctx, work); err != nil {
			return true, consumererror.NewLogs(fmt.Errorf("failed to requeue batch after connection error: %w", err), ld)
		}
		return false, nil
	}

	//nolint:gosec //G115: MaxRetries is positive.
	if l.config.MaxRetries > 0 && batch.NumRetries() >= uint64(l.config.MaxRetries) {
		return true, consumererror.NewLogs(
			fmt.Errorf("max number of retries exceeded: %d", l.config.MaxRetries),
			ld,
		)
	}

	l.logger.Debugf("Attempt %d of %d to publish events", batch.NumRetries()+1, l.config.MaxRetries)
	if err := l.enqueueWork(ctx, work); err != nil {
		return true, consumererror.NewLogs(fmt.Errorf("failed to requeue batch for retry: %w", err), ld)
	}

	return false, nil
}

func (l *logstashExporter) makeLogstashWorkers(ctx context.Context) ([]internal.Worker, error) {
	if w := l.getWorkers(); w != nil {
		return w, nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	// Re-check after acquiring write lock
	if l.workers != nil {
		return l.workers, nil
	}

	beatVersion := otelctx.GetBeatVersion(ctx)
	beatIndexPrefix := otelctx.GetBeatIndexPrefix(ctx)
	group, err := logstash.MakeLogstashClients(beatVersion, l.logger, l.observer, l.rawConfig, beatIndexPrefix, nil)
	if err != nil {
		return nil, err
	}

	workers := make([]internal.Worker, 0, len(group.Clients))
	for _, cli := range group.Clients {
		workers = append(workers, internal.MakeClientWorker(l.workQueue, cli, *l.logger))
	}

	l.workers = workers
	return workers, nil
}

func (l *logstashExporter) getWorkers() []internal.Worker {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.workers
}

func (l *logstashExporter) shutdownLogstashWorkers() error {
	l.mu.Lock()
	closingWorkers := l.workers
	l.workers = nil
	l.mu.Unlock()

	var errs error
	for _, cw := range closingWorkers {
		err := cw.Close()
		if err != nil {
			errs = errors.Join(errs, err)
		}
	}

	return errs
}
