// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package jobruntime runs a periodic input as a bounded job: one cycle of
// its work, on a budget, ending with a Report the host can trust. The host
// decides when jobs run; the input never knows it is not running in its own
// loop.
//
// An input here is anything that publishes events through a Beat's publisher
// pipeline: a Filebeat input, a Metricbeat metricset, or any other pipeline
// client. One that works through a schedule.Scheduler can be run by its Beat
// on its interval (schedule.Periodic) or here, one job at a time. Run gives
// it a schedule.Once that runs a single cycle on the job's budget, and bounds
// how long the job takes to stop once the budget is spent. It wraps the
// host's pipeline to count what the input publishes and wait, at the end of
// the job, until every published event was acknowledged. The Report then
// says how the cycle ended, whether everything it published was
// acknowledged, and the input's own last status.
//
// The package is shared by every Beat. It knows nothing of how a Beat builds
// its inputs or metricsets: each Beat has an adapter, an Input func, that
// builds the input from the job's Env and runs it.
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
	// ID identifies the job, and is the ID of the input it runs: the same
	// for every run of the job, as an input's id is for every start in a
	// Beat.
	ID string
	// InputType is the type of the input the job runs, such as aws-s3.
	InputType string
	// Pipeline is where the input publishes. The host owns it: Run
	// connects clients through it but never disconnects it. Its clients
	// must report every acknowledged event through their
	// ClientConfig.EventListener, as the libbeat publisher pipeline does.
	Pipeline beat.PipelineConnector
	// Logger is the host's logger. The job names it after InputType and
	// adds the field id, as Filebeat does for an input's logger, logs every
	// change of the input's status to it, and gives it to the input as
	// Env.Logger.
	Logger *logp.Logger
	// Budget is how long the input may work. At its end the input stops
	// at its next safe point, and the cycle ends with schedule.More. Zero means no budget: the cycle ends when there is
	// nothing more to do, and only ctx stops it from outside.
	Budget time.Duration
	// ShutdownTimeout is how long the job may take to stop. It starts when
	// the budget is spent, the input returns or ctx is cancelled,
	// whichever is first, and covers the input reaching a safe point and
	// returning, and the acknowledgement of everything it published. When
	// it ends the job is over: an input still running is cancelled and
	// abandoned. A job with a budget so ends by Budget plus
	// ShutdownTimeout. Zero means 30s.
	ShutdownTimeout time.Duration
}

// Env is what a job gives its input.
type Env struct {
	// ID and InputType are the job's. The adapter builds the input with
	// them, as a Beat builds an input with its id and type.
	ID, InputType string
	// Logger is the job's logger, named after the input type and with the
	// field id. The adapter builds the input with it, so that the input's
	// logs and the job's carry the same fields.
	Logger *logp.Logger
	// Scheduler runs the input's cycles for this job, on the job's budget.
	// The adapter hands it to the input in place of schedule.Periodic.
	Scheduler schedule.Scheduler
	// Pipeline is Job.Pipeline as the job sees it. The input must
	// publish through it, not through Job.Pipeline, for its events to be
	// counted.
	Pipeline beat.PipelineConnector
	// Status receives the input's status. The adapter hands it to the
	// input as its status reporter; the last status is Report.Health.
	Status status.StatusReporter
}

// Input is a Beat's adapter for one job of an input: it builds the input from
// env, runs it with ctx and returns when the input returned. ctx is cancelled
// when the job is stopped from outside, or when its shutdown timeout ends
// with the input still running. The returned error is the input's own, such
// as a failed setup.
type Input func(ctx context.Context, env Env) error

// Report is the result of a job. Err is nil when the job succeeded: its cycle
// finished and everything it published was acknowledged. The other fields
// say how the job went, whether or not it succeeded.
type Report struct {
	// Err is why the job did not succeed: the input's error, the cycle's
	// error, events not acknowledged in time, an input that did not stop
	// in time or returned without finishing a cycle, or a cancellation.
	Err error

	// Outcome is how the cycle ended: schedule.Exhausted when there was
	// nothing more to do, schedule.More when the budget was spent with work
	// left. Zero when the cycle did not finish.
	Outcome schedule.Outcome
	// Cancelled is true when the job was stopped, from outside or at the
	// end of its shutdown timeout, before the cycle finished: whatever the
	// cycle was doing was cut short. What it published before is counted,
	// and the job still waits for it to be acknowledged.
	Cancelled bool

	// Published counts the events handed to the pipeline, Dropped the
	// events the pipeline's processors dropped, and Acked the published
	// events acknowledged.
	Published, Dropped, Acked int64
	// Drained is true when every published event was acknowledged before
	// the shutdown timeout ended. An input that keeps a cursor writes it
	// when its events are acknowledged, so a drained job has written them.
	Drained bool

	// Health is the last status the input reported. A job can succeed with
	// the input Degraded: a source that answers every request with an
	// error leaves nothing to publish and nothing to wait for, and the
	// input reports the failure through its status.
	Health Health
}

// Run runs one job of an input, through the adapter input. It blocks until
// the input returned and the events it published were acknowledged, or until
// the shutdown timeout ended.
//
// The shutdown timeout starts when the budget is spent, the input returns
// or ctx is cancelled. A spent budget leaves the input running to its next
// safe point. A cancelled ctx cancels the input and closes the
// job's pipeline clients, so it stops publishing. When the shutdown timeout
// ends, an input still running is cancelled the same way and abandoned,
// and the job is reported as it stands.
func Run(ctx context.Context, job Job, input Input) Report {
	if job.Pipeline == nil {
		return Report{Err: errors.New("jobruntime: a job needs a pipeline")}
	}
	if job.Logger == nil {
		return Report{Err: errors.New("jobruntime: a job needs a logger")}
	}
	if job.ID == "" || job.InputType == "" {
		return Report{Err: errors.New("jobruntime: a job needs an ID and an input type")}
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

	var (
		deadline  time.Time
		budgetEnd <-chan time.Time
	)
	if job.Budget > 0 {
		deadline = time.Now().Add(job.Budget)
		timer := time.NewTimer(job.Budget)
		defer timer.Stop()
		budgetEnd = timer.C
	}
	sched := schedule.NewOnce(deadline)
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
	case <-budgetEnd:
	case <-runCtx.Done():
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelShutdown()
	if !inputReturned {
		select {
		case inputErr = <-returned:
			inputReturned = true
		case <-shutdownCtx.Done():
			// The job is over. The input stops publishing, and a
			// cycle it finishes from now on is not recorded.
			cancelRun()
		}
	}
	cycle, finished := sched.Result()
	cancelled := !finished && runCtx.Err() != nil

	// The checkpoint barrier: wait until every event the input
	// published was acknowledged, and so its cursor, if it keeps one,
	// written.
	pipeline.waitAcked(shutdownCtx)
	counts := pipeline.end()
	var drainErr error
	if unacked := counts.published - counts.acked; unacked > 0 {
		drainErr = fmt.Errorf("drain timed out with %d of %d published events not acknowledged", unacked, counts.published)
		log.Warnf("%d of %d published events were not acknowledged when the job ended. "+
			"They may still be delivered, and a later run may deliver them again.", unacked, counts.published)
	}
	// Close what the input left open; it publishes nothing more.
	pipeline.closeClients()

	rep := Report{
		Cancelled: cancelled,
		Published: counts.published,
		Dropped:   counts.dropped,
		Acked:     counts.acked,
		Drained:   drainErr == nil,
		Health:    health.get(),
	}
	if finished {
		rep.Outcome = cycle.Outcome
	}

	var errs []error
	switch {
	case !inputReturned:
		errs = append(errs, fmt.Errorf("the input did not stop within the %v shutdown timeout", shutdownTimeout))
	case cancelled:
		// Only ctx cancels a job whose input returned.
		errs = append(errs, fmt.Errorf("the job was cancelled before its cycle finished: %w", context.Cause(ctx)))
	case !finished && inputErr == nil:
		errs = append(errs, errors.New("the input returned without finishing a cycle"))
	}
	errs = append(errs, drainErr, inputErr, cycle.Err)
	rep.Err = errors.Join(errs...)
	return rep
}
