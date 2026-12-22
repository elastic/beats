// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package jobruntime runs an input as a bounded job: one cycle on a budget,
// then a Report of how it ended and whether everything it published was
// acknowledged.
//
// An input is anything that publishes through a Beat's publisher pipeline: a
// Filebeat input, a Metricbeat metricset, or another pipeline client. It runs
// its work through a schedule.Scheduler, and Run gives it a schedule.Once.
// Each Beat supplies an Input adapter that builds its input from the job's Env.
package jobruntime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

const defaultShutdownTimeout = 30 * time.Second

// Job is one bounded run of an input.
type Job struct {
	// ID is the input's ID, the same for every run of the job.
	ID string
	// InputType is the input's type, such as aws-s3.
	InputType string
	// Pipeline is the host's pipeline; Run never disconnects it. Its clients
	// must report acknowledgements through ClientConfig.EventListener.
	Pipeline beat.PipelineConnector
	// Logger is named after InputType, given the field id, and passed to the
	// input as Env.Logger. Status changes are logged to it.
	Logger *logp.Logger
	// Budget is how long the input may work before it stops at its next safe
	// point with schedule.More. It is required, so that a job always ends
	// within Budget plus ShutdownTimeout.
	Budget time.Duration
	// ShutdownTimeout bounds stopping. It starts when the budget is spent, the
	// input returns or ctx is cancelled, and covers the input returning and its
	// events being acknowledged. An input still running at its end is
	// cancelled and abandoned. Zero means 30s.
	ShutdownTimeout time.Duration
}

// Env is what a job gives its input.
type Env struct {
	// ID and InputType are the job's.
	ID, InputType string
	// Logger is the job's logger, for the input to log with.
	Logger *logp.Logger
	// Scheduler runs the input's cycles on the job's budget, in place of
	// schedule.Periodic.
	Scheduler schedule.Scheduler
	// Pipeline counts what the input publishes. The input must publish
	// through it, not through Job.Pipeline.
	Pipeline beat.PipelineConnector
	// Status is the input's status reporter; its last status is
	// Report.Health.
	Status status.StatusReporter
}

// Input is a Beat's adapter: it builds the input from env and runs it until it
// returns. ctx is cancelled when the job is stopped or its shutdown timeout
// ends. The error is the input's own, such as a failed setup.
type Input func(ctx context.Context, env Env) error

// Result is how a job ended. When several apply, the first in this list wins.
type Result int

const (
	// Cancelled means ctx was cancelled before the input returned.
	Cancelled Result = iota + 1
	// TimedOut means the shutdown timeout ended with the input still running
	// or published events not acknowledged.
	TimedOut
	// Failed means the input or its cycle returned an error, or the input
	// returned without finishing its cycle.
	Failed
	// Succeeded means the cycle finished, the input returned on its own, and
	// everything it published was acknowledged.
	Succeeded
)

// Report is the result of a job.
type Report struct {
	// Result is how the job ended.
	Result Result
	// Err is why the job did not succeed. It is nil exactly when Result is
	// Succeeded.
	Err error

	// Outcome is how the cycle ended, or zero if it did not finish.
	Outcome schedule.Outcome

	// Published, Dropped (by processors) and Acked count the input's events.
	Published, Dropped, Acked int64

	// Health is the input's last status. It is not part of Result: a
	// Degraded input may have done its work and left failed items to be
	// retried, and only the host knows what that means for the run.
	Health Health
}

// Run runs one job through the adapter input. It returns once the input has
// returned and its events are acknowledged, or the shutdown timeout ends. A
// cancelled ctx, or the end of the shutdown timeout, cancels the input and
// closes its pipeline clients.
func Run(ctx context.Context, job Job, input Input) Report {
	if job.Pipeline == nil {
		return Report{Result: Failed, Err: errors.New("jobruntime: a job needs a pipeline")}
	}
	if job.Logger == nil {
		return Report{Result: Failed, Err: errors.New("jobruntime: a job needs a logger")}
	}
	if job.ID == "" || job.InputType == "" {
		return Report{Result: Failed, Err: errors.New("jobruntime: a job needs an ID and an input type")}
	}
	if job.Budget <= 0 {
		return Report{Result: Failed, Err: errors.New("jobruntime: a job needs a budget")}
	}
	log := job.Logger.Named(job.InputType).With("id", job.ID)
	shutdownTimeout := job.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = defaultShutdownTimeout
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	pipeline := newJobPipeline(job.Pipeline, log)
	// A cancelled job stops publishing.
	defer context.AfterFunc(runCtx, pipeline.closeClients)()

	sched := schedule.NewOnce(time.Now().Add(job.Budget))
	budgetEnd := time.NewTimer(job.Budget)
	defer budgetEnd.Stop()
	health := &healthRecorder{log: log}

	returned := make(chan error, 1)
	go func() {
		returned <- input(runCtx, Env{ID: job.ID, InputType: job.InputType, Logger: log, Scheduler: sched, Pipeline: pipeline, Status: health})
	}()

	var (
		inputErr      error
		inputReturned bool
	)
	select {
	case inputErr = <-returned:
		inputReturned = true
	case <-budgetEnd.C:
	case <-runCtx.Done():
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelShutdown()
	if !inputReturned {
		select {
		case inputErr = <-returned:
			inputReturned = true
		case <-shutdownCtx.Done():
			// The job is over: a cycle finished from now on is not recorded.
			cancelRun()
		}
	}
	cycle, finished := sched.Result()
	// A cancellation that reached the input, before or after its cycle,
	// cut its work short.
	cancelled := ctx.Err() != nil

	// The checkpoint barrier.
	pipeline.waitAcked(shutdownCtx)
	counts := pipeline.end()
	var drainErr error
	if unacked := counts.published - counts.acked; unacked > 0 {
		drainErr = fmt.Errorf("drain timed out with %d of %d published events not acknowledged", unacked, counts.published)
		log.Warnf("%d of %d published events were not acknowledged when the job ended.", unacked, counts.published)
	}
	// Close what the input left open; it publishes nothing more.
	pipeline.closeClients()

	rep := Report{
		Published: counts.published,
		Dropped:   counts.dropped,
		Acked:     counts.acked,
		Health:    health.get(),
	}
	if finished {
		rep.Outcome = cycle.Outcome
	}

	var errs []error
	if cancelled {
		errs = append(errs, fmt.Errorf("the job was cancelled: %w", context.Cause(ctx)))
	}
	if !inputReturned {
		errs = append(errs, fmt.Errorf("the input did not stop within the %v shutdown timeout", shutdownTimeout))
	}
	if inputReturned && !finished && inputErr == nil && !cancelled {
		errs = append(errs, errors.New("the input returned without finishing a cycle"))
	}
	errs = append(errs, drainErr, inputErr, cycle.Err)
	rep.Err = errors.Join(errs...)

	switch {
	case cancelled:
		rep.Result = Cancelled
	case !inputReturned || drainErr != nil:
		rep.Result = TimedOut
	case rep.Err != nil:
		rep.Result = Failed
	default:
		rep.Result = Succeeded
	}
	return rep
}
