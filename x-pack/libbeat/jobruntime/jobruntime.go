// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package jobruntime runs a periodic component as a bounded job: one cycle of
// its work, on a budget, ending with a Report the host can trust. The host
// decides when jobs run; the component never knows it is not running in its
// own loop.
//
// A component that works through a schedule.Scheduler can be run by a Beat on
// its interval (schedule.Periodic) or here, one job at a time. Run gives the
// component a schedule.Once that runs a single cycle on the job's budget, and
// bounds how long the job takes to stop once the budget is spent. It wraps the host's
// pipeline to count what the job publishes and wait, at the end of the job,
// until every published event was acknowledged. The Report then says how the
// cycle ended, whether everything it published was acknowledged, and the
// component's own last status.
//
// The package is shared by every Beat. It knows nothing of how a Beat builds
// its inputs or metricsets: each Beat has an adapter, an Input, that builds
// the component from the Env of the job and runs it.
package jobruntime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

const defaultShutdownTimeout = 30 * time.Second

// Job is one bounded run of a component.
type Job struct {
	// Pipeline is where the component publishes. The host owns it: Run
	// connects clients through it but never disconnects it. Its clients
	// must report every acknowledged event through their
	// ClientConfig.EventListener, as the libbeat publisher pipeline does.
	Pipeline beat.PipelineConnector
	// Budget is how long the component may work. At its end the component
	// stops at its next safe point, and the cycle ends with
	// schedule.More. Zero means no budget: the cycle ends when there is
	// nothing more to do, and only ctx stops it from outside.
	Budget time.Duration
	// ShutdownTimeout is how long the job may take to stop. It starts when
	// the budget is spent, the component returns or ctx is cancelled,
	// whichever is first, and covers the component reaching a safe point
	// and returning, and the acknowledgement of everything it published.
	// When it ends the job is over: a component still running is
	// cancelled and abandoned. A job with a budget so ends by Budget plus
	// ShutdownTimeout. Zero means 30s.
	ShutdownTimeout time.Duration
}

// Env is what a job gives its component.
type Env struct {
	// Scheduler is a schedule.Once: it runs one cycle on the job's budget.
	// The adapter hands it to the component in place of
	// schedule.Periodic.
	Scheduler schedule.Scheduler
	// Pipeline is Job.Pipeline as the job sees it. The component must
	// publish through it, not through Job.Pipeline, for its events to be
	// counted.
	Pipeline beat.PipelineConnector
	// Status receives the component's status. The adapter hands it to the
	// component as its status reporter; the last status is
	// Report.Health.
	Status status.StatusReporter
}

// Input runs one job of a component: it builds the component from env, runs
// it with ctx and returns when the component returned. ctx is cancelled when
// the job is stopped from outside, or when its shutdown timeout ends with the
// component still running. The returned error
// is the component's own, such as a failed setup.
type Input func(ctx context.Context, env Env) error

// Report is the result of a job.
type Report struct {
	// Outcome is how the cycle ended: schedule.Exhausted when there was
	// nothing more to do, schedule.More when the budget was spent with work
	// left. Zero when the cycle did not finish: the job was cancelled, or
	// the component failed or never ran a cycle.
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
	// the shutdown timeout ended. A component that keeps a cursor writes
	// it when its events are acknowledged, so a drained job has written
	// them.
	Drained bool

	// Health is the last status the component reported. A job can be
	// Complete with the component Degraded: a source that answers every
	// request with an error leaves nothing to publish and nothing to wait
	// for, and the component reports the failure through its status.
	Health Health

	// Err is why the job failed: the component's error, the cycle's error,
	// events not acknowledged in time, a component that did not stop in
	// time, or one that returned without finishing a cycle.
	Err error
}

// Complete reports whether the job did what it was given: the cycle finished
// and everything it published was acknowledged.
func (r Report) Complete() bool {
	return r.Err == nil && !r.Cancelled && r.Outcome != 0 && r.Drained
}

// Run runs one job of the component that input builds. It blocks until the
// component returned and the events it published were acknowledged, or until
// the shutdown timeout ended.
//
// The shutdown timeout starts when the budget is spent, the component
// returns or ctx is cancelled. A spent budget leaves the component running to
// its next safe point. A cancelled ctx cancels the component and closes the
// job's pipeline clients, so it stops publishing. When the shutdown timeout
// ends, a component still running is cancelled the same way and abandoned,
// and the job is reported as it stands.
func Run(ctx context.Context, job Job, input Input) Report {
	if job.Pipeline == nil {
		return Report{Err: errors.New("jobruntime: a job needs a pipeline")}
	}
	shutdownTimeout := job.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = defaultShutdownTimeout
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	pipeline := newJobPipeline(job.Pipeline)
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
	health := &healthRecorder{}

	returned := make(chan error, 1)
	go func() {
		returned <- input(runCtx, Env{Scheduler: sched, Pipeline: pipeline, Status: health})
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
			// The job is over. The component stops publishing, and a
			// cycle it finishes from now on is not recorded.
			cancelRun()
		}
	}
	cycle, finished := sched.Result()
	cancelled := !finished && runCtx.Err() != nil

	// The checkpoint barrier: wait until every event the component
	// published was acknowledged, and so its cursor, if it keeps one,
	// written.
	drainErr := pipeline.waitAcked(shutdownCtx)
	counts := pipeline.counts()
	// Close what the component left open; it publishes nothing more.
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
	if !inputReturned {
		errs = append(errs, fmt.Errorf("the component did not stop within the %v shutdown timeout", shutdownTimeout))
	}
	errs = append(errs, drainErr, inputErr, cycle.Err)
	if inputReturned && !finished && !cancelled && inputErr == nil {
		errs = append(errs, errors.New("the component returned without finishing a cycle"))
	}
	rep.Err = errors.Join(errs...)
	return rep
}
