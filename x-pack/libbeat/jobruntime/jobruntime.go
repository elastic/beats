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
// stops the job from outside if the cycle overruns. It wraps the host's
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

const (
	defaultHardStop     = 30 * time.Second
	defaultDrainTimeout = 30 * time.Second
)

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
	// HardStop is how long after the budget the job is cancelled if the
	// component has not reached a safe point. Zero means 30s.
	HardStop time.Duration
	// DrainTimeout bounds the wait, once the component returned or the job
	// was cancelled, for the component to return and for what it published
	// to be acknowledged. Zero means 30s.
	DrainTimeout time.Duration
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
// the job is stopped from outside or overruns its budget. The returned error
// is the component's own, such as a failed setup.
type Input func(ctx context.Context, env Env) error

// Report is the result of a job.
type Report struct {
	// Outcome is how the cycle ended: schedule.Exhausted when there was
	// nothing more to do, schedule.More when the budget was spent with work
	// left. Zero when the cycle did not finish: the job was cancelled, or
	// the component failed or never ran a cycle.
	Outcome schedule.Outcome
	// Cancelled is true when the job was stopped from outside, or overran
	// its budget, before the cycle finished. Events the cycle published
	// were still drained, but whatever it was doing was cut short.
	Cancelled bool

	// Published counts the events handed to the pipeline, Dropped the
	// events the pipeline's processors dropped, and Acked the published
	// events acknowledged.
	Published, Dropped, Acked int64
	// Drained is true when every published event was acknowledged before
	// the drain deadline. A component that keeps a cursor writes it when
	// its events are acknowledged, so a drained job has written them.
	Drained bool

	// Health is the last status the component reported. A job can be
	// Complete with the component Degraded: a source that answers every
	// request with an error leaves nothing to publish and nothing to wait
	// for, and the component reports the failure through its status.
	Health Health

	// Err is why the job failed: the component's error, the cycle's error,
	// a drain timeout, or a component that returned without finishing a
	// cycle.
	Err error
}

// Complete reports whether the job did what it was given: the cycle finished
// and everything it published was acknowledged.
func (r Report) Complete() bool {
	return r.Err == nil && !r.Cancelled && r.Outcome != 0 && r.Drained
}

// Run runs one job of the component that input builds. It blocks until the
// component returned and the events it published were acknowledged, or until
// the drain deadline.
//
// The job is cancelled when ctx is, or when the component has not finished
// its cycle at Budget plus HardStop. A cancelled job's pipeline clients are
// closed, so the component stops publishing, and the job waits up to
// DrainTimeout for the component to return and its events to be
// acknowledged. A component still running then is abandoned and reported.
func Run(ctx context.Context, job Job, input Input) Report {
	if job.Pipeline == nil {
		return Report{Err: errors.New("jobruntime: a job needs a pipeline")}
	}
	hardStop := job.HardStop
	if hardStop <= 0 {
		hardStop = defaultHardStop
	}
	drainTimeout := job.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = defaultDrainTimeout
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	pipeline := newJobPipeline(job.Pipeline)
	// A cancelled job stops publishing.
	defer context.AfterFunc(runCtx, pipeline.closeClients)()

	var deadline time.Time
	stopHardStop := func() bool { return false }
	if job.Budget > 0 {
		deadline = time.Now().Add(job.Budget)
		stopHardStop = time.AfterFunc(job.Budget+hardStop, cancelRun).Stop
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
		stopHardStop()
	case <-runCtx.Done():
	}

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), drainTimeout)
	defer cancelDrain()
	if !inputReturned {
		select {
		case inputErr = <-returned:
			inputReturned = true
		case <-drainCtx.Done():
		}
	}
	cycle, finished := sched.Result()
	cancelled := !finished && runCtx.Err() != nil

	// The checkpoint barrier: wait until every event the component
	// published was acknowledged, and so its cursor, if it keeps one,
	// written.
	drainErr := pipeline.waitAcked(drainCtx)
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
		errs = append(errs, fmt.Errorf("the component did not return within %v of the job's cancellation", drainTimeout))
	}
	errs = append(errs, drainErr, inputErr, cycle.Err)
	if inputReturned && !finished && !cancelled && inputErr == nil {
		errs = append(errs, errors.New("the component returned without finishing a cycle"))
	}
	rep.Err = errors.Join(errs...)
	return rep
}
